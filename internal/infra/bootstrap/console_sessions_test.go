package bootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/authn"
	"winterflow/internal/infra/db/dbtest"
	"winterflow/internal/infra/db/repository/accesstoken"
	userrepo "winterflow/internal/infra/db/repository/user"
	"winterflow/internal/infra/recoverykeys"
)

// The database answers nobody: a sign-in gives up well before those who wait for
// the key file do, and says what became of the key.
func TestKeySessionsWithABusyDatabase(t *testing.T) {
	conn := dbtest.Open(t)
	repo, err := accesstoken.New(conn.Tx, conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	users, err := userrepo.New(conn.Tx, conn.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	user, err := users.BootstrapLocalAdmin(ctx, "A", "a@example.test", "password")
	if err != nil {
		t.Fatal(err)
	}
	keys := recoverykeys.New(t.TempDir())
	s := &KeySessions{tokens: authn.New(repo, nil), keys: keys, userID: user.ID}
	hash := func(c string) string { return strings.Repeat(c, 64) }
	add := func(c string) {
		t.Helper()
		if err := keys.Create(recoverykeys.Key{ID: c, Hash: hash(c)}); err != nil {
			t.Fatal(err)
		}
	}
	used := func() map[string]bool {
		t.Helper()
		list, err := keys.List()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, k := range list {
			out[k.ID] = k.UsedAt != nil
		}
		return out
	}
	add("a")
	add("b")
	live, left, err := s.SignIn(ctx, hash("a"), "test")
	if err != nil || left != 1 {
		t.Fatalf("sign-in = %d, %v", left, err)
	}

	conn.SQL.SetMaxOpenConns(1)
	held, err := conn.SQL.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	signIn := func(c string) error {
		t.Helper()
		started := time.Now()
		raw, _, err := s.SignIn(ctx, hash(c), "test")
		if took := time.Since(started); err == nil || raw != "" || took > 4*time.Second {
			t.Errorf("sign-in = %v, after %s", err, took)
		}
		return err
	}
	if err := signIn("b"); errors.Is(err, ErrKeySpent) || errors.Is(err, recoverykeys.ErrNoKey) {
		t.Errorf("the last key: %v", err)
	}
	add("c")
	add("d")
	if err := signIn("c"); !errors.Is(err, ErrKeySpent) {
		t.Errorf("a key of two: %v", err)
	}
	if err := s.Forget(ctx); err == nil {
		t.Error("Forget went through")
	}
	if got := used(); len(got) != 4 || !got["a"] || !got["b"] || !got["c"] || got["d"] {
		t.Errorf("keys = %v", got)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Authenticate(short, live); !errors.Is(err, model.ErrAuthUnavailable) {
		t.Errorf("authenticate = %v", err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, live); err != nil {
		t.Errorf("afterwards: %v", err)
	}
	// c never got a session, b neither.
	if err := s.Forget(ctx); err != nil {
		t.Fatal(err)
	}
	if got := used(); len(got) != 2 || !got["a"] || got["d"] {
		t.Errorf("keys = %v, want a, used, and d", got)
	}
}

// A PAT named like a key is no session.
func TestKeySessionsTakeOnlySessions(t *testing.T) {
	in, _ := testConsole(t, "srv-1")
	deps, _ := startConsole(t, in)
	ctx := context.Background()
	if err := in.Keys.Create(recoverykeys.Key{ID: "a", Hash: strings.Repeat("a", 64)}); err != nil {
		t.Fatal(err)
	}
	list, err := in.Keys.List()
	if err != nil {
		t.Fatal(err)
	}
	_, pat, err := deps.Authn.CreatePAT(ctx, deps.Console.UserID, list[0].Gen, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deps.Console.Sessions.Authenticate(ctx, pat); !errors.Is(err, model.ErrUnauthorized) {
		t.Errorf("a PAT = %v", err)
	}
}
