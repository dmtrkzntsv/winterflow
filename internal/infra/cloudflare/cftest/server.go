// Package cftest is an in-memory Cloudflare API, with its authorization
// server, for tests and the demo: the calls internal/infra/cloudflare makes, the refusals the real API is
// documented to make, and injectable failures. It is safe for concurrent use.
package cftest

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"winterflow/internal/domain/model"
	"winterflow/internal/infra/cloudflare"
)

// The permissions a token can lack (Permit), named as on Cloudflare's token
// page.
const (
	PermZoneRead   = "Zone Read"
	PermTunnelEdit = "Cloudflare Tunnel Edit"
	PermDNSEdit    = "DNS Edit"
)

const (
	prefix     = "/client/v4"
	maxComment = 100
	minPerPage = 5
)

// TB is what New needs of a *testing.T.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
	Cleanup(func())
}

// Tunnel is a tunnel that is not deleted.
type Tunnel struct {
	ID, AccountID, Name string
}

type account struct{ id, name string }

type zone struct {
	id, name, account string
	records           []model.DNSRecord
}

type tunnel struct {
	Tunnel
	deleted   bool
	connected bool
	// rules is nil until the tunnel is configured.
	rules []cloudflare.Rule
}

// injection fails or drops the next n requests whose "METHOD /path?query"
// contains match; status 0 drops the answer.
type injection struct {
	match           string
	n, status, code int
}

// Server is the fake. AccountID is fixed once it is made; Token changes only
// through ReissueToken.
type Server struct {
	// Token is the API token every request must carry.
	Token string
	// AccountID is the account AddZone uses.
	AccountID string

	url    string
	server *http.Server
	fail   func(format string, args ...any)
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	// revoked is what every request answers once the token is revoked.
	revoked    *answer
	denied     map[string]bool
	seq        int
	accounts   []account
	zones      []*zone
	tunnels    []*tunnel
	injections []*injection
	limited    int
	retryAfter time.Duration
	onRequest  func(method, path string)
	// noConfig: see UnconfiguredNotFound.
	noConfig bool
	oauth    oauth
}

// New serves a fake with one account on a loopback port until the test ends.
// A request for a route it does not have fails the test.
func New(t TB) *Server {
	t.Helper()
	s, err := listen("127.0.0.1:0", t.Errorf)
	if err != nil {
		t.Errorf("cftest: %v", err)
		panic(err)
	}
	t.Cleanup(s.Close)
	return s
}

// Serve serves a fake on addr, a loopback host:port, until Close.
func Serve(addr string) (*Server, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("cftest: %w", err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, errors.New("cftest: serves on a loopback address only")
	}
	return listen(addr, log.Printf)
}

func listen(addr string, fail func(string, ...any)) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{Token: "cftest-token", fail: fail, denied: map[string]bool{}, url: "http://" + ln.Addr().String() + prefix,
		oauth: oauth{codes: map[string]oauthCode{}, life: time.Hour}}
	s.AccountID = s.AddAccount("Example Account")
	s.server = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(ln) }()
	return s, nil
}

// URL is the base URL for cloudflare.New.
func (s *Server) URL() string { return s.url }

// Close stops serving and waits for the requests under way.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.server.Close()
	s.wg.Wait()
}

// AddAccount adds another account the token sees and answers its id.
func (s *Server) AddAccount(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := account{id: s.newID(), name: name}
	s.accounts = append(s.accounts, a)
	return a.id
}

// AddZone adds an active zone to AccountID and answers its id.
func (s *Server) AddZone(name string) string { return s.AddZoneIn(s.AccountID, name) }

// AddZoneIn adds an active zone to the account and answers its id.
func (s *Server) AddZoneIn(accountID, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	z := &zone{id: s.newID(), name: name, account: accountID}
	s.zones = append(s.zones, z)
	return z.id
}

// RemoveZone takes the zone (name or id) away with its records.
func (s *Server) RemoveZone(zoneRef string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.zones = slices.DeleteFunc(s.zones, func(z *zone) bool { return z.id == zoneRef || z.name == zoneRef })
}

// AddRecord puts r into the zone (name or id) as it is, with a new id and
// modification time, and answers it.
func (s *Server) AddRecord(zoneRef string, r model.DNSRecord) model.DNSRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	z := s.zone(zoneRef)
	if z == nil {
		s.fail("cftest: AddRecord: no zone %q", zoneRef)
		return model.DNSRecord{}
	}
	r.ID, r.ModifiedOn = s.newID(), s.now()
	z.records = append(z.records, r)
	return r
}

// EditRecord changes a record as a user would; its modification time moves.
func (s *Server) EditRecord(zoneRef, id string, change func(*model.DNSRecord)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if z := s.zone(zoneRef); z != nil {
		if i := recordIndex(z.records, id); i >= 0 {
			change(&z.records[i])
			z.records[i].ModifiedOn = s.now()
			return
		}
	}
	s.fail("cftest: EditRecord: no record %q in zone %q", id, zoneRef)
}

// RemoveRecord deletes a record as a user would.
func (s *Server) RemoveRecord(zoneRef, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if z := s.zone(zoneRef); z != nil {
		z.records = slices.DeleteFunc(z.records, func(r model.DNSRecord) bool { return r.ID == id })
	}
}

// Records are the zone's records (name or id), in the order they were made.
func (s *Server) Records(zoneRef string) []model.DNSRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if z := s.zone(zoneRef); z != nil {
		return slices.Clone(z.records)
	}
	return nil
}

// Tunnels are the tunnels that are not deleted, in the order they were made.
func (s *Server) Tunnels() []Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Tunnel
	for _, t := range s.tunnels {
		if !t.deleted {
			out = append(out, t.Tunnel)
		}
	}
	return out
}

// Config is the tunnel's ingress as stored, the final rule included; nil
// when it was never configured.
func (s *Server) Config(tunnelID string) []cloudflare.Rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tunnels {
		if t.ID == tunnelID {
			return slices.Clone(t.rules)
		}
	}
	return nil
}

// Revoke makes the token unknown: every request answers 401 with code 1000.
func (s *Server) Revoke() { s.RevokeAs(http.StatusUnauthorized, 1000) }

// RevokeAs is Revoke with another status and error codes: how the real API
// answers a revoked token is not documented (403 9109, 400 6003 and 1000).
func (s *Server) RevokeAs(status int, codes ...int) {
	a := answer{status: status, message: "Invalid API Token"}
	if len(codes) > 0 {
		a.code, a.more = codes[0], codes[1:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked = &a
}

// Connect marks the tunnel as having a connector: it is then deleted only
// with cascade=true.
func (s *Server) Connect(tunnelID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.tunnels {
		if t.ID == tunnelID {
			t.connected = true
			return
		}
	}
	s.fail("cftest: Connect: no tunnel %q", tunnelID)
}

// ReissueToken replaces the token with a new, accepted one (after Revoke, to
// connect again) and answers it.
func (s *Server) ReissueToken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Token, s.revoked = "cftest-token-"+s.newID(), nil
	return s.Token
}

// Permit grants (the default) or takes away one of the Perm permissions.
func (s *Server) Permit(perm string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denied[perm] = !ok
}

// Fail answers status to the next n requests whose "METHOD /path?query"
// (the path without /client/v4) contains match, doing nothing.
func (s *Server) Fail(match string, n, status int) { s.FailAs(match, n, status, status) }

// FailAs is Fail with an error code of its own.
func (s *Server) FailAs(match string, n, status, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.injections = append(s.injections, &injection{match, n, status, code})
}

// Heal ends every injected failure.
func (s *Server) Heal() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.injections = nil
}

// UnconfiguredNotFound has the configuration of a tunnel that was never
// configured answer 404 with code 1055 instead of an empty one. That the real
// API does so is assumed: a public report shows this answer for a deleted
// tunnel.
func (s *Server) UnconfiguredNotFound() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noConfig = true
}

// DropAnswer does the work of the next n matching requests (as Fail matches),
// then closes the connection before the answer is complete.
func (s *Server) DropAnswer(match string, n int) { s.Fail(match, n, 0) }

// RateLimit answers 429 with retry-after to the next n requests.
func (s *Server) RateLimit(n int, after time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limited, s.retryAfter = n, after
}

// OnRequest calls f before each request is served, with the path without
// /client/v4. f may use the server.
func (s *Server) OnRequest(f func(method, path string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onRequest = f
}

func (s *Server) newID() string {
	s.seq++
	return fmt.Sprintf("%032x", s.seq)
}

// now is a clock that moves with every change, so no two share a time.
func (s *Server) now() string {
	s.seq++
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(s.seq) * time.Second).Format(time.RFC3339Nano)
}

func (s *Server) zone(ref string) *zone {
	for _, z := range s.zones {
		if z.id == ref || z.name == ref {
			return z
		}
	}
	return nil
}

func recordIndex(records []model.DNSRecord, id string) int {
	return slices.IndexFunc(records, func(r model.DNSRecord) bool { return r.ID == id })
}

// answer is what a request gets: a result, or a status with an error.
type answer struct {
	status  int
	code    int
	more    []int // further error codes
	message string
	result  any
	info    any
}

func ok(result any) answer { return answer{status: http.StatusOK, result: result} }

func refused(status, code int, message string) answer {
	return answer{status: status, code: code, message: message}
}

func (a answer) encode() []byte {
	type apiError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	errs := []apiError{}
	if a.status != http.StatusOK {
		errs = append(errs, apiError{a.code, a.message})
		for _, code := range a.more {
			errs = append(errs, apiError{code, a.message})
		}
	}
	raw, err := json.Marshal(struct {
		Success  bool       `json:"success"`
		Errors   []apiError `json:"errors"`
		Messages []string   `json:"messages"`
		Result   any        `json:"result"`
		Info     any        `json:"result_info,omitempty"`
	}{a.status == http.StatusOK, errs, []string{}, a.result, a.info})
	if err != nil {
		panic(err)
	}
	return raw
}

// call is a routed request.
type call struct {
	perm string
	// run is called with the server locked.
	run func(query url.Values, body []byte) answer
}

// ServeHTTP serves the fake API.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		panic(http.ErrAbortHandler)
	}
	s.wg.Add(1)
	hook := s.onRequest
	s.mu.Unlock()
	defer s.wg.Done()

	if strings.HasPrefix(r.URL.Path, "/oauth2/") {
		if hook != nil {
			hook(r.Method, r.URL.Path)
		}
		if !s.serveOAuth(w, r) {
			s.fail("cftest: unknown route %s %s", r.Method, r.URL.EscapedPath())
			http.NotFound(w, r)
		}
		return
	}
	path, under := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if hook != nil {
		hook(r.Method, path)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	c, found := s.route(r.Method, path)
	if !under || !found {
		s.fail("cftest: unknown route %s %s", r.Method, r.URL.EscapedPath())
		write(w, refused(http.StatusNotFound, 7003, "No route for that URI"))
		return
	}

	key := r.Method + " " + path
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	s.mu.Lock()
	var a answer
	drop := false
	byGrant := s.grantOf(r.Header.Get("Authorization")) != nil
	switch {
	case s.revoked != nil && !byGrant:
		a = *s.revoked
	case r.Header.Get("Authorization") != "Bearer "+s.Token && !byGrant:
		a = refused(http.StatusUnauthorized, 1000, "Invalid API Token")
	case s.limited > 0:
		s.limited--
		w.Header().Set("Retry-After", strconv.Itoa(int(s.retryAfter/time.Second)))
		a = refused(http.StatusTooManyRequests, 971, "Please wait and consider throttling your request speed")
	default:
		in := s.injected(key)
		switch {
		case in != nil && in.status != 0:
			a = refused(in.status, in.code, "injected failure")
		case s.denied[c.perm]:
			a, drop = refused(http.StatusForbidden, 10000, "Authentication error"), in != nil
		default:
			a, drop = c.run(r.URL.Query(), body), in != nil
		}
	}
	// Encoded under the lock: a result may share the server's state.
	raw := a.encode()
	s.mu.Unlock()

	if drop {
		// A started answer keeps the client's transport from replaying the
		// request.
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)+1))
		w.WriteHeader(a.status)
		_, _ = w.Write(raw[:1])
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = w.Write(raw)
}

func write(w http.ResponseWriter, a answer) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = w.Write(a.encode())
}

func (s *Server) injected(key string) *injection {
	for _, in := range s.injections {
		if in.n > 0 && strings.Contains(key, in.match) {
			in.n--
			return in
		}
	}
	return nil
}

func (s *Server) route(method, path string) (call, bool) {
	p := strings.Split(strings.TrimPrefix(path, "/"), "/")
	switch {
	case len(p) == 1 && p[0] == "zones" && method == http.MethodGet:
		return call{PermZoneRead, s.listZones}, true

	case len(p) >= 3 && p[0] == "accounts" && p[2] == "cfd_tunnel":
		acc := p[1]
		var run func(url.Values, []byte) answer
		switch {
		case len(p) == 3 && method == http.MethodGet:
			run = func(q url.Values, _ []byte) answer { return s.listTunnels(acc, q) }
		case len(p) == 3 && method == http.MethodPost:
			run = func(_ url.Values, b []byte) answer { return s.createTunnel(acc, b) }
		case len(p) == 4 && method == http.MethodDelete:
			run = func(q url.Values, _ []byte) answer { return s.deleteTunnel(acc, p[3], q.Get("cascade") == "true") }
		case len(p) == 5 && p[4] == "token" && method == http.MethodGet:
			run = func(url.Values, []byte) answer { return s.tunnelToken(acc, p[3]) }
		case len(p) == 5 && p[4] == "configurations" && method == http.MethodGet:
			run = func(url.Values, []byte) answer { return s.getConfig(acc, p[3]) }
		case len(p) == 5 && p[4] == "configurations" && method == http.MethodPut:
			run = func(_ url.Values, b []byte) answer { return s.putConfig(acc, p[3], b) }
		default:
			return call{}, false
		}
		return call{PermTunnelEdit, func(q url.Values, b []byte) answer {
			if !slices.ContainsFunc(s.accounts, func(a account) bool { return a.id == acc }) {
				return refused(http.StatusForbidden, 10000, "Authentication error")
			}
			return run(q, b)
		}}, true

	case len(p) >= 3 && p[0] == "zones" && p[2] == "dns_records":
		var run func(*zone, url.Values, []byte) answer
		switch {
		case len(p) == 3 && method == http.MethodGet:
			run = func(z *zone, q url.Values, _ []byte) answer { return listRecords(z, q) }
		case len(p) == 3 && method == http.MethodPost:
			run = func(z *zone, _ url.Values, b []byte) answer { return s.createRecord(z, b) }
		case len(p) == 4 && p[3] == "batch" && method == http.MethodPost:
			run = func(z *zone, _ url.Values, b []byte) answer { return s.batch(z, b) }
		case len(p) == 4 && method == http.MethodDelete:
			run = func(z *zone, _ url.Values, _ []byte) answer { return deleteRecord(z, p[3]) }
		default:
			return call{}, false
		}
		return call{PermDNSEdit, func(q url.Values, b []byte) answer {
			i := slices.IndexFunc(s.zones, func(z *zone) bool { return z.id == p[1] })
			if i < 0 {
				return refused(http.StatusForbidden, 10000, "Authentication error")
			}
			return run(s.zones[i], q, b)
		}}, true
	}
	return call{}, false
}

// paged cuts items to the page the query asks for.
func paged[T any](items []T, q url.Values, perPage, maxPerPage int) answer {
	page := 1
	for name, v := range map[string]*int{"page": &page, "per_page": &perPage} {
		if raw := q.Get(name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				return refused(http.StatusBadRequest, 1004, "invalid "+name)
			}
			*v = n
		}
	}
	if q.Has("per_page") && (perPage < minPerPage || perPage > maxPerPage) {
		return refused(http.StatusBadRequest, 1004, "per_page is out of range")
	}
	from := min((page-1)*perPage, len(items))
	out := append([]T{}, items[from:min(from+perPage, len(items))]...)
	a := ok(out)
	a.info = map[string]int{
		"page": page, "per_page": perPage, "count": len(out),
		"total_count": len(items), "total_pages": (len(items) + perPage - 1) / perPage,
	}
	return a
}

func (s *Server) listZones(q url.Values, _ []byte) answer {
	type ref struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	type item struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Status  string `json:"status"`
		Account ref    `json:"account"`
	}
	var items []item
	for _, z := range s.zones {
		acc := ref{ID: z.account}
		for _, a := range s.accounts {
			if a.id == z.account {
				acc.Name = a.name
			}
		}
		items = append(items, item{z.id, z.name, "active", acc})
	}
	return paged(items, q, 20, 50)
}

type tunnelView struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	DeletedAt *string `json:"deleted_at"`
}

// listTunnels filters by a part of the name, looser than the real API may,
// so that a client has to compare.
func (s *Server) listTunnels(acc string, q url.Values) answer {
	var items []tunnelView
	for _, t := range s.tunnels {
		if t.AccountID != acc || !strings.Contains(t.Name, q.Get("name")) || (t.deleted && q.Get("is_deleted") == "false") {
			continue
		}
		v := tunnelView{ID: t.ID, Name: t.Name}
		if t.deleted {
			at := "2026-01-01T00:00:00Z"
			v.DeletedAt = &at
		}
		items = append(items, v)
	}
	return paged(items, q, 20, 1000)
}

func (s *Server) createTunnel(acc string, body []byte) answer {
	var in struct {
		Name      string `json:"name"`
		ConfigSrc string `json:"config_src"`
	}
	if json.Unmarshal(body, &in) != nil || in.Name == "" || in.ConfigSrc != "cloudflare" {
		return refused(http.StatusBadRequest, 1001, "name and config_src are required")
	}
	for _, t := range s.tunnels {
		if !t.deleted && t.AccountID == acc && t.Name == in.Name {
			return refused(http.StatusConflict, 1013, "You already have a tunnel with this name")
		}
	}
	s.seq++
	t := &tunnel{Tunnel: Tunnel{ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", s.seq), AccountID: acc, Name: in.Name}}
	s.tunnels = append(s.tunnels, t)
	return ok(tunnelView{ID: t.ID, Name: t.Name})
}

func (s *Server) tunnel(acc, id string) *tunnel {
	for _, t := range s.tunnels {
		if !t.deleted && t.AccountID == acc && t.ID == id {
			return t
		}
	}
	return nil
}

func noTunnel() answer { return refused(http.StatusNotFound, 1003, "Tunnel not found") }

func (s *Server) deleteTunnel(acc, id string, cascade bool) answer {
	t := s.tunnel(acc, id)
	if t == nil {
		return noTunnel()
	}
	if t.connected && !cascade {
		return refused(http.StatusBadRequest, 1022, "Cannot delete the tunnel: it has active connections")
	}
	t.deleted = true
	return ok(tunnelView{ID: t.ID, Name: t.Name})
}

func (s *Server) tunnelToken(acc, id string) answer {
	if s.tunnel(acc, id) == nil {
		return noTunnel()
	}
	raw, err := json.Marshal(map[string]string{"a": acc, "t": id, "s": "cftest-secret"})
	if err != nil {
		panic(err)
	}
	return ok(base64.StdEncoding.EncodeToString(raw))
}

type ingress struct {
	Ingress []cloudflare.Rule `json:"ingress"`
}

type configView struct {
	TunnelID string   `json:"tunnel_id"`
	Config   *ingress `json:"config"`
}

func (s *Server) getConfig(acc, id string) answer {
	t := s.tunnel(acc, id)
	if t == nil {
		return noTunnel()
	}
	if t.rules == nil && s.noConfig {
		return refused(http.StatusNotFound, 1055, "Configuration for tunnel not found")
	}
	v := configView{TunnelID: id}
	if t.rules != nil {
		v.Config = &ingress{t.rules}
	}
	return ok(v)
}

func (s *Server) putConfig(acc, id string, body []byte) answer {
	t := s.tunnel(acc, id)
	if t == nil {
		return noTunnel()
	}
	var in struct {
		Config ingress `json:"config"`
	}
	if json.Unmarshal(body, &in) != nil {
		return refused(http.StatusBadRequest, 1056, "Bad Configuration")
	}
	rules := in.Config.Ingress
	for i, r := range rules {
		// Every rule but the last names a hostname; the last matches all.
		if r.Service == "" || (r.Hostname == "") != (i == len(rules)-1) {
			return refused(http.StatusBadRequest, 1056, "Bad Configuration: the last ingress rule must match all URLs")
		}
	}
	if len(rules) == 0 {
		return refused(http.StatusBadRequest, 1056, "Bad Configuration: no ingress rules")
	}
	t.rules = rules
	return ok(configView{TunnelID: id, Config: &ingress{rules}})
}

func listRecords(z *zone, q url.Values) answer {
	name, kind := q.Get("name.exact"), q.Get("type")
	var items []model.DNSRecord
	for _, r := range z.records {
		if (name == "" || strings.EqualFold(r.Name, name)) && (kind == "" || r.Type == kind) {
			items = append(items, r)
		}
	}
	return paged(items, q, 100, 5000000)
}

type recordInput struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Comment string `json:"comment"`
	Proxied bool   `json:"proxied"`
}

// insert adds in to records as the API would, or says why not.
func (s *Server) insert(z *zone, records []model.DNSRecord, in recordInput) ([]model.DNSRecord, model.DNSRecord, *answer) {
	no := func(code int, message string) ([]model.DNSRecord, model.DNSRecord, *answer) {
		a := refused(http.StatusBadRequest, code, message)
		return nil, model.DNSRecord{}, &a
	}
	name := strings.ToLower(in.Name)
	switch {
	case in.Type == "" || in.Content == "":
		return no(9005, "type and content are required")
	case name != strings.ToLower(z.name) && !strings.HasSuffix(name, "."+strings.ToLower(z.name)):
		return no(9000, "DNS name is invalid")
	case utf8.RuneCountInString(in.Comment) > maxComment:
		return no(9020, "DNS record comment is too long")
	}
	address := func(t string) bool { return t == "A" || t == "AAAA" || t == "CNAME" }
	for _, r := range records {
		if !strings.EqualFold(r.Name, in.Name) {
			continue
		}
		if r.Type == in.Type && r.Content == in.Content {
			return no(81058, "An identical record already exists.")
		}
		if address(r.Type) && address(in.Type) && (r.Type == "CNAME" || in.Type == "CNAME") {
			return no(81053, "An A, AAAA, or CNAME record with that host already exists.")
		}
	}
	made := model.DNSRecord{
		ID: s.newID(), Type: in.Type, Name: name, Content: in.Content,
		Comment: in.Comment, Proxied: in.Proxied, ModifiedOn: s.now(),
	}
	return append(records, made), made, nil
}

func (s *Server) createRecord(z *zone, body []byte) answer {
	var in recordInput
	if json.Unmarshal(body, &in) != nil {
		return refused(http.StatusBadRequest, 6007, "Malformed JSON")
	}
	records, made, no := s.insert(z, z.records, in)
	if no != nil {
		return *no
	}
	z.records = records
	return ok(made)
}

func noRecord() answer { return refused(http.StatusNotFound, 81044, "Record does not exist.") }

func deleteRecord(z *zone, id string) answer {
	i := recordIndex(z.records, id)
	if i < 0 {
		return noRecord()
	}
	z.records = slices.Delete(z.records, i, i+1)
	return ok(map[string]string{"id": id})
}

// batch deletes, then creates, all or nothing.
func (s *Server) batch(z *zone, body []byte) answer {
	var in struct {
		Deletes []struct {
			ID string `json:"id"`
		} `json:"deletes"`
		Posts []recordInput `json:"posts"`
	}
	if json.Unmarshal(body, &in) != nil {
		return refused(http.StatusBadRequest, 6007, "Malformed JSON")
	}
	records := slices.Clone(z.records)
	deleted, posted := []model.DNSRecord{}, []model.DNSRecord{}
	for _, d := range in.Deletes {
		i := recordIndex(records, d.ID)
		if i < 0 {
			return refused(http.StatusBadRequest, 81044, "Record does not exist.")
		}
		deleted = append(deleted, records[i])
		records = slices.Delete(records, i, i+1)
	}
	for _, p := range in.Posts {
		next, made, no := s.insert(z, records, p)
		if no != nil {
			return *no
		}
		records, posted = next, append(posted, made)
	}
	z.records = records
	return ok(map[string][]model.DNSRecord{"deletes": deleted, "posts": posted})
}
