// Package execrun keeps app command runs on the agent's disk: one JSON record
// per run and a capped output log, under {dataDir}/exec/<app-id>/.
package execrun

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"winterflow/internal/domain/command"
)

// A run's output log is two rotating segment files, <run>.<start>.log, the
// start being the segment's first byte's absolute offset in the whole
// output. Each segment holds cap/2 bytes; when the active one is full a new
// one starts and the one before the full one is deleted, so between cap/2
// and cap bytes are held and offsets never change. The file names alone say
// where each segment's bytes belong, so a reader needs no writer.

// minOutputCap is the smallest cap OpenOutput takes (the settings minimum).
const minOutputCap = command.MinExecOutputBytes

// readAttempts bounds ReadOutput's retries when a segment it listed was
// deleted by a rotation before it was opened.
const readAttempts = 5

// Output is a run's output log, written by one goroutine. Total and
// Truncated may be called from others.
type Output struct {
	dir     string
	runID   string
	segSize int64

	mu         sync.Mutex
	f          *os.File // the active segment
	activeAt   int64    // the active segment's start
	activeSize int64
	prevPath   string   // the full segment before the active one, "" when none
	stale      []string // dropped segments a failed delete left behind
	firstHeld  int64
	closed     bool
}

// OpenOutput opens run runID's log in dir (created 0700 when missing),
// keeping at most capBytes. An existing log is continued at its offsets.
func OpenOutput(dir, runID string, capBytes int64) (*Output, error) {
	if !command.ValidRunID(runID) {
		return nil, fmt.Errorf("invalid run id %q", runID)
	}
	if capBytes < minOutputCap {
		return nil, fmt.Errorf("output cap %d is below %d", capBytes, minOutputCap)
	}
	runID = filepath.Base(runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o := &Output{dir: dir, runID: runID, segSize: capBytes / 2}
	segs, _, err := listSegments(dir, runID)
	if err != nil {
		return nil, err
	}
	held := heldChain(segs)
	// Leftovers outside the newest two contiguous segments go.
	if len(held) > 2 {
		held = held[len(held)-2:]
	}
	for _, s := range segs {
		if !slices.Contains(held, s) {
			_ = os.Remove(s.path)
		}
	}
	if len(held) > 0 {
		last := held[len(held)-1]
		o.activeAt, o.activeSize, o.firstHeld = last.start, last.size, held[0].start
		if len(held) == 2 {
			o.prevPath = held[0].path
		}
	}
	f, err := os.OpenFile(o.segPath(o.activeAt), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	o.f = f
	return o, nil
}

func (o *Output) segPath(start int64) string {
	return filepath.Join(o.dir, o.runID+"."+strconv.FormatInt(start, 10)+".log")
}

// Write appends p, dropping the oldest output past the cap; being over the
// cap never fails it. Only a disk error does, and then Total counts only
// the bytes that reached the log.
func (o *Output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0, os.ErrClosed
	}
	written := 0
	for len(p) > 0 {
		if o.activeSize >= o.segSize {
			if err := o.rotate(); err != nil {
				return written, err
			}
		}
		n := int(min(int64(len(p)), o.segSize-o.activeSize))
		m, err := o.f.Write(p[:n])
		o.activeSize += int64(m)
		written += m
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// rotate starts a new active segment at the current end, then deletes the
// segment before the one just filled; only creating the new one can fail.
// Readers see every byte in at least one listing: the new file exists
// before the old one goes.
func (o *Output) rotate() error {
	start := o.activeAt + o.activeSize
	f, err := os.OpenFile(o.segPath(start), os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = o.f.Close()
	if o.prevPath != "" {
		o.stale = append(o.stale, o.prevPath)
	}
	o.firstHeld = o.activeAt
	o.prevPath = o.segPath(o.activeAt)
	o.f, o.activeAt, o.activeSize = f, start, 0
	// A failed delete does not fail the write: the segment is tried again at
	// the next rotation (and removed with the run's records in any case).
	kept := o.stale[:0]
	for _, p := range o.stale {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			kept = append(kept, p)
		}
	}
	o.stale = kept
	return nil
}

// Total is the number of bytes ever written.
func (o *Output) Total() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.activeAt + o.activeSize
}

// Truncated reports whether the oldest output was dropped at the cap.
func (o *Output) Truncated() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.firstHeld > 0
}

// Close closes the active segment; the log stays readable.
func (o *Output) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	o.closed = true
	return o.f.Close()
}

// ReadOutput works on a closed or live log. It returns up to max raw bytes
// from offset (or from the first byte still held), never ending inside a
// character, invalid bytes replaced with U+FFFD in the string. next is the
// offset after the bytes returned; dropped counts the bytes between offset
// and the first byte held. An offset at or past the end answers nothing
// with next at the end; a missing log reads as empty.
//
// ended says the run is over. While it is not, a character the log's end
// cuts short is held back (the chunk may be empty, next == offset) until
// its remaining bytes are written; once it is, such bytes come out as
// U+FFFD so a reader always reaches the end.
func ReadOutput(dir, runID string, offset int64, max int, ended bool) (out string, next, dropped int64, err error) {
	if !command.ValidRunID(runID) {
		return "", 0, 0, fmt.Errorf("invalid run id %q", runID)
	}
	if offset < 0 {
		return "", 0, 0, errors.New("offset must not be negative")
	}
	if max < 1 {
		return "", 0, 0, errors.New("max must be positive")
	}
	runID = filepath.Base(runID)
	for attempt := 1; ; attempt++ {
		if attempt > readAttempts {
			return "", 0, 0, fmt.Errorf("output of run %s kept rotating under the read", runID)
		}
		segs, raced, err := listSegments(dir, runID)
		if err != nil {
			return "", 0, 0, err
		}
		if raced {
			// A rotation deleted a segment between the listing and its stat:
			// the view may miss the newest bytes, so its end could lie behind
			// an offset already answered. List again.
			continue
		}
		held := heldChain(segs)
		total := int64(0)
		if len(held) > 0 {
			last := held[len(held)-1]
			total = last.start + last.size
		}
		if offset > total && attempt < readAttempts {
			// A directory read racing two rotations can miss the newer
			// names, so a view ending before an offset already answered is
			// checked again before it is believed.
			continue
		}
		if offset >= total {
			return "", total, 0, nil
		}
		from, dropped := offset, int64(0)
		if first := held[0].start; from < first {
			from, dropped = first, first-from
		}
		// Up to 3 bytes beyond max, to finish a rune max cuts into.
		buf, gone, err := readHeld(held, from, int(min(int64(max)+utf8.UTFMax-1, total-from)))
		if err != nil {
			return "", 0, 0, err
		}
		if gone {
			continue
		}
		chunk := utf8Chunk(buf, max, ended)
		return strings.ToValidUTF8(string(chunk), "\uFFFD"), from + int64(len(chunk)), dropped, nil
	}
}

// readHeld reads up to n bytes from offset from across the held segments,
// each read only up to the size it was listed with. gone reports a segment
// deleted since the listing: the caller lists again.
func readHeld(held []segment, from int64, n int) (buf []byte, gone bool, err error) {
	buf = make([]byte, 0, n)
	pos := from
	for _, s := range held {
		if len(buf) == n {
			break
		}
		end := s.start + s.size
		if pos >= end {
			continue
		}
		want := int(min(int64(n-len(buf)), end-pos))
		f, err := os.Open(s.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		got, err := f.ReadAt(buf[len(buf):len(buf)+want], pos-s.start)
		_ = f.Close()
		buf = buf[:len(buf)+got]
		pos += int64(got)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		if got < want {
			// Shorter than listed: never skip ahead into the next segment.
			break
		}
	}
	return buf, false, nil
}

// utf8Chunk takes up to max bytes of buf (buf being everything readable
// from the chunk's start, up to max+3 bytes), never ending inside a
// character: trailing bytes that begin a valid character but do not finish
// it are cut off. Invalid bytes are left alone (they come out as U+FFFD).
// A chunk makes progress whenever it can: when max is smaller than the
// first character, that whole character is taken from buf's look-ahead.
// When buf itself ends inside its first character, the chunk is empty
// while the run goes on, and those bytes once it has ended.
func utf8Chunk(buf []byte, max int, ended bool) []byte {
	chunk := buf[:min(max, len(buf))]
	i := len(chunk) - 1
	for i >= 0 && i >= len(chunk)-(utf8.UTFMax-1) && !utf8.RuneStart(chunk[i]) {
		i--
	}
	// FullRune is true for an invalid sequence too: false means a valid
	// character's first bytes.
	if i < 0 || utf8.FullRune(chunk[i:]) {
		return chunk
	}
	if i > 0 {
		return chunk[:i]
	}
	if utf8.FullRune(buf) {
		_, size := utf8.DecodeRune(buf)
		return buf[:size]
	}
	if ended {
		return buf
	}
	return buf[:0]
}

type segment struct {
	path  string
	start int64
	size  int64
}

// listSegments lists run runID's segments in dir by start. A segment
// deleted between the listing and its stat is left out and reported as
// raced.
func listSegments(dir, runID string) (segs []segment, raced bool, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	prefix := runID + "."
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".log") {
			continue
		}
		start, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".log"), 10, 64)
		if err != nil || start < 0 {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			raced = true
			continue
		}
		if !fi.Mode().IsRegular() {
			continue
		}
		segs = append(segs, segment{path: filepath.Join(dir, name), start: start, size: fi.Size()})
	}
	slices.SortFunc(segs, func(a, b segment) int { return cmp.Compare(a.start, b.start) })
	return segs, raced, nil
}

// heldChain is the newest contiguous run of segments: walking back from
// the last, each earlier one must end exactly where the next starts.
// Anything before a gap is a leftover and not part of the log.
func heldChain(segs []segment) []segment {
	if len(segs) == 0 {
		return nil
	}
	i := len(segs) - 1
	for i > 0 && segs[i-1].start+segs[i-1].size == segs[i].start {
		i--
	}
	return segs[i:]
}

// removeOutput deletes run runID's log segments in dir.
func removeOutput(dir, runID string) error {
	segs, _, err := listSegments(dir, runID)
	if err != nil {
		return err
	}
	for _, s := range segs {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
