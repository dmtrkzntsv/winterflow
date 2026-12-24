package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

func TestControls(t *testing.T) {
	api := cftest.New(t)
	seed(api)
	ctl := httptest.NewServer(controls(api))
	defer ctl.Close()
	client, err := cloudflare.New(api.URL())
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, status int) (s state) {
		t.Helper()
		req, err := http.NewRequest(method, ctl.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("%s %s = %d, want %d", method, path, resp.StatusCode, status)
		}
		if status == http.StatusOK {
			if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}

	s := call("GET", "/state", 200)
	if len(s.Records["example.com"]) != 2 || len(s.Records["example.org"]) != 0 || len(s.Tunnels) != 0 {
		t.Fatalf("seeded state = %+v", s)
	}
	s = call("POST", "/record?zone=example.org&type=A&name=shop.example.org&content=203.0.113.9", 200)
	if len(s.Records["example.org"]) != 1 {
		t.Errorf("records after /record = %+v", s.Records)
	}
	call("POST", "/record?zone=example.net&type=A&name=a.example.net&content=203.0.113.9", 400)
	call("POST", "/permit?permission=nonsense&ok=false", 400)
	call("POST", "/fail?match=GET&n=1&status=200", 400)

	zones := func(token string) error { _, err := client.Zones(context.Background(), token); return err }
	call("POST", "/permit?permission=Zone+Read&ok=false", 200)
	if err := zones(s.Token); !errors.Is(err, cloudflare.ErrForbidden) {
		t.Errorf("zones without Zone Read = %v", err)
	}
	call("POST", "/permit?permission=Zone+Read&ok=true", 200)
	call("POST", "/fail?match=GET+/zones&n=1&status=500", 200)
	if err := zones(s.Token); err == nil {
		t.Error("zones went through an injected failure")
	}
	call("POST", "/revoke", 200)
	if err := zones(s.Token); !errors.Is(err, cloudflare.ErrUnauthorized) {
		t.Errorf("zones with a revoked token = %v", err)
	}
	if err := zones(call("POST", "/reissue", 200).Token); err != nil {
		t.Errorf("zones with the new token = %v", err)
	}
}
