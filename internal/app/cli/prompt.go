package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

// askOn is where an answer is read, and whether somebody can type one there. A
// variable for the tests.
var askOn = func() (io.Reader, bool) { return os.Stdin, term.IsTerminal(int(os.Stdin.Fd())) }

var errUnchanged = errors.New("Nothing was changed.")

// asker reads the answers of whoever runs a command.
type asker struct {
	in       *bufio.Reader // one for all answers: it reads ahead
	terminal bool
	tty      *os.File // the terminal, for what is not shown; nil without
	out      io.Writer
}

func newAsker(out io.Writer) *asker {
	in, terminal := askOn()
	a := &asker{in: bufio.NewReader(in), terminal: terminal, out: out}
	if f, ok := in.(*os.File); ok && terminal {
		a.tty = f
	}
	return a
}

// line asks for one line, and on a terminal shows what for. io.EOF says that
// nobody answers.
func (a *asker) line(ctx context.Context, prompt string) (string, error) {
	return a.ask(ctx, prompt, nil, func() (string, error) {
		line, err := a.in.ReadString('\n')
		if line != "" {
			err = nil // the last line need not end
		}
		return strings.TrimRight(line, "\r\n"), err
	})
}

// secret is line for what must not be seen.
func (a *asker) secret(ctx context.Context, prompt string) (string, error) {
	if a.tty == nil {
		return a.line(ctx, prompt)
	}
	fd := int(a.tty.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	// What is typed while the echo is still on is shown.
	echoOff := func() bool {
		now, err := term.GetState(fd)
		return err != nil || *now != *before
	}
	answer, err := a.ask(ctx, prompt, echoOff, func() (string, error) {
		raw, err := term.ReadPassword(fd)
		return string(raw), err
	})
	_ = term.Restore(fd, before) // the read may go on, with its echo off
	if ctx.Err() == nil {
		fmt.Fprintln(a.out) // the Enter wasn't shown either
	}
	return answer, err
}

// ask waits for read or ctx: a read can't be interrupted, and Ctrl-C must work.
// The prompt is shown once read is ready for the answer; nil is always.
func (a *asker) ask(ctx context.Context, prompt string, ready func() bool, read func() (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	type answer struct {
		text string
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		text, err := read()
		got <- answer{text, err}
	}()
	// Not for ever: a terminal that never echoes looks the same before and after.
	for end := time.Now().Add(time.Second); ready != nil && !ready() && len(got) == 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if a.terminal {
		fmt.Fprint(a.out, prompt)
	}
	select {
	case <-ctx.Done():
		fmt.Fprintln(a.out)
		return "", ctx.Err()
	case r := <-got:
		return r.text, r.err
	}
}

// confirm asks a question and answers nil for yes.
func (a *asker) confirm(ctx context.Context, question string) error {
	if !a.terminal {
		return errors.New("Nothing was changed: there is no terminal to ask on. To go on without being asked, add --yes.")
	}
	answer, err := a.line(ctx, question+" [y/N] ")
	if err == nil {
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return nil
		}
	}
	return errUnchanged
}
