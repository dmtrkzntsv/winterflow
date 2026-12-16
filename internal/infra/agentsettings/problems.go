package agentsettings

import (
	"sort"
	"sync"

	"winterflow/internal/domain/command"
	"winterflow/pkg/logger"
)

// MaxProblems is how many problems the board holds.
const MaxProblems = 500

// moreProblem ends the list while problems past MaxProblems are reported.
var moreProblem = command.Problem{
	ID: "problems.more", Section: sectionFile, Severity: command.SeverityInfo,
	Message: "Some problems aren't shown here; see the agent's log.",
}

type problemKey struct{ source, id string }

// Board holds the agent's current problems, each owned by a source (the
// settings file, ingress, certificates, monitoring). A problem is logged when
// it appears or changes and once when it clears. At most MaxProblems are
// held; one past that is logged and kept aside, whole, so problems.more ends
// the list until it clears or moves in. When a held problem clears, the first
// kept aside (by severity, then id, then source) moves in at once. Its lock is
// a leaf: lines are logged and Changed signalled after it is released.
type Board struct {
	log *logger.Logger

	mu   sync.Mutex
	held map[problemKey]command.Problem
	// over are the problems reported past MaxProblems, as last logged;
	// never more than what sources currently report.
	over map[problemKey]command.Problem

	changed chan struct{}
}

// NewBoard returns an empty board.
func NewBoard(log *logger.Logger) *Board {
	return &Board{
		log:     log,
		held:    map[problemKey]command.Problem{},
		over:    map[problemKey]command.Problem{},
		changed: make(chan struct{}, 1),
	}
}

// logLine is one line logged after the lock is released.
type logLine struct {
	source  string
	p       command.Problem
	cleared bool
}

// edit runs fn under the lock, then logs its lines and signals Changed when
// fn reports a change.
func (b *Board) edit(fn func(lines *[]logLine) bool) {
	var lines []logLine
	b.mu.Lock()
	changed := fn(&lines)
	b.mu.Unlock()
	for _, l := range lines {
		b.logLine(l)
	}
	if changed {
		select {
		case b.changed <- struct{}{}:
		default:
		}
	}
}

func (b *Board) logLine(l logLine) {
	if b.log == nil {
		return
	}
	args := []any{"source", l.source, "id", l.p.ID, "section", l.p.Section}
	if l.p.Key != "" {
		args = append(args, "key", l.p.Key)
	}
	if l.cleared {
		b.log.Info("settings problem cleared", args...)
		return
	}
	args = append(args, "severity", string(l.p.Severity), "message", l.p.Message)
	switch l.p.Severity {
	case command.SeverityError:
		b.log.Error("settings problem", args...)
	case command.SeverityWarning:
		b.log.Warn("settings problem", args...)
	default:
		b.log.Info("settings problem", args...)
	}
}

// setLocked adds or changes one problem; it answers whether the list changed.
func (b *Board) setLocked(source string, p command.Problem, lines *[]logLine) bool {
	k := problemKey{source, p.ID}
	if old, ok := b.held[k]; ok {
		if old == p {
			return false
		}
		b.held[k] = p
		*lines = append(*lines, logLine{source: source, p: p})
		return true
	}
	old, wasOver := b.over[k]
	if !wasOver || old != p {
		*lines = append(*lines, logLine{source: source, p: p})
	}
	if len(b.held) < MaxProblems {
		delete(b.over, k)
		b.held[k] = p
		return true
	}
	b.over[k] = p
	return !wasOver && len(b.over) == 1 // problems.more appears
}

// clearLocked removes one problem; it answers whether the list changed.
func (b *Board) clearLocked(k problemKey, lines *[]logLine) bool {
	if p, ok := b.held[k]; ok {
		delete(b.held, k)
		*lines = append(*lines, logLine{source: k.source, p: p, cleared: true})
		b.promoteLocked()
		return true
	}
	if p, ok := b.over[k]; ok {
		delete(b.over, k)
		*lines = append(*lines, logLine{source: k.source, p: p, cleared: true})
		return len(b.over) == 0 // problems.more goes
	}
	return false
}

// promoteLocked moves the first problem kept aside into the room a cleared
// one left. It was logged when it was set, so it is not logged again.
func (b *Board) promoteLocked() {
	if len(b.over) == 0 || len(b.held) >= MaxProblems {
		return
	}
	var first problemKey
	found := false
	for k, p := range b.over {
		if !found || problemBefore(k.source, p, first.source, b.over[first]) {
			first, found = k, true
		}
	}
	b.held[first] = b.over[first]
	delete(b.over, first)
}

// problemBefore orders problems by severity, then id, then source.
func problemBefore(sa string, a command.Problem, sc string, c command.Problem) bool {
	if ra, rc := severityRank(a.Severity), severityRank(c.Severity); ra != rc {
		return ra < rc
	}
	if a.ID != c.ID {
		return a.ID < c.ID
	}
	return sa < sc
}

// Set adds a problem of source or changes the one with its id.
func (b *Board) Set(source string, p command.Problem) {
	b.edit(func(lines *[]logLine) bool { return b.setLocked(source, p, lines) })
}

// Clear removes source's problem id.
func (b *Board) Clear(source, id string) {
	b.edit(func(lines *[]logLine) bool { return b.clearLocked(problemKey{source, id}, lines) })
}

// Retain removes source's problems for which keep answers false. keep is
// called without the board's lock and decides by id alone, so a problem set
// meanwhile under an id it dropped goes too.
func (b *Board) Retain(source string, keep func(id string) bool) {
	b.mu.Lock()
	keys := b.keysLocked(source)
	b.mu.Unlock()
	var drop []problemKey
	for _, k := range keys {
		if !keep(k.id) {
			drop = append(drop, k)
		}
	}
	b.edit(func(lines *[]logLine) bool {
		changed := false
		for _, k := range drop {
			if b.clearLocked(k, lines) {
				changed = true
			}
		}
		return changed
	})
}

func (b *Board) retainLocked(source string, keep func(id string) bool, lines *[]logLine) bool {
	changed := false
	for _, k := range b.keysLocked(source) {
		if !keep(k.id) && b.clearLocked(k, lines) {
			changed = true
		}
	}
	return changed
}

// Replace makes probs source's whole list: its problems not in probs clear.
// For one id given twice, the last wins.
func (b *Board) Replace(source string, probs []command.Problem) {
	ids := make(map[string]bool, len(probs))
	for _, p := range probs {
		ids[p.ID] = true
	}
	b.edit(func(lines *[]logLine) bool {
		changed := b.retainLocked(source, func(id string) bool { return ids[id] }, lines)
		for _, p := range probs {
			if b.setLocked(source, p, lines) {
				changed = true
			}
		}
		return changed
	})
}

// keysLocked lists source's keys, held and past the cap, in id order.
func (b *Board) keysLocked(source string) []problemKey {
	var keys []problemKey
	for k := range b.held {
		if k.source == source {
			keys = append(keys, k)
		}
	}
	for k := range b.over {
		if k.source == source {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].id < keys[j].id })
	return keys
}

func severityRank(s command.Severity) int {
	switch s {
	case command.SeverityError:
		return 0
	case command.SeverityWarning:
		return 1
	default:
		return 2
	}
}

// List answers the problems held: errors, warnings, then info, each by id;
// problems.more last while problems past the cap are reported.
func (b *Board) List() []command.Problem {
	b.mu.Lock()
	type entry struct {
		source string
		p      command.Problem
	}
	all := make([]entry, 0, len(b.held))
	for k, p := range b.held {
		all = append(all, entry{k.source, p})
	}
	more := len(b.over) > 0
	b.mu.Unlock()
	sort.Slice(all, func(i, j int) bool {
		return problemBefore(all[i].source, all[i].p, all[j].source, all[j].p)
	})
	out := make([]command.Problem, 0, len(all)+1)
	for _, e := range all {
		out = append(out, e.p)
	}
	if more {
		out = append(out, moreProblem)
	}
	return out
}

// Changed is signalled after a change of the list. It holds at most one
// signal, so a writer never waits for a reader.
func (b *Board) Changed() <-chan struct{} { return b.changed }
