package user

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/internal/domain/dto"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/auth/password"
	"winterflow/internal/infra/db"
	"winterflow/internal/infra/db/dbtest"

	"golang.org/x/crypto/bcrypt"
)

func newRepo(t *testing.T) (*Repo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	r, err := New(d.Tx, d.Driver, dbtest.Log)
	if err != nil {
		t.Fatal(err)
	}
	return r, d
}

func mustCreateUser(t *testing.T, r *Repo, d dto.UserDTO) model.User {
	t.Helper()
	u, err := r.CreateUser(dbtest.Ctx(t), d)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustBootstrap(t *testing.T, r *Repo, name, email, password string) model.User {
	t.Helper()
	u, err := r.BootstrapLocalAdmin(dbtest.Ctx(t), name, email, password)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustPrimaryOrg(t *testing.T, r *Repo, userID string) string {
	t.Helper()
	id, err := r.PrimaryOrganizationID(dbtest.Ctx(t), userID)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustMember(t *testing.T, r *Repo, orgID, name, email, password string) model.User {
	t.Helper()
	u, err := r.CreateMemberUser(dbtest.Ctx(t), orgID, name, email, password)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustRegister(t *testing.T, r *Repo, name, email, password string) model.User {
	t.Helper()
	u, err := r.RegisterLocalUser(dbtest.Ctx(t), name, email, password)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustMembers(t *testing.T, r *Repo, orgID string) []model.Member {
	t.Helper()
	members, err := r.ListMembers(dbtest.Ctx(t), orgID)
	if err != nil {
		t.Fatal(err)
	}
	return members
}

// storedRole reads organization_users.role straight from the table: the app
// no longer reads it, but it is still written (see model.OrganizationRole).
func storedRole(t *testing.T, d *db.DB, userID string) string {
	t.Helper()
	return dbtest.QueryString(t, d, `SELECT role FROM organization_users WHERE user_id = ?`, userID)
}

func TestNewRejectsUnknownDriver(t *testing.T) {
	if _, err := New(nil, "mysql", dbtest.Log); err == nil {
		t.Fatal("unknown driver accepted")
	}
}

func TestCreateUserCreatesOrgMembershipAndAccount(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)

	u := mustCreateUser(t, repo, dto.UserDTO{
		Name:      "Alice",
		AvatarURL: "https://example.com/a.png",
		Provider:  "google",
		AccountID: "goog-123",
	})
	if u.ID == "" || u.Name != "Alice" {
		t.Fatalf("user = %+v", u)
	}

	// Membership: the auto-created org is discoverable.
	if orgID := mustPrimaryOrg(t, repo, u.ID); orgID == "" {
		t.Fatal("empty primary organization id")
	}

	// Connected account resolves back to the same user.
	got, err := repo.GetByConnectedAccount(ctx, "google", "goog-123")
	if err != nil || got.ID != u.ID {
		t.Fatalf("GetByConnectedAccount = %+v, %v", got, err)
	}

	// And a plain lookup works.
	byID, err := repo.GetUser(ctx, u.ID)
	if err != nil || byID.Name != "Alice" || byID.AvatarURL != "https://example.com/a.png" {
		t.Fatalf("GetUser = %+v, %v", byID, err)
	}
}

func TestUserLookupsReturnNotFound(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)

	if _, err := repo.GetByConnectedAccount(ctx, "google", "nope"); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("GetByConnectedAccount err = %v", err)
	}
	if _, err := repo.GetUser(ctx, dbtest.ID(404)); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("GetUser err = %v", err)
	}
	if _, err := repo.PrimaryOrganizationID(ctx, dbtest.ID(404)); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("PrimaryOrganizationID err = %v", err)
	}
}

func TestFindOrCreateUserIsIdempotent(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	in := dto.UserDTO{Name: "Alice", Provider: "google", AccountID: "g-1"}

	first, err := repo.FindOrCreateUser(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := repo.FindOrCreateUser(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("second call created a new user: %q vs %q", first.ID, second.ID)
	}
}

func TestBootstrapLocalAdminCreatesOwnerOnce(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)

	if n, err := repo.CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("CountUsers = %d, %v", n, err)
	}

	admin := mustBootstrap(t, repo, "Ada Admin", "  Admin@Example.COM ", "SuperSecret1")
	if admin.Name != "Ada Admin" {
		t.Errorf("name = %q, want submitted 'Ada Admin'", admin.Name)
	}
	if role := storedRole(t, d, admin.ID); role != "owner" {
		t.Errorf("stored role = %q, want owner", role)
	}

	// Email was normalized on write; verify with normalized form.
	got, err := repo.VerifyLocalCredentials(ctx, "admin@example.com", "SuperSecret1")
	if err != nil || got.ID != admin.ID {
		t.Fatalf("verify after bootstrap: %+v, %v", got, err)
	}

	// Second bootstrap must refuse: users exist now.
	if _, err := repo.BootstrapLocalAdmin(ctx, "", "evil@example.com", "x"); !errors.Is(err, model.ErrNotBootstrap) {
		t.Errorf("second bootstrap err = %v, want ErrNotBootstrap", err)
	}
}

func TestBootstrapLocalAdminNameFallsBackToEmailLocalPart(t *testing.T) {
	repo, _ := newRepo(t)
	admin := mustBootstrap(t, repo, "   ", "ops@host.io", "SuperSecret1")
	if admin.Name != "ops" {
		t.Fatalf("name = %q, want the email's local part", admin.Name)
	}
}

func TestVerifyLocalCredentials(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	admin := mustBootstrap(t, repo, "", "a@b.io", "correct-horse-1")

	if u, err := repo.VerifyLocalCredentials(ctx, "A@B.io", "correct-horse-1"); err != nil || u.ID != admin.ID {
		t.Errorf("valid creds: %+v, %v", u, err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "a@b.io", "wrong"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Errorf("wrong password err = %v", err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "nobody@b.io", "x"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Errorf("unknown email err = %v", err)
	}
}

func TestCreateMemberUserJoinsOrgWithoutNewOrg(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	admin := mustBootstrap(t, repo, "", "boss@x.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, admin.ID)

	member := mustMember(t, repo, orgID, "Bob", "Bob@X.io", "temp-pass-16char")
	if got := mustPrimaryOrg(t, repo, member.ID); got != orgID {
		t.Errorf("member org = %q; want admin's org %q", got, orgID)
	}
	// Admin, not the column default 'member': an older binary run against
	// this database must not demote accounts created without roles.
	if role := storedRole(t, d, member.ID); role != "admin" {
		t.Errorf("stored role = %q, want admin", role)
	}
	if u, err := repo.VerifyLocalCredentials(ctx, "bob@x.io", "temp-pass-16char"); err != nil || u.ID != member.ID {
		t.Errorf("temp password login: %v", err)
	}
	if creds, err := repo.GetCredentials(ctx, member.ID); err != nil || !creds.MustChangePassword || creds.Email != "bob@x.io" {
		t.Errorf("creds = %+v, %v; want must_change=true", creds, err)
	}

	// Duplicate email refused.
	if _, err := repo.CreateMemberUser(ctx, orgID, "Bob2", "bob@x.io", "zz"); !errors.Is(err, model.ErrEmailTaken) {
		t.Errorf("dup email err = %v, want ErrEmailTaken", err)
	}

	// No second org was created for the member.
	if members := mustMembers(t, repo, orgID); len(members) != 2 {
		t.Fatalf("members = %d, want 2", len(members))
	}
}

func TestSetPasswordClearsMustChange(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	admin := mustBootstrap(t, repo, "", "boss@y.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, admin.ID)
	m := mustMember(t, repo, orgID, "M", "m@y.io", "old-temp-pass1")

	if err := repo.SetPassword(ctx, m.ID, "brand-new-pass1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "m@y.io", "old-temp-pass1"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Error("old password still valid after SetPassword")
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "m@y.io", "brand-new-pass1"); err != nil {
		t.Errorf("new password rejected: %v", err)
	}
	creds, err := repo.GetCredentials(ctx, m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if creds.MustChangePassword {
		t.Error("must_change_password not cleared")
	}
}

func TestRemoveMemberAnyMemberOnlyInOrg(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	creator := mustBootstrap(t, repo, "", "boss@z.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, creator.ID)
	m := mustMember(t, repo, orgID, "M", "m@z.io", "temp-password1")
	outsider := mustRegister(t, repo, "Eve", "eve@z.io", "evepass-1234")

	// A user of another org is not a member here: refused, and untouched.
	if err := repo.RemoveMember(ctx, orgID, creator.ID, outsider.ID); !errors.Is(err, model.ErrorUserNotFound) {
		t.Errorf("remove outsider err = %v, want ErrorUserNotFound", err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "eve@z.io", "evepass-1234"); err != nil {
		t.Errorf("outsider lost their account: %v", err)
	}

	// No owner rule: the org's creator can be removed like anyone else, and
	// the org lives on with the remaining member.
	if err := repo.RemoveMember(ctx, orgID, m.ID, creator.ID); err != nil {
		t.Fatalf("remove creator: %v", err)
	}
	members := mustMembers(t, repo, orgID)
	if len(members) != 1 || members[0].ID != m.ID {
		t.Fatalf("members after removing the creator = %+v", members)
	}
	if got := mustPrimaryOrg(t, repo, m.ID); got != orgID {
		t.Errorf("remaining member's org = %q; want %q", got, orgID)
	}
}

// Two members removing each other concurrently must not empty the org: once
// the caller itself has been removed, its pending removal is refused.
func TestRemoveMemberRefusesRemovedCaller(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	a := mustBootstrap(t, repo, "", "a@r.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, a.ID)
	b := mustMember(t, repo, orgID, "B", "b@r.io", "temp-password1")

	// B removes A first; A's in-flight request to remove B then arrives.
	if err := repo.RemoveMember(ctx, orgID, b.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveMember(ctx, orgID, a.ID, b.ID); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("removal by a removed caller err = %v, want ErrorUserNotFound", err)
	}
	members := mustMembers(t, repo, orgID)
	if len(members) != 1 || members[0].ID != b.ID {
		t.Fatalf("members = %+v; want only B", members)
	}
	// A caller from another org is not a member here either.
	other := mustRegister(t, repo, "Eve", "eve@r.io", "evepass-1234")
	if err := repo.RemoveMember(ctx, orgID, other.ID, b.ID); !errors.Is(err, model.ErrorUserNotFound) {
		t.Errorf("foreign caller err = %v, want ErrorUserNotFound", err)
	}
}

func TestRemoveMemberDeletesUserAndTokens(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	admin := mustBootstrap(t, repo, "", "boss@w.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, admin.ID)
	m := mustMember(t, repo, orgID, "M", "m@w.io", "temp-password1")
	dbtest.Exec(t, d, `INSERT INTO access_tokens (id, user_id, kind, token_hash, scope, created_at)
		VALUES (?, ?, 'pat', 'hash-m', 'full', '2026-01-01 00:00:00')`, dbtest.ID(55), m.ID)

	if err := repo.RemoveMember(ctx, orgID, admin.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "m@w.io", "temp-password1"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Error("removed member can still log in")
	}
	if n := dbtest.QueryString(t, d, `SELECT COUNT(*) FROM access_tokens WHERE user_id = ?`, m.ID); n != "0" {
		t.Errorf("removed member keeps %s access tokens", n)
	}
	if members := mustMembers(t, repo, orgID); len(members) != 1 {
		t.Errorf("members after removal = %d, want 1", len(members))
	}
}

func TestRegisterLocalUserCreatesOwnOrg(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)

	a := mustRegister(t, repo, "Alice", "Alice@X.io", "alicepass-123")
	b := mustRegister(t, repo, "Bob", "bob@x.io", "bobpass-1234")
	if a.Name != "Alice" {
		t.Errorf("name = %q", a.Name)
	}
	orgA, orgB := mustPrimaryOrg(t, repo, a.ID), mustPrimaryOrg(t, repo, b.ID)
	if orgA == "" || orgA == orgB {
		t.Errorf("orgs not distinct: %q vs %q", orgA, orgB)
	}
	if name := dbtest.QueryString(t, d, `SELECT name FROM organizations WHERE organization_id = ?`, orgA); name != "Alice's org" {
		t.Errorf("org name = %q, want the name as given", name)
	}
	if role := storedRole(t, d, a.ID); role != "owner" {
		t.Errorf("stored role = %q, want owner", role)
	}
	if u, err := repo.VerifyLocalCredentials(ctx, "alice@x.io", "alicepass-123"); err != nil || u.ID != a.ID {
		t.Errorf("login after register: %v", err)
	}
	if _, err := repo.RegisterLocalUser(ctx, "Eve", "ALICE@x.io", "x-password-1"); !errors.Is(err, model.ErrEmailTaken) {
		t.Errorf("dup email err = %v, want ErrEmailTaken", err)
	}
}

func TestGetUpdateOrganization(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	u := mustRegister(t, repo, "Alice", "a@o.io", "alicepass-123")
	orgID := mustPrimaryOrg(t, repo, u.ID)

	org, err := repo.GetOrganization(ctx, orgID)
	if err != nil || org.ID != orgID || org.Name == "" {
		t.Fatalf("GetOrganization = %+v, %v", org, err)
	}
	if err := repo.UpdateOrganization(ctx, orgID, "Homelab", "server", "#3b82f6"); err != nil {
		t.Fatal(err)
	}
	org, err = repo.GetOrganization(ctx, orgID)
	if err != nil {
		t.Fatal(err)
	}
	if org.Name != "Homelab" || org.Icon != "server" || org.Color != "#3b82f6" {
		t.Errorf("after update: %+v", org)
	}
	if _, err := repo.GetOrganization(ctx, dbtest.ID(404)); !errors.Is(err, model.ErrorUserNotFound) {
		t.Errorf("unknown org err = %v, want ErrorUserNotFound", err)
	}
}

func TestUserCreatedAtLocationIsUTC(t *testing.T) {
	repo, _ := newRepo(t)
	u := mustRegister(t, repo, "Zed", "z@utc.io", "zedpass-1234")
	got, err := repo.GetUser(dbtest.Ctx(t), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreatedAt.Location() != time.UTC || got.LastSeenAt.Location() != time.UTC {
		t.Fatalf("locations = %v / %v, want UTC", got.CreatedAt.Location(), got.LastSeenAt.Location())
	}
	if d := time.Since(got.CreatedAt); d < 0 || d > time.Minute {
		t.Fatalf("created_at %v is not now: the session or format shifted it", got.CreatedAt)
	}
}

func TestSetPasswordUnknownUser(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	if err := repo.SetPassword(ctx, dbtest.ID(404), "whatever-123", false); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("err = %v, want ErrorUserNotFound", err)
	}
	if err := repo.UpdateOrganization(ctx, dbtest.ID(404), "x", "y", "#000000"); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("UpdateOrganization err = %v", err)
	}
	if _, err := repo.GetCredentials(ctx, dbtest.ID(404)); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("GetCredentials err = %v", err)
	}
}

// A member without local credentials is listed with the provider of their
// connected account and no email.
func TestListMembersReportsProvider(t *testing.T) {
	repo, d := newRepo(t)
	g := mustCreateUser(t, repo, dto.UserDTO{Name: "Gina", Provider: "google", AccountID: "g-77", AvatarURL: "https://example.com/g.png"})
	orgID := mustPrimaryOrg(t, repo, g.ID)
	if name := dbtest.QueryString(t, d, `SELECT name FROM organizations WHERE organization_id = ?`, orgID); name != "gina's org" {
		t.Fatalf("org name = %q, want the lower-cased user name", name)
	}
	m := mustMember(t, repo, orgID, "Lou", "lou@x.io", "temp-password1")

	members := mustMembers(t, repo, orgID)
	if len(members) != 2 {
		t.Fatalf("members = %+v", members)
	}
	byID := map[string]model.Member{}
	for _, mm := range members {
		byID[mm.ID] = mm
	}
	if gm := byID[g.ID]; gm.Provider != "google" || gm.Email != "" || gm.AvatarURL != "https://example.com/g.png" {
		t.Errorf("google member = %+v", gm)
	}
	if lm := byID[m.ID]; lm.Provider != "local" || lm.Email != "lou@x.io" {
		t.Errorf("local member = %+v", lm)
	}
}

// A member with neither credentials nor a connected account (a row created
// outside the app) still lists, with an empty email and provider: a missing
// lookup row means "none", not a failure.
func TestListMembersWithoutCredentialsOrAccount(t *testing.T) {
	repo, d := newRepo(t)
	org, bare := dbtest.ID(1), dbtest.ID(2)
	dbtest.SeedOrg(t, d, org)
	dbtest.SeedMember(t, d, bare, org)

	members := mustMembers(t, repo, org)
	if len(members) != 1 || members[0].ID != bare || members[0].Email != "" || members[0].Provider != "" {
		t.Fatalf("members = %+v; want the bare member with no email or provider", members)
	}
}

// Postgres: concurrent mutual removals serialize on the caller's row lock,
// so exactly one succeeds and the org keeps a member. (SQLite serializes
// every writer, which the same assertions also hold for.)
func TestRemoveMemberConcurrentMutualRemoval(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	a := mustBootstrap(t, repo, "", "a@c.io", "bootpass-123")
	orgID := mustPrimaryOrg(t, repo, a.ID)
	b := mustMember(t, repo, orgID, "B", "b@c.io", "temp-password1")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, pair := range [][2]string{{a.ID, b.ID}, {b.ID, a.ID}} {
		wg.Add(1)
		go func(i int, caller, target string) {
			defer wg.Done()
			errs[i] = repo.RemoveMember(ctx, orgID, caller, target)
		}(i, pair[0], pair[1])
	}
	wg.Wait()
	// The loser fails with ErrorUserNotFound, or on Postgres possibly with
	// a deadlock error (each side's cascade waits on the other's row lock);
	// either way it changed nothing.
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if members := mustMembers(t, repo, orgID); len(members) != 1 || ok != 1 {
		t.Fatalf("successes = %d (%v), members left = %d; want exactly one of each", ok, errs, len(members))
	}
}

// The account rows go in one transaction: a membership insert that fails
// (unknown org) after the user row went in leaves no user behind.
func TestCreateMemberUserIsAtomic(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	if _, err := repo.CreateMemberUser(ctx, dbtest.ID(404), "Ghost", "ghost@x.io", "temp-password1"); err == nil {
		t.Fatal("member of an unknown org created")
	}
	if n, err := repo.CountUsers(ctx); err != nil || n != 0 {
		t.Fatalf("users after the failed create = %d, %v; want 0", n, err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "ghost@x.io", "temp-password1"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Fatalf("credentials survived: %v", err)
	}
}

func TestVerifyLocalCredentialsRehashes(t *testing.T) {
	repo, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	u := mustBootstrap(t, repo, "Bcrypt User", "legacy@x.io", "legacy-pass-1")
	legacy, err := bcrypt.GenerateFromPassword([]byte("legacy-pass-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `UPDATE user_credentials SET password_hash = ? WHERE user_id = ?`), string(legacy), u.ID)

	if _, err := repo.VerifyLocalCredentials(ctx, "legacy@x.io", "legacy-pass-1"); err != nil {
		t.Fatal(err)
	}
	got := dbtest.QueryString(t, d, `SELECT password_hash FROM user_credentials WHERE user_id = '`+u.ID+`'`)
	if !strings.HasPrefix(got, "$argon2id$") {
		t.Fatalf("stored hash = %q, want argon2id", got)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "legacy@x.io", "legacy-pass-1"); err != nil {
		t.Fatalf("login after rehash: %v", err)
	}
}

// A rehash racing a password change must not write the old password back: the
// UPDATE applies only while the verified hash is still the stored one.
func TestRehashSkipsChangedPassword(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	u := mustBootstrap(t, repo, "Race User", "race@x.io", "old-pass-1")
	legacy, err := bcrypt.GenerateFromPassword([]byte("old-pass-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	// The login verified this legacy hash; the reset then lands first.
	if err := repo.SetPassword(ctx, u.ID, "new-pass-1", false); err != nil {
		t.Fatal(err)
	}
	repo.rehash(ctx, u.ID, "old-pass-1", string(legacy))
	if _, err := repo.VerifyLocalCredentials(ctx, "race@x.io", "old-pass-1"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Fatalf("old password works after the reset: %v", err)
	}
	if _, err := repo.VerifyLocalCredentials(ctx, "race@x.io", "new-pass-1"); err != nil {
		t.Fatalf("new password lost: %v", err)
	}
}

func TestVerifyUnknownEmailIsInvalid(t *testing.T) {
	repo, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	if _, err := repo.VerifyLocalCredentials(ctx, "nobody@x.io", "pw"); !errors.Is(err, model.ErrInvalidCredentials) {
		t.Fatalf("unknown email = %v, want ErrInvalidCredentials", err)
	}
}

func TestCreateProviderUser(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	id := model.Identity{Provider: "oidc", Subject: "sub-1", Email: "ida@example.test", CreatedAt: at}

	u, err := r.CreateProviderUser(ctx, "Ida", id, true)
	if err != nil {
		t.Fatalf("first user, firstOnly: %v", err)
	}
	if u.Name != "Ida" {
		t.Fatalf("name = %q", u.Name)
	}
	org := mustPrimaryOrg(t, r, u.ID)
	if m := mustMembers(t, r, org); len(m) != 1 || m[0].ID != u.ID || m[0].Provider != "oidc" {
		t.Fatalf("members = %+v", m)
	}
	if got, err := r.GetByConnectedAccount(ctx, "oidc", "sub-1"); err != nil || got.ID != u.ID {
		t.Fatalf("identity owner = %+v, %v", got, err)
	}
	if _, err := r.GetCredentials(ctx, u.ID); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("a provider account has no password, got %v", err)
	}

	id2 := model.Identity{Provider: "oidc", Subject: "sub-2", CreatedAt: at}
	if _, err := r.CreateProviderUser(ctx, "Late", id2, true); !errors.Is(err, model.ErrNotBootstrap) {
		t.Fatalf("firstOnly with a user = %v, want ErrNotBootstrap", err)
	}
	u2, err := r.CreateProviderUser(ctx, "Second", id2, false)
	if err != nil {
		t.Fatal(err)
	}
	if mustPrimaryOrg(t, r, u2.ID) == org {
		t.Fatal("a provider sign-up shares the first user's org")
	}
	if _, err := r.CreateProviderUser(ctx, "Dup", id2, false); err == nil {
		t.Fatal("a second user for one provider account must fail")
	}
}

// An email a provider account answers to is in use for every way an account
// is created: password registration and member creation are refused, and a
// provider account is refused an email a password account (or another
// provider account) holds, case-insensitively.
func TestEmailInUseAcrossPasswordAndProviderAccounts(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	prov, err := r.CreateProviderUser(ctx, "Ida", model.Identity{Provider: "oidc", Subject: "sub-1", Email: "ida@example.test", CreatedAt: at}, false)
	if err != nil {
		t.Fatal(err)
	}
	org := mustPrimaryOrg(t, r, prov.ID)

	if _, err := r.RegisterLocalUser(ctx, "Ida", "IDA@Example.test", "password-123"); !errors.Is(err, model.ErrEmailTaken) {
		t.Fatalf("password registration with a provider account's email = %v, want ErrEmailTaken", err)
	}
	if _, err := r.CreateMemberUser(ctx, org, "Ida", " ida@example.TEST ", "temp-password1"); !errors.Is(err, model.ErrEmailTaken) {
		t.Fatalf("member creation with a provider account's email = %v, want ErrEmailTaken", err)
	}
	if _, err := r.CreateProviderUser(ctx, "Ida2", model.Identity{Provider: "github", Subject: "gh-1", Email: "ida@example.test", CreatedAt: at}, false); !errors.Is(err, model.ErrEmailTaken) {
		t.Fatalf("second provider account with the same email = %v, want ErrEmailTaken", err)
	}

	pat := mustRegister(t, r, "Pat", "pat@example.test", "password-123")
	if _, err := r.CreateProviderUser(ctx, "Pat", model.Identity{Provider: "oidc", Subject: "sub-2", Email: "pat@example.test", CreatedAt: at}, false); !errors.Is(err, model.ErrEmailTaken) {
		t.Fatalf("provider account with a password account's email = %v, want ErrEmailTaken", err)
	}
	// An identity email stored with another case (written before the
	// callback lower-cased it) still counts.
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `UPDATE user_connected_accounts SET email = ? WHERE provider = ? AND external_id = ?`), "Mixed@Example.test", "oidc", "sub-1")
	if _, err := r.RegisterLocalUser(ctx, "M", "mixed@example.test", "password-123"); !errors.Is(err, model.ErrEmailTaken) {
		t.Fatalf("registration against a mixed-case identity email = %v, want ErrEmailTaken", err)
	}
	// The "local" connected account (external id = the email) is the
	// password account itself, not a second claim on the address: the
	// refusals above leave exactly the two accounts.
	if n, err := r.CountUsers(ctx); err != nil || n != 2 {
		t.Fatalf("users = %d, %v; want 2 (%s, %s)", n, err, prov.ID, pat.ID)
	}
}

// Concurrent first accounts have one owner: of racing first provider
// sign-ins (firstOnly) and a racing password bootstrap, exactly one
// succeeds and the rest are refused with ErrNotBootstrap. On Postgres this
// holds only because each creating transaction takes the user-creation
// lock before it counts (READ COMMITTED would let every one see zero).
func TestConcurrentFirstUsersHaveOneOwner(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	const providers = 6
	var wg sync.WaitGroup
	errs := make([]error, providers+1)
	start := make(chan struct{})
	for i := range providers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := model.Identity{Provider: "oidc", Subject: "race-" + string(rune('a'+i)), Email: string(rune('a'+i)) + "@race.test", CreatedAt: at}
			_, errs[i] = r.CreateProviderUser(ctx, "Racer", id, true)
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		_, errs[providers] = r.BootstrapLocalAdmin(ctx, "Boot", "boot@race.test", "bootpass-123")
	}()
	close(start)
	wg.Wait()
	ok := 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, model.ErrNotBootstrap):
			t.Errorf("creator %d: %v, want nil or ErrNotBootstrap", i, err)
		}
	}
	if n, err := r.CountUsers(ctx); err != nil || ok != 1 || n != 1 {
		t.Fatalf("successes = %d, users = %d (%v); want exactly one first user (%v)", ok, n, err, errs)
	}
}

// Concurrent registrations of one address (any case, password or provider)
// create one account.
func TestConcurrentSameEmailCreatesOneAccount(t *testing.T) {
	r, _ := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				_, errs[i] = r.RegisterLocalUser(ctx, "Pat", []string{"same@race.test", "SAME@race.test", "Same@Race.Test"}[i/2], "password-123")
				return
			}
			id := model.Identity{Provider: "oidc", Subject: "same-" + string(rune('a'+i)), Email: "same@race.test", CreatedAt: at}
			_, errs[i] = r.CreateProviderUser(ctx, "Pat", id, false)
		}(i)
	}
	close(start)
	wg.Wait()
	ok := 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, model.ErrEmailTaken):
			t.Errorf("creator %d: %v, want nil or ErrEmailTaken", i, err)
		}
	}
	if n, err := r.CountUsers(ctx); err != nil || ok != 1 || n != 1 {
		t.Fatalf("successes = %d, users = %d (%v); want exactly one account (%v)", ok, n, err, errs)
	}
}

// TestAddPassword: an account made through a sign-in provider adds a
// password for an address one of its identities vouched for (any case),
// then signs in with it; an account with a password, another address, or
// an address another account answers to is refused, and nothing is
// written.
func TestAddPassword(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	ida, err := r.CreateProviderUser(ctx, "Ida", model.Identity{Provider: "oidc", Subject: "sub-1", Email: "ida@example.test", CreatedAt: at}, false)
	if err != nil {
		t.Fatal(err)
	}
	pat := mustRegister(t, r, "Pat", "pat@example.test", "password-123")
	// Ida also linked a provider account whose address Pat's password
	// account uses, and Bo (a provider account) one with her other address.
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES (?, ?, ?, ?)`),
		"google", "g-1", ida.ID, "pat@example.test")
	bo, err := r.CreateProviderUser(ctx, "Bo", model.Identity{Provider: "apple", Subject: "a-1", Email: "bo@example.test", CreatedAt: at}, false)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES (?, ?, ?, ?)`),
		"github", "gh-1", ida.ID, "shared@example.test")
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES (?, ?, ?, ?)`),
		"github", "gh-2", bo.ID, "shared@example.test")
	// Bo linked a Cloudflare account carrying Ida's address, which
	// Cloudflare never says is verified: it must not stop Ida below.
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES (?, ?, ?, ?)`),
		model.ProviderCloudflare, "cf-1", bo.ID, "ida@example.test")
	// Cy signs in with Cloudflare only, and Ida linked a Cloudflare account
	// carrying Cy's address: neither claim is verified, so Ida can't take it.
	if _, err := r.CreateProviderUser(ctx, "Cy", model.Identity{Provider: model.ProviderCloudflare, Subject: "cf-2", Email: "cy@example.test", CreatedAt: at}, false); err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, d, dbtest.Rebind(d.Driver, `INSERT INTO user_connected_accounts (provider, external_id, user_id, email) VALUES (?, ?, ?, ?)`),
		model.ProviderCloudflare, "cf-3", ida.ID, "cy@example.test")

	for _, c := range []struct {
		user, email string
		want        error
	}{
		{pat.ID, "pat@example.test", model.ErrPasswordAlreadySet},
		{ida.ID, "nobody@example.test", model.ErrNotIdentityEmail},
		{ida.ID, "pat@example.test", model.ErrEmailTaken},
		{ida.ID, "shared@example.test", model.ErrEmailTaken},
		{bo.ID, "ida@example.test", model.ErrEmailTaken},
		{ida.ID, "cy@example.test", model.ErrEmailTaken},
	} {
		if err := r.AddPassword(ctx, c.user, c.email, "new-password"); !errors.Is(err, c.want) {
			t.Errorf("AddPassword(%s) = %v, want %v", c.email, err, c.want)
		}
	}
	if _, err := r.GetCredentials(ctx, ida.ID); !errors.Is(err, model.ErrorUserNotFound) {
		t.Fatalf("a refused AddPassword wrote credentials: %v", err)
	}

	if err := r.AddPassword(ctx, ida.ID, " IDA@Example.test ", "new-password"); err != nil {
		t.Fatal(err)
	}
	creds, err := r.GetCredentials(ctx, ida.ID)
	if err != nil || creds.Email != "ida@example.test" || creds.MustChangePassword {
		t.Fatalf("credentials = %+v, %v", creds, err)
	}
	if u, err := r.VerifyLocalCredentials(ctx, "ida@example.test", "new-password"); err != nil || u.ID != ida.ID {
		t.Fatalf("sign-in with the new password = %+v, %v", u, err)
	}
	if err := r.AddPassword(ctx, ida.ID, "ida@example.test", "other-password"); !errors.Is(err, model.ErrPasswordAlreadySet) {
		t.Fatalf("second AddPassword = %v, want ErrPasswordAlreadySet", err)
	}
	if m := mustMembers(t, r, mustPrimaryOrg(t, r, ida.ID)); len(m) != 1 || m[0].Provider != "local" || m[0].Email != "ida@example.test" {
		t.Fatalf("members = %+v", m)
	}
}

// Every way to make the first account goes through OnNewAccount, which can
// refuse it.
func TestOnNewAccount(t *testing.T) {
	for name, create := range map[string]func(*Repo) error{
		"first password": func(r *Repo) error {
			_, err := r.BootstrapLocalAdmin(dbtest.Ctx(t), "Ann", "ann@example.com", "password-1")
			return err
		},
		"registration": func(r *Repo) error {
			_, err := r.RegisterLocalUser(dbtest.Ctx(t), "Ann", "ann@example.com", "password-1")
			return err
		},
		"sign-in provider": func(r *Repo) error {
			_, err := r.CreateProviderUser(dbtest.Ctx(t), "Ann", model.Identity{Provider: "google", Subject: "1", Email: "ann@example.com"}, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newRepo(t)
			refused, calls := errors.New("no"), 0
			r.OnNewAccount(func(context.Context, func() error) error { calls++; return refused })
			if err := create(r); !errors.Is(err, refused) {
				t.Errorf("error = %v, want the refusal", err)
			}
			if n, err := r.CountUsers(dbtest.Ctx(t)); n != 0 || err != nil {
				t.Errorf("%d users, %v; want none", n, err)
			}
			r.OnNewAccount(func(_ context.Context, create func() error) error { calls++; return create() })
			if err := create(r); err != nil {
				t.Fatal(err)
			}
			if n, _ := r.CountUsers(dbtest.Ctx(t)); n != 1 || calls != 2 {
				t.Errorf("%d users after %d calls, want 1 and 2", n, calls)
			}
		})
	}
}

func TestJoinOrganizationOf(t *testing.T) {
	r, d := newRepo(t)
	// Nobody needs to be in it.
	dbtest.SeedServer(t, d, dbtest.ID(1), dbtest.ID(11))
	key := mustCreateUser(t, r, dto.UserDTO{Name: "Key", Provider: "recovery-key", AccountID: "srv-1"})
	if err := r.JoinOrganizationOf(dbtest.Ctx(t), key.ID, dbtest.ID(12)); err == nil {
		t.Error("joined the organization of a server that does not exist")
	}
	if err := r.JoinOrganizationOf(dbtest.Ctx(t), key.ID, dbtest.ID(11)); err != nil {
		t.Fatal(err)
	}
	if got := mustPrimaryOrg(t, r, key.ID); got != dbtest.ID(1) {
		t.Errorf("organization %s, want the server's", got)
	}
}

func TestConvertToLocalOwner(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	ann := mustBootstrap(t, r, "Ann", "ann@example.com", "password-1")
	org := mustPrimaryOrg(t, r, ann.ID)
	dbtest.Exec(t, d, `INSERT INTO servers (server_id, organization_id, name, created_at) VALUES (?, ?, 'box', '2026-01-01 00:00:00')`, dbtest.ID(1), org)
	mustMember(t, r, org, "Sam", "sam@example.com", "password-2")
	keys := mustCreateUser(t, r, dto.UserDTO{Name: "Recovery key", Provider: "recovery-key", AccountID: dbtest.ID(1)})
	own := mustPrimaryOrg(t, r, keys.ID)
	if err := r.JoinOrganizationOf(ctx, keys.ID, dbtest.ID(1)); err != nil {
		t.Fatal(err)
	}
	hash, err := password.Hash(ctx, "password-3")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ user, org, email, hash string }{
		"no such user":         {dbtest.ID(404), org, "sam@example.com", hash},
		"no such organization": {keys.ID, dbtest.ID(404), "sam@example.com", hash},
		"no address":           {keys.ID, org, " ", hash},
		"no hash":              {keys.ID, org, "sam@example.com", ""},
		"a password":           {keys.ID, org, "sam@example.com", "password-3"},
	} {
		if err := r.ConvertToLocalOwner(ctx, c.user, c.org, c.email, c.hash); err == nil {
			t.Errorf("%s: no error", name)
		} else if c.hash != "" && strings.Contains(err.Error(), c.hash) {
			t.Errorf("%s: the error has the hash", name)
		}
		if n, _ := r.CountUsers(ctx); n != 3 {
			t.Fatalf("%s: %d users, want 3", name, n)
		}
	}

	if err := r.ConvertToLocalOwner(ctx, keys.ID, org, " Sam@Example.com", hash); err != nil {
		t.Fatal(err)
	}
	if u, err := r.VerifyLocalCredentials(ctx, "sam@example.com", "password-3"); err != nil || u.ID != keys.ID || u.Name != "sam" {
		t.Errorf("signed in as %+v, %v", u, err)
	}
	if n, err := r.CountUsers(ctx); n != 1 || err != nil {
		t.Errorf("%d users, %v", n, err)
	}
	if _, err := r.GetByConnectedAccount(ctx, "recovery-key", dbtest.ID(1)); !errors.Is(err, model.ErrorUserNotFound) {
		t.Errorf("the recovery keys' identity: %v", err)
	}
	if got := mustPrimaryOrg(t, r, keys.ID); got != org {
		t.Errorf("organization %s, want %s", got, org)
	}
	if o, err := r.GetOrganization(ctx, org); err != nil || o.Name != "Ann's org" {
		t.Errorf("the organization keeps the name somebody gave it: %+v, %v", o, err)
	}
	if _, err := r.GetOrganization(ctx, own); !errors.Is(err, model.ErrorUserNotFound) {
		t.Errorf("the empty organization: %v", err)
	}
	if role := dbtest.QueryString(t, d, `SELECT role FROM organization_users`); role != "owner" {
		t.Errorf("role %q", role)
	}
}

// An organization with something in it is not deleted: nobody may lose that, or
// it can't be.
func TestConvertToLocalOwnerDeletesOnlyEmptyOrganizations(t *testing.T) {
	r, d := newRepo(t)
	ctx := dbtest.Ctx(t)
	keys := mustCreateUser(t, r, dto.UserDTO{Name: "Recovery key", Provider: "recovery-key", AccountID: dbtest.ID(1)})
	for n := 11; n <= 15; n++ {
		dbtest.SeedOrg(t, d, dbtest.ID(n))
	}
	const at = `'2026-01-01 00:00:00'`
	dbtest.SeedServer(t, d, dbtest.ID(10), dbtest.ID(2))
	dbtest.Exec(t, d, `INSERT INTO templates (id, source, org_id, name, latest_revision, created_at, updated_at) VALUES (?, 'org', ?, 'Blog', 1, `+at+`, `+at+`)`, dbtest.ID(3), dbtest.ID(11))
	dbtest.Exec(t, d, `INSERT INTO cloudflare_connections (org_id, account_id, account_name, token_encrypted, state, zones, error, created_at, updated_at) VALUES (?, '', '', '', '', '', '', `+at+`, `+at+`)`, dbtest.ID(12))
	dbtest.Exec(t, d, `INSERT INTO cloudflare_tunnels (server_id, org_id) VALUES (?, ?)`, dbtest.ID(2), dbtest.ID(13))
	dbtest.Exec(t, d, `INSERT INTO cloudflare_hostnames (org_id, hostname, server_id, app_id, claimed_at, updated_at) VALUES (?, 'a.example.com', ?, ?, `+at+`, `+at+`)`, dbtest.ID(14), dbtest.ID(2), dbtest.ID(21))
	hash, err := password.Hash(ctx, "password-3")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ConvertToLocalOwner(ctx, keys.ID, mustPrimaryOrg(t, r, keys.ID), "sam@example.com", hash); err != nil {
		t.Fatal(err)
	}
	for n := 10; n <= 15; n++ {
		if _, err := r.GetOrganization(ctx, dbtest.ID(n)); (err == nil) != (n < 15) {
			t.Errorf("organization %d: %v", n, err)
		}
	}
}
