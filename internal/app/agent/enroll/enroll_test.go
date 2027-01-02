package enroll

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type script struct {
	t        *testing.T
	statuses []string // states returned by successive status calls
	fail502  int32    // start calls answered 502 first
	starts   int32
	refresh  int32
	status   int32
	mu       sync.Mutex
	other    bool // sign a foreign key instead of the posted CSR
	otherCA  bool // return a CA that did not sign the certificate
	csr      string
	hubAddr  string   // overrides the claimed hub address
	serverID string   // overrides the claimed server id
	hubFPs   []string // hub_fingerprints in the claimed answer
}

func (s *script) setCSR(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.other {
		s.csr = v
	}
}
func (s *script) getCSR() string { s.mu.Lock(); defer s.mu.Unlock(); return s.csr }

// sign issues a certificate for the stored CSR from a throwaway CA.
func (s *script) sign() (string, string) {
	block, _ := pem.Decode([]byte(s.getCSR()))
	req, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		s.t.Error(err)
		return "", ""
	}
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "srv-1"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, caCert, req.PublicKey, caKey)
	if err != nil {
		s.t.Error(err)
	}
	p := func(d []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d})) }
	if s.otherCA {
		oKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		oDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &oKey.PublicKey, oKey)
		return p(der), p(oDER)
	}
	return p(der), p(caDER)
}

func (s *script) handler() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, data any) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": code == 200, "data": data})
	}
	mux.HandleFunc("/api/v1/agent/enroll", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		s.setCSR(b["csr"])
		if atomic.AddInt32(&s.fail502, -1) >= 0 {
			reply(w, 502, nil)
			return
		}
		atomic.AddInt32(&s.starts, 1)
		reply(w, 200, map[string]any{"enrollment_id": "e1", "poll_secret": "sec", "code": "AAAAAA",
			"expires_at": time.Now().Add(10 * time.Minute), "codes_left": 9})
	})
	mux.HandleFunc("/api/v1/agent/enroll/refresh", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&s.refresh, 1)
		reply(w, 200, map[string]any{"enrollment_id": "e1", "poll_secret": "sec", "code": "BBBBBB",
			"expires_at": time.Now().Add(10 * time.Minute), "codes_left": 8})
	})
	mux.HandleFunc("/api/v1/agent/enroll/status", func(w http.ResponseWriter, r *http.Request) {
		i := int(atomic.AddInt32(&s.status, 1)) - 1
		st := s.statuses[min(i, len(s.statuses)-1)]
		d := map[string]any{"state": st}
		if st == "claimed" {
			d["server_id"] = "srv-1"
			if s.serverID != "" {
				d["server_id"] = s.serverID
			}
			d["certificate"], d["ca_certificate"] = s.sign()
			d["hub_addr"] = "hub-01.winterflow.dev:50051"
			if s.hubAddr != "" {
				d["hub_addr"] = s.hubAddr
			}
			d["hub_fingerprints"] = []string{}
			if s.hubFPs != nil {
				d["hub_fingerprints"] = s.hubFPs
			}
		}
		reply(w, 200, d)
	})
	return mux
}

func opts(url, dir string, out *bytes.Buffer) options {
	return options{url: url, certDir: dir, dataDir: dir, envOut: filepath.Join(dir, "agent.env"), hostname: "box",
		pollEvery: time.Millisecond, sleep: func(context.Context, time.Duration) {}, backoff: func(int) time.Duration { return 0 }, out: out}
}

func TestEnrollHappyPath(t *testing.T) {
	s := &script{t: t, statuses: []string{"pending", "claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, dir, &out))
	if code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v out=%s", code, err, out.String())
	}
	for f, mode := range map[string]os.FileMode{"agent.key": 0o600, "agent.crt": 0o644, "ca.crt": 0o644, "agent.env": 0o600} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v", f, err, fi)
		}
	}
	env, _ := os.ReadFile(filepath.Join(dir, "agent.env"))
	// Installers already out there refuse any other line.
	if want := "HUB_HOST=hub-01.winterflow.dev\nHUB_PORT=50051\nAGENT_ID=srv-1\nWINTERFLOW_API_URL=" + srv.URL + "\n"; string(env) != want {
		t.Fatalf("env = %q, want %q", env, want)
	}
	if !strings.Contains(out.String(), "AAAAAA") || !strings.Contains(out.String(), "9 codes left") || !strings.Contains(out.String(), "Connected as srv-1") {
		t.Fatalf("output: %s", out.String())
	}
	if !strings.Contains(s.getCSR(), "CERTIFICATE REQUEST") {
		t.Fatalf("csr: %q", s.csr)
	}
}

func TestEnrollWritesHubJSON(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	s := &script{t: t, statuses: []string{"claimed"}, hubFPs: []string{strings.ToUpper(fp)}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	o := opts(srv.URL, dir, &bytes.Buffer{})
	o.dataDir = filepath.Join(dir, "data")
	if code, err := run(context.Background(), o); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	path := filepath.Join(o.dataDir, "hub.json")
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("hub.json: %v %v", err, fi)
	}
	raw, _ := os.ReadFile(path)
	var f struct {
		Host, Port   string
		Fingerprints []string
		Pinned       bool
		ServerID     string `json:"server_id"`
	}
	if err := json.Unmarshal(raw, &f); err != nil || f.ServerID != "srv-1" || f.Host != "hub-01.winterflow.dev" || f.Port != "50051" || len(f.Fingerprints) != 1 || f.Fingerprints[0] != fp || !f.Pinned {
		t.Fatalf("hub.json = %s (%v)", raw, err)
	}

	// No trusted hub certificates yet: an empty set.
	s2 := &script{t: t, statuses: []string{"claimed"}}
	srv2 := httptest.NewServer(s2.handler())
	defer srv2.Close()
	dir2 := t.TempDir()
	o2 := opts(srv2.URL, dir2, &bytes.Buffer{})
	o2.dataDir = dir2
	// A pinned hub.json from an earlier enrollment does not carry over.
	if err := os.WriteFile(filepath.Join(dir2, "hub.json"), []byte(`{"host":"old","port":"1","fingerprints":["`+fp+`"],"pinned":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, err := run(context.Background(), o2); code != ExitOK || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir2, "hub.json"))
	if !strings.Contains(string(raw), `"fingerprints":[]`) || strings.Contains(string(raw), `"pinned"`) {
		t.Fatalf("hub.json = %s", raw)
	}
}

func TestEnrollRejectsBadFingerprint(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, hubFPs: []string{"not-hex"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	o := opts(srv.URL, dir, &bytes.Buffer{})
	o.dataDir = dir
	if code, err := run(context.Background(), o); code != ExitError || err == nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, f := range []string{"hub.json", "agent.crt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s written for a refused answer", f)
		}
	}
}

func TestEnrollRefreshesExpiredCode(t *testing.T) {
	s := &script{t: t, statuses: []string{"expired", "claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, t.TempDir(), &out))
	if code != ExitOK || err != nil || !strings.Contains(out.String(), "BBBBBB") || atomic.LoadInt32(&s.refresh) != 1 {
		t.Fatalf("code=%d err=%v out=%s", code, err, out.String())
	}
}

func TestEnrollGivesUp(t *testing.T) {
	s := &script{t: t, statuses: []string{"failed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	code, _ := run(context.Background(), opts(srv.URL, dir, &out))
	if code != ExitGaveUp || !strings.Contains(out.String(), "No code was entered. Run the installer again to get a new one.") {
		t.Fatalf("code=%d out=%s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "agent.crt")); err == nil {
		t.Fatal("agent.crt written")
	}
}

func TestEnrollUncollected(t *testing.T) {
	s := &script{t: t, statuses: []string{"uncollected"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	code, _ := run(context.Background(), opts(srv.URL, dir, &out))
	want := "This server was added but the certificate wasn't collected in time. Remove it in Winterflow and run the installer again."
	if code != ExitError || !strings.Contains(out.String(), want) {
		t.Fatalf("code=%d out=%s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "agent.crt")); err == nil {
		t.Fatal("agent.crt written")
	}
}

func TestEnrollGivesUpOnNoCodesLeft(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/agent/enroll", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(409) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var out bytes.Buffer
	if code, _ := run(context.Background(), opts(srv.URL, t.TempDir(), &out)); code != ExitGaveUp {
		t.Fatalf("code=%d", code)
	}
}

// A file without a certificate in it is no enrollment, but a connected server
// does not get another identity unasked.
func TestEnrollDamagedCertificate(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	for name, tt := range map[string]struct {
		connected bool
		reenroll  bool
		setup     func(crt string) error
		code      int
		want      string
	}{
		"not connected": {code: ExitOK, setup: func(crt string) error { return os.WriteFile(crt, []byte("x"), 0o644) }},
		"not connected, cut short": {code: ExitOK, setup: func(crt string) error {
			return os.WriteFile(crt, []byte("-----BEGIN CERTIFICATE-----\nMAAA\n-----END CERTIFICATE-----\n"), 0o644)
		}},
		"connected":                    {connected: true, code: ExitError, want: "is damaged", setup: func(crt string) error { return os.WriteFile(crt, nil, 0o644) }},
		"connected, asked for another": {connected: true, reenroll: true, code: ExitOK, setup: func(crt string) error { return os.WriteFile(crt, nil, 0o644) }},
		"can't be read":                {code: ExitError, want: "is a directory", setup: func(crt string) error { return os.Mkdir(crt, 0o700) }},
		"a link to nothing":            {code: ExitError, want: "no such file", setup: func(crt string) error { return os.Symlink(crt+".gone", crt) }},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			o := opts(srv.URL, t.TempDir(), &out)
			o.connected, o.reenroll = tt.connected, tt.reenroll
			crt := filepath.Join(o.certDir, "agent.crt")
			if err := tt.setup(crt); err != nil {
				t.Fatal(err)
			}
			code, err := run(context.Background(), o)
			if code != tt.code || (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("code %d, err %v", code, err)
			}
			if _, statErr := os.Stat(filepath.Join(o.certDir, "agent.key")); (statErr == nil) != (code == ExitOK) {
				t.Errorf("agent.key: %v", statErr)
			}
		})
	}
}

func TestEnrollAlreadyEnrolled(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	from := t.TempDir()
	if code, err := run(context.Background(), opts(srv.URL, from, &bytes.Buffer{})); code != ExitOK {
		t.Fatal(err)
	}
	old, err := os.ReadFile(filepath.Join(from, "agent.crt"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	crt := filepath.Join(dir, "agent.crt")
	_ = os.WriteFile(crt, old, 0o644)
	var out bytes.Buffer
	if code, _ := run(context.Background(), opts("https://example.invalid", dir, &out)); code != ExitAlreadyEnrolled {
		t.Fatalf("code=%d", code)
	}
	if b, _ := os.ReadFile(crt); string(b) != string(old) {
		t.Fatal("cert changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "agent.key")); err == nil {
		t.Fatal("key written")
	}
}

func TestEnrollTransientErrorRetries(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, fail502: 1}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, t.TempDir(), &out))
	if code != ExitOK || err != nil || atomic.LoadInt32(&s.starts) != 1 {
		t.Fatalf("code=%d err=%v starts=%d", code, err, atomic.LoadInt32(&s.starts))
	}
}

func TestParse(t *testing.T) {
	folders := []string{"--cert-dir", "c", "--data-dir", "d", "--env-out", "e"}
	for _, tt := range []struct {
		args         []string
		fromSettings bool
		want         string // the error; "" for none
	}{
		{args: folders},
		{args: folders[:4], want: "--env-out are required"},
		{args: folders[2:], want: "required"},
		{args: slices.Concat(folders[:2], folders[4:]), want: "required"},
		{args: append([]string{"--env-file", "f"}, folders...), want: "not defined"},
		{args: append([]string{"--url", "http://api.example.com"}, folders...), want: "must be https"},
		{args: append([]string{"x"}, folders...), want: "unexpected argument"},
		{args: append([]string{"--reenroll"}, folders...)},
		{fromSettings: true, args: []string{"--reenroll"}},
		{args: []string{"--help"}, want: "new-key"}, // installers look for it before they let a release enroll
		{fromSettings: true},
		{args: []string{"--env-file", "f"}, fromSettings: true},
		{args: []string{"--env-file", ""}, fromSettings: true, want: "no file named"},
		{args: []string{"now", "--env-file", "f"}, fromSettings: true, want: "unexpected argument"},
	} {
		var stderr bytes.Buffer
		_, err := Parse(tt.args, tt.fromSettings, &stderr)
		if (err == nil) != (tt.want == "") || !strings.Contains(stderr.String(), tt.want) || err == nil && stderr.Len() > 0 {
			t.Errorf("%q, settings %v: %v\n%s", tt.args, tt.fromSettings, err, &stderr)
		}
	}
}

func TestEnrollDoesNotFollowRedirects(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://203.0.113.9/api/v1/agent/enroll", http.StatusTemporaryRedirect)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, t.TempDir(), &out))
	if code != ExitError || err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("code=%d err=%v", code, err)
	}
}

func TestCheckURL(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://api.winterflow.dev": true, "http://localhost:8080": true, "http://[::1]:8080": true,
		"http://127.0.0.1": true, "http://localhost.evil.com": false, "http://u@localhost": false,
		"ftp://localhost": false, "http://example.com": false, "https://u@example.com": false,
	} {
		if _, err := checkURL(u); (err == nil) != ok {
			t.Errorf("%s: err=%v want ok=%v", u, err, ok)
		}
	}
}

func TestEnrollNeverPrintsPollSecret(t *testing.T) {
	s := &script{t: t, statuses: []string{"expired", "claimed"}}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	var out bytes.Buffer
	run(context.Background(), opts(srv.URL, t.TempDir(), &out))
	if strings.Contains(out.String(), "sec\n") || strings.Contains(out.String(), "poll_secret") {
		t.Fatal(out.String())
	}
}

func TestEnrollRejectsMismatchedCertificate(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, other: true}
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	s.csr = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, dir, &out))
	if code != ExitError || err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, f := range []string{"agent.crt", "ca.crt", "agent.env"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s written", f)
		}
	}
}

func TestEnrollRejectsCertFromOtherCA(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, otherCA: true}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	dir := t.TempDir()
	var out bytes.Buffer
	code, err := run(context.Background(), opts(srv.URL, dir, &out))
	if code != ExitError || err == nil || !strings.Contains(err.Error(), "chain") {
		t.Fatalf("code=%d err=%v", code, err)
	}
	for _, f := range []string{"agent.crt", "ca.crt", "agent.env"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Fatalf("%s written", f)
		}
	}
}

func TestEnrollRejectsHostileServerValues(t *testing.T) {
	for name, c := range map[string]struct{ addr, id string }{
		"host newline": {"hub\nLD_PRELOAD=/x:50051", "srv-1"},
		"host space":   {"hub host:50051", "srv-1"},
		"port zero":    {"hub.example.com:0", "srv-1"},
		"port big":     {"hub.example.com:70000", "srv-1"},
		"id newline":   {"hub.example.com:50051", "srv\nLD_PRELOAD=/x"},
		"id empty chr": {"hub.example.com:50051", "srv 1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &script{t: t, statuses: []string{"claimed"}, hubAddr: c.addr, serverID: c.id}
			srv := httptest.NewServer(s.handler())
			defer srv.Close()
			dir := t.TempDir()
			var out bytes.Buffer
			code, err := run(context.Background(), opts(srv.URL, dir, &out))
			if code != ExitError || err == nil {
				t.Fatalf("code=%d err=%v", code, err)
			}
			for _, f := range []string{"agent.crt", "agent.env"} {
				if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
					t.Fatalf("%s written", f)
				}
			}
		})
	}
}

func TestEnrollAcceptsIPv6Hub(t *testing.T) {
	s := &script{t: t, statuses: []string{"claimed"}, hubAddr: "[2001:db8::1]:50051"}
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	var out bytes.Buffer
	if code, err := run(context.Background(), opts(srv.URL, t.TempDir(), &out)); code != ExitOK {
		t.Fatalf("code=%d err=%v", code, err)
	}
}
