package command

import (
	"encoding/json"
	"errors"
	"fmt"
)

// TypeHistoryList asks a server for what its own database has recorded, a page
// at a time: its metric samples, or its ended command runs.
const TypeHistoryList Type = "history.list"

// FeatureHistory marks a server that serves history.list.
const FeatureHistory = "history"

// The kinds of a server's history.
const (
	HistoryMetrics = "metrics"
	HistoryRuns    = "runs"
)

// maxHistoryTime is the end of the year 9999, in Unix milliseconds: a later
// time has no four-digit year, and would compare wrongly as text.
const maxHistoryTime = 253402300799999

// HistoryRequest asks for a page of one kind. Times are Unix milliseconds by
// the server's clock. Since leaves out what was over by then: a metric bucket
// that ended, a run that ended before it. NotBefore leaves out what started
// before it. Through leaves out what is newer: a bucket that starts at it or
// later, a run that ended then. It is 0 on the first page, where the server
// sets it. A later page repeats the first request with the answer's Through
// and NextCursor.
type HistoryRequest struct {
	Kind      string `json:"kind"`
	Since     int64  `json:"since"`
	NotBefore int64  `json:"not_before"`
	Through   int64  `json:"through,omitempty"`
	Cursor    string `json:"cursor,omitempty"`
}

func (r HistoryRequest) Validate() error {
	if r.Kind != HistoryMetrics && r.Kind != HistoryRuns {
		return fmt.Errorf("unknown kind of history %q", r.Kind)
	}
	for _, t := range []int64{r.Since, r.NotBefore, r.Through} {
		if t < 0 || t > maxHistoryTime {
			return errors.New("a time is out of range")
		}
	}
	// A page with another end than the first could miss rows unnoticed.
	if (r.Cursor == "") != (r.Through == 0) {
		return errors.New("through belongs to the cursor: give both, or neither for the first page")
	}
	return nil
}

// HistoryRow is one stored metric bucket: AppID "" is the server itself, Tier
// the bucket's length in minutes, Start its start in Unix milliseconds, Data
// its values by field.
type HistoryRow struct {
	AppID   string          `json:"app_id"`
	Tier    int             `json:"tier"`
	Start   int64           `json:"start"`
	Samples int             `json:"samples"`
	Data    json.RawMessage `json:"data"`
}

// HistoryResponse is a page: Rows by tier, start and app, or Runs by their end,
// app and run id. Without a NextCursor it is the last. Now is the server's clock
// when it answered.
type HistoryResponse struct {
	Rows       []HistoryRow `json:"rows,omitempty"`
	Runs       []Run        `json:"runs,omitempty"`
	Through    int64        `json:"through"`
	Now        int64        `json:"now"`
	NextCursor string       `json:"next_cursor,omitempty"`
}
