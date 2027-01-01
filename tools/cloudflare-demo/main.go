// Command cloudflare-demo serves the in-memory Cloudflare API of
// internal/infra/cloudflare/cftest, for trying the publishing pages without a
// Cloudflare account. It listens on loopback only and forgets everything when
// it stops.
//
//	go run ./tools/cloudflare-demo
//
// then start Winterflow with the CLOUDFLARE_API_URL it prints and connect
// with the token it prints. No cloudflared can connect to it, so an address
// stays at Connecting. The CLOUDFLARE_OAUTH_* lines offer "Connect with
// Cloudflare" too, with a consent page of the demo's.
//
// A second loopback port changes the account as its owner or Cloudflare
// would, with curl:
//
//	GET  /state                                      the token, tunnels and records
//	POST /permit?permission=DNS+Edit&ok=false        take a permission away (ok=true: give it back)
//	POST /revoke                                     refuse the token from now on
//	POST /expire                                     end the access tokens, not the grants
//	POST /end                                        take away what was allowed at the consent page
//	POST /reissue                                    accept a new token, which it answers
//	POST /record?zone=example.com&type=A&name=shop.example.com&content=203.0.113.9
//	POST /fail?match=POST+/zones&status=500&n=3      fail the next n requests like that
//	POST /heal                                       end the failures
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/cloudflare"
	"winterflow/internal/infra/cloudflare/cftest"
)

// zones are the demo account's domains.
var zones = []string{"example.com", "example.org"}

func main() {
	addr := flag.String("addr", "127.0.0.1:9180", "loopback address of the fake Cloudflare API")
	control := flag.String("control", "127.0.0.1:9181", "loopback address of the control port")
	flag.Parse()
	if err := run(*addr, *control); err != nil {
		log.Fatal(err)
	}
}

func run(addr, control string) error {
	host, _, err := net.SplitHostPort(control)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("%s is not a loopback address", control)
	}
	api, err := cftest.Serve(addr)
	if err != nil {
		return err
	}
	defer api.Close()
	seed(api)
	fmt.Printf("CLOUDFLARE_API_URL=%s\nCLOUDFLARE_OAUTH_URL=%s\nCLOUDFLARE_OAUTH_CLIENT_ID=%s\nCLOUDFLARE_OAUTH_CLIENT_SECRET=%s\ntoken: %s\ncontrol: http://%s/state\n",
		api.URL(), api.OAuthURL(), cftest.OAuthClientID, cftest.OAuthClientSecret, api.Token, control)

	srv := &http.Server{Addr: control, Handler: controls(api), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-failed:
		return err
	case <-stop:
		return srv.Close()
	}
}

// seed gives the account two domains with two records of somebody else's:
// mail, which must never change, and blog, in the way of a published app.
func seed(api *cftest.Server) {
	for _, z := range zones {
		api.AddZone(z)
	}
	api.AddRecord("example.com", model.DNSRecord{Type: "A", Name: "mail.example.com", Content: "203.0.113.25"})
	api.AddRecord("example.com", model.DNSRecord{Type: "A", Name: "blog.example.com", Content: "203.0.113.7"})
}

type tunnelState struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Config []cloudflare.Rule `json:"config"`
}

type state struct {
	Token   string                       `json:"token"`
	Tunnels []tunnelState                `json:"tunnels"`
	Records map[string][]model.DNSRecord `json:"records"`
}

func stateOf(api *cftest.Server) state {
	s := state{Token: api.Token, Tunnels: []tunnelState{}, Records: map[string][]model.DNSRecord{}}
	for _, t := range api.Tunnels() {
		s.Tunnels = append(s.Tunnels, tunnelState{ID: t.ID, Name: t.Name, Config: api.Config(t.ID)})
	}
	for _, z := range zones {
		s.Records[z] = append([]model.DNSRecord{}, api.Records(z)...)
	}
	return s
}

// controls is the control port. Every call answers the state after it.
func controls(api *cftest.Server) http.Handler {
	mux := http.NewServeMux()
	on := func(pattern string, do func(r *http.Request) error) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if err := do(r); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(stateOf(api))
		})
	}
	on("GET /state", func(*http.Request) error { return nil })
	on("POST /permit", func(r *http.Request) error {
		perm, ok := r.FormValue("permission"), r.FormValue("ok")
		if !slices.Contains([]string{cftest.PermZoneRead, cftest.PermTunnelEdit, cftest.PermDNSEdit}, perm) || ok != "true" && ok != "false" {
			return fmt.Errorf("permission is %q, %q or %q, ok is true or false", cftest.PermZoneRead, cftest.PermTunnelEdit, cftest.PermDNSEdit)
		}
		api.Permit(perm, ok == "true")
		return nil
	})
	on("POST /revoke", func(*http.Request) error { api.Revoke(); return nil })
	on("POST /expire", func(*http.Request) error { api.ExpireAccess(); return nil })
	on("POST /end", func(*http.Request) error { api.EndGrants(); return nil })
	on("POST /reissue", func(*http.Request) error { api.ReissueToken(); return nil })
	on("POST /record", func(r *http.Request) error {
		zone := r.FormValue("zone")
		rec := model.DNSRecord{Type: r.FormValue("type"), Name: r.FormValue("name"), Content: r.FormValue("content")}
		if !slices.Contains(zones, zone) || rec.Type == "" || rec.Name == "" || rec.Content == "" {
			return fmt.Errorf("zone (one of %v), type, name and content are required", zones)
		}
		api.AddRecord(zone, rec)
		return nil
	})
	on("POST /fail", func(r *http.Request) error {
		n, nerr := strconv.Atoi(r.FormValue("n"))
		status, serr := strconv.Atoi(r.FormValue("status"))
		if r.FormValue("match") == "" || nerr != nil || serr != nil || status < 400 || status > 599 {
			return fmt.Errorf("match, n and a status from 400 to 599 are required")
		}
		api.Fail(r.FormValue("match"), n, status)
		return nil
	})
	on("POST /heal", func(*http.Request) error { api.Heal(); return nil })
	return mux
}
