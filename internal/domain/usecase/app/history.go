package app

import (
	"context"
	"errors"

	"winterflow/internal/domain/port"
)

// ListRunHistory answers a page of the API's command history: the runs on
// the servers of f.UserID's organizations (the repository scopes it; the
// caller has checked a given server's ownership), live or ended, newest
// first, and the next page's cursor ("" at the end). A malformed cursor is
// model.ErrRejected.
func (uc *UseCase) ListRunHistory(ctx context.Context, f port.CommandRunFilter) ([]port.CommandRun, string, error) {
	if uc.runs == nil {
		return nil, "", errors.New("no command history")
	}
	if f.UserID == "" {
		return nil, "", errors.New("command history: no user")
	}
	runs, next, err := uc.runs.ListRuns(ctx, f)
	if err != nil {
		return nil, "", err
	}
	if runs == nil {
		runs = []port.CommandRun{}
	}
	return runs, next, nil
}
