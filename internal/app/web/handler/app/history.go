package server

import (
	"errors"
	"net/http"
	"strconv"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
)

// maxHistoryPage is the most runs one history page answers.
const maxHistoryPage = 100

// RunHistoryQuery is the query of GET /api/v1/app/exec/get-history.
type RunHistoryQuery struct {
	ServerID string `query:"server_id" description:"Only this server's runs; absent: every server of the caller's organizations."`
	AppID    string `query:"app_id" description:"Only this app's runs."`
	Live     bool   `query:"live" description:"true: the runs still running; false or absent: the ended ones. A page with both asks twice."`
	Cursor   string `query:"cursor" description:"next_cursor of the previous page."`
	Limit    int32  `query:"limit" description:"Runs per page, 1 to 100; default 50."`
}

// RunHistoryResponse is a page of the command history, newest first.
type RunHistoryResponse struct {
	Runs       []port.CommandRun `json:"runs"`
	NextCursor string            `json:"next_cursor" description:"The next page's cursor; empty on the last page."`
}

// GetRunHistory serves GET /api/v1/app/exec/get-history from the API's
// database: the runs on the caller's servers (a given server_id must be
// theirs), never asking an agent.
func (h *Handler) GetRunHistory(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	f := port.CommandRunFilter{UserID: userID, ServerID: q.Get("server_id"), AppID: q.Get("app_id"), Cursor: q.Get("cursor")}
	if s := q.Get("live"); s != "" {
		live, err := strconv.ParseBool(s)
		if err != nil {
			webutil.Error(w, "live must be true or false", nil)
			return
		}
		f.Live = live
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxHistoryPage {
			webutil.Error(w, "limit must be 1 to 100", nil)
			return
		}
		f.Limit = n
	}
	if f.ServerID != "" && !webutil.RequireServerAccess(w, r, h.servers, userID, f.ServerID) {
		return
	}
	runs, next, err := h.usecase.ListRunHistory(r.Context(), f)
	if err != nil {
		if errors.Is(err, model.ErrRejected) {
			webutil.Error(w, err.Error(), nil)
			return
		}
		h.log.Error("read command history", "error", err)
		webutil.ErrorStatus(w, http.StatusInternalServerError, "failed to read the command history")
		return
	}
	webutil.Success(w, "ok", RunHistoryResponse{Runs: runs, NextCursor: next})
}
