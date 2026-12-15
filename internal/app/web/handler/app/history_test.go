package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/domain/service/status"
	"winterflow/pkg/logger"
)

// fakeHistory answers ListRuns and keeps the filter.
type fakeHistory struct {
	port.CommandRunRepository
	calls int
	got   port.CommandRunFilter
	runs  []port.CommandRun
}

func (f *fakeHistory) ListRuns(_ context.Context, filter port.CommandRunFilter) ([]port.CommandRun, string, error) {
	f.calls++
	f.got = filter
	switch filter.Cursor {
	case "bad":
		return nil, "", model.Rejected("invalid cursor")
	case "boom":
		return nil, "", errors.New("database is down")
	}
	return f.runs, "next-1", nil
}

func newHistoryHandler(runs *fakeHistory) *Handler {
	return NewHandler(&Deps{
		Logger:        logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}),
		AppRepository: &fakeAppRepo{}, StatusCache: status.NewCache(time.Minute),
		Servers:     &fakeServerAccess{owned: map[string]bool{"s1": true}},
		CommandRuns: runs,
	})
}

func getHistory(h *Handler, query string) *httptest.ResponseRecorder {
	return do(h.GetRunHistory, authed(httptest.NewRequest(http.MethodGet, "/api/v1/app/exec/get-history?"+query, nil)))
}

func TestGetRunHistory(t *testing.T) {
	runs := &fakeHistory{runs: []port.CommandRun{{ServerID: "s1", Run: command.Run{RunID: execRunID, AppID: "a1", Status: command.RunExited}}}}
	h := newHistoryHandler(runs)

	w := getHistory(h, "server_id=s1&app_id=a1&live=true&cursor=c1&limit=20")
	if w.Code != http.StatusOK {
		t.Fatalf("history: %d %s", w.Code, w.Body)
	}
	want := port.CommandRunFilter{UserID: "u1", ServerID: "s1", AppID: "a1", Live: true, Cursor: "c1", Limit: 20}
	if runs.got != want {
		t.Fatalf("filter = %+v", runs.got)
	}
	var body struct {
		Data RunHistoryResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Data.Runs) != 1 || body.Data.NextCursor != "next-1" ||
		body.Data.Runs[0].ServerID != "s1" || body.Data.Runs[0].RunID != execRunID {
		t.Fatalf("body = %s (%v)", w.Body, err)
	}

	// Every server of the caller's organizations, ended runs, the
	// default page.
	if w := getHistory(h, ""); w.Code != http.StatusOK || runs.got != (port.CommandRunFilter{UserID: "u1"}) {
		t.Fatalf("all servers: %d %s, filter %+v", w.Code, w.Body, runs.got)
	}

	calls := runs.calls
	for query, code := range map[string]int{
		"server_id=s2":   http.StatusForbidden,
		"live=maybe":     http.StatusBadRequest,
		"limit=0":        http.StatusBadRequest,
		"limit=101":      http.StatusBadRequest,
		"limit=ten":      http.StatusBadRequest,
		"cursor=bad":     http.StatusBadRequest,
		"cursor=boom":    http.StatusBadRequest,
		"server_id=s1&x": http.StatusOK,
	} {
		if w := getHistory(h, query); w.Code != code {
			t.Errorf("%s: %d %s, want %d", query, w.Code, w.Body, code)
		}
	}
	// Only the two cursors and the good call reached the history.
	if runs.calls != calls+3 {
		t.Fatalf("%d reads", runs.calls-calls)
	}
}

// An empty page is a list, never null.
func TestGetRunHistoryEmpty(t *testing.T) {
	w := getHistory(newHistoryHandler(&fakeHistory{}), "")
	var body struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || string(body.Data["runs"]) != "[]" {
		t.Fatalf("body = %s", w.Body)
	}
}
