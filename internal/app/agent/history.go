package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
	"winterflow/internal/domain/port"
)

const (
	// historyLag is how long before now the first page ends. By then a
	// minute's samples are in the database, and the rollup closes its buckets
	// then too, so nothing older is still on its way.
	historyLag = metrics.RollupGrace
	// historyPageRoom is kept free in a page for what is not a row or a run.
	historyPageRoom = 512
	// historyTimeout bounds a page: the database has one connection, which a
	// copy of it, say, can keep for a while.
	historyTimeout = 25 * time.Second
)

// historyPageMax bounds one answer, encoded (a variable so that tests shorten
// it).
var historyPageMax = 1 << 20

// HistoryKey is a place in the history.
type HistoryKey = port.HistoryKey

// HistorySource is what the local database has recorded of this server. Metrics
// and Runs answer a page after after (the zero key: from the start), of at most
// maxBytes encoded or a single element, and where the next one begins, nil at the
// end; port.MetricRepository.History and port.CommandRunRepository.History say
// what the times leave out.
type HistorySource interface {
	// Rollup builds the coarser metric rows that can be built by now.
	Rollup(ctx context.Context, now time.Time) (int, error)
	Metrics(ctx context.Context, since, notBefore, through time.Time, after HistoryKey, maxBytes int) ([]command.HistoryRow, *HistoryKey, error)
	Runs(ctx context.Context, since, notBefore, through time.Time, after HistoryKey, maxBytes int) ([]command.Run, *HistoryKey, error)
}

// NewHistorySource reads the history of serverID, this server's id in the
// database, from its repositories.
func NewHistorySource(serverID string, metrics port.MetricRepository, runs port.CommandRunRepository) HistorySource {
	return historySource{serverID, metrics, runs}
}

type historySource struct {
	serverID string
	metrics  port.MetricRepository
	runs     port.CommandRunRepository
}

func (s historySource) Rollup(ctx context.Context, now time.Time) (int, error) {
	return s.metrics.Rollup(ctx, now)
}

func (s historySource) Metrics(ctx context.Context, since, notBefore, through time.Time, after HistoryKey, maxBytes int) ([]command.HistoryRow, *HistoryKey, error) {
	return s.metrics.History(ctx, s.serverID, since, notBefore, through, after, maxBytes)
}

func (s historySource) Runs(ctx context.Context, since, notBefore, through time.Time, after HistoryKey, maxBytes int) ([]command.Run, *HistoryKey, error) {
	return s.runs.History(ctx, s.serverID, since, notBefore, through, after, maxBytes)
}

// errNoHistory answers history.list while the local database is not open.
var errNoHistory = errors.New("This server's history can't be read at the moment.")

// history answers history.list. The source comes and goes with the database
// while commands are served.
type history struct {
	source atomic.Pointer[openHistory]
	now    func() time.Time
}

// openHistory is a source until ctx ends, which unset does.
type openHistory struct {
	HistorySource
	ctx context.Context
}

// SetHistory gives history.list the open local database. Call unset before it
// is closed: it ends the pages that are being read from it, whose transaction
// would keep the file busy for the next one to open it, and until another one
// is set, the command answers an error. An unset that comes after the next
// SetHistory leaves that one alone.
func (d *Dispatcher) SetHistory(s HistorySource) (unset func()) {
	ctx, cancel := context.WithCancel(context.Background())
	open := &openHistory{s, ctx}
	d.history.source.Store(open)
	return func() {
		// In this order, so that a page that was ended knows why.
		d.history.source.CompareAndSwap(open, nil)
		cancel()
	}
}

// SetHistoryClock replaces the clock of history.list, for the tests of other
// packages. It must be called before the dispatcher is used.
func (d *Dispatcher) SetHistoryClock(now func() time.Time) { d.history.now = now }

func (h *history) list(ctx context.Context, in command.HistoryRequest) (command.HistoryResponse, error) {
	open := h.source.Load()
	if open == nil {
		return command.HistoryResponse{}, errNoHistory
	}
	ctx, cancel := context.WithTimeout(ctx, historyTimeout)
	defer cancel()
	defer context.AfterFunc(open.ctx, cancel)()
	out, err := h.page(ctx, open, in)
	if err != nil && h.source.Load() != open {
		return command.HistoryResponse{}, errNoHistory // it was closed meanwhile
	}
	return out, err
}

func (h *history) page(ctx context.Context, s HistorySource, in command.HistoryRequest) (command.HistoryResponse, error) {
	now := h.now()
	through := time.UnixMilli(in.Through)
	var after HistoryKey
	if in.Cursor == "" {
		through = now.Add(-historyLag)
		if in.Kind == command.HistoryMetrics {
			if _, err := s.Rollup(ctx, now); err != nil {
				return command.HistoryResponse{}, fmt.Errorf("build the history's longer buckets: %w", err)
			}
		}
	} else {
		var err error
		if after, err = decodeHistoryCursor(in.Kind, in.Cursor); err != nil {
			return command.HistoryResponse{}, err
		}
	}
	since, notBefore := time.UnixMilli(in.Since), time.UnixMilli(in.NotBefore)
	room := historyPageMax - historyPageRoom
	out := command.HistoryResponse{Through: through.UnixMilli(), Now: now.UnixMilli()}
	// The first page reads to the same millisecond as the later ones.
	through = time.UnixMilli(out.Through)
	var next *HistoryKey
	var err error
	if in.Kind == command.HistoryMetrics {
		out.Rows, next, err = s.Metrics(ctx, since, notBefore, through, after, room)
	} else {
		out.Runs, next, err = s.Runs(ctx, since, notBefore, through, after, room)
	}
	if err != nil {
		return command.HistoryResponse{}, fmt.Errorf("read the history: %w", err)
	}
	if next != nil {
		out.NextCursor = encodeHistoryCursor(in.Kind, *next)
	}
	return out, nil
}

// historyCursor is a HistoryKey as the asker keeps it.
type historyCursor struct {
	Kind string `json:"k"`
	Tier int    `json:"t,omitempty"`
	At   int64  `json:"at"`
	App  string `json:"a,omitempty"`
	Run  string `json:"r,omitempty"`
}

func encodeHistoryCursor(kind string, k HistoryKey) string {
	raw, _ := json.Marshal(historyCursor{kind, k.Tier, k.At.UnixMilli(), k.AppID, k.RunID})
	return base64.RawURLEncoding.EncodeToString(raw)
}

var errHistoryCursor = errors.New("invalid cursor; read the history again from the start")

func decodeHistoryCursor(kind, s string) (HistoryKey, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return HistoryKey{}, errHistoryCursor
	}
	var c historyCursor
	if json.Unmarshal(raw, &c) != nil || c.Kind != kind || c.At < 0 {
		return HistoryKey{}, errHistoryCursor
	}
	if kind == command.HistoryMetrics && !slices.Contains(metrics.Tiers, metrics.Tier(c.Tier)) ||
		kind == command.HistoryRuns && (c.Tier != 0 || c.App == "" || c.Run == "") {
		return HistoryKey{}, errHistoryCursor
	}
	return HistoryKey{Tier: c.Tier, At: time.UnixMilli(c.At), AppID: c.App, RunID: c.Run}, nil
}
