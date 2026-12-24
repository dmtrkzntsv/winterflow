package cftest_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/cloudflare/cftest"
)

type reply struct {
	status  int
	code    int
	result  json.RawMessage
	success bool
	header  http.Header
}

func call(t *testing.T, base, token, method, path, body string) (reply, error) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	var env struct {
		Success bool `json:"success"`
		Errors  []struct {
			Code int `json:"code"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, raw)
	}
	r := reply{status: resp.StatusCode, result: env.Result, success: env.Success, header: resp.Header}
	if len(env.Errors) > 0 {
		r.code = env.Errors[0].Code
	}
	return r, nil
}

func must(t *testing.T, s *cftest.Server, method, path, body string) reply {
	t.Helper()
	r, err := call(t, s.URL(), s.Token, method, path, body)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRefusals(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	records := "/zones/" + zone + "/dns_records"
	s.AddRecord("example.com", model.DNSRecord{Type: "A", Name: "a.example.com", Content: "203.0.113.7"})
	s.AddRecord(zone, model.DNSRecord{Type: "CNAME", Name: "c.example.com", Content: "x.example.org"})

	tunnels := "/accounts/" + s.AccountID + "/cfd_tunnel"
	made := must(t, s, "POST", tunnels, `{"name":"one","config_src":"cloudflare"}`)
	var tun struct{ ID string }
	if err := json.Unmarshal(made.result, &tun); err != nil || tun.ID == "" {
		t.Fatalf("tunnel = %s, %v", made.result, err)
	}
	config := tunnels + "/" + tun.ID + "/configurations"

	for _, tt := range []struct {
		name, method, path, body string
		status, code             int
	}{
		{"cname beside a", "POST", records, `{"type":"CNAME","name":"a.example.com","content":"y.example.org"}`, 400, 81053},
		{"a beside cname", "POST", records, `{"type":"A","name":"c.example.com","content":"203.0.113.7"}`, 400, 81053},
		{"identical", "POST", records, `{"type":"A","name":"a.example.com","content":"203.0.113.7"}`, 400, 81058},
		{"outside the zone", "POST", records, `{"type":"A","name":"a.example.org","content":"203.0.113.7"}`, 400, 0},
		{"long comment", "POST", records, `{"type":"A","name":"d.example.com","content":"203.0.113.7","comment":"` + strings.Repeat("x", 101) + `"}`, 400, 0},
		{"no catch-all", "PUT", config, `{"config":{"ingress":[{"hostname":"a.example.com","service":"http://127.0.0.1:1"}]}}`, 400, 0},
		{"empty ingress", "PUT", config, `{"config":{"ingress":[]}}`, 400, 0},
		{"catch-all first", "PUT", config, `{"config":{"ingress":[{"service":"http_status:404"},{"service":"http_status:404"}]}}`, 400, 0},
		{"same tunnel name", "POST", tunnels, `{"name":"one","config_src":"cloudflare"}`, 409, 0},
		{"unknown account", "GET", "/accounts/nope/cfd_tunnel", "", 403, 0},
		{"unknown zone", "DELETE", "/zones/nope/dns_records/x", "", 403, 0},
		{"missing record", "DELETE", records + "/nope", "", 404, 81044},
		{"big page", "GET", "/zones?per_page=51", "", 400, 0},
	} {
		r := must(t, s, tt.method, tt.path, tt.body)
		if r.success || r.status != tt.status || (tt.code != 0 && r.code != tt.code) {
			t.Errorf("%s: %d code %d, want %d code %d", tt.name, r.status, r.code, tt.status, tt.code)
		}
	}
	if got := len(s.Records(zone)); got != 2 {
		t.Fatalf("records = %d", got)
	}
}

func TestBatchIsAtomic(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	a := s.AddRecord(zone, model.DNSRecord{Type: "A", Name: "a.example.com", Content: "203.0.113.7"})
	batch := "/zones/" + zone + "/dns_records/batch"
	bad := fmt.Sprintf(`{"deletes":[{"id":%q}],"posts":[{"type":"A","name":"a.example.org","content":"203.0.113.7"}]}`, a.ID)
	if r := must(t, s, "POST", batch, bad); r.success {
		t.Fatal("bad batch accepted")
	}
	if got := s.Records(zone); len(got) != 1 || got[0] != a {
		t.Fatalf("records = %+v", got)
	}
	good := fmt.Sprintf(`{"deletes":[{"id":%q}],"posts":[{"type":"CNAME","name":"a.example.com","content":"y.example.org"}]}`, a.ID)
	if r := must(t, s, "POST", batch, good); !r.success {
		t.Fatalf("batch = %d %d", r.status, r.code)
	}
	if got := s.Records(zone); len(got) != 1 || got[0].Type != "CNAME" {
		t.Fatalf("records = %+v", got)
	}
}

func TestEditAndRemove(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	a := s.AddRecord(zone, model.DNSRecord{Type: "A", Name: "a.example.com", Content: "203.0.113.7"})
	s.EditRecord(zone, a.ID, func(r *model.DNSRecord) { r.Proxied = true })
	got := s.Records(zone)
	if !got[0].Proxied || got[0].ModifiedOn == a.ModifiedOn || a.Same(got[0]) {
		t.Fatalf("edited = %+v", got[0])
	}
	got[0].Content = "changed by the caller"
	if s.Records(zone)[0].Content != a.Content {
		t.Fatal("Records did not copy")
	}
	s.RemoveRecord(zone, a.ID)
	if len(s.Records(zone)) != 0 {
		t.Fatal("not removed")
	}
	s.RemoveZone("example.com")
	if r := must(t, s, "GET", "/zones", ""); string(r.result) != "[]" {
		t.Fatalf("zones = %s", r.result)
	}
}

func TestTokenAndPermissions(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	paths := map[string]string{
		cftest.PermZoneRead:   "/zones",
		cftest.PermTunnelEdit: "/accounts/" + s.AccountID + "/cfd_tunnel",
		cftest.PermDNSEdit:    "/zones/" + zone + "/dns_records",
	}
	for denied := range paths {
		s.Permit(denied, false)
		for perm, path := range paths {
			want := 200
			if perm == denied {
				want = 403
			}
			if r := must(t, s, "GET", path, ""); r.status != want {
				t.Errorf("without %q, %s = %d", denied, path, r.status)
			}
		}
		s.Permit(denied, true)
	}
	if r, _ := call(t, s.URL(), "wrong", "GET", "/zones", ""); r.status != 401 {
		t.Errorf("wrong token = %d", r.status)
	}
	s.Revoke()
	if r := must(t, s, "GET", "/zones", ""); r.status != 401 {
		t.Errorf("revoked = %d", r.status)
	}
}

func TestSecondAccount(t *testing.T) {
	s := cftest.New(t)
	other := s.AddAccount("Second")
	s.AddZone("example.com")
	s.AddZoneIn(other, "example.org")
	r := must(t, s, "GET", "/zones?per_page=50&page=1", "")
	var zones []struct {
		Name    string
		Account struct{ ID, Name string }
	}
	if err := json.Unmarshal(r.result, &zones); err != nil {
		t.Fatal(err)
	}
	if len(zones) != 2 || zones[1].Account.ID != other || zones[1].Account.Name != "Second" || zones[0].Account.ID != s.AccountID {
		t.Fatalf("zones = %+v", zones)
	}
}

func TestInjectedFailures(t *testing.T) {
	s := cftest.New(t)
	tunnels := "/accounts/" + s.AccountID + "/cfd_tunnel"
	body := `{"name":"one","config_src":"cloudflare"}`

	s.Fail("POST /accounts/", 1, 500)
	if r := must(t, s, "POST", tunnels, body); r.status != 500 || r.success {
		t.Fatalf("fail = %d", r.status)
	}
	if len(s.Tunnels()) != 0 {
		t.Fatal("a failed request did its work")
	}
	s.RateLimit(1, 7e9)
	if r := must(t, s, "POST", tunnels, body); r.status != 429 || r.header.Get("Retry-After") != "7" {
		t.Fatalf("limit = %d %q", r.status, r.header.Get("Retry-After"))
	}
	s.DropAnswer("POST ", 1)
	if _, err := call(t, s.URL(), s.Token, "POST", tunnels, body); err == nil {
		t.Fatal("answer arrived")
	}
	if got := s.Tunnels(); len(got) != 1 || got[0].Name != "one" || got[0].AccountID != s.AccountID {
		t.Fatalf("tunnels = %+v", got)
	}
	// A GET is dropped once too, not replayed by the transport.
	s.DropAnswer("GET /zones", 1)
	must(t, s, "GET", tunnels, "")
	if _, err := call(t, s.URL(), s.Token, "GET", "/zones", ""); err == nil {
		t.Fatal("GET answer arrived")
	}
	must(t, s, "GET", "/zones", "")
}

// A hook may change the state the request is about to see.
func TestOnRequestRunsBeforeTheWork(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	var once sync.Once
	s.OnRequest(func(method, path string) {
		once.Do(func() {
			if method != "GET" || path != "/zones/"+zone+"/dns_records" {
				t.Errorf("hook = %s %s", method, path)
			}
			s.AddRecord(zone, model.DNSRecord{Type: "A", Name: "a.example.com", Content: "203.0.113.7"})
		})
	})
	r := must(t, s, "GET", "/zones/"+zone+"/dns_records?name.exact=a.example.com", "")
	if !strings.Contains(string(r.result), "203.0.113.7") {
		t.Fatalf("result = %s", r.result)
	}
}

func TestConcurrent(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"type":"A","name":"h%d.example.com","content":"203.0.113.7"}`, i)
			if _, err := call(t, s.URL(), s.Token, "POST", "/zones/"+zone+"/dns_records", body); err != nil {
				t.Error(err)
			}
			s.Records(zone)
			s.Tunnels()
		}()
	}
	wg.Wait()
	if got := len(s.Records(zone)); got != 20 {
		t.Fatalf("records = %d", got)
	}
}

type recorder struct {
	mu       sync.Mutex
	errors   []string
	cleanups []func()
}

func (r *recorder) Helper() {}
func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}
func (r *recorder) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }

func TestUnknownRouteFailsTheTest(t *testing.T) {
	rec := &recorder{}
	s := cftest.New(rec)
	r := must(t, s, "GET", "/nothing/here", "")
	for _, f := range rec.cleanups {
		f()
	}
	if r.status != 404 || len(rec.errors) != 1 || !strings.Contains(rec.errors[0], "/nothing/here") {
		t.Fatalf("status %d, errors %q", r.status, rec.errors)
	}
	if _, err := call(t, s.URL(), s.Token, "GET", "/zones", ""); err == nil {
		t.Fatal("still serving after cleanup")
	}
}

func TestServe(t *testing.T) {
	s, err := cftest.Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AddZone("example.com")
	if r := must(t, s, "GET", "/zones", ""); !r.success {
		t.Fatalf("zones = %d", r.status)
	}
	if _, err := cftest.Serve("0.0.0.0:0"); err == nil {
		t.Fatal("served on every interface")
	}
}

func TestReissueToken(t *testing.T) {
	s := cftest.New(t)
	old := s.Token
	s.Revoke()
	fresh := s.ReissueToken()
	if fresh == old || fresh != s.Token {
		t.Fatalf("token = %q, was %q", fresh, old)
	}
	if r := must(t, s, "GET", "/zones", ""); r.status != 200 {
		t.Errorf("new token = %d", r.status)
	}
	if r, _ := call(t, s.URL(), old, "GET", "/zones", ""); r.status != 401 {
		t.Errorf("old token = %d", r.status)
	}
}

func TestSmallPageRefused(t *testing.T) {
	s := cftest.New(t)
	zone := s.AddZone("example.com")
	for _, path := range []string{"/zones", "/zones/" + zone + "/dns_records", "/accounts/" + s.AccountID + "/cfd_tunnel"} {
		if r := must(t, s, "GET", path+"?per_page=4", ""); r.status != 400 {
			t.Errorf("%s per_page=4: %d", path, r.status)
		}
		if r := must(t, s, "GET", path+"?per_page=5", ""); r.status != 200 {
			t.Errorf("%s per_page=5: %d", path, r.status)
		}
	}
}

func TestConnectedTunnelNeedsCascade(t *testing.T) {
	s := cftest.New(t)
	tunnels := "/accounts/" + s.AccountID + "/cfd_tunnel"
	var tun struct{ ID string }
	if err := json.Unmarshal(must(t, s, "POST", tunnels, `{"name":"one","config_src":"cloudflare"}`).result, &tun); err != nil {
		t.Fatal(err)
	}
	s.Connect(tun.ID)
	if r := must(t, s, "DELETE", tunnels+"/"+tun.ID, ""); r.success || r.status != 400 || len(s.Tunnels()) != 1 {
		t.Fatalf("without cascade: %d", r.status)
	}
	if r := must(t, s, "DELETE", tunnels+"/"+tun.ID+"?cascade=true", ""); !r.success || len(s.Tunnels()) != 0 {
		t.Fatalf("with cascade: %d", r.status)
	}
}
