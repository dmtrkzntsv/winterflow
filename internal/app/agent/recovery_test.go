package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/transport/grpc/proto"
)

// recoveryDispatcher is a dispatcher with a key store in dir, and its log.
func recoveryDispatcher(t *testing.T) (*Dispatcher, *RecoveryService, *recoverykeys.Store, *bytes.Buffer) {
	t.Helper()
	d := newTestDispatcher(t)
	var log bytes.Buffer
	d.log.Logger = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	store := recoverykeys.New(t.TempDir(), recoverykeys.Of("srv-1"))
	s := NewRecoveryService(store)
	d.SetRecovery(s)
	return d, s, store, &log
}

func recovery(d *Dispatcher, typ command.Type, req any) *proto.ResponseEnvelope {
	payload, _ := json.Marshal(req)
	return d.Dispatch(context.Background(), envelope(string(typ), payload))
}

func listRecovery(t *testing.T, d *Dispatcher) command.RecoveryListResponse {
	t.Helper()
	resp := recovery(d, command.TypeRecoveryList, command.RecoveryListRequest{})
	var out command.RecoveryListResponse
	if resp.Base.ResponseCode != proto.ResponseCode_RESPONSE_CODE_SUCCESS || json.Unmarshal(resp.Payload, &out) != nil {
		t.Fatalf("recovery.list: %+v", resp.Base)
	}
	return out
}

func recoveryHash(n int) string { return fmt.Sprintf("%064x", 0xabc000+n) }

func newKey(n int) command.RecoveryCreateRequest {
	return command.RecoveryCreateRequest{ID: fmt.Sprintf("key-%05d", n), Label: " laptop ", Hash: recoveryHash(n), MadeBy: "a@example.test", MadeByID: "u-a"}
}

func TestRecoveryCommands(t *testing.T) {
	d, s, store, log := recoveryDispatcher(t)
	first := recovery(d, command.TypeRecoveryList, command.RecoveryListRequest{})
	if got := string(first.Payload); got != `{"keys":[],"console":{"enabled":false,"urls":[],"fingerprint":"","command":""}}` {
		t.Fatalf("before any key: %s", got)
	}

	var answers []string
	create := func(req command.RecoveryCreateRequest, want string) {
		t.Helper()
		resp := recovery(d, command.TypeRecoveryCreate, req)
		answers = append(answers, string(resp.Payload)+resp.Base.Detail)
		if want == "" {
			want = "ok"
		}
		if resp.Base.Detail != want {
			t.Errorf("create %s: %q, want %q", req.ID, resp.Base.Detail, want)
		}
	}
	create(newKey(0), "")
	create(newKey(0), "") // its answer was lost
	other := newKey(0)
	other.Hash = recoveryHash(9)
	create(other, recoverykeys.ErrIDTaken.Error())
	same := newKey(9)
	same.Hash = recoveryHash(0)
	create(same, recoverykeys.ErrExists.Error())
	bad := newKey(1)
	bad.Label = strings.Repeat("x", 101)
	create(bad, "invalid payload: A recovery key's label can have at most 100 bytes.")
	bad = newKey(1)
	bad.Hash = strings.ToUpper(bad.Hash)
	create(bad, "invalid payload: The hash must be the SHA-256 of the recovery key, as 64 lower-case hex characters.")

	got := listRecovery(t, d).Keys
	if len(got) != 1 || got[0].ID != "key-00000" || got[0].Label != "laptop" || got[0].MadeBy != "a@example.test" || got[0].MadeByID != "u-a" ||
		got[0].CreatedAt.IsZero() || got[0].UsedAt != nil || !got[0].StillOpens {
		t.Fatalf("keys = %+v", got)
	}

	// The last key still opens the server after its use; the UI can say so.
	use := func(n int) {
		t.Helper()
		if _, err := store.Use(context.Background(), recoveryHash(n), func(recoverykeys.Key) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	use(0)
	if got := listRecovery(t, d).Keys[0]; got.UsedAt == nil || !got.StillOpens {
		t.Errorf("the last key, used: %+v", got)
	}
	create(newKey(1), "")
	if got := listRecovery(t, d).Keys; got[0].UsedAt == nil || got[0].StillOpens || got[1].UsedAt != nil || !got[1].StillOpens {
		t.Errorf("after another key was made: %+v", got)
	}

	s.SetConsole(func() command.ConsoleInfo {
		return command.ConsoleInfo{Enabled: true, URLs: []string{"https://192.0.2.1:7443"}, Fingerprint: "ab:cd", Command: "sudo x recovery-key"}
	})
	resp := recovery(d, command.TypeRecoveryList, command.RecoveryListRequest{})
	answers = append(answers, string(resp.Payload))
	if c := listRecovery(t, d).Console; !c.Enabled || len(c.URLs) != 1 || c.Fingerprint != "ab:cd" || c.Command != "sudo x recovery-key" {
		t.Errorf("console = %+v", c)
	}
	s.SetConsole(func() command.ConsoleInfo { return command.ConsoleInfo{} })
	if c := listRecovery(t, d).Console; c.URLs == nil {
		t.Error("urls is null")
	}

	if resp := recovery(d, command.TypeRecoveryDelete, command.RecoveryDeleteRequest{ID: "key-00000"}); string(resp.Payload) != `{"id":"key-00000"}` {
		t.Errorf("delete: %s %+v", resp.Payload, resp.Base)
	}
	if resp := recovery(d, command.TypeRecoveryDelete, command.RecoveryDeleteRequest{ID: "key-00000"}); resp.Base.Detail != recoverykeys.ErrNoID.Error() {
		t.Errorf("delete again: %+v", resp.Base)
	}
	if got := listRecovery(t, d).Keys; len(got) != 1 || got[0].ID != "key-00001" {
		t.Errorf("after the delete: %+v", got)
	}

	// Failures are logged; neither the log nor an answer has a hash.
	if !strings.Contains(log.String(), "command failed") {
		t.Errorf("nothing was logged: %s", log)
	}
	for _, text := range append(answers, log.String()) {
		if strings.Contains(strings.ToLower(text), "abc00") {
			t.Errorf("a hash in %s", text)
		}
	}
}

// What the local UI sends says whose session it is, never whose key.
func TestRecoveryCreateFromTheLocalUI(t *testing.T) {
	d, _, store, _ := recoveryDispatcher(t)
	local := func(req command.RecoveryCreateRequest) string {
		payload, _ := json.Marshal(req)
		return NewLocalRunner(d).Dispatch(context.Background(), envelope(string(command.TypeRecoveryCreate), payload)).Base.Detail
	}
	recovery(d, command.TypeRecoveryCreate, newKey(0))
	var gen string
	if _, err := store.Use(context.Background(), recoveryHash(0), func(k recoverykeys.Key) error { gen = k.Gen; return nil }); err != nil {
		t.Fatal(err)
	}
	req := newKey(1)
	req.MadeBy, req.MadeByID = "b@example.test", "u-b"
	if got := local(req); got != recoverykeys.ErrSignedOut.Error() {
		t.Errorf("without a session's key: %q", got)
	}
	req.SessionKey = gen
	if got := local(req); got != "ok" {
		t.Fatalf("create: %q", got)
	}
	if got := listRecovery(t, d).Keys; len(got) != 2 || got[1].MadeBy != "a@example.test" || got[1].MadeByID != "u-a" {
		t.Errorf("keys = %+v", got)
	}
	// The cloud's commands come from no session here.
	req = newKey(2)
	req.MadeBy, req.MadeByID, req.SessionKey = "b@example.test", "u-b", gen
	recovery(d, command.TypeRecoveryCreate, req)
	if got := listRecovery(t, d).Keys; len(got) != 3 || got[2].MadeByID != "u-b" {
		t.Errorf("keys = %+v", got)
	}
	recovery(d, command.TypeRecoveryDelete, command.RecoveryDeleteRequest{ID: "key-00000"})
	req = newKey(3)
	req.SessionKey = gen
	if got := local(req); got != recoverykeys.ErrSignedOut.Error() {
		t.Errorf("once the session's key was deleted: %q", got)
	}
}

func TestRecoveryNotConnected(t *testing.T) {
	d := newTestDispatcher(t)
	for typ, req := range map[command.Type]any{
		command.TypeRecoveryList: command.RecoveryListRequest{}, command.TypeRecoveryCreate: newKey(0),
		command.TypeRecoveryDelete: command.RecoveryDeleteRequest{ID: "key-00000"},
	} {
		if got := recovery(d, typ, req).Base.Detail; got != errNoRecovery.Error() {
			t.Errorf("%s: %q", typ, got)
		}
	}
}

// Connected to the cloud again while the service runs, maybe by somebody else,
// the server takes no key for the old connection: it would open the new one
// after the restart.
func TestNoKeyForAnEarlierConnection(t *testing.T) {
	d, s, store, _ := recoveryDispatcher(t)
	current := true
	s.SetCurrent(func() bool { return current })
	if resp := recovery(d, command.TypeRecoveryCreate, newKey(0)); resp.Base.Detail != "ok" {
		t.Fatalf("create = %q", resp.Base.Detail)
	}
	current = false
	resp := recovery(d, command.TypeRecoveryCreate, newKey(1))
	if !strings.Contains(resp.Base.Detail, "Restart the Winterflow service") {
		t.Errorf("create = %q", resp.Base.Detail)
	}
	if keys, err := store.List(); err != nil || len(keys) != 1 {
		t.Errorf("keys = %v, %v", keys, err)
	}
}
