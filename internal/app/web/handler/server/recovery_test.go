package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	appuc "winterflow/internal/domain/usecase/app"
)

// credentials answers GetCredentials and nothing else.
type credentials struct {
	port.UserService
	email string
	err   error
}

func (c credentials) GetCredentials(context.Context, string) (model.Credentials, error) {
	return model.Credentials{Email: c.email}, c.err
}

// failingDispatcher fails after the command may have gone out.
type failingDispatcher struct{}

func (failingDispatcher) Dispatch(context.Context, port.DispatchInput) (string, error) {
	return "", errors.New("bus write timed out")
}

func TestRecoveryKeyRoutes(t *testing.T) {
	h, userID, serverID, _ := newEnv(t)
	if _, err := h.servers.SaveCapabilities(context.Background(), serverID, nil, map[string]bool{command.FeatureRecoveryKeys: true}); err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("5e", 32)
	create := func(server string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		body := `{"server_id":"` + server + `","id":"0d6f3c2e","label":"x","hash":"` + hash + `","made_by":"someone@example.test"}`
		h.CreateRecoveryKey(w, authedAs(t, httptest.NewRequest("POST", "/", strings.NewReader(body)), userID))
		return w
	}
	wire := func(d port.CommandDispatcher) {
		h.recovery = appuc.NewUseCase(&appuc.Deps{CommandDispatcher: d, Features: h.servers, Log: h.log})
	}
	d := &recordingDispatcher{}
	wire(d)

	if w := create(""); w.Code != http.StatusBadRequest {
		t.Errorf("no server: %d %s", w.Code, w.Body)
	}
	if w := create("srv-other"); w.Code != http.StatusForbidden {
		t.Errorf("foreign create: %d %s", w.Code, w.Body)
	}
	w := httptest.NewRecorder()
	h.GetRecoveryKeys(w, authedAs(t, httptest.NewRequest("GET", "/?server_id=srv-other", nil), userID))
	if w.Code != http.StatusForbidden {
		t.Errorf("foreign list: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.DeleteRecoveryKey(w, authedAs(t, httptest.NewRequest("POST", "/", strings.NewReader(`{"server_id":"srv-other","id":"0d6f3c2e"}`)), userID))
	if w.Code != http.StatusForbidden {
		t.Errorf("foreign delete: %d %s", w.Code, w.Body)
	}
	// Who makes a key is never guessed: a failed lookup sends nothing.
	h.users = credentials{err: errors.New("database is down")}
	if w := create(serverID); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no user lookup: %d %s", w.Code, w.Body)
	}
	if len(d.all) != 0 {
		t.Fatalf("%d refused commands were sent", len(d.all))
	}

	for want, users := range map[string]port.UserService{
		"a@example.test": credentials{email: "a@example.test"},
		userID:           credentials{err: model.ErrorUserNotFound}, // signs in through a provider only
	} {
		h.users = users
		if w := create(serverID); w.Code != http.StatusAccepted {
			t.Fatalf("create: %d %s", w.Code, w.Body)
		}
		if got := d.all[len(d.all)-1].Payload.(command.RecoveryCreateRequest).MadeBy; got != want {
			t.Errorf("made by %q, want %q", got, want)
		}
	}

	wire(failingDispatcher{})
	if w := create(serverID); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "5e5e") {
		t.Errorf("failed send: %d %s", w.Code, w.Body)
	}
}
