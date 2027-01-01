package app

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/pkg/util"
)

// ErrReloadPage refuses an edit that does not say what it was based on: an
// old browser tab.
var ErrReloadPage = model.Conflict("Reload the page and try again.")

var (
	errNewAppID = model.Rejected("The id of a new app must be a UUID, sent without the id of an existing app.")
	// errAppIDTaken is one text for every app the id may belong to: whose it
	// is must not show.
	errAppIDTaken = model.Conflict("This app can't be created under the id it was given. Reload the page and try again.")
)

// SaveCheck says what a save was based on; the agent compares it with the app
// (see command.SaveAppRequest).
type SaveCheck struct {
	Base, SaveID string
	After        []string
	// NewAppID is the id a new app gets, a UUID its form made, so a create
	// sent again never makes a second app. Only without an app id.
	NewAppID string
	// Unchecked is for the API's own saves of an app a template manages,
	// never for what a user or an MCP client sends: nothing is compared, and
	// the rest is left out.
	Unchecked bool
}

// saveTarget is the id a save addresses: appID, the one the form of a new app
// chose, or a new one. isNew: the server has no such app as far as the API
// knows, and the save did not claim to change one.
func (uc *UseCase) saveTarget(ctx context.Context, serverID, appID string, check SaveCheck) (id string, isNew bool, err error) {
	switch {
	case check.NewAppID == "" && appID == "":
		return util.GenerateID(), true, nil
	case check.NewAppID == "":
		return appID, false, nil
	}
	if u, err := uuid.Parse(check.NewAppID); appID != "" || err != nil || u.String() != check.NewAppID {
		return "", false, errNewAppID
	}
	server, err := uc.repo.AppServer(ctx, check.NewAppID)
	if errors.Is(err, model.ErrAppNotFound) {
		return check.NewAppID, true, nil
	}
	if err != nil {
		uc.log.Error("SaveApp: look up the new app's id", "error", err, "app_id", check.NewAppID)
		return "", false, err
	}
	// Only the same form sent again may find its app here.
	if !strings.EqualFold(server, serverID) || len(check.After) == 0 {
		return "", false, errAppIDTaken
	}
	if _, err := uc.repo.GetApp(ctx, check.NewAppID); errors.Is(err, model.ErrAppNotFound) {
		return "", false, errAppIDTaken // hidden: its server does not report it
	} else if err != nil {
		uc.log.Error("SaveApp: look up the new app's id", "error", err, "app_id", check.NewAppID)
		return "", false, err
	}
	return check.NewAppID, false, nil
}

// requireBase refuses an edit that does not say what it was based on, of an
// app the server is known to have (a missing one too), once the server's
// agent compares it.
func (uc *UseCase) requireBase(ctx context.Context, serverID, appID string) error {
	if uc.features == nil {
		return nil
	}
	compares, err := uc.features.ServerHasFeature(ctx, serverID, command.FeatureAppBase)
	if err != nil {
		uc.log.Error("look up the server's features", "error", err, "server_id", serverID)
		return err
	}
	if !compares {
		return nil
	}
	server, err := uc.repo.AppServer(ctx, appID)
	if errors.Is(err, model.ErrAppNotFound) {
		return nil
	}
	if err != nil {
		uc.log.Error("look up the app's server", "error", err, "app_id", appID)
		return err
	}
	if strings.EqualFold(server, serverID) {
		return ErrReloadPage
	}
	return nil
}
