package agentsettings

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/pkg/logger"
)

func testBoard() (*Board, *bytes.Buffer) {
	var buf bytes.Buffer
	return NewBoard(&logger.Logger{Logger: slog.New(slog.NewTextHandler(&buf, nil))}), &buf
}

func logLines(buf *bytes.Buffer) int {
	return strings.Count(buf.String(), "\n")
}

func drained(b *Board) bool {
	select {
	case <-b.Changed():
		return true
	default:
		return false
	}
}

func prob(id, msg string) command.Problem {
	return command.Problem{ID: id, Section: sectionIngress, Severity: command.SeverityError, Message: msg}
}

func TestBoardLogsOncePerChange(t *testing.T) {
	b, buf := testBoard()
	b.Set("ingress", prob("ingress.running", "Ingress isn't running."))
	b.Set("ingress", prob("ingress.running", "Ingress isn't running."))
	b.Replace("ingress", []command.Problem{prob("ingress.running", "Ingress isn't running.")})
	if n := logLines(buf); n != 1 {
		t.Fatalf("after the same problem again: %d lines\n%s", n, buf)
	}
	b.Set("ingress", prob("ingress.running", "Ingress isn't running: port 80 is taken."))
	b.Clear("ingress", "ingress.running")
	b.Clear("ingress", "ingress.running")
	if n := logLines(buf); n != 3 {
		t.Fatalf("lines = %d\n%s", n, buf)
	}
	if len(b.List()) != 0 {
		t.Fatalf("list = %+v", b.List())
	}
}

func TestBoardListOrder(t *testing.T) {
	b, _ := testBoard()
	b.Replace("a", []command.Problem{
		{ID: "z.info", Severity: command.SeverityInfo, Message: "i"},
		{ID: "b.warn", Severity: command.SeverityWarning, Message: "w"},
		{ID: "y.err", Severity: command.SeverityError, Message: "e"},
	})
	b.Set("b", command.Problem{ID: "a.err", Severity: command.SeverityError, Message: "e"})
	var ids []string
	for _, p := range b.List() {
		ids = append(ids, p.ID)
	}
	if got := strings.Join(ids, ","); got != "a.err,y.err,b.warn,z.info" {
		t.Fatalf("order = %s", got)
	}
	// Replace owns the source's whole list; Retain keeps what keep says.
	b.Replace("a", []command.Problem{{ID: "b.warn", Severity: command.SeverityWarning, Message: "w"}})
	b.Retain("b", func(string) bool { return false })
	if l := b.List(); len(l) != 1 || l[0].ID != "b.warn" {
		t.Fatalf("list = %+v", l)
	}
}

func TestBoardCap(t *testing.T) {
	b, buf := testBoard()
	for i := range MaxProblems {
		b.Set("certs", prob(fmt.Sprintf("cert.%04d", i), "no certificate"))
	}
	if l := b.List(); len(l) != MaxProblems {
		t.Fatalf("held %d", len(l))
	}
	before := logLines(buf)
	b.Set("certs", prob("cert.extra", "no certificate"))
	if logLines(buf) != before+1 {
		t.Fatal("the problem past the cap was not logged")
	}
	l := b.List()
	if len(l) != MaxProblems+1 || l[MaxProblems].ID != "problems.more" || l[MaxProblems].Severity != command.SeverityInfo ||
		l[MaxProblems].Section != sectionFile || l[MaxProblems].Message != "Some problems aren't shown here; see the agent's log." {
		t.Fatalf("tail = %+v", l[len(l)-1])
	}
	for i, p := range l[:MaxProblems] {
		if p.ID != fmt.Sprintf("cert.%04d", i) {
			t.Fatalf("held[%d] = %s", i, p.ID)
		}
	}
	// Sent again, it is not logged again.
	b.Set("certs", prob("cert.extra", "no certificate"))
	if logLines(buf) != before+1 {
		t.Fatal("the problem past the cap was logged twice")
	}

	// Clear one: room again, and the next time the problem is sent it is held.
	b.Clear("certs", "cert.0000")
	b.Set("certs", prob("cert.extra", "no certificate"))
	l = b.List()
	if len(l) != MaxProblems || l[len(l)-1].ID != "cert.extra" {
		t.Fatalf("after clearing one: %d, last %s", len(l), l[len(l)-1].ID)
	}
	if logLines(buf) != before+2 { // only the clear
		t.Fatalf("lines = %d", logLines(buf)-before)
	}

	// A problem past the cap that clears takes problems.more with it.
	b.Set("certs", prob("cert.over", "no certificate"))
	if l := b.List(); l[len(l)-1].ID != "problems.more" {
		t.Fatal("no problems.more")
	}
	b.Clear("certs", "cert.over")
	if l := b.List(); len(l) != MaxProblems || l[len(l)-1].ID == "problems.more" {
		t.Fatal("problems.more stayed")
	}
	// Replace drops a source's problems past the cap with the rest.
	b.Set("certs", prob("cert.over", "no certificate"))
	b.Replace("certs", nil)
	if l := b.List(); len(l) != 0 {
		t.Fatalf("after replace: %d", len(l))
	}
}

func TestBoardChangedNeverBlocks(t *testing.T) {
	b, _ := testBoard()
	if drained(b) {
		t.Fatal("changed before any change")
	}
	done := make(chan struct{})
	go func() {
		for i := range 1000 {
			b.Set("s", prob(fmt.Sprintf("p.%d", i), "m"))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a writer blocked on Changed")
	}
	if !drained(b) || drained(b) {
		t.Fatal("want exactly one pending signal")
	}
	// No change, no signal.
	b.Set("s", prob("p.1", "m"))
	b.Clear("s", "nope")
	if drained(b) {
		t.Fatal("signal without a change")
	}
	b.Clear("s", "p.1")
	if !drained(b) {
		t.Fatal("no signal for a clear")
	}
}
