package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	webmcp "winterflow/internal/app/web/mcp"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/secretreq"
)

type requestSecretsInput struct {
	ServerID string            `json:"server_id" jsonschema:"the server the app runs on, from list_servers"`
	AppID    string            `json:"app_id,omitempty" jsonschema:"the app, from list_apps; omit for a new app (required with purpose run)"`
	Names    []string          `json:"names" jsonschema:"the secret variables to ask for (at most 32), e.g. API_KEY; the save that uses the request (secrets_from) must declare each as a secret. With purpose run: variables for a raw command, or a declared command's secret parameters, e.g. password, not both"`
	Purpose  string            `json:"purpose,omitempty" jsonschema:"what the values are for: save (default; save_app takes them) or run (run_app_command takes them for one run of a command in app_id)"`
	Notes    map[string]string `json:"notes,omitempty" jsonschema:"an optional note per name, shown beside its field (at most 500 bytes each), e.g. where to find the value"`
	Message  string            `json:"message,omitempty" jsonschema:"an optional message shown above the fields (at most 2000 bytes)"`
}

type secretRequestInput struct {
	RequestID string `json:"request_id" jsonschema:"the request, from request_secrets"`
}

func (t *tools) secretTools(s *sdk.Server) {
	add(s, "request_secrets", "Ask the user for secret values without seeing them: answers a link for the user to open "+
		"(signed in to Winterflow) within 24 hours. Their browser encrypts each value to the server's key; neither you "+
		"nor Winterflow's API ever see them. Poll get_secret_request until it reads submitted, then call save_app with "+
		"secrets_from: <request_id> (within 24 hours of the submission). For one run of a command (purpose run, with "+
		"app_id), call run_app_command with secrets_from instead: the values are used for that run only.", nil, t.requestSecrets)
	add(s, "get_secret_request", "A secret request's status: pending (the user has not submitted it yet), submitted "+
		"(save_app, or run_app_command for purpose run, with secrets_from can use it), used (a save or a run took it) "+
		"or expired.", readOnly, t.getSecretRequest)
}

func (t *tools) requestSecrets(ctx context.Context, in requestSecretsInput) *sdk.CallToolResult {
	userID, fail := t.owner(ctx, in.ServerID)
	if fail != nil {
		return fail
	}
	// The user would fill in a link nothing can use.
	if _, err := t.Servers.ServerHub(ctx, in.ServerID); errors.Is(err, model.ErrServerDisconnected) {
		return t.fail(err, "create the secret request")
	}
	var appID *string
	if in.AppID != "" {
		appID = &in.AppID
	}
	req, raw, err := t.secrets.Create(ctx, userID, in.ServerID, appID, in.Names, in.Notes, in.Message, model.SecretPurpose(in.Purpose))
	if err != nil {
		return t.fail(err, "create the secret request")
	}
	base := t.linkBase(ctx)
	answer := map[string]any{"request_id": req.ID, "url": base + "/secrets/" + raw, "expires_at": req.ExpiresAt.UTC().Format(time.RFC3339)}
	if base == "" {
		answer["note"] = "Winterflow's WEB_URL is not set: the link is a path; put the address the user opens Winterflow at in front of it"
	}
	return webmcp.JSONResult(answer)
}

// linkBase is the origin a secret link is built on: WEB_URL, unless it is
// empty or on loopback (the installer's default http://localhost:<port>,
// which opens nothing on the user's laptop); then the origin this MCP call
// came in on, which the client could reach. "" when neither is known.
func (t *tools) linkBase(ctx context.Context) string {
	base := strings.TrimRight(t.WebURL, "/")
	if base == "" || webmcp.IsLoopbackOrigin(base) {
		if origin := webmcp.Origin(ctx); origin != "" {
			return origin
		}
	}
	return base
}

func (t *tools) getSecretRequest(ctx context.Context, in secretRequestInput) *sdk.CallToolResult {
	userID, fail := t.caller(ctx)
	if fail != nil {
		return fail
	}
	if in.RequestID == "" {
		return webmcp.ErrorText("request_id is required")
	}
	req, err := t.secrets.Get(ctx, userID, in.RequestID)
	if err != nil {
		return t.fail(err, "read the secret request")
	}
	return webmcp.JSONResult(map[string]any{
		"status": req.Status, "names": req.Names, "purpose": purpose(req), "expires_at": req.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// purpose is req's purpose as get_secret_request names it (a request from
// before purposes is a save's).
func purpose(req secretreq.Request) model.SecretPurpose {
	if req.Purpose == "" {
		return model.SecretForSave
	}
	return req.Purpose
}

// secretUse is a tool's hold on a submitted secret request (secrets_from)
// for one save or run: claimed by useSecrets, marked dispatched by gate
// right before the send, used by commit right after it, and released by
// release on every path that sent nothing.
type secretUse struct {
	t     *tools
	id    string
	claim *secretreq.Claim
	// fill is the request's ciphertexts by name.
	fill map[string]string
	// sent is set once gate passed: the ciphertexts may have reached the
	// agent, whatever the send answered, so the request is used.
	sent bool
	// usedErr is commit's failure to mark the request used (it stays
	// dispatched, so no other use takes it).
	usedErr error
}

// useSecrets claims the caller's request id for a use of purpose on the
// server and app. The caller defers release at once.
func (t *tools) useSecrets(ctx context.Context, userID, serverID, appID, id string,
	purpose model.SecretPurpose) (*secretUse, *sdk.CallToolResult) {
	fill, claim, err := t.secrets.Consume(ctx, userID, serverID, appID, id, purpose)
	if err != nil {
		return nil, t.fail(err, "read the secret request")
	}
	return &secretUse{t: t, id: id, claim: claim, fill: fill}, nil
}

// gate marks the request dispatched once every check passed, right before
// the send: a use whose claim lapsed (and may be another's now) sends
// nothing, and a dispatched request is never claimed again.
func (u *secretUse) gate(ctx context.Context) error {
	if err := u.claim.Dispatch(ctx); err != nil {
		return err
	}
	u.sent = true
	return nil
}

// commit marks the request used once gate passed; call it as soon as the
// gated send returns, whatever it answered.
func (u *secretUse) commit() {
	if u.sent {
		u.usedErr = u.claim.Commit(true)
	}
}

// release ends the claim (deferred): a request nothing was sent with
// returns to submitted for a retry; after gate it is marked used (Commit
// runs once, so after commit this is a no-op).
func (u *secretUse) release() {
	if err := u.claim.Commit(false); err != nil {
		u.t.Log.Error("mcp: release a secret request", "error", err, "request_id", u.id)
	}
}

// logUsedErr logs commit's failure, if any, and reports it.
func (u *secretUse) logUsedErr() bool {
	if u == nil || u.usedErr == nil {
		return false
	}
	u.t.Log.Error("mcp: mark a secret request used", "error", u.usedErr, "request_id", u.id)
	return true
}

// withNote adds note to an answer: to an error's text in parentheses, to a
// JSON answer's "hint" (set when it has none).
func withNote(res *sdk.CallToolResult, note string) *sdk.CallToolResult {
	if res == nil || len(res.Content) != 1 {
		return res
	}
	text, ok := res.Content[0].(*sdk.TextContent)
	if !ok {
		return res
	}
	if res.IsError {
		return webmcp.ErrorText(text.Text + " (" + note + ")")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text.Text), &fields); err != nil {
		return res
	}
	var hint string
	_ = json.Unmarshal(fields["hint"], &hint)
	if hint != "" {
		hint += "; "
	}
	b, _ := json.Marshal(hint + note)
	fields["hint"] = b
	return webmcp.JSONResult(fields)
}
