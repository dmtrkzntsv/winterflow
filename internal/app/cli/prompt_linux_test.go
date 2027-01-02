package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// terminal is a real one: what is written to keys is typed there, and screen
// answers all that it showed.
func terminal(t *testing.T) (tty, keys *os.File, screen func() string) {
	t.Helper()
	keys, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no terminals here:", err)
	}
	n, err := unix.IoctlGetInt(int(keys.Fd()), unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(int(keys.Fd()), unix.TIOCSPTLCK, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	tty, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var shown bytes.Buffer
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := keys.Read(buf)
			mu.Lock()
			shown.Write(buf[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { tty.Close(); keys.Close() })
	return tty, keys, func() string { mu.Lock(); defer mu.Unlock(); return shown.String() }
}

func TestPasswordIsNotEchoed(t *testing.T) {
	tty, keys, screen := terminal(t)
	hooked(t, &askOn, func() (io.Reader, bool) { return tty, term.IsTerminal(int(tty.Fd())) })
	until := func(want string) {
		for end := time.Now().Add(10 * time.Second); !strings.Contains(screen(), want); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("%q is not on the screen: %q", want, screen())
				return
			}
		}
	}
	noEcho := func() {
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			if state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS); err == nil && state.Lflag&unix.ECHO == 0 {
				return
			}
			if time.Now().After(end) {
				t.Error("the echo stays on")
				return
			}
		}
	}
	a := newAsker(tty)
	go func() {
		until("Email address: ")
		fmt.Fprint(keys, leaverMail+"\n")
		until("Password: ")
		noEcho()
		fmt.Fprint(keys, leaverPass+"\n")
		until("Password again: ")
		noEcho()
		fmt.Fprint(keys, leaverPass+"\n")
	}()
	got, err := askAccount(context.Background(), a)
	if err != nil || got != (account{leaverMail, leaverPass}) {
		t.Errorf("%v, the address %s", err, got.email)
	}
	if s := screen(); strings.Contains(s, leaverPass) || !strings.Contains(s, leaverMail) {
		t.Errorf("on the screen: %q", s)
	}

	// Ctrl-C in the middle of one: the terminal is as before.
	ctx, stop := context.WithCancel(context.Background())
	go func() { noEcho(); stop() }()
	if _, err := a.secret(ctx, "Password: "); !errors.Is(err, context.Canceled) {
		t.Errorf("interrupted: %v", err)
	}
	state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil || state.Lflag&unix.ECHO == 0 {
		t.Fatalf("the echo is off afterwards: %v", err)
	}
	// The read goes on, and sets the echo of its file number when it ends: wait
	// for that, or it does so to another test's terminal.
	state.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(int(tty.Fd()), unix.TCSETS, state); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(keys, "\n")
	for end := time.Now().Add(10 * time.Second); state.Lflag&unix.ECHO == 0; time.Sleep(time.Millisecond) {
		if state, err = unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS); err != nil || time.Now().After(end) {
			t.Fatalf("the read did not end: %v", err)
		}
	}
}

// A program types at once when it sees the prompt.
func TestPasswordPromptComesAfterTheEchoIsOff(t *testing.T) {
	tty, keys, _ := terminal(t)
	hooked(t, &askOn, func() (io.Reader, bool) { return tty, true })
	echo := true
	a := newAsker(writerFunc(func(p []byte) (int, error) {
		if strings.Contains(string(p), "Password: ") {
			state, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
			if err != nil {
				t.Error(err)
			} else {
				echo = state.Lflag&unix.ECHO != 0
			}
			fmt.Fprint(keys, leaverPass+"\n")
		}
		return len(p), nil
	}))
	got, err := a.secret(context.Background(), "Password: ")
	if err != nil || got != leaverPass {
		t.Errorf("read %t, %v", got == leaverPass, err)
	}
	if echo {
		t.Error("the echo was on when the prompt was shown")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
