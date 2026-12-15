package sysmetrics

import (
	"testing"
	"time"
)

const otherCID = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

// hideTree is baseTree plus a second process in container cid, one in
// another container, and one whose cgroup file is gone.
func hideTree(t *testing.T) string {
	root := baseTree(t)
	write(t, root, map[string]string{
		"proc/43/stat":    statLine(43, "mysql", "S", 42, 1, 1, 1, 950),
		"proc/43/cmdline": "mysql\x00-pS3cret\x00",
		"proc/43/cgroup":  "0::/system.slice/docker-" + cid + ".scope\n",
		"proc/44/stat":    statLine(44, "redis-server", "S", 1, 1, 1, 1, 960),
		"proc/44/cmdline": "redis-server\x00--port\x006379\x00",
		"proc/44/cgroup":  "0::/system.slice/docker-" + otherCID + ".scope\n",
		"proc/45/stat":    statLine(45, "mysql", "S", 1, 1, 1, 1, 970),
		"proc/45/cmdline": "mysql\x00-pS3cret\x00",
	})
	return root
}

func TestHideContainers(t *testing.T) {
	root := hideTree(t)
	c := &fakeClock{t: time.Unix(1700001000, 0)}
	p := newTestProcesses(root, c)
	var calls []time.Time
	p.HideContainers(func(since time.Time) []string {
		calls = append(calls, since)
		return []string{cid}
	})
	resp, err := p.List()
	if err != nil {
		t.Fatal(err)
	}
	// The second reading (the one answered) started after the first's
	// second of sleep.
	if want := time.Unix(1700001000, 0).Add(firstGap - time.Minute); len(calls) != 1 || !calls[0].Equal(want) {
		t.Fatalf("asked %v, want once with %v", calls, want)
	}
	got := byPID(resp.Processes)
	for _, pid := range []int{42, 43} {
		if got[pid].Cmdline != HiddenCmdline {
			t.Fatalf("pid %d cmdline %q", pid, got[pid].Cmdline)
		}
	}
	if got[44].Cmdline != "redis-server --port 6379" || got[1].Cmdline != "/sbin/init splash" {
		t.Fatalf("other command lines: %q, %q", got[44].Cmdline, got[1].Cmdline)
	}
	if p, ok := got[45]; !ok || p.Cmdline != "" {
		t.Fatalf("a process whose cgroup was not read: %+v", p)
	}
}

// seqClock answers its times in turn, the last one from then on.
type seqClock struct{ ts []time.Time }

func (c *seqClock) now() time.Time {
	t := c.ts[0]
	if len(c.ts) > 1 {
		c.ts = c.ts[1:]
	}
	return t
}

// An enumeration that took longer than the registry keeps ended runs hides
// every command line.
func TestHideContainersSlowEnumeration(t *testing.T) {
	root := hideTree(t)
	t0 := time.Unix(1700001000, 0)
	c := &seqClock{ts: []time.Time{t0, t0.Add(time.Second), t0.Add(time.Second + 51*time.Minute)}}
	p := NewProcesses(root, 4)
	p.now, p.sleep = c.now, func(time.Duration) {}
	p.HideContainers(func(time.Time) []string { return nil })
	resp, err := p.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, proc := range resp.Processes {
		if proc.Cmdline != "" && proc.Cmdline != HiddenCmdline {
			t.Fatalf("pid %d shows %q", proc.PID, proc.Cmdline)
		}
	}
}
