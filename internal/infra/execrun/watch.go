package execrun

import (
	"context"
	"sync"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
)

// detach lets go of lv at agent shutdown without ending it: the process
// goes on in its container, the record stays live on disk, and the next
// start's Sweep handles it.
func (g *Registry) detach(lv *live) {
	lv.endOnce.Do(func() {
		g.mu.Lock()
		out := lv.out
		g.mu.Unlock()
		if out != nil {
			_ = out.Close()
		}
		if lv.release != nil {
			lv.release()
		}
		lv.closeLeft()
		close(lv.done)
	})
}

// finalFor decides how lv ended from the exec's last state: a stop wins,
// then a sweep's adoption (lost), then a timeout; an exec the daemon no
// longer knows (or a container gone under a live one) is lost.
func (g *Registry) finalFor(lv *live, st dockerapi.ExecState) final {
	g.mu.Lock()
	stopping, timedOut := lv.stopping, lv.timedOut
	g.mu.Unlock()
	f := final{}
	if st.Ended() {
		f.code = st.ExitCode
	}
	switch {
	case stopping:
		f.status = command.RunStopped
	case lv.adopted:
		f.status, f.errText = command.RunLost, "the agent restarted while the command ran; it was stopped"
	case timedOut:
		f.status = command.RunTimedOut
	case st.Ended():
		f.status = command.RunExited
	default:
		f.status, f.errText = command.RunLost, "the command's container or exec went away; its end could not be read"
	}
	return f
}

// watch follows one run until it ends or life does: the stream into the
// output (on a goroutine of its own, since ExecStart blocks), then inspect
// polling, the timeout and its kill retries, and a stop's confirmed end.
func (g *Registry) watch(lv *live) {
	defer g.wg.Done()
	g.mu.Lock()
	rec := lv.rec
	g.mu.Unlock()

	streamCtx, cancelStream := context.WithCancel(g.life)
	defer cancelStream()
	var streamDone chan error
	var accepted chan struct{}
	var pollC, timeoutC, retryC <-chan time.Time
	retries := 0
	streaming := false
	// pendingStart is a start error whose exec could not be inspected yet.
	var pendingStart error

	if lv.adopted {
		pollC = time.After(g.tm.inspectEvery)
		retryC = g.after(g.tm.backoff(0))
		retries = 1
	} else {
		streaming = true
		streamDone = make(chan error, 1)
		accepted = make(chan struct{})
		var once sync.Once
		started := func() { once.Do(func() { close(accepted) }) }
		go func() { streamDone <- g.eng.ExecStart(streamCtx, rec.ExecID, lv.sink, started) }()
		// The clock started with the run and covers all of it, a broken
		// stream included (TimeoutSeconds is at most a day).
		tt := time.NewTimer(time.Until(rec.StartedAt.Add(time.Duration(rec.TimeoutSeconds) * g.tm.timeoutUnit)))
		defer tt.Stop()
		timeoutC = tt.C
	}

	// finish ends the run; a stream still open gets streamDrain to close by
	// itself (the process is over), then is cut.
	finish := func(f final) {
		if streaming {
			t := time.NewTimer(g.tm.streamDrain)
			select {
			case <-streamDone:
			case <-t.C:
				cancelStream()
				<-streamDone
			}
			t.Stop()
			streaming = false
		}
		g.end(lv, f)
	}
	shutdown := func() {
		cancelStream()
		if streaming {
			<-streamDone
		}
		g.detach(lv)
	}
	// check inspects once; true when the run ended. The container is asked
	// only when the inspect failed: a container gone under the exec leaves
	// its end unreadable.
	check := func() bool {
		ictx, cancel := context.WithTimeout(g.life, g.tm.callBound)
		st, err := g.eng.ExecInspect(ictx, rec.ExecID)
		cancel()
		if g.life.Err() != nil {
			return false
		}
		if err == nil && st.Found && !st.Ended() {
			return false
		}
		if err != nil {
			g.debug("exec inspect failed", "exec", rec.ExecID, "error", err)
			cctx, cancel := context.WithTimeout(g.life, g.tm.callBound)
			running, cerr := g.eng.ContainerRunning(cctx, rec.ContainerID)
			cancel()
			if cerr != nil || running {
				return false
			}
			st = dockerapi.ExecState{} // the container is gone: so is the exec's end
		}
		finish(g.finalFor(lv, st))
		return true
	}
	// tryKill is a timeout's (or an adopted run's) kill attempt; true when
	// the run ended. One inspect comes first: a process that ended by itself
	// needs no helper, and must not keep its run slot while the kill waits
	// for one of the server's helper slots (finalFor decides its status as
	// for any end the watcher sees after the timeout).
	tryKill := func() bool {
		if acquireKill(g.life, lv) != nil {
			return false
		}
		g.mu.Lock()
		confirmed := lv.confirmed
		g.mu.Unlock()
		if confirmed != nil {
			releaseKill(lv)
			finish(g.finalFor(lv, *confirmed))
			return true
		}
		if st, ended := g.inspectEnded(g.life, rec.ExecID); ended && g.life.Err() == nil {
			releaseKill(lv)
			finish(g.finalFor(lv, st))
			return true
		}
		st, _, ended, err := g.killConfirmed(g.life, rec.ContainerID, rec.RunID, rec.ExecID, time.Time{}, nil)
		releaseKill(lv)
		if err != nil && g.life.Err() == nil {
			g.warn("exec run kill failed", "app", rec.AppID, "run", rec.RunID, "error", err)
		}
		if ended {
			finish(g.finalFor(lv, st))
			return true
		}
		return false
	}

	for {
		if g.life.Err() != nil {
			shutdown()
			return
		}
		select {
		case <-g.life.Done():
			shutdown()
			return

		case <-accepted:
			accepted = nil
			g.markRunning(lv)

		case err := <-streamDone:
			streaming = false
			if g.life.Err() != nil {
				shutdown()
				return
			}
			if accepted != nil {
				select {
				case <-accepted:
					accepted = nil
					g.markRunning(lv)
				default:
				}
			}
			if accepted != nil {
				// The daemon never accepted the start. Only an inspect that
				// answers decides: launched (the error came after) goes on,
				// not launched fails the start; no answer leaves it pending
				// for the polls.
				accepted = nil
				if err == nil {
					g.markRunning(lv)
				} else {
					switch g.launchState(rec.ExecID) {
					case launched:
						g.markRunning(lv)
					case notLaunched:
						finish(final{status: command.RunLost, errText: err.Error(), startErr: err})
						return
					default:
						pendingStart = err
					}
				}
			}
			if err != nil {
				// The exec goes on in its container; later output is lost.
				g.mu.Lock()
				lv.rec.OutputLost = true
				g.mu.Unlock()
				g.debug("exec run stream broke", "app", rec.AppID, "run", rec.RunID, "error", err)
			}
			pollC = time.After(0)

		case <-pollC:
			if pendingStart != nil {
				switch g.launchState(rec.ExecID) {
				case launched:
					pendingStart = nil
					g.markRunning(lv)
				case notLaunched:
					finish(final{status: command.RunLost, errText: pendingStart.Error(), startErr: pendingStart})
					return
				default:
					pollC = time.After(g.tm.inspectEvery)
					continue
				}
			}
			if check() {
				return
			}
			pollC = time.After(g.tm.inspectEvery)

		case <-timeoutC:
			timeoutC = nil
			g.mu.Lock()
			lv.timedOut = true
			g.mu.Unlock()
			if tryKill() {
				return
			}
			retryC = g.after(g.tm.backoff(retries))
			retries++

		case <-retryC:
			if tryKill() {
				return
			}
			retryC = g.after(g.tm.backoff(retries))
			retries++

		case <-lv.wake:
			g.mu.Lock()
			confirmed := lv.confirmed
			g.mu.Unlock()
			if confirmed != nil {
				finish(g.finalFor(lv, *confirmed))
				return
			}
			if check() {
				return
			}
		}
	}
}

type launch int

const (
	launchUnknown launch = iota // the inspect failed
	launched                    // running or ended
	notLaunched                 // created and never started, or gone
)

// launchState inspects an exec whose start answered an error: the error may
// have come after the daemon launched it.
func (g *Registry) launchState(execID string) launch {
	ictx, cancel := context.WithTimeout(g.life, g.tm.callBound)
	defer cancel()
	st, err := g.eng.ExecInspect(ictx, execID)
	switch {
	case err != nil:
		return launchUnknown
	case st.Found && (st.Running || st.ExitCode != nil):
		return launched
	default:
		return notLaunched
	}
}

// markRunning records that the daemon accepted the start.
func (g *Registry) markRunning(lv *live) {
	g.mu.Lock()
	changed := lv.rec.Status == command.RunStarting
	if changed {
		lv.rec.Status = command.RunRunning
	}
	appID, runID := lv.rec.AppID, lv.rec.RunID
	g.mu.Unlock()
	if changed {
		if err := g.save(lv); err != nil {
			g.warn("exec run record not written", "app", appID, "run", runID, "error", err)
		}
	}
	lv.closeLeft()
}
