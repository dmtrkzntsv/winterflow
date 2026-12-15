package execrun

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/dockerapi"
)

// Sweep settles the runs a previous agent left live on disk; call it once at
// agent start, before commands are served (Start, Stop and List wait for
// it). Each run gets sweepRunBound, the whole sweep sweepBound: a run whose
// container is gone, or whose processes the helper ends and the daemon
// confirms over, is marked lost; any other (the kill failed, the exec still
// reads live, no time was left) is re-adopted: it holds its slot and the
// adopt guard, is followed by inspect and killed again with the backoff,
// and ends lost. Its output is not captured any more. A starting run that
// provably never ran (no exec was created, or the daemon reads it created and
// never started) is marked StartFailed; a starting one it adopts reads
// running.
func (g *Registry) Sweep(ctx context.Context) {
	defer g.sweepOnce.Do(func() { close(g.swept) })
	ctx, cancel := context.WithTimeout(ctx, g.tm.sweep)
	defer cancel()
	runs, err := g.store.All()
	if err != nil {
		g.warn("exec runs not swept", "error", err)
		return
	}
	pruned := map[string]bool{}
	for _, r := range runs {
		if ended(r.Status) {
			// Monitoring hides the container of a run given a secret for a
			// while after it ended, across a restart too.
			if r.EndedAt != nil {
				g.mu.Lock()
				g.noteSecretEndLocked(r, *r.EndedAt)
				g.mu.Unlock()
			}
			continue
		}
		r.OutputBytes, r.Truncated = logTotals(g.store.Dir(r.AppID), r.RunID)
		var over, neverStarted bool
		var st dockerapi.ExecState
		var why string
		switch {
		case r.ContainerID == "" || r.ExecID == "":
			// Recorded before its exec was created, or created and never
			// started (the start comes after the exec id is written): never
			// adopted, even with no time left.
			over, neverStarted, why = true, true, "the agent restarted before the command started"
		case ctx.Err() != nil:
			g.adoptRun(r)
			continue
		default:
			rctx, cancel := context.WithTimeout(ctx, g.tm.sweepRun)
			over, neverStarted, st, why = g.sweepOne(rctx, r)
			cancel()
			if !over {
				g.adoptRun(r)
				continue
			}
		}
		now := time.Now().UTC()
		if st.Ended() {
			r.ExitCode = st.ExitCode
		}
		r.StartFailed = startFailed(r.Status, r.ExitCode, neverStarted)
		r.Status, r.EndedAt = command.RunLost, &now
		if r.Error == "" {
			r.Error = why
		}
		if err := g.store.Put(r); err != nil {
			g.warn("swept exec run not written", "app", r.AppID, "run", r.RunID, "error", err)
		}
		// Published once written, so a history read after the change sees it.
		g.mu.Lock()
		g.noteSecretEndLocked(r, now)
		if !r.StartFailed {
			g.publishLocked(r)
		}
		g.mu.Unlock()
		pruned[r.AppID] = true
	}
	for app := range pruned {
		if err := g.store.Prune(app, g.tm.keepEnded); err != nil {
			g.warn("exec runs not pruned", "app", app, "error", err)
		}
	}
}

// sweepOne decides whether a run left live is over; why says how.
// neverStarted is the daemon reading its exec created and never started.
func (g *Registry) sweepOne(ctx context.Context, r command.Run) (over, neverStarted bool, st dockerapi.ExecState, why string) {
	const restarted = "the agent restarted while the command ran"
	cctx, cancel := context.WithTimeout(ctx, g.tm.callBound)
	running, err := g.eng.ContainerRunning(cctx, r.ContainerID)
	cancel()
	if err != nil {
		g.warn("swept exec run's container not checked", "app", r.AppID, "run", r.RunID, "error", err)
		return false, false, st, ""
	}
	if !running {
		return true, false, st, restarted + "; its container is gone"
	}
	if g.neverLaunched(ctx, r.ExecID) {
		return true, true, st, "the agent restarted before the command started"
	}
	st, _, ended, err := g.killConfirmed(ctx, r.ContainerID, r.RunID, r.ExecID, time.Time{}, nil)
	if err != nil {
		g.warn("swept exec run not killed", "app", r.AppID, "run", r.RunID, "error", err)
	}
	if !ended {
		return false, false, st, ""
	}
	return true, false, st, restarted + "; it was stopped"
}

// adoptRun tracks a run Sweep could not end: it holds a slot and the adopt
// guard until its watcher sees it end.
func (g *Registry) adoptRun(r command.Run) {
	if r.Status == command.RunStarting {
		// Its exec was created, and nothing showed it never started (the
		// sweep may have run out of time, or its container could not be
		// checked): it may have run, so it is followed, and listed, as a
		// running one.
		r.Status = command.RunRunning
		if err := g.store.Put(r); err != nil {
			g.warn("adopted exec run not written", "app", r.AppID, "run", r.RunID, "error", err)
		}
	}
	var release func()
	if g.adopt != nil {
		rel, err := g.adopt(r.AppID)
		if err != nil {
			g.warn("swept exec run not guarded", "app", r.AppID, "run", r.RunID, "error", err)
		} else {
			release = rel
		}
	}
	lv := newLive(r)
	lv.adopted = true
	lv.written = true
	lv.release = release
	lv.closeLeft()
	g.mu.Lock()
	g.runs[runKey{r.AppID, r.RunID}] = lv
	g.publishLocked(r)
	g.mu.Unlock()
	g.wg.Add(1)
	go g.watch(lv)
}

// logTotals reads a run's output log for its total and whether the oldest
// bytes were dropped (a run whose watcher is gone never recorded them).
func logTotals(dir, runID string) (total int64, truncated bool) {
	segs, _, err := listSegments(dir, runID)
	held := heldChain(segs)
	if err != nil || len(held) == 0 {
		return 0, false
	}
	last := held[len(held)-1]
	return last.start + last.size, held[0].start > 0
}

// neverLaunched reports a recorded exec that reads created-but-not-started
// on two inspects inspectEvery apart. After a restart nothing will start it
// (the agent that would have is gone), so unlike a live run's, such an exec
// is over. Any inspect error or another state is false.
func (g *Registry) neverLaunched(ctx context.Context, execID string) bool {
	created := func() bool {
		ictx, cancel := context.WithTimeout(ctx, g.tm.callBound)
		defer cancel()
		st, err := g.eng.ExecInspect(ictx, execID)
		return err == nil && st.Found && !st.Running && st.ExitCode == nil
	}
	if !created() {
		return false
	}
	t := time.NewTimer(g.tm.inspectEvery)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
		return false
	}
	return created()
}
