package execrun

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

const testRun = "run-0001-abcd"

func openTest(t *testing.T, dir string, capBytes int64) *Output {
	t.Helper()
	o, err := OpenOutput(dir, testRun, capBytes)
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	return o
}

// numbered returns n bytes of numbered lines.
func numbered(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "line %06d\n", i)
	}
	return b.Bytes()[:n]
}

func TestOutputDropsOldestKeepsOffsets(t *testing.T) {
	dir := t.TempDir()
	const capBytes = 64 << 10
	o := openTest(t, dir, capBytes)
	all := numbered(200 << 10)
	// Uneven writes, so segment boundaries fall inside writes.
	for rest := all; len(rest) > 0; {
		n := min(len(rest), 3001)
		if w, err := o.Write(rest[:n]); err != nil || w != n {
			t.Fatalf("Write = %d, %v", w, err)
		}
		rest = rest[n:]
	}
	if o.Total() != 204800 {
		t.Fatalf("Total = %d", o.Total())
	}
	if !o.Truncated() {
		t.Fatal("Truncated = false")
	}

	out, next, dropped, err := ReadOutput(dir, testRun, 0, 1<<20, true)
	if err != nil {
		t.Fatal(err)
	}
	if dropped <= 0 {
		t.Fatalf("dropped = %d", dropped)
	}
	if next-int64(len(out)) != dropped {
		t.Fatalf("next %d - len %d != dropped %d", next, len(out), dropped)
	}
	if dropped%(capBytes/2) != 0 {
		t.Fatalf("first held byte %d is not a segment boundary", dropped)
	}
	held := o.Total() - dropped
	if held < capBytes/2 || held > capBytes {
		t.Fatalf("held %d bytes, want %d..%d", held, capBytes/2, capBytes)
	}
	if out != string(all[dropped:]) {
		t.Fatal("first read is not the held tail")
	}

	// Small chunks from the first held byte concatenate to the held tail.
	var got strings.Builder
	off := int64(0)
	for i := 0; off != o.Total(); i++ {
		if i > 10000 {
			t.Fatal("reads do not reach Total")
		}
		chunk, n, d, err := ReadOutput(dir, testRun, off, 4093, true)
		if err != nil {
			t.Fatal(err)
		}
		if off > 0 && d != 0 {
			t.Fatalf("dropped %d mid-read at %d", d, off)
		}
		got.WriteString(chunk)
		off = n
	}
	if got.String() != string(all[dropped:]) {
		t.Fatal("chunked reads differ from the held tail")
	}

	// Only two segments remain, both 0600.
	segs, _ := filepath.Glob(filepath.Join(dir, testRun+".*.log"))
	if len(segs) != 2 {
		t.Fatalf("segments = %v", segs)
	}
	for _, s := range segs {
		fi, err := os.Stat(s)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", s, fi.Mode().Perm())
		}
	}
}

func TestReadOutputChunkAndUTF8(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	text := strings.Repeat("héllo", 100) // é is 2 bytes at offset 1 of each 6
	if _, err := o.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}

	// max 2 cuts inside é: the chunk ends before it.
	out, next, _, err := ReadOutput(dir, testRun, 0, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if out != "h" || next != 1 {
		t.Fatalf("got %q next %d, want \"h\" 1", out, next)
	}
	// max 1 at é: smaller than the rune, the whole rune comes anyway.
	out, next, _, err = ReadOutput(dir, testRun, 1, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if out != "é" || next != 3 {
		t.Fatalf("got %q next %d, want \"é\" 3", out, next)
	}
	// Reading in odd chunks rebuilds the text exactly.
	var b strings.Builder
	for off := int64(0); off < o.Total(); {
		out, off, _, err = ReadOutput(dir, testRun, off, 7, true)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(out, '\uFFFD') {
			t.Fatalf("replacement char at %d: %q", off, out)
		}
		b.WriteString(out)
	}
	if b.String() != text {
		t.Fatal("chunked UTF-8 reads differ")
	}

	// An invalid byte comes out as U+FFFD; offsets count raw bytes.
	start := o.Total()
	if _, err := o.Write([]byte("a\xffb")); err != nil {
		t.Fatal(err)
	}
	out, next, _, err = ReadOutput(dir, testRun, start, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	if out != "a\uFFFDb" || next != start+3 {
		t.Fatalf("got %q next %d, want %q %d", out, next, "a\uFFFDb", start+3)
	}

	// A character cut off at the end of an ended run's output still makes
	// progress, as U+FFFD.
	start = o.Total()
	if _, err := o.Write([]byte{0xc3}); err != nil {
		t.Fatal(err)
	}
	out, next, _, err = ReadOutput(dir, testRun, start, 100, true)
	if err != nil {
		t.Fatal(err)
	}
	if next != start+1 || out != "\uFFFD" {
		t.Fatalf("got %q next %d", out, next)
	}
}

func TestReadOutputPastEnd(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	if _, err := o.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	out, next, dropped, err := ReadOutput(dir, testRun, 100, 10, true)
	if err != nil || out != "" || next != 5 || dropped != 0 {
		t.Fatalf("got %q %d %d %v", out, next, dropped, err)
	}
	out, next, _, err = ReadOutput(dir, testRun, 5, 10, true)
	if err != nil || out != "" || next != 5 {
		t.Fatalf("at end: %q %d %v", out, next, err)
	}
}

func TestOutputRefusals(t *testing.T) {
	dir := t.TempDir()
	if _, err := OpenOutput(dir, testRun, 65535); err == nil {
		t.Fatal("cap below 64 KiB accepted")
	}
	if _, err := OpenOutput(dir, "../x", 65536); err == nil {
		t.Fatal("bad run id accepted")
	}
	if _, _, _, err := ReadOutput(dir, "../x", 0, 10, true); err == nil {
		t.Fatal("ReadOutput accepted a bad run id")
	}
	if _, _, _, err := ReadOutput(dir, testRun, -1, 10, true); err == nil {
		t.Fatal("negative offset accepted")
	}
	// No log at all reads as empty.
	out, next, dropped, err := ReadOutput(dir, testRun, 0, 10, true)
	if err != nil || out != "" || next != 0 || dropped != 0 {
		t.Fatalf("missing log: %q %d %d %v", out, next, dropped, err)
	}
}

func TestOutputReadAfterCloseAndReopen(t *testing.T) {
	dir := t.TempDir()
	o, err := OpenOutput(dir, testRun, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	all := numbered(100 << 10)
	if _, err := o.Write(all); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	out, next, dropped, err := ReadOutput(dir, testRun, 0, 1<<20, true)
	if err != nil {
		t.Fatal(err)
	}
	if next != int64(len(all)) || out != string(all[dropped:]) {
		t.Fatalf("closed log read next %d dropped %d", next, dropped)
	}
	// Reopening continues at the same offsets.
	o2 := openTest(t, dir, 64<<10)
	if o2.Total() != int64(len(all)) || !o2.Truncated() {
		t.Fatalf("reopened Total %d Truncated %v", o2.Total(), o2.Truncated())
	}
	if _, err := o2.Write([]byte("tail")); err != nil {
		t.Fatal(err)
	}
	out, _, _, err = ReadOutput(dir, testRun, int64(len(all)), 10, true)
	if err != nil || out != "tail" {
		t.Fatalf("after reopen: %q %v", out, err)
	}
}

// A reader racing the writer's rotations never sees a gap or a repeat.
func TestReadOutputDuringRotation(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	all := numbered(2 << 20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for rest := all; len(rest) > 0; {
			n := min(len(rest), 997)
			_, _ = o.Write(rest[:n])
			rest = rest[n:]
		}
	}()
	off := int64(0)
	for reading := true; reading; {
		select {
		case <-done:
			reading = false
		default:
		}
		out, next, dropped, err := ReadOutput(dir, testRun, off, 5000, false)
		if err != nil {
			t.Fatal(err)
		}
		start := off + dropped
		if next != start+int64(len(out)) {
			t.Fatalf("next %d != %d + %d", next, start, len(out))
		}
		if out != string(all[start:next]) {
			t.Fatalf("chunk at %d differs from the written bytes", start)
		}
		off = next
	}
}

// After a drop the first held byte can sit mid-rune: the first chunk's end
// is still cut back to a rune boundary.
func TestReadOutputFirstHeldMidRune(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	// é is bytes 0-1 of every 3, so offset 65536 (1 mod 3) is inside one.
	if _, err := o.Write([]byte(strings.Repeat("\u00e9a", 40000))); err != nil {
		t.Fatal(err)
	}
	out, next, dropped, err := ReadOutput(dir, testRun, 0, 999, true) // ends inside an é too
	if err != nil {
		t.Fatal(err)
	}
	if dropped%3 != 1 {
		t.Fatalf("dropped %d: want a boundary inside a rune", dropped)
	}
	if strings.HasSuffix(out, "\uFFFD") || next%3 == 1 {
		t.Fatalf("chunk ends in a split rune: next %d", next)
	}
}

// On a live run a character the log's end cuts short is held back until
// its remaining bytes arrive, then comes out whole.
func TestReadOutputLiveHoldsPartialRune(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	if _, err := o.Write([]byte{'a', 0xc3}); err != nil {
		t.Fatal(err)
	}
	out, next, _, err := ReadOutput(dir, testRun, 0, 100, false)
	if err != nil || out != "a" || next != 1 {
		t.Fatalf("first poll: %q %d %v", out, next, err)
	}
	out, next, _, err = ReadOutput(dir, testRun, 1, 100, false)
	if err != nil || out != "" || next != 1 {
		t.Fatalf("partial poll: %q %d %v", out, next, err)
	}
	if _, err := o.Write([]byte{0xa9}); err != nil {
		t.Fatal(err)
	}
	out, next, _, err = ReadOutput(dir, testRun, 1, 100, false)
	if err != nil || out != "\u00e9" || next != 3 {
		t.Fatalf("completed poll: %q %d %v", out, next, err)
	}
}

// An invalid byte early in a chunk does not stop its end from being cut
// back to a character boundary.
func TestReadOutputCutsAfterInvalidByte(t *testing.T) {
	dir := t.TempDir()
	o := openTest(t, dir, 64<<10)
	if _, err := o.Write([]byte("\xffab\u00e9c")); err != nil {
		t.Fatal(err)
	}
	out, next, _, err := ReadOutput(dir, testRun, 0, 4, true)
	if err != nil || out != "\uFFFDab" || next != 3 {
		t.Fatalf("got %q %d %v", out, next, err)
	}
}

func TestCutText(t *testing.T) {
	long := "\xff" + strings.Repeat("a", 2000)
	cases := []struct {
		name, in string
		n        int
		want     string
	}{
		{"short", "hello", 10, "hello"},
		{"exact", "hello", 5, "hello"},
		{"cut ascii", "hello world", 5, "hello"},
		{"not inside a character", "abécd", 3, "ab"},
		{"whole character", "abécd", 4, "abé"},
		{"invalid byte early", long, 10, "�" + strings.Repeat("a", 7)},
		{"invalid short input", "a\xffb", 10, "a�b"},
		{"invalid short input cut", "a\xffb", 3, "a"},
		{"invalid at the cut", "abc\xff", 4, "abc"},
		{"zero", "abc", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := cutText(c.in, c.n)
			if got != c.want {
				t.Fatalf("cutText(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
			}
			if !utf8.ValidString(got) || len(got) > c.n {
				t.Fatalf("cutText(%q, %d) = %q: not valid UTF-8 within %d bytes", c.in, c.n, got, c.n)
			}
		})
	}
	if got := cutText(long, errorTextMax); len(got) < errorTextMax-3 {
		t.Fatalf("one invalid byte erased the text: %d bytes left", len(got))
	}
}
