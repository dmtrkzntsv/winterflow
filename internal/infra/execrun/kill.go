package execrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/backup/helper"
	"winterflow/internal/infra/dockerapi"
)

// Killer ends every process in containerID whose environment has
// WF_RUN_ID=runID. gone is true when none is left (or the container is not
// running). gone alone never ends a run: the helper also finds nothing when
// it cannot read environ, or when the daemon has not launched the process
// yet, so the caller confirms with ExecInspect.
type Killer func(ctx context.Context, containerID, runID string) (gone bool, err error)

// killScript runs in the helper with the run id as $1 ("wf-kill" fills $0):
// SIGTERM to every process whose environment holds the exact line
// WF_RUN_ID=$1 (the helper itself excluded), up to 10 one-second polls,
// SIGKILL to what remains. Exit 0 when none remain, 3 when some do.
const killScript = `want="WF_RUN_ID=$1"
pids() {
	for d in /proc/[0-9]*; do
		p=${d#/proc/}
		[ "$p" = "$$" ] && continue
		tr '\000' '\n' 2>/dev/null <"$d/environ" | grep -qxF -e "$want" && echo "$p"
	done
	return 0
}
left=$(pids)
[ -z "$left" ] && exit 0
kill -TERM $left 2>/dev/null
i=0
while [ "$i" -lt 10 ]; do
	sleep 1
	left=$(pids)
	[ -z "$left" ] && exit 0
	i=$((i + 1))
done
kill -KILL $left 2>/dev/null
sleep 1
left=$(pids)
[ -z "$left" ] && exit 0
exit 3`

// killHelperLimits keep a kill helper small and quiet: no privileges gained
// through exec, no container log, a small memory and process cap (the
// script forks a few short-lived tr and grep at a time) and a low CPU
// weight.
var killHelperLimits = []string{
	"--security-opt", "no-new-privileges", "--log-driver", "none",
	"--memory", "32m", "--pids-limit", "32", "--cpu-shares", "256",
}

// DockerKiller builds the helper: docker run --rm --pid=container:<id>
// --network none --cap-drop ALL --cap-add KILL --cap-add SYS_PTRACE
// --cap-add DAC_READ_SEARCH <killHelperLimits> alpine:3.20 sh -c <script>
// wf-kill <runID>.
// run executes `docker` with args and returns its combined output; its error
// carries the exit code through an ExitCode() int method (exec.ExitError).
func DockerKiller(run func(ctx context.Context, args []string) ([]byte, error)) Killer {
	return func(ctx context.Context, containerID, runID string) (bool, error) {
		if !command.ValidRunID(runID) {
			return false, fmt.Errorf("invalid run id %q", runID)
		}
		if containerID == "" {
			return false, errors.New("no container id")
		}
		args := []string{"run", "--rm", "--pid=container:" + containerID, "--network", "none",
			"--cap-drop", "ALL", "--cap-add", "KILL", "--cap-add", "SYS_PTRACE", "--cap-add", "DAC_READ_SEARCH"}
		args = append(args, killHelperLimits...)
		args = append(args, helper.Image, "sh", "-c", killScript, "wf-kill", runID)
		out, err := run(ctx, args)
		if err == nil {
			return true, nil
		}
		var coder interface{ ExitCode() int }
		if errors.As(err, &coder) && coder.ExitCode() == 3 {
			return false, nil
		}
		text := string(out) + " " + err.Error()
		if strings.Contains(text, "No such container") || strings.Contains(text, "is not running") {
			return true, nil
		}
		return false, fmt.Errorf("kill helper: %w: %s", err, strings.TrimSpace(string(out)))
	}
}

// backoff is the wait before kill retry n (0-based): retryEvery doubling,
// capped at retryMax.
func (t timings) backoff(n int) time.Duration {
	d := t.retryEvery
	for range n {
		if d >= t.retryMax/2 {
			return t.retryMax
		}
		d *= 2
	}
	return min(d, t.retryMax)
}

// inspectEnded asks the daemon whether run lv's exec is over: ended or
// unknown to the daemon. An inspect error is "can't tell" (false).
func (g *Registry) inspectEnded(ctx context.Context, execID string) (dockerapi.ExecState, bool) {
	ictx, cancel := context.WithTimeout(ctx, g.tm.callBound)
	defer cancel()
	st, err := g.eng.ExecInspect(ictx, execID)
	if err != nil {
		g.debug("exec inspect failed", "exec", execID, "error", err)
		return st, false
	}
	return st, !st.Found || st.Ended()
}

// killConfirmed runs the killer once and, when it reports gone, confirms
// with an inspect. ended means the exec is over (st says how); gone without
// ended means the helper found nothing while the exec still reads live (or
// the inspect failed). The helper waits for one of the server's
// helperSlots first, with ctx and, when queueBy is set, until then
// (ErrStopQueued: nothing was tried); onSlot, when set, is called once the
// slot is held, before the helper starts. The slot is held for the helper
// alone, and its killBound starts only once the slot is held.
func (g *Registry) killConfirmed(ctx context.Context, containerID, runID, execID string, queueBy time.Time, onSlot func()) (st dockerapi.ExecState, gone, ended bool, err error) {
	if err := g.acquireHelper(ctx, queueBy); err != nil {
		return st, false, false, err
	}
	if onSlot != nil {
		onSlot()
	}
	kctx, cancel := context.WithTimeout(ctx, g.tm.killBound)
	gone, err = g.kill(kctx, containerID, runID)
	cancel()
	g.releaseHelper()
	if err != nil || !gone {
		return st, false, false, err
	}
	st, ended = g.inspectEnded(ctx, execID)
	return st, true, ended, nil
}

// acquireHelper takes one of the server's helper slots, waiting with ctx
// and, when queueBy is set, until then. Called with no lock held, and with
// the run's killSem (if any) already held. A wait that ends answers
// ErrStopQueued.
func (g *Registry) acquireHelper(ctx context.Context, queueBy time.Time) error {
	select {
	case g.helpers <- struct{}{}:
		return nil
	default:
	}
	var limit <-chan time.Time
	if !queueBy.IsZero() {
		t := time.NewTimer(time.Until(queueBy))
		defer t.Stop()
		limit = t.C
	}
	select {
	case g.helpers <- struct{}{}:
		return nil
	case <-limit:
		return ErrStopQueued
	case <-ctx.Done():
		return fmt.Errorf("%w (%v)", ErrStopQueued, ctx.Err())
	}
}

func (g *Registry) releaseHelper() { <-g.helpers }

// acquireKill takes lv's kill slot, so one helper runs per run at a time.
func acquireKill(ctx context.Context, lv *live) error {
	select {
	case lv.killSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseKill(lv *live) { <-lv.killSem }

// stopKill is a stop's kill, with lv's kill slot held: the helper, then the
// inspect; while the helper finds nothing but the exec still reads live, the
// helper runs again every killPoll for up to termGrace after the first one.
// The first helper waits for a server slot until queueBy (when set) and ctx;
// a wait that ends answers ErrStopQueued with the run untouched. Once the
// first helper holds its slot, the whole kill (that helper and its inspect,
// the grace, every re-run with its wait for a slot and its inspect) ends
// within killBound + callBound + termGrace: a re-run is cut at what is left
// of that budget and then answers ErrStillAlive, so a stop never outlasts
// the API's wait. On success the confirmed end is left on lv for its
// watcher. The stopping flag is set once a helper holds its slot, so an end
// the signal causes reads stopped (and one that came while the stop queued
// does not); it is cleared again when the stop fails.
func (g *Registry) stopKill(ctx context.Context, lv *live, queueBy time.Time) error {
	g.mu.Lock()
	if lv.confirmed != nil || lv.isDone() {
		g.mu.Unlock()
		return nil
	}
	cid, runID, execID := lv.rec.ContainerID, lv.rec.RunID, lv.rec.ExecID
	g.mu.Unlock()
	var budgetEnd time.Time // set once the first helper holds its slot
	markStopping := func() {
		if budgetEnd.IsZero() {
			budgetEnd = time.Now().Add(g.tm.killBound + g.tm.callBound + g.tm.termGrace)
		}
		g.mu.Lock()
		if !lv.isDone() && lv.confirmed == nil {
			lv.stopping = true
		}
		g.mu.Unlock()
	}
	fail := func(err error) error {
		g.mu.Lock()
		if !lv.isDone() && lv.confirmed == nil {
			lv.stopping = false
		}
		g.mu.Unlock()
		return err
	}
	var deadline time.Time // termGrace from the first helper's end
	for {
		kctx, cancel := ctx, context.CancelFunc(func() {})
		if !budgetEnd.IsZero() {
			// A re-run (its slot wait, the helper and the inspect) gets what
			// is left of the budget.
			kctx, cancel = context.WithDeadline(ctx, budgetEnd)
		}
		st, gone, ended, err := g.killConfirmed(kctx, cid, runID, execID, queueBy, markStopping)
		cut := kctx.Err() != nil && ctx.Err() == nil
		cancel()
		if !ended && cut {
			// The budget ran out under a re-run: the end was not confirmed.
			return fail(ErrStillAlive)
		}
		if errors.Is(err, ErrStopQueued) {
			if !deadline.IsZero() {
				// A re-run found no slot within the grace.
				return fail(ErrStillAlive)
			}
			return fail(err)
		}
		if err != nil {
			return fail(fmt.Errorf("%w (%v)", ErrStillAlive, err))
		}
		if ended {
			g.confirm(lv, st)
			return nil
		}
		if !gone {
			return fail(ErrStillAlive) // the helper's own TERM, wait and KILL did not end it
		}
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(g.tm.termGrace)
		}
		if time.Now().Add(g.tm.killPoll).After(deadline) {
			return fail(ErrStillAlive)
		}
		// A re-run waits for a slot no later than the grace's end.
		queueBy = deadline
		t := time.NewTimer(g.tm.killPoll)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return fail(ctx.Err())
		}
	}
}

// confirm leaves a confirmed end on lv and wakes its watcher to write it.
func (g *Registry) confirm(lv *live, st dockerapi.ExecState) {
	g.mu.Lock()
	if lv.confirmed == nil {
		lv.confirmed = &st
	}
	g.mu.Unlock()
	lv.poke()
}
