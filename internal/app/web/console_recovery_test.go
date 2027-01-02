package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"winterflow/internal/app/web/middleware/authn"
	"winterflow/internal/domain/command"
	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

const (
	recoverPath = "/api/v1/auth/recover"
	aRoute      = "/api/v1/server/get-servers"
)

// key adds a recovery key under id and answers it as shown to the user.
func (c *console) key(t *testing.T, id string) string {
	t.Helper()
	key, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := recoverykeys.Hash(key)
	if err := c.deps.Console.Keys.Create(recoverykeys.Key{ID: id, Hash: hash, MadeBy: "test"}); err != nil {
		t.Fatal(err)
	}
	return key
}

// keys are the ids of the keys, with whether each is used.
func (c *console) keys(t *testing.T) map[string]bool {
	t.Helper()
	list, err := c.deps.Console.Keys.List()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, k := range list {
		out[k.ID] = k.UsedAt != nil
	}
	return out
}

// recoverFrom signs in with key from addr.
func (c *console) recoverFrom(addr, key string, more http.Header) *httptest.ResponseRecorder {
	header := http.Header{authn.CSRFHeader: {"1"}}
	for name, values := range more {
		header[name] = values
	}
	body, _ := json.Marshal(map[string]string{"key": key})
	return c.doFrom(addr, "POST", recoverPath, string(body), header)
}

func (c *console) recover(key string) *httptest.ResponseRecorder {
	return c.recoverFrom("192.0.2.1:1234", key, nil)
}

// session are the headers of the browser that got rec.
func session(t *testing.T, rec *httptest.ResponseRecorder) http.Header {
	t.Helper()
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusOK || len(cookies) != 1 || cookies[0].Name != authn.CookieName || !strings.HasPrefix(cookies[0].Value, "wfs_") {
		t.Fatalf("sign-in = %d %s, %d cookies", rec.Code, rec.Body, len(cookies))
	}
	return http.Header{"Cookie": {authn.CookieName + "=" + cookies[0].Value}, authn.CSRFHeader: {"1"}}
}

func keysLeft(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	var out struct {
		Data struct {
			KeysLeft *int `json:"keys_left"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Data.KeysLeft == nil {
		t.Fatalf("answer = %s, %v", rec.Body, err)
	}
	return *out.Data.KeysLeft
}

func TestRecover(t *testing.T) {
	c := newConsole(t, nil)
	first := c.key(t, "first")
	last := c.key(t, "last")
	rec := c.recover(strings.ToLower(strings.ReplaceAll(first, "-", " ")))
	in := session(t, rec)
	if n := keysLeft(t, rec); n != 1 {
		t.Errorf("keys_left = %d, want 1", n)
	}
	cookie := rec.Result().Cookies()[0]
	if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
		t.Errorf("cookie = %+v", cookie)
	}
	if rec := c.do("GET", aRoute, "", in); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), consoleServer) {
		t.Errorf("signed in: %d %s", rec.Code, rec.Body)
	}
	wrong, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	// Used, wrong and malformed read the same.
	used := c.recover(first)
	for name, key := range map[string]string{"used": first, "wrong": wrong, "malformed": "WFR-1", "empty": ""} {
		rec := c.recover(key)
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != used.Body.String() || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// The last one opens several sessions, until there is another.
	for range 2 {
		rec := c.recover(last)
		if n := keysLeft(t, rec); n != 1 {
			t.Errorf("keys_left = %d, want 1", n)
		}
		if rec := c.do("GET", aRoute, "", session(t, rec)); rec.Code != http.StatusOK {
			t.Errorf("with the last key: %d", rec.Code)
		}
	}
	c.key(t, "another")
	if rec := c.recover(last); rec.Code != http.StatusUnauthorized {
		t.Errorf("once another key exists: %d", rec.Code)
	}
}

// Without keys, as on a server nobody made one for yet, nobody gets in.
func TestRecoverWithoutKeys(t *testing.T) {
	c := newConsole(t, nil)
	key, _ := recoverykeys.Generate()
	if rec := c.recover(key); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("sign-in = %d", rec.Code)
	}
}

func TestRecoverNeedsTheAppsHeader(t *testing.T) {
	c := newConsole(t, nil)
	key := c.key(t, "a")
	c.key(t, "b")
	if rec := c.recoverFrom("192.0.2.1:1", key, http.Header{authn.CSRFHeader: nil}); rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Errorf("without the header = %d", rec.Code)
	}
	if c.keys(t)["a"] {
		t.Error("the key is used")
	}
}

func TestRecoverIsLimited(t *testing.T) {
	c := newConsole(t, nil)
	key := c.key(t, "a")
	for i := range 10 {
		if rec := c.recover("WFR-1"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("try %d = %d", i+1, rec.Code)
		}
	}
	if rec := c.recover("WFR-1"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("try 11 = %d, want 429", rec.Code)
	}
	session(t, c.recoverFrom("192.0.2.2:1", key, nil)) // somebody else isn't held up
}

func TestRecoverBodies(t *testing.T) {
	c := newConsole(t, nil)
	key := c.key(t, "a")
	c.key(t, "b")
	in := http.Header{authn.CSRFHeader: {"1"}}
	for name, body := range map[string]string{
		"oversized": fmt.Sprintf(`{"pad":%q,"key":%q}`, strings.Repeat("x", 8<<10), key),
		"not JSON":  "{",
		"no body":   "",
		"a number":  `{"key":1}`,
	} {
		if rec := c.do("POST", recoverPath, body, in); rec.Code != http.StatusBadRequest || len(rec.Result().Cookies()) != 0 {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
	}
	if c.keys(t)["a"] {
		t.Error("the key is used")
	}
}

// What a key opened is a session for the cookie alone.
func TestRecoveredSessionIsNoToken(t *testing.T) {
	c := newConsole(t, nil)
	in := session(t, c.recover(c.key(t, "a")))
	_, raw, _ := strings.Cut(in.Get("Cookie"), "=")
	basic := httptest.NewRequest("GET", "/", nil)
	basic.SetBasicAuth("any", raw)
	for name, value := range map[string]string{"Bearer": "Bearer " + raw, "Basic": basic.Header.Get("Authorization")} {
		if rec := c.do("GET", aRoute, "", http.Header{"Authorization": {value}}); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s = %d, want 401", name, rec.Code)
		}
	}
}

// A session lives as long as its key is in the file.
func TestDeletedKeyEndsItsSessions(t *testing.T) {
	c := newConsole(t, nil)
	keys := c.deps.Console.Keys
	code := func(in http.Header) int { return c.do("GET", aRoute, "", in).Code }
	a, b := c.key(t, "a"), c.key(t, "b")
	inA, inB := session(t, c.recover(a)), session(t, c.recover(b))
	if code(inA) != http.StatusOK || code(inB) != http.StatusOK {
		t.Fatal("the sessions don't work")
	}
	if err := keys.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if got := code(inA); got != http.StatusUnauthorized {
		t.Errorf("after its key was deleted = %d", got)
	}
	if got := code(inB); got != http.StatusOK {
		t.Errorf("another key's = %d", got)
	}
	// The same id and key again are another key.
	hash, _ := recoverykeys.Hash(a)
	if err := keys.Create(recoverykeys.Key{ID: "a", Hash: hash}); err != nil {
		t.Fatal(err)
	}
	if got := code(inA); got != http.StatusUnauthorized {
		t.Errorf("after the key was added again = %d", got)
	}
	if err := keys.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := code(inB); got != http.StatusUnauthorized {
		t.Errorf("after Clear = %d", got)
	}
	// A session that names no key is none here.
	raw, err := c.deps.Authn.IssueSession(context.Background(), c.deps.Console.UserID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := code(http.Header{"Cookie": {authn.CookieName + "=" + raw}}); got != http.StatusUnauthorized {
		t.Errorf("a session without a key = %d", got)
	}
}

// streamRecorder is a recorder that may be read while the handler still writes.
type streamRecorder struct {
	mu  sync.Mutex
	rec *httptest.ResponseRecorder
}

func (s *streamRecorder) Header() http.Header { return s.rec.Header() }

func (s *streamRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.WriteHeader(code)
}

func (s *streamRecorder) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec.Write(b)
}

func (s *streamRecorder) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec.Flush()
}

// sent is the status that went out, 0 before the first flush.
func (s *streamRecorder) sent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.rec.Flushed {
		return 0
	}
	return s.rec.Code
}

// Whoever signs in with a key and makes another one here made both.
func TestKeyMadeHereIsItsMakers(t *testing.T) {
	c := newConsole(t, nil)
	if _, err := c.deps.ServerRepository.SaveCapabilities(context.Background(), consoleServer, nil, map[string]bool{command.FeatureRecoveryKeys: true}); err != nil {
		t.Fatal(err)
	}
	create := func(id string, in http.Header) string {
		t.Helper()
		key, err := recoverykeys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		hash, _ := recoverykeys.Hash(key)
		body := fmt.Sprintf(`{"server_id":%q,"id":%q,"label":"","hash":%q,"made_by_id":"u-other"}`, consoleServer, id, hash)
		if rec := c.do("POST", "/api/v1/server/create-recovery-key", body, in); rec.Code != http.StatusAccepted {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
		for range 500 { // the command runs after the answer
			if _, there := c.keys(t)[id]; there {
				return key
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s was not made", id)
		return ""
	}
	key, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	hash, _ := recoverykeys.Hash(key)
	if err := c.deps.Console.Keys.Create(recoverykeys.Key{ID: "key-first", Hash: hash, MadeBy: "a@example.test", MadeByID: "u-a"}); err != nil {
		t.Fatal(err)
	}
	second := create("key-second", session(t, c.recover(key)))
	create("key-third", session(t, c.recover(second)))
	list, err := c.deps.Console.Keys.List()
	if err != nil || len(list) != 3 {
		t.Fatalf("%d keys, %v", len(list), err)
	}
	for _, k := range list {
		if k.MadeBy != "a@example.test" || k.MadeByID != "u-a" {
			t.Errorf("%s was made by %q, %q", k.ID, k.MadeBy, k.MadeByID)
		}
	}
}

func TestDeletedKeyEndsTheStream(t *testing.T) {
	c := newConsole(t, nil)
	in := session(t, c.recover(c.key(t, "a")))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, "GET", "/api/v1/sse", nil)
		req.Header["Cookie"] = in["Cookie"]
		ended := make(chan struct{})
		rec := &streamRecorder{rec: httptest.NewRecorder()}
		go func() {
			defer close(ended)
			c.http.ServeHTTP(rec, req)
		}()
		open := func() bool {
			select {
			case <-ended:
				return false
			default:
				return true
			}
		}
		time.Sleep(90 * time.Second)
		if code := rec.sent(); !open() || code != http.StatusOK {
			t.Fatalf("the stream ended or never began: %d", code)
		}
		if err := c.deps.Console.Keys.Delete("a"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(61 * time.Second)
		if open() {
			t.Error("the stream goes on without its key")
		}
	})
}

func TestRecoveryCookieIsSecure(t *testing.T) {
	https := http.Header{"X-Forwarded-Proto": {"https"}}
	proxied := http.Header{"X-Forwarded-Proto": {"https"}, "X-Forwarded-For": {"203.0.113.9"}}
	for name, tc := range map[string]struct {
		tls, url, addr string
		header         http.Header
		want           bool
	}{
		"TLS":                            {"", "", "192.0.2.1:1", nil, true},
		"TLS, WEB_URL http":              {"", "http://panel.example.com", "192.0.2.1:1", nil, true},
		"plain":                          {"off", "", "192.0.2.1:1", nil, false},
		"plain, WEB_URL https":           {"off", "https://panel.example.com", "192.0.2.1:1", nil, false},
		"plain, loopback":                {"off", "", "127.0.0.1:1", nil, false},
		"https said by a proxy":          {"off", "", "127.0.0.1:1", proxied, true},
		"https said by a proxy, no for":  {"off", "", "[::1]:1", https, true},
		"https said by a stranger":       {"off", "", "192.0.2.1:1", proxied, false},
		"http by the proxy, after a lie": {"off", "", "127.0.0.1:1", http.Header{"X-Forwarded-Proto": {"https, http"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("WEB_TLS", tc.tls)
			t.Setenv("WEB_URL", tc.url)
			c := newConsole(t, nil)
			rec := c.recoverFrom(tc.addr, c.key(t, "a"), tc.header)
			in := session(t, rec)
			if got := rec.Result().Cookies()[0].Secure; got != tc.want {
				t.Errorf("Secure = %v, want %v", got, tc.want)
			}
			for name, values := range tc.header {
				in[name] = values
			}
			out := c.doFrom(tc.addr, "POST", "/api/v1/auth/logout", "", in)
			if cookies := out.Result().Cookies(); out.Code != http.StatusOK || len(cookies) != 1 || cookies[0].MaxAge >= 0 || cookies[0].Secure != tc.want {
				t.Errorf("logout = %d, %v", out.Code, cookies)
			}
		})
	}
}

func TestSignOutFreesAUsedKey(t *testing.T) {
	c := newConsole(t, nil)
	a, b := c.key(t, "a"), c.key(t, "b")
	c.key(t, "c")
	inA := session(t, c.recover(a))
	session(t, c.recover(b))
	if got := c.keys(t); len(got) != 3 || !got["a"] || !got["b"] {
		t.Fatalf("keys = %v", got)
	}
	if rec := c.do("POST", "/api/v1/auth/logout", "", inA); rec.Code != http.StatusOK {
		t.Fatalf("logout = %d", rec.Code)
	}
	if got := c.keys(t); len(got) != 2 || !got["b"] || got["c"] {
		t.Errorf("keys = %v, want b, used, and c", got)
	}
}

func TestOneKeyOneSession(t *testing.T) {
	c := newConsole(t, nil)
	key := c.key(t, "a")
	c.key(t, "b")
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = c.recoverFrom(fmt.Sprintf("192.0.2.%d:1", i+1), key, nil).Code })
	}
	wg.Wait()
	n := map[int]int{}
	for _, code := range codes {
		n[code]++
	}
	if n[http.StatusOK] != 1 || n[http.StatusUnauthorized] != len(codes)-1 {
		t.Errorf("answers = %v, want one 200 and only 401 else", n)
	}
}

func TestDeleteRacesTheSignIn(t *testing.T) {
	c := newConsole(t, nil)
	c.key(t, "other")
	for i := range 30 {
		id := fmt.Sprintf("k%d", i)
		key := c.key(t, id)
		var rec *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Go(func() { rec = c.recoverFrom(fmt.Sprintf("192.0.2.%d:1", i+1), key, nil) })
		wg.Go(func() {
			time.Sleep(time.Duration(i) * 100 * time.Microsecond)
			if err := c.deps.Console.Keys.Delete(id); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if rec.Code == http.StatusUnauthorized {
			continue
		}
		if got := c.do("GET", aRoute, "", session(t, rec)).Code; got != http.StatusUnauthorized {
			t.Fatalf("a session without its key answers %d", got)
		}
	}
}

// Nobody is told that their key or session is bad because the file can't be
// asked, and nobody gets in.
func TestUnreadableKeysAreNo401(t *testing.T) {
	check := func(t *testing.T, c *console, key string, in http.Header) {
		t.Helper()
		var wg sync.WaitGroup
		wg.Go(func() {
			rec := c.recover(key)
			if rec.Code != http.StatusServiceUnavailable || len(rec.Result().Cookies()) != 0 {
				t.Errorf("sign-in = %d %s", rec.Code, rec.Body)
			}
		})
		wg.Go(func() {
			if rec := c.do("GET", aRoute, "", in); rec.Code != http.StatusServiceUnavailable {
				t.Errorf("with a session = %d %s", rec.Code, rec.Body)
			}
		})
		wg.Wait()
	}
	file := func(c *console, name string) string { return filepath.Join(c.cfg.GetAgentDataDir(), name) }
	t.Run("busy", func(t *testing.T) {
		c := newConsole(t, nil)
		in := session(t, c.recover(c.key(t, "a")))
		key := c.key(t, "b") // a new file, so that it is read again
		lock, err := os.Open(file(c, "recovery-keys.lock"))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		check(t, c, key, in)
		lock.Close()
		if rec := c.do("GET", aRoute, "", in); rec.Code != http.StatusOK {
			t.Errorf("afterwards = %d", rec.Code)
		}
		session(t, c.recover(key))
	})
	t.Run("damaged", func(t *testing.T) {
		c := newConsole(t, nil)
		key := c.key(t, "a")
		in := session(t, c.recover(key))
		if err := os.WriteFile(file(c, "recovery-keys.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, c, key, in)
	})
}

func TestRecoveryState(t *testing.T) {
	c := newConsole(t, nil)
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	usable := func() bool {
		t.Helper()
		var out struct {
			Data struct {
				Recovery *struct {
					UsableKeys bool   `json:"usable_keys"`
					ServerName string `json:"server_name"`
					Command    string `json:"command"`
				} `json:"recovery"`
			} `json:"data"`
		}
		rec := c.do("GET", "/api/v1/auth/state", "", nil)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK || out.Data.Recovery == nil {
			t.Fatalf("state = %d %s", rec.Code, rec.Body)
		}
		if got := out.Data.Recovery.ServerName; got != host {
			t.Errorf("server_name = %q, want %q", got, host)
		}
		if got := out.Data.Recovery.Command; got != makeKey {
			t.Errorf("command = %q", got)
		}
		return out.Data.Recovery.UsableKeys
	}
	if usable() {
		t.Error("usable_keys without a key")
	}
	key := c.key(t, "a")
	if !usable() {
		t.Error("no usable_keys with a key")
	}
	session(t, c.recover(key))
	if !usable() {
		t.Error("the last key still opens")
	}
	c.key(t, "b")
	if err := c.deps.Console.Keys.Delete("b"); err != nil {
		t.Fatal(err)
	}
	if usable() {
		t.Error("usable_keys with a used key only")
	}
	// It must not send people to make a key they may have.
	if err := os.WriteFile(filepath.Join(c.cfg.GetAgentDataDir(), "recovery-keys.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !usable() {
		t.Error("no usable_keys although nobody can know")
	}
}

// Anywhere else there is no such sign-in.
func TestRecoverOnlyWhenConnected(t *testing.T) {
	t.Setenv("WEB_URL", "http://localhost")
	t.Setenv("ENCRYPTION_KEY", "test-secret")
	for _, mode := range []string{"standalone", "distributed"} {
		h := NewServer(context.Background(), &bootstrap.Deps{
			Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"}), Cfg: config.NewServerConfig(mode),
		}).Handler
		req := httptest.NewRequest("POST", recoverPath, strings.NewReader(`{"key":"WFR-1"}`))
		req.Header.Set(authn.CSRFHeader, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d %s, want 404", mode, rec.Code, rec.Body)
		}
	}
}

func TestKeysAreNotLogged(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(writerFunc(func(b []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(b)
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))}
	c := newConsoleLogging(t, nil, log)
	good := c.key(t, "a")
	spare := c.key(t, "b")
	wrong, _ := recoverykeys.Generate()
	answers := ""
	try := func(key string) { answers += c.recover(key).Body.String() }
	in := session(t, c.recover(spare))
	try(wrong)
	try(good)
	try(good)
	try(good + "0")
	answers += c.do("POST", recoverPath, `{"key":"`+wrong+`"`+strings.Repeat(" ", 8<<10)+`}`, http.Header{authn.CSRFHeader: {"1"}}).Body.String()
	// A file that holds what it never should.
	last := c.key(t, "c")
	if err := os.WriteFile(filepath.Join(c.cfg.GetAgentDataDir(), "recovery-keys.json"), []byte(last), 0o600); err != nil {
		t.Fatal(err)
	}
	try(last)
	for range 3 {
		rec := c.do("GET", aRoute, "", in)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("with a session = %d", rec.Code)
		}
		answers += rec.Body.String()
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(buf.String(), "a session can't be checked"); n != 1 {
		t.Errorf("the cause of the 503s is logged %d times, want once:\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), recoverPath) {
		t.Fatalf("the log has no request:\n%s", buf.String())
	}
	for _, key := range []string{good, spare, wrong, last} {
		hash, _ := recoverykeys.Hash(key)
		for _, text := range []string{key, key[4:], strings.ReplaceAll(key, "-", ""), hash} {
			if strings.Contains(buf.String(), text) || strings.Contains(answers, text) {
				t.Errorf("a key or its hash is in the log or an answer:\n%s\n%s", buf.String(), answers)
			}
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
