package model

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestIngressVia(t *testing.T) {
	const noRedirect = "redirects are not available on a Cloudflare tunnel hostname"
	tunnel := IngressDomain{Domain: "blog.example.com", Expose: "web:8080", Via: ViaCloudflare}
	cases := map[string]struct {
		ing  Ingress
		want string // "" = accepted
	}{
		"expose":        {ing: Ingress{Domains: []IngressDomain{tunnel}}},
		"upstream port": {ing: Ingress{Domains: []IngressDomain{{Domain: "blog.example.com", UpstreamPort: 8080, Via: ViaCloudflare}}}},
		"unknown value": {
			ing:  Ingress{Domains: []IngressDomain{{Domain: "blog.example.com", UpstreamPort: 8080, Via: "tailscale"}}},
			want: `domain "blog.example.com": via "tailscale" is not "cloudflare" or empty`,
		},
		"domain redirect": {
			ing: Ingress{
				Domains:   []IngressDomain{tunnel},
				Redirects: []IngressRedirect{{Domain: "blog.example.com", To: "https://example.org", Code: 301}},
			},
			want: noRedirect,
		},
		"path rule": {
			ing: Ingress{
				Domains:   []IngressDomain{tunnel},
				Redirects: []IngressRedirect{{Domain: "blog.example.com", Path: "/old", To: "https://example.org", Code: 301}},
			},
			want: noRedirect,
		},
		"redirect beside a tunnel hostname": {ing: Ingress{
			Domains:   []IngressDomain{tunnel},
			Redirects: []IngressRedirect{{Domain: "old.example.com", To: "https://blog.example.com", Code: 301}},
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := tc.ing.Validate()
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.want {
				t.Errorf("Validate() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Stored configs, the app_domains chips and the instance request hash must
// not change for hostnames without via.
func TestViaOmittedWhenEmpty(t *testing.T) {
	for want, v := range map[string]any{
		`{"domain":"a.example.com","upstream_port":80,"ssl":false}`: IngressDomain{Domain: "a.example.com", UpstreamPort: 80},
		`{"host":"a.example.com","expose":"app:80"}`:                InstanceHost{Host: "a.example.com", Expose: "app:80"},
		`{"domain":"a.example.com","ssl":true,"kind":"route"}`:      AppDomainInfo{Domain: "a.example.com", SSL: true, Kind: "route"},
		`{"host":"a.example.com","expose":"app:80","via":"cloudflare"}`: InstanceHost{
			Host: "a.example.com", Expose: "app:80", Via: ViaCloudflare,
		},
	} {
		got, err := json.Marshal(v)
		if err != nil || string(got) != want {
			t.Errorf("Marshal(%#v) = %s, %v; want %s", v, got, err, want)
		}
	}
}

func TestProxyAndTunnelDomainNames(t *testing.T) {
	ing := Ingress{
		Domains: []IngressDomain{
			{Domain: "a.example.com", UpstreamPort: 1, Via: ViaCloudflare},
			{Domain: "b.example.com", UpstreamPort: 2},
			{Domain: "C.example.com", UpstreamPort: 3, Via: ViaCloudflare},
		},
		Redirects: []IngressRedirect{
			{Domain: "old.example.com", To: "https://b.example.com", Code: 301},
			{Domain: "b.example.com", Path: "/x", To: "https://example.org", Code: 301},
		},
	}
	if got, want := ing.ProxyDomainNames(), []string{"b.example.com", "old.example.com"}; !slices.Equal(got, want) {
		t.Errorf("ProxyDomainNames() = %v, want %v", got, want)
	}
	if got, want := ing.TunnelDomainNames(), []string{"a.example.com", "c.example.com"}; !slices.Equal(got, want) {
		t.Errorf("TunnelDomainNames() = %v, want %v", got, want)
	}
	if got := ing.DomainNames(); len(got) != 4 {
		t.Errorf("DomainNames() = %v, want every hostname", got)
	}
}

func TestZoneFor(t *testing.T) {
	zones := []CloudflareZone{
		{ID: "1", Name: "example.com", Status: "active"},
		{ID: "2", Name: "dev.example.com", Status: "active"},
		{ID: "3", Name: "example.org", Status: "active"},
		{ID: "4", Name: "example.net", Status: "pending"},
	}
	const tail = "; Cloudflare's certificate covers only one level. Choose a name directly below the domain."
	const add = ". Choose a name on one of the connected domains, or add its domain to the Cloudflare account and refresh the list in Settings, Cloudflare."
	for host, want := range map[string]struct{ id, reason string }{
		"example.com":         {id: "1"},
		"blog.example.com":    {id: "1"},
		"Blog.Example.COM":    {id: "1"},
		"dev.example.com":     {id: "2"},
		"a.dev.example.com":   {id: "2"},
		"a.b.example.org":     {reason: "a.b.example.org is two levels below example.org" + tail},
		"a.b.c.example.org":   {reason: "a.b.c.example.org is 3 levels below example.org" + tail},
		"a.b.dev.example.com": {reason: "a.b.dev.example.com is two levels below dev.example.com" + tail},
		"notexample.com":      {reason: "notexample.com is not on a connected domain" + add},
		"blog.example.net":    {reason: "blog.example.net is not on a connected domain" + add},
		"com":                 {reason: "com is not on a connected domain" + add},
	} {
		z, reason := ZoneFor(zones, host)
		if z.ID != want.id || reason != want.reason {
			t.Errorf("ZoneFor(%q) = %q, %q; want %q, %q", host, z.ID, reason, want.id, want.reason)
		}
	}
}

func TestDNSRecordSame(t *testing.T) {
	base := DNSRecord{ID: "r1", Type: "A", Name: "blog.example.com", Content: "203.0.113.7", Comment: "x", ModifiedOn: "2026-01-01T00:00:00Z"}
	for name, tc := range map[string]struct {
		change func(*DNSRecord)
		same   bool
	}{
		"nothing":     {func(*DNSRecord) {}, true},
		"name":        {func(r *DNSRecord) { r.Name = "other.example.com" }, true},
		"comment":     {func(r *DNSRecord) { r.Comment = "y" }, true},
		"id":          {func(r *DNSRecord) { r.ID = "r2" }, false},
		"type":        {func(r *DNSRecord) { r.Type = "CNAME" }, false},
		"content":     {func(r *DNSRecord) { r.Content = "203.0.113.8" }, false},
		"proxied":     {func(r *DNSRecord) { r.Proxied = true }, false},
		"modified_on": {func(r *DNSRecord) { r.ModifiedOn = "2026-01-02T00:00:00Z" }, false},
	} {
		other := base
		tc.change(&other)
		if got := base.Same(other); got != tc.same {
			t.Errorf("%s changed: Same = %v, want %v", name, got, tc.same)
		}
	}
	raw, err := json.Marshal(base)
	want := `{"id":"r1","type":"A","name":"blog.example.com","content":"203.0.113.7","comment":"x","proxied":false,"modified_on":"2026-01-01T00:00:00Z"}`
	if err != nil || string(raw) != want {
		t.Errorf("Marshal = %s, %v; want %s", raw, err, want)
	}
}
