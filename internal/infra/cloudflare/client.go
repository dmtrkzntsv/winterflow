// Package cloudflare is the client of the Cloudflare API calls publishing
// through a tunnel needs: zones, tunnels, their configuration and DNS
// records. Every call takes the organization's API token or access token, which
// appears in no error; nothing here logs. Requests are bounded in time and size and
// follow no redirect. Only https is used, except to a loopback host (tests,
// cftest).
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
)

const (
	// requestTimeout bounds each request, body included.
	requestTimeout = 15 * time.Second
	// maxAnswerBytes caps an answer.
	maxAnswerBytes = 8 << 20
	// maxPages ends a listing whose paging never does.
	maxPages = 200

	defaultRetryAfter = time.Minute
	maxRetryAfter     = time.Hour

	// catchAllService answers what no rule matches; a configuration ends
	// with it.
	catchAllService = "http_status:404"
)

// The errors' texts are details that finish a sentence of the caller's, such
// as "The request to Cloudflare failed: ...", so they don't name Cloudflare.
var (
	// ErrUnauthorized: Cloudflare does not accept the token.
	ErrUnauthorized = errors.New("the API token is not accepted")
	// ErrForbidden: the token lacks a permission.
	ErrForbidden = errors.New("the API token is not allowed to do this")
	// ErrNotFound: no such tunnel or record.
	ErrNotFound = errors.New("not found")
	// ErrConflict: a record is in the way.
	ErrConflict = errors.New("a DNS record with that name already exists")
)

// conflictCodes are Cloudflare's "a record already exists" errors.
var conflictCodes = []int{81053, 81057, 81058}

// tokenCodes are Cloudflare's "this token is no good" errors. Which status a
// revoked token gets is not documented, so they count at any below 500.
var tokenCodes = []int{1000, 6003, 9109}

// RateLimited is a request Cloudflare refused for now.
type RateLimited struct{ RetryAfter time.Duration }

func (e RateLimited) Error() string {
	return "Cloudflare is limiting requests; retry in " + e.RetryAfter.String()
}

// Uncertain is a change whose outcome is unknown: it may have been made.
type Uncertain struct{ Err error }

func (e Uncertain) Error() string {
	return "Cloudflare didn't confirm the change: " + e.Err.Error()
}

func (e Uncertain) Unwrap() error { return e.Err }

// Unreachable is a request that got no whole answer. Text says why, without
// the request's address.
type Unreachable struct {
	Text string
	Err  error
}

func (e Unreachable) Error() string { return e.Text }
func (e Unreachable) Unwrap() error { return e.Err }

func unreachable(err error, token string) error {
	why := err
	if u := (*url.Error)(nil); errors.As(err, &u) {
		why = u.Err
	}
	text := redact(why.Error(), token)
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		text = "it did not answer in time"
	}
	return Unreachable{Text: text, Err: scrubError(err, token)}
}

// Zone is a domain the token sees, with the account it belongs to.
type Zone struct {
	ID, Name, Status, AccountID, AccountName string
}

// Rule is one ingress rule of a tunnel: Hostname is served by Service.
type Rule struct {
	Hostname string `json:"hostname,omitempty"`
	Service  string `json:"service"`
}

// Client calls one Cloudflare API. Safe for concurrent use.
type Client struct {
	base    string
	http    *http.Client
	refusal error // every call's answer, when set
}

// Refusing is a client that asks nothing: every call answers err.
func Refusing(err error) *Client { return &Client{refusal: err} }

// New makes the client of the API at baseURL.
func New(baseURL string) (*Client, error) {
	base, err := parseBase(baseURL)
	if err != nil {
		return nil, fmt.Errorf("cloudflare API URL: %w", err)
	}
	return &Client{base: base, http: httpClient()}, nil
}

// parseBase checks an address credentials are sent to: https, or http to a
// loopback host. A trailing slash is dropped.
func parseBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("not a URL")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := strings.EqualFold(u.Hostname(), "localhost") || (ip != nil && ip.IsLoopback())
	switch {
	case u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return "", errors.New("want https://host/path")
	case u.Scheme != "https" && (u.Scheme != "http" || !loopback):
		return "", errors.New("https only (http only to a loopback host)")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func httpClient() *http.Client {
	return &http.Client{
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
		// A redirect is an answer like any other: never followed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Zones lists every zone the token sees.
func (c *Client) Zones(ctx context.Context, token string) ([]Zone, error) {
	type zone struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Status  string `json:"status"`
		Account struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"account"`
	}
	all, err := list[zone](ctx, c, token, "/zones", nil, 50)
	if err != nil {
		return nil, err
	}
	zones := make([]Zone, len(all))
	for i, z := range all {
		zones[i] = Zone{ID: z.ID, Name: z.Name, Status: z.Status, AccountID: z.Account.ID, AccountName: z.Account.Name}
	}
	return zones, nil
}

type tunnel struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	DeletedAt *string `json:"deleted_at"`
}

// FindTunnel is the id of the account's tunnel of exactly that name, deleted
// ones aside; ErrNotFound when there is none.
func (c *Client) FindTunnel(ctx context.Context, token, account, name string) (string, error) {
	path, err := apiPath("accounts", account, "cfd_tunnel")
	if err != nil {
		return "", err
	}
	tunnels, err := list[tunnel](ctx, c, token, path, url.Values{"name": {name}, "is_deleted": {"false"}}, 100)
	if errors.Is(err, ErrNotFound) {
		// The account's tunnels were not listed: that says nothing about this one.
		return "", fmt.Errorf("the account's tunnels could not be listed: %s", err)
	}
	if err != nil {
		return "", err
	}
	// Cloudflare's filter is not documented to match exactly.
	for _, t := range tunnels {
		if t.Name == name && t.DeletedAt == nil && t.ID != "" {
			return t.ID, nil
		}
	}
	return "", ErrNotFound
}

// TunnelsReadable checks that the token may list the account's tunnels.
func (c *Client) TunnelsReadable(ctx context.Context, token, account string) error {
	path, err := apiPath("accounts", account, "cfd_tunnel")
	if err != nil {
		return err
	}
	_, err = c.do(ctx, token, http.MethodGet, path, url.Values{"is_deleted": {"false"}, "per_page": {"5"}}, nil, nil)
	return err
}

// CreateTunnel makes a tunnel configured at Cloudflare and answers its id.
func (c *Client) CreateTunnel(ctx context.Context, token, account, name string) (string, error) {
	path, err := apiPath("accounts", account, "cfd_tunnel")
	if err != nil {
		return "", err
	}
	in := map[string]string{"name": name, "config_src": "cloudflare"}
	var out tunnel
	if _, err := c.do(ctx, token, http.MethodPost, path, nil, in, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", Uncertain{errors.New("the answer has no tunnel id")}
	}
	return out.ID, nil
}

// TunnelToken is the token cloudflared runs the tunnel with.
func (c *Client) TunnelToken(ctx context.Context, token, account, id string) (string, error) {
	path, err := apiPath("accounts", account, "cfd_tunnel", id, "token")
	if err != nil {
		return "", err
	}
	var out string
	if _, err := c.do(ctx, token, http.MethodGet, path, nil, nil, &out); err != nil {
		return "", err
	}
	if out == "" {
		return "", errors.New("the answer has no tunnel token")
	}
	return out, nil
}

type tunnelConfig struct {
	Config struct {
		Ingress []Rule `json:"ingress"`
	} `json:"config"`
}

// PutConfig replaces the tunnel's rules with rules and the final 404.
func (c *Client) PutConfig(ctx context.Context, token, account, id string, rules []Rule) error {
	path, err := apiPath("accounts", account, "cfd_tunnel", id, "configurations")
	if err != nil {
		return err
	}
	var in tunnelConfig
	in.Config.Ingress = append(slices.Clone(rules), Rule{Service: catchAllService})
	_, err = c.do(ctx, token, http.MethodPut, path, nil, in, nil)
	return err
}

// GetConfig is the tunnel's rules as PutConfig takes them: without the final
// 404 (any other last rule is kept). Empty for a tunnel never configured.
func (c *Client) GetConfig(ctx context.Context, token, account, id string) ([]Rule, error) {
	path, err := apiPath("accounts", account, "cfd_tunnel", id, "configurations")
	if err != nil {
		return nil, err
	}
	var out tunnelConfig
	if _, err := c.do(ctx, token, http.MethodGet, path, nil, nil, &out); err != nil {
		return nil, err
	}
	rules := out.Config.Ingress
	if n := len(rules); n > 0 && rules[n-1] == (Rule{Service: catchAllService}) {
		rules = rules[:n-1]
	}
	return rules, nil
}

// DeleteTunnel deletes the tunnel with its connections; one already gone is
// deleted.
func (c *Client) DeleteTunnel(ctx context.Context, token, account, id string) error {
	path, err := apiPath("accounts", account, "cfd_tunnel", id)
	if err != nil {
		return err
	}
	return c.delete(ctx, token, path, url.Values{"cascade": {"true"}})
}

// Records lists the A, AAAA and CNAME records of exactly name.
func (c *Client) Records(ctx context.Context, token, zone, name string) ([]model.DNSRecord, error) {
	path, err := apiPath("zones", zone, "dns_records")
	if err != nil {
		return nil, err
	}
	all, err := list[model.DNSRecord](ctx, c, token, path, url.Values{"name.exact": {name}}, 100)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(r model.DNSRecord) bool {
		addresses := r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME"
		return !addresses || !strings.EqualFold(r.Name, name)
	}), nil
}

// newRecord is a record as it is created; ttl 1 is automatic.
type newRecord struct {
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Comment string `json:"comment,omitempty"`
	Proxied bool   `json:"proxied"`
	TTL     int    `json:"ttl"`
}

func asNewRecord(r model.DNSRecord) newRecord {
	return newRecord{Type: r.Type, Name: r.Name, Content: r.Content, Comment: r.Comment, Proxied: r.Proxied, TTL: 1}
}

// CreateRecord creates r (its id and modification time are ignored) and
// answers it as Cloudflare shows it.
func (c *Client) CreateRecord(ctx context.Context, token, zone string, r model.DNSRecord) (model.DNSRecord, error) {
	path, err := apiPath("zones", zone, "dns_records")
	if err != nil {
		return model.DNSRecord{}, err
	}
	var out model.DNSRecord
	if _, err := c.do(ctx, token, http.MethodPost, path, nil, asNewRecord(r), &out); err != nil {
		return model.DNSRecord{}, err
	}
	if out.ID == "" {
		return model.DNSRecord{}, Uncertain{errors.New("the answer has no record id")}
	}
	return out, nil
}

// ReplaceRecords deletes deleteIDs and creates r in one batch.
func (c *Client) ReplaceRecords(ctx context.Context, token, zone string, deleteIDs []string, r model.DNSRecord) (model.DNSRecord, error) {
	path, err := apiPath("zones", zone, "dns_records", "batch")
	if err != nil {
		return model.DNSRecord{}, err
	}
	type id struct {
		ID string `json:"id"`
	}
	in := struct {
		Deletes []id        `json:"deletes"`
		Posts   []newRecord `json:"posts"`
	}{Deletes: make([]id, len(deleteIDs)), Posts: []newRecord{asNewRecord(r)}}
	for i, d := range deleteIDs {
		in.Deletes[i] = id{d}
	}
	var out struct {
		Posts []model.DNSRecord `json:"posts"`
	}
	if _, err := c.do(ctx, token, http.MethodPost, path, nil, in, &out); err != nil {
		return model.DNSRecord{}, err
	}
	if len(out.Posts) != 1 || out.Posts[0].ID == "" {
		return model.DNSRecord{}, Uncertain{errors.New("the answer has no record id")}
	}
	return out.Posts[0], nil
}

// DeleteRecord deletes the record; one already gone is deleted.
func (c *Client) DeleteRecord(ctx context.Context, token, zone, id string) error {
	path, err := apiPath("zones", zone, "dns_records", id)
	if err != nil {
		return err
	}
	return c.delete(ctx, token, path, nil)
}

func (c *Client) delete(ctx context.Context, token, path string, query url.Values) error {
	_, err := c.do(ctx, token, http.MethodDelete, path, query, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// apiPath joins segments, each escaped: an account or record id never steers
// the token to another endpoint.
func apiPath(segments ...string) (string, error) {
	var b strings.Builder
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", errors.New("an id is empty or invalid")
		}
		b.WriteByte('/')
		b.WriteString(url.PathEscape(s))
	}
	return b.String(), nil
}

// list reads every page of a listing.
func list[T any](ctx context.Context, c *Client, token, path string, query url.Values, perPage int) ([]T, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("per_page", strconv.Itoa(perPage))
	var all []T
	for page := 1; page <= maxPages; page++ {
		q.Set("page", strconv.Itoa(page))
		var items []T
		pages, err := c.do(ctx, token, http.MethodGet, path, q, nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) == 0 || (pages > 0 && page >= pages) || (pages == 0 && len(items) < perPage) {
			return all, nil
		}
	}
	return nil, errors.New("the listing has too many pages")
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []apiError      `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// do sends one request, decodes its result into out (nil: ignored) and
// answers the listing's page count. Anything but a GET is a change: when
// it may have been made and the answer does not say, the error is Uncertain.
func (c *Client) do(ctx context.Context, token, method, path string, query url.Values, in, out any) (int, error) {
	if c.refusal != nil {
		return 0, c.refusal
	}
	write := method != http.MethodGet
	unknown := func(err error) error {
		if write {
			return Uncertain{err}
		}
		return err
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	target := c.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, scrubError(err, token)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "winterflow")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, unknown(unreachable(err, token))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if readErr != nil {
		readErr = unreachable(readErr, token)
	} else if len(raw) > maxAnswerBytes {
		readErr = fmt.Errorf("the answer is larger than %d bytes", maxAnswerBytes)
	}
	var env envelope
	if readErr == nil && json.Unmarshal(raw, &env) != nil {
		// The body is not quoted: it could hold anything.
		env, readErr = envelope{}, errors.New("the answer is not JSON")
	}
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if ok && readErr != nil {
		return 0, unknown(readErr)
	}
	if ok && env.Success {
		if out != nil {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return 0, unknown(errors.New("the result is not what was expected"))
			}
		}
		return env.ResultInfo.TotalPages, nil
	}
	// A success status that says neither "done" nor why not tells nothing
	// about a change.
	if ok && len(env.Errors) == 0 {
		return 0, unknown(errors.New("the answer does not say it succeeded"))
	}
	return 0, refusal(resp, env, token, unknown)
}

// refusal is the error of an answer that is not a success.
func refusal(resp *http.Response, env envelope, token string, unknown func(error) error) error {
	// The token is removed before the text is cut, which could leave a part.
	msg := ""
	if len(env.Errors) > 0 {
		msg = command.ExternalText(redact(env.Errors[0].Message, token))
	}
	with := func(kind error) error {
		if msg == "" {
			return kind
		}
		return fmt.Errorf("%w: %s", kind, msg)
	}
	has := func(codes []int) bool {
		for _, e := range env.Errors {
			if slices.Contains(codes, e.Code) {
				return true
			}
		}
		return false
	}
	if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests && has(tokenCodes) {
		return with(ErrUnauthorized)
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return with(ErrUnauthorized)
	case http.StatusForbidden:
		return with(ErrForbidden)
	case http.StatusNotFound:
		// Only Cloudflare's own 404 says the thing is gone: a delete counts
		// it as done, so another server's must not.
		if slices.ContainsFunc(env.Errors, func(e apiError) bool { return e.Code != 0 }) {
			return with(ErrNotFound)
		}
	case http.StatusTooManyRequests:
		return RateLimited{RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	// A server error says nothing about a change, whatever its code.
	if resp.StatusCode < 500 && has(conflictCodes) {
		return with(ErrConflict)
	}
	err := fmt.Errorf("HTTP %d", resp.StatusCode)
	if msg != "" {
		err = fmt.Errorf("%s (HTTP %d)", strings.TrimRight(msg, ". "), resp.StatusCode)
	}
	if resp.StatusCode >= 500 {
		return unknown(err)
	}
	return err
}

func retryAfter(header string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(header))
	switch {
	case err != nil || seconds <= 0:
		return defaultRetryAfter
	case seconds >= int(maxRetryAfter/time.Second):
		return maxRetryAfter
	}
	return time.Duration(seconds) * time.Second
}

func redact(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "[token]")
}

// scrubError keeps err, unless its text quotes the token.
func scrubError(err error, token string) error {
	if s := err.Error(); redact(s, token) != s {
		return errors.New(redact(s, token))
	}
	return err
}
