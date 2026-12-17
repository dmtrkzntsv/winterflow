package alerts

import (
	"context"
	"net/http"
	"time"

	webutil "winterflow/internal/app/web/util"
	"winterflow/internal/domain/alert"
	"winterflow/internal/domain/model"
)

// maxArchiveIDs bounds the ids of one archive or restore.
const maxArchiveIDs = 200

// OrgMembers lists an organization's members.
type OrgMembers interface {
	GetOrgUserIDs(ctx context.Context, orgID string) ([]string, error)
}

// Publisher sends a notification to one user's browsers.
type Publisher interface {
	Publish(userID string, msg model.Notification)
}

// ArchiveEventsRequest is the body of POST /api/v1/alerts/archive-events:
// exactly one of ids, or all with up_to and up_to_id (the created_at and id
// of the newest event the user saw, so one that arrived since, even within
// the same second, is not archived unseen), optionally narrowed to a server
// and a kind.
type ArchiveEventsRequest struct {
	IDs      []string   `json:"ids" description:"Events to archive (at most 200)."`
	All      bool       `json:"all" description:"Archive every active event created up to up_to."`
	UpTo     *time.Time `json:"up_to" description:"With all: the newest event's created_at."`
	UpToID   string     `json:"up_to_id" description:"With all: the newest event's id."`
	ServerID string     `json:"server_id" description:"With all: only this server's events."`
	Kind     string     `json:"kind" enum:",fired,resolved" description:"With all: only fired or only resolved events."`
}

// RestoreEventsRequest is the body of POST /api/v1/alerts/restore-events.
type RestoreEventsRequest struct {
	IDs []string `json:"ids" description:"Archived events to bring back (at most 200)."`
}

// ArchiveResponse says how many events changed; ids of another
// organization, unknown ones and those already in that state count for
// nothing.
type ArchiveResponse struct {
	Changed int `json:"changed"`
}

// ArchiveEvents serves POST /api/v1/alerts/archive-events. Archiving is the
// organization's: the event leaves every member's Inbox (and its unread
// count), and a firing alert keeps firing and notifying.
func (h *Handler) ArchiveEvents(w http.ResponseWriter, r *http.Request) {
	userID, orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[ArchiveEventsRequest](w, r)
	if !ok {
		return
	}
	var n int
	var err error
	switch {
	case req.All && len(req.IDs) > 0:
		webutil.Error(w, "send ids or all, not both", nil)
		return
	case req.All:
		if req.UpTo == nil || req.UpToID == "" || len(req.UpToID) > 36 {
			webutil.Error(w, "all needs up_to and up_to_id", nil)
			return
		}
		if req.ServerID != "" {
			if !webutil.RequireServerAccess(w, r, h.access, userID, req.ServerID) {
				return
			}
			if owner, err := h.store.ServerOrgID(r.Context(), req.ServerID); err != nil || owner != orgID {
				webutil.Forbidden(w)
				return
			}
		}
		kind := alert.EventKind(req.Kind)
		if kind != "" && kind != alert.EventFired && kind != alert.EventResolved {
			webutil.Error(w, "kind must be fired or resolved", nil)
			return
		}
		n, err = h.store.ArchiveAll(r.Context(), orgID, req.ServerID, kind, *req.UpTo, req.UpToID, h.now())
	default:
		if req.ServerID != "" || req.UpTo != nil || req.UpToID != "" || req.Kind != "" {
			webutil.Error(w, "server_id, kind, up_to and up_to_id go with all", nil)
			return
		}
		if !validIDs(w, req.IDs) {
			return
		}
		n, err = h.store.SetArchived(r.Context(), orgID, req.IDs, true, h.now())
	}
	if err != nil {
		h.fail(w, "archive events", err)
		return
	}
	h.notifyInbox(r.Context(), orgID, model.InboxPayload{Archived: n})
	webutil.Success(w, "ok", ArchiveResponse{Changed: n})
}

// RestoreEvents serves POST /api/v1/alerts/restore-events.
func (h *Handler) RestoreEvents(w http.ResponseWriter, r *http.Request) {
	_, orgID, ok := h.callerOrg(w, r)
	if !ok {
		return
	}
	req, ok := webutil.DecodeBody[RestoreEventsRequest](w, r)
	if !ok {
		return
	}
	if !validIDs(w, req.IDs) {
		return
	}
	n, err := h.store.SetArchived(r.Context(), orgID, req.IDs, false, h.now())
	if err != nil {
		h.fail(w, "restore events", err)
		return
	}
	h.notifyInbox(r.Context(), orgID, model.InboxPayload{Restored: n})
	webutil.Success(w, "ok", ArchiveResponse{Changed: n})
}

// validIDs checks a list of event ids: 1..maxArchiveIDs, none empty or
// longer than an event id.
func validIDs(w http.ResponseWriter, ids []string) bool {
	if len(ids) == 0 {
		webutil.Error(w, "ids are required", nil)
		return false
	}
	if len(ids) > maxArchiveIDs {
		webutil.Error(w, "at most 200 ids", nil)
		return false
	}
	for _, id := range ids {
		if id == "" || len(id) > 36 {
			webutil.Error(w, "invalid event id", nil)
			return false
		}
	}
	return true
}

// notifyInbox tells every member's browsers that the Inbox changed, when
// something did. Best effort: a page also re-reads when it becomes
// visible.
func (h *Handler) notifyInbox(ctx context.Context, orgID string, p model.InboxPayload) {
	if p.Archived+p.Restored == 0 || h.members == nil || h.notifier == nil {
		return
	}
	users, err := h.members.GetOrgUserIDs(ctx, orgID)
	if err != nil {
		h.log.Warn("alerts: inbox notice: list members", "error", err, "org_id", orgID)
		return
	}
	n := model.Notification{Type: model.NotificationInbox, Payload: p, Timestamp: h.now()}
	for _, uid := range users {
		h.notifier.Publish(uid, n)
	}
}
