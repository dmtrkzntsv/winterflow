package app

import (
	"context"
	"errors"
	"testing"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

const tunnelConfig = `{"name":"demo","ingress":{"domains":[{"domain":"blog.example.com","upstream_port":8088,"via":"cloudflare"}],"redirects":[]}}`

func TestCheckSaveTunnelNeedsNoRegistration(t *testing.T) {
	uc := newDomainsUseCase(&recordingDispatcher{}, newFakeServerDomains())
	check := func(cfg string) error {
		_, err := uc.CheckSave(context.Background(), "srv-1", model.App{Name: "demo"}, command.AppPayload{Config: []byte(cfg)}, false)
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
		command.AppPayload{Config: ingressWith("blog.example.com", "")}, false)
	if !errors.Is(err, model.ErrDomainNotCovered) {
		t.Fatalf("err = %v, want not covered", err)
	}
}
