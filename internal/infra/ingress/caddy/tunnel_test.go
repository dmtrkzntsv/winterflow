package caddy

import (
	"context"
	"slices"
	"strings"
	"testing"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/ingress/domains"
)

func tunnelHost(host string) model.IngressDomain {
	return model.IngressDomain{Domain: host, UpstreamPort: 9000, Via: model.ViaCloudflare}
}

func TestBuildLeavesOutTunnelHostnames(t *testing.T) {
	apps := []AppIngress{{AppID: "app-a", Ingress: model.Ingress{Domains: []model.IngressDomain{
		{Domain: "blog.example.com", UpstreamPort: 8088},
		// No host port yet: a tunnel hostname is not the ingress's to warn
		// about, nor one outside every registration.
		{Domain: "tunnel.example.com", Expose: "web:8080", Via: model.ViaCloudflare},
		tunnelHost("tunnel.example.org"),
	}}}}
	b, err := build(apps, []domains.Registration{reg("*.example.com", model.DomainTLSAuto)}, opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Warnings) != 0 {
		t.Errorf("warnings = %v", b.Warnings)
	}
	if !slices.Equal(b.ACMEHosts, []string{"blog.example.com"}) {
		t.Errorf("ACMEHosts = %v", b.ACMEHosts)
	}
	if cfg := string(b.JSON); !strings.Contains(cfg, "blog.example.com") || strings.Contains(cfg, "tunnel.example") {
		t.Errorf("config = %s", cfg)
	}
}

func TestBuildTunnelHostnameStillDuplicates(t *testing.T) {
	// The tunnel app sorts first: it must not win the name from the other.
	apps := []AppIngress{
		{AppID: "app-a", Ingress: model.Ingress{Domains: []model.IngressDomain{tunnelHost("blog.example.com")}}},
		{AppID: "app-b", Ingress: model.Ingress{Domains: []model.IngressDomain{{Domain: "blog.example.com", UpstreamPort: 8088}}}},
	}
	b, err := build(apps, []domains.Registration{reg("*.example.com", model.DomainTLSAuto)}, opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Warnings) != 0 || !slices.Equal(b.ACMEHosts, []string{"blog.example.com"}) ||
		!strings.Contains(string(b.JSON), "127.0.0.1:8088") || strings.Contains(string(b.JSON), "127.0.0.1:9000") {
		t.Errorf("warnings %v, ACMEHosts %v, config %s", b.Warnings, b.ACMEHosts, b.JSON)
	}
}

func TestBuildRefusesUnknownVia(t *testing.T) {
	apps := []AppIngress{{AppID: "app-a", Ingress: model.Ingress{Domains: []model.IngressDomain{
		{Domain: "blog.example.com", UpstreamPort: 8088, Via: "other"},
	}}}}
	b, err := build(apps, []domains.Registration{reg("*.example.com", model.DomainTLSAuto)}, opts())
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Warnings) != 1 || strings.Contains(string(b.JSON), "127.0.0.1:8088") {
		t.Errorf("warnings %v, config %s", b.Warnings, b.JSON)
	}
}

func TestSeedRegistrationsSkipsTunnel(t *testing.T) {
	got := seedRegistrations([]AppIngress{
		{AppID: "app-a", Ingress: model.Ingress{
			Domains: []model.IngressDomain{tunnelHost("blog.example.com"), tunnelHost("only.example.com")},
			// Refused by Validate, which seeding does not run.
			Redirects: []model.IngressRedirect{{Domain: "only.example.com", To: "https://example.org", Code: 301}},
		}},
		// Another app's ingress hostname is seeded, with its own mode.
		{AppID: "app-b", Ingress: model.Ingress{Domains: []model.IngressDomain{{Domain: "blog.example.com", UpstreamPort: 1, SSL: true}}}},
	})
	want := []model.RegisteredDomain{{Name: "blog.example.com", TLS: model.DomainTLSAuto}}
	if !slices.Equal(got, want) {
		t.Errorf("seeded = %+v, want %+v", got, want)
	}
}

func TestDeleteDomainIgnoresTunnelUsers(t *testing.T) {
	m, dataDir := startedManager(t)
	writeApp(t, dataDir, "app-1", `{"name":"Blog","ingress":{"domains":[{"domain":"blog.example.com","upstream_port":1,"via":"cloudflare"}]}}`)
	registerDomain(t, dataDir, "*.example.com", model.DomainTLSOff)
	ctx := context.Background()
	doms, err := m.ListDomains(ctx)
	if err != nil || len(doms) != 1 || len(doms[0].Apps) != 0 {
		t.Fatalf("domains = %+v, %v; want no users", doms, err)
	}
	if err := m.DeleteDomain(ctx, "*.example.com"); err != nil {
		t.Fatalf("delete = %v", err)
	}
}
