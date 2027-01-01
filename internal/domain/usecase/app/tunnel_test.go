package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/domain/port"
	"winterflow/internal/infra/transport/bus"
)

const tunnelConfig = `{"name":"demo","ingress":{"domains":[{"domain":"blog.example.com","upstream_port":8088,"via":"cloudflare"}],"redirects":[]}}`

func TestCheckSaveTunnelNeedsNoRegistration(t *testing.T) {
	uc := newDomainsUseCase(&recordingDispatcher{}, newFakeServerDomains())
	uc.tunnels = &fakeTunnels{}
	check := func(cfg string) error {
		_, err := uc.CheckSave(context.Background(), "srv-1", model.App{Name: "demo"}, command.AppPayload{Config: []byte(cfg)}, false, SaveCheck{})
		return err
	}
	if err := check(tunnelConfig); err != nil {
		t.Fatalf("tunnel hostname: %v", err)
	}
	unknown := `{"name":"demo","ingress":{"domains":[{"domain":"blog.example.com","upstream_port":8088,"via":"other"}],"redirects":[]}}`
	if err := check(unknown); !errors.Is(err, model.ErrIngressInvalid) {
		t.Fatalf("unknown via: %v", err)
	}
}

// A hostname held through the tunnel was never covered: moving it to the
// ingress needs a registration like a new one.
func TestCheckSaveTunnelHostnameNotGrandfathered(t *testing.T) {
	uc := newTestUseCaseWithDomains(&recordingDispatcher{}, &fakeDomainRepo{held: map[string][]model.AppDomainInfo{
		"app-1": {{Domain: "blog.example.com", Kind: "route", Via: model.ViaCloudflare}},
	}})
	uc.serverDomains = newFakeServerDomains()
	_, err := uc.CheckSave(context.Background(), "srv-1", model.App{ID: "app-1", Name: "demo"},
		command.AppPayload{Config: ingressWith("blog.example.com", "")}, false, SaveCheck{})
	if !errors.Is(err, model.ErrDomainNotCovered) {
		t.Fatalf("err = %v, want not covered", err)
	}
}

// fakeTunnels writes each call down, like the dispatcher it stands beside.
type fakeTunnels struct {
	calls                        []string
	sent                         port.DispatchInput
	checkErr, claimErr, graceErr error
	sendErr, graceCtx            error
	graceBefore                  time.Time
}

func (f *fakeTunnels) note(what, serverID, appID string, hostnames []string) {
	f.calls = append(f.calls, fmt.Sprintf("%s %s %s %v", what, serverID, appID, hostnames))
}

func (f *fakeTunnels) CheckTunnel(_ context.Context, serverID, appID string, hostnames []string) error {
	f.note("check", serverID, appID, hostnames)
	return f.checkErr
}

func (f *fakeTunnels) ClaimTunnel(_ context.Context, serverID, appID string, hostnames []string) error {
	f.note("claim", serverID, appID, hostnames)
	return f.claimErr
}

func (f *fakeTunnels) EndGraceTunnel(ctx context.Context, serverID, appID string, keep []string, before time.Time) error {
	f.graceBefore = before
	f.graceCtx = ctx.Err()
	f.note("grace", serverID, appID, keep)
	return f.graceErr
}

func (f *fakeTunnels) Dispatch(_ context.Context, in port.DispatchInput) (string, error) {
	f.calls = append(f.calls, "send "+string(in.Type))
	f.sent = in
	return "req", f.sendErr
}

func newTunnelUseCase() (*UseCase, *fakeTunnels) {
	f := &fakeTunnels{}
	uc := newDomainsUseCase(f, newFakeServerDomains())
	uc.tunnels = f
	return uc, f
}

func (f *fakeTunnels) want(t *testing.T, calls ...string) {
	t.Helper()
	if !slices.Equal(f.calls, calls) {
		t.Errorf("calls = %q, want %q", f.calls, calls)
	}
	f.calls = nil
}

func saveTunnel(uc *UseCase, config string, draft bool, gate func(context.Context) error) (string, error) {
	appID, _, err := uc.SaveAppGated(context.Background(), "u", "srv-1", model.App{ID: "app-1", Name: "demo"},
		command.AppPayload{Config: []byte(config)}, draft, SaveCheck{}, nil, gate)
	return appID, err
}

func TestSaveClaimsBeforeDispatch(t *testing.T) {
	const hosts = " srv-1 app-1 [blog.example.com]"
	for _, draft := range []bool{false, true} {
		uc, f := newTunnelUseCase()
		if _, err := saveTunnel(uc, tunnelConfig, draft, nil); err != nil {
			t.Fatal(err)
		}
		f.want(t, "check"+hosts, "claim"+hosts, "send app.save")
	}

	// The last hostname is dropped by a save that has none.
	uc, f := newTunnelUseCase()
	if _, err := saveTunnel(uc, `{"name":"demo"}`, false, nil); err != nil {
		t.Fatal(err)
	}
	f.want(t, "send app.save")

	// What a template instance uses claims too, for the id a new app got.
	checked, err := uc.CheckSave(context.Background(), "srv-1", model.App{Name: "demo"}, command.AppPayload{Config: []byte(tunnelConfig)}, false, SaveCheck{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uc.DispatchSave(context.Background(), "u", checked, nil); err != nil {
		t.Fatal(err)
	}
	hostsNew := " srv-1 " + checked.AppID() + " [blog.example.com]"
	f.want(t, "check"+hostsNew, "claim"+hostsNew, "send app.save")
}

// A create the agent refused gives its hostnames up; an edit, a success and a
// save that may still be running don't.
func TestRefusedCreateEndsTheGrace(t *testing.T) {
	failed := port.CommandResult{Error: "port 80 is in use"}
	for _, c := range []struct {
		name, appID, config string
		res                 port.CommandResult
		want                string // the addresses that keep it
	}{
		{"refused create", "", tunnelConfig, failed, "[]"},
		{"edit", "app-1", tunnelConfig, failed, ""},
		{"no tunnel", "", `{"name":"demo"}`, failed, ""},
		{"not delivered", "", tunnelConfig, port.CommandResult{Error: bus.ErrDeliveryFailed}, ""},
		{"created", "", tunnelConfig, port.CommandResult{Success: true}, "[blog.example.com]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			uc, f := newTunnelUseCase()
			appID, _, err := uc.SaveAppAssigned(context.Background(), "u", "srv-1", model.App{ID: c.appID, Name: "demo"},
				command.AppPayload{Config: []byte(c.config)}, false, SaveCheck{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.calls = nil
			f.sent.OnResult(c.res)
			if c.want != "" {
				f.want(t, "grace srv-1 "+appID+" "+c.want)
			} else {
				f.want(t)
			}
		})
	}
}

// A create that failed before the agent had it gives its hostnames up too,
// also when the request was cancelled meanwhile; an edit keeps them.
func TestUnsentCreateEndsTheGrace(t *testing.T) {
	broken := errors.New("redis is down")
	for _, failing := range []string{"gate", "send"} {
		for _, id := range []string{"", "app-1"} {
			uc, f := newTunnelUseCase()
			ctx, cancel := context.WithCancel(context.Background())
			gate := func(context.Context) error { cancel(); return nil }
			if failing == "gate" {
				gate = func(context.Context) error { cancel(); return broken }
			} else {
				f.sendErr = broken
			}
			_, _, err := uc.SaveAppGated(ctx, "u", "srv-1", model.App{ID: id, Name: "demo"},
				command.AppPayload{Config: []byte(tunnelConfig)}, false, SaveCheck{}, nil, gate)
			if !errors.Is(err, broken) {
				t.Fatalf("%s: err = %v", failing, err)
			}
			ended := slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "grace ") })
			if ended != (id == "") || f.graceCtx != nil {
				t.Errorf("%s, app %q: calls = %q, context %v", failing, id, f.calls, f.graceCtx)
			}
		}
	}
}

// The answer of a save, however late, ends the grace only of claims made
// before its own; a refused create gives up its own too, so it has no limit.
func TestGraceLimit(t *testing.T) {
	for _, c := range []struct {
		name, appID, config string
		res                 port.CommandResult
		limited             bool
	}{
		{"saved", "app-1", tunnelConfig, port.CommandResult{Success: true}, true},
		{"saved without a tunnel", "app-1", `{"name":"demo"}`, port.CommandResult{Success: true}, true},
		{"refused create", "", tunnelConfig, port.CommandResult{Error: "refused"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				uc, f := newTunnelUseCase()
				checked, err := uc.CheckSave(context.Background(), "srv-1", model.App{ID: c.appID, Name: "demo"},
					command.AppPayload{Config: []byte(c.config)}, false, SaveCheck{})
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute) // checked long before it is sent
				sent := time.Now()
				if _, err := uc.DispatchSave(context.Background(), "u", checked, nil); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				f.sent.OnResult(c.res)
				want := time.Time{}
				if c.limited {
					want = sent
				}
				if !f.graceBefore.Equal(want) {
					t.Errorf("limit = %v, want %v", f.graceBefore, want)
				}
			})
		})
	}
}

func TestFailedClaimSendsNothing(t *testing.T) {
	refused := model.Rejected("held")
	for name, set := range map[string]func(f *fakeTunnels){
		"check": func(f *fakeTunnels) { f.checkErr = refused },
		"claim": func(f *fakeTunnels) { f.claimErr = refused },
	} {
		uc, f := newTunnelUseCase()
		set(f)
		gated := false
		// Nothing was sent, so what the gate would mark sent stays usable
		// and no app id is answered.
		appID, err := saveTunnel(uc, tunnelConfig, false, func(context.Context) error { gated = true; return nil })
		if !errors.Is(err, refused) || appID != "" || gated {
			t.Errorf("%s: app %q, gate %v, err %v", name, appID, gated, err)
		}
		if slices.Contains(f.calls, "send app.save") {
			t.Errorf("%s: the save was sent", name)
		}
	}
}

func TestTunnelHostnameWithoutTunnelsIsRefused(t *testing.T) {
	uc := newDomainsUseCase(&recordingDispatcher{}, newFakeServerDomains())
	_, err := saveTunnel(uc, tunnelConfig, false, nil)
	const want = "Publishing through a Cloudflare tunnel is not available on this Winterflow. Publish the address through the server's ingress instead."
	if !errors.Is(err, model.ErrRejected) || err.Error() != want {
		t.Fatalf("err = %v", err)
	}
	if _, err := saveTunnel(uc, `{"name":"demo"}`, false, nil); err != nil {
		t.Fatalf("a save without one: %v", err)
	}
}

func TestRollbackEndsGraceBeforeDispatch(t *testing.T) {
	uc, f := newTunnelUseCase()
	if _, err := uc.RollbackApp(context.Background(), "u", "srv-1", "app-1", "abc"); err != nil {
		t.Fatal(err)
	}
	f.want(t, "grace srv-1 app-1 []", "send app.rollback")
	if !f.graceBefore.IsZero() {
		t.Errorf("limit = %v", f.graceBefore)
	}
	f.graceErr = errors.New("database")
	if _, err := uc.RollbackApp(context.Background(), "u", "srv-1", "app-1", "abc"); err == nil {
		t.Fatal("rolled back")
	}
	f.want(t, "grace srv-1 app-1 []")
}

// flakyDeletes fails the first fails deletes.
type flakyDeletes struct {
	noopAppRepo
	fails, calls int
}

func (f *flakyDeletes) DeleteApp(context.Context, string, string) error {
	if f.calls++; f.calls <= f.fails {
		return errors.New("database is busy")
	}
	return nil
}

// Deleting the app's row is also what unpublishes its hostnames, and nothing
// else would.
func TestDeleteAppRowIsRetried(t *testing.T) {
	for fails, want := range map[int]int{0: 1, 1: 2, 2: 3, 99: 1 + len(deleteRetryPauses)} {
		synctest.Test(t, func(t *testing.T) {
			repo, disp := &flakyDeletes{fails: fails}, &captureDispatcher{}
			uc := newTestUseCase(disp)
			uc.repo = repo
			if _, err := uc.DeleteApp(context.Background(), "u", "srv-1", "app-1", false, false); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			disp.last.OnResult(port.CommandResult{Success: true})
			if time.Since(start) != 0 {
				t.Error("the result handler waited")
			}
			time.Sleep(time.Hour)
			synctest.Wait()
			if repo.calls != want {
				t.Errorf("%d failures: %d deletes, want %d", fails, repo.calls, want)
			}
		})
	}
}
