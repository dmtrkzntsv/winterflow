package server

import (
	"encoding/json"
	"errors"
	"net/http"
	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	useapp "winterflow/internal/domain/usecase/app"
)

// ContentItemRequest is the browser's form of a file/variable. content is a
// plain string for non-secrets, or an ECIES base64 payload (or the
// "<encrypted>" sentinel) when encrypted is true.
type ContentItemRequest struct {
	Name      string `json:"name"`
	Content   string `json:"content"`
	Encrypted bool   `json:"encrypted"`
}

// SourceRequest configures a git-sourced app. token is an ECIES base64
// payload, the "<encrypted>" sentinel, or empty for anonymous access.
type SourceRequest struct {
	RepoURL     string `json:"repo_url"`
	Branch      string `json:"branch"`
	ComposePath string `json:"compose_path"`
	AutoUpdate  bool   `json:"auto_update"`
	PollSeconds int    `json:"poll_seconds"`
	Token       string `json:"token"`
}

// SaveAppRequest is the body of POST /api/v1/app/save-app.
type SaveAppRequest struct {
	ServerID  string               `json:"server_id"`
	App       model.App            `json:"app"`
	Config    json.RawMessage      `json:"config"`
	Files     []ContentItemRequest `json:"files"`
	Variables []ContentItemRequest `json:"variables"`
	Source    *SourceRequest       `json:"source,omitempty"`
	// Draft saves the changes as a commit without deploying.
	Draft bool `json:"draft,omitempty"`
	// Base is what get-app answered with the app this edit started from. An
	// edit of an existing app needs it, or After.
	Base string `json:"base,omitempty"`
	// SaveID is this save's own random id, After the ids of the same
	// editor's earlier saves since it read the app (at most 50), whatever
	// became of them.
	SaveID string   `json:"save_id,omitempty"`
	After  []string `json:"after,omitempty"`
	// NewAppID is the id a new app is to get, a UUID the form makes and
	// keeps, so a create sent again never makes a second app. Only without
	// app.id.
	NewAppID string `json:"new_app_id,omitempty"`
}

func toContentItems(items []ContentItemRequest) []command.ContentItem {
	out := make([]command.ContentItem, 0, len(items))
	for _, it := range items {
		out = append(out, command.ContentItem{
			Name:      it.Name,
			Content:   []byte(it.Content),
			Encrypted: it.Encrypted,
		})
	}
	return out
}

// SaveApp accepts the app's full desired state and dispatches an app.save
// command to the target agent (fire-and-forward). Create vs edit is decided by
// the presence of app.id in the body; an edit says what it was based on, or is
// refused with 409. It returns 202 immediately with a request_id; the result is
// delivered to the caller over the SSE notification stream, correlated by that
// request_id.
func (h *Handler) SaveApp(w http.ResponseWriter, r *http.Request) {
	userID, ok := webutil.RequireUser(w, r)
	if !ok {
		return
	}

	req, ok := webutil.DecodeBody[SaveAppRequest](w, r)
	if !ok {
		return
	}
	if req.ServerID == "" {
		webutil.Error(w, "server_id is required", nil)
		return
	}
	// A client-supplied id means "edit this app" and becomes a folder name on
	// the agent; an empty id is a create and gets a generated one.
	if req.App.ID != "" && !requireValidAppID(w, req.App.ID) {
		return
	}
	if !webutil.RequireServerAccess(w, r, h.servers, userID, req.ServerID) {
		return
	}

	app := req.App
	app.ServerID = req.ServerID

	payload := command.AppPayload{
		Config:    req.Config,
		Files:     toContentItems(req.Files),
		Variables: toContentItems(req.Variables),
	}
	if req.Source != nil {
		if req.Source.RepoURL == "" || req.Source.Branch == "" {
			webutil.Error(w, "source repo_url and branch are required", nil)
			return
		}
		payload.Source = &command.SourcePayload{
			RepoURL:     req.Source.RepoURL,
			Branch:      req.Source.Branch,
			ComposePath: req.Source.ComposePath,
			AutoUpdate:  req.Source.AutoUpdate,
			PollSeconds: req.Source.PollSeconds,
			Token:       []byte(req.Source.Token),
		}
	}

	requestID, err := h.usecase.SaveApp(r.Context(), userID, req.ServerID, app, payload, req.Draft,
		useapp.SaveCheck{Base: req.Base, SaveID: req.SaveID, After: req.After, NewAppID: req.NewAppID})
	if err != nil {
		switch {
		case errors.Is(err, model.ErrRejected), errors.Is(err, model.ErrConflict):
			webutil.ErrorStatus(w, webutil.StatusFor(err), err.Error())
		default:
			webutil.NotSent(w, err, http.StatusBadRequest, "failed to save app")
		}
		return
	}

	accepted(w, "app save dispatched", requestID)
}
