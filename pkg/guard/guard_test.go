package guard

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func explode() { panic("bug") }

func TestGo(t *testing.T) {
	got := make(chan string, 1)
	ctx, cancel := context.WithCancel(With(context.Background(), func(p any, stack []byte) {
		got <- p.(string) + string(stack)
	}))
	defer cancel()
	Go(ctx, explode)
	select {
	case s := <-got:
		if !strings.HasPrefix(s, "bug") || !strings.Contains(s, "explode") {
			t.Errorf("told %q, want the panic and where it was", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nobody was told")
	}
}

// Without a handler nothing changes: the process ends.
func TestGoWithoutHandler(t *testing.T) {
	if os.Getenv("GUARD_CHILD") != "" {
		Go(context.Background(), explode)
		time.Sleep(5 * time.Second)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestGoWithoutHandler")
	cmd.Env = append(os.Environ(), "GUARD_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "panic: bug") || !strings.Contains(string(out), "explode") {
		t.Errorf("err = %v, output:\n%s", err, out)
	}
}
