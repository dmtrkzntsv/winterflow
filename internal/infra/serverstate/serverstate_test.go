package serverstate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLock(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if pid, yes, err := Running(dir); yes || err != nil {
		t.Fatalf("no folder: running %v (%d), %v", yes, pid, err)
	}
	if _, err := os.Lstat(dir); err == nil {
		t.Error("asking made the folder")
	}
	release, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "serve.lock")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("serve.lock: %v, %v", fi, err)
	}
	if pid, yes, err := Running(dir); !yes || pid != os.Getpid() || err != nil {
		t.Errorf("held: running %v (%d), %v", yes, pid, err)
	}
	old := lockWait
	lockWait = 20 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
	var running ErrRunning
	if _, err := Lock(dir); !errors.As(err, &running) || running.PID != os.Getpid() {
		t.Errorf("a second one: %v", err)
	}
	// The two locks are not each other's.
	change, err := ChangeLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	var changing ErrChanging
	if _, err := ChangeLock(dir); !errors.As(err, &changing) || changing.PID != os.Getpid() {
		t.Errorf("a second change: %v", err)
	}
	change()
	release()
	if _, yes, err := Running(dir); yes || err != nil {
		t.Errorf("released: running %v, %v", yes, err)
	}
	release, err = Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// Somebody who only asks holds up nobody.
func TestLockWaitsForAQuestion(t *testing.T) {
	dir := t.TempDir()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_, _, _ = Running(dir)
			}
		}
	}()
	for range 50 {
		release, err := Lock(dir)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	close(stop)
	<-done
}

func TestLockFollowsNoLink(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(dir, "serve.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(dir); err == nil {
		t.Error("took a lock through a link")
	}
	if raw, _ := os.ReadFile(other); string(raw) != "keep" {
		t.Errorf("the link's file is now %q", raw)
	}
}

func TestMark(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "certs")
	if m, err := ReadMark(dir); m != nil || err != nil {
		t.Fatalf("none: %v, %v", m, err)
	}
	for _, state := range []string{Claiming, Owned} {
		if err := WriteMark(dir, Mark{ServerID: "srv-1", State: state}); err != nil {
			t.Fatal(err)
		}
		if m, err := ReadMark(dir); err != nil || m == nil || *m != (Mark{ServerID: "srv-1", State: state}) {
			t.Errorf("%s: %+v, %v", state, m, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, MarkFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", fi, err)
	}
	if err := WriteMark(dir, Mark{State: "other"}); err == nil {
		t.Error("wrote a state nobody knows")
	}
	// What can't be read is never "no mark".
	for name, content := range map[string]string{"empty": "", "not JSON": "x", "another state": `{"server_id":"a","state":"later"}`} {
		if err := os.WriteFile(filepath.Join(dir, MarkFile), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if m, err := ReadMark(dir); err == nil || m != nil || !strings.Contains(err.Error(), MarkFile) {
			t.Errorf("%s: %+v, %v", name, m, err)
		}
	}
	// A folder that should be there says nothing about a mark.
	link := filepath.Join(t.TempDir(), "certs")
	if err := os.Symlink(filepath.Join(dir, "gone"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMark(link); err == nil {
		t.Error("a link to nothing reads as no mark")
	}
}
