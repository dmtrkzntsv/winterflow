package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/recoverykeys"
	membus "winterflow/internal/infra/transport/mem/bus"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// A server connected by hand has its id in no settings line. When its
// certificate is lost the local UI still takes its recovery keys, made before
// or after, and nothing else.
func TestLostCertificateAfterConnect(t *testing.T) {
	port := freePort(t)
	env := map[string]string{"WEB_PORT": port, "WEB_LISTEN_ADDR": "127.0.0.1"}
	e := newServeEnv(t, env)
	write(t, systemEnvFile, "AGENT_DATA_DIR="+filepath.Join(e.dir, "data")+"\nHUB_CERT_DIR="+filepath.Join(e.dir, "certs")+"\nDATABASE_URL=sqlite://"+e.database()+"\n")
	var out, errs bytes.Buffer
	if code := Main(Winterflow, []string{"connect", "--url", claimedAPI(t)}, &out, &errs); code != 0 {
		t.Fatalf("connect: %d\n%s%s", code, &out, &errs)
	}
	if raw, err := os.ReadFile(systemEnvFile); err != nil || strings.Contains(string(raw), "AGENT_ID") {
		t.Fatalf("settings = %s, %v", raw, err)
	}
	newKey := func() string {
		t.Helper()
		code, out, errs := recovery(t, Winterflow)
		if code != 0 {
			t.Fatalf("recovery-key: %d\n%s", code, errs)
		}
		return keyRE.FindString(out)
	}
	keys := []string{newKey()}
	pat := leftPAT(t)
	if err := os.Remove(filepath.Join(e.dir, "certs", "agent.crt")); err != nil {
		t.Fatal(err)
	}
	keys = append(keys, newKey())
	// The command leaves the process with the settings file's environment alone.
	for name, value := range env {
		t.Setenv(name, value)
	}

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	call := func(method, path, body string, header http.Header) (*http.Response, string) {
		req, err := http.NewRequest(method, "https://127.0.0.1:"+port+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = header
		req.Header.Set("X-Winterflow-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err.Error()
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp, string(raw)
	}
	const servers = "/api/v1/server/get-servers"
	code := e.serveUntil(t, Winterflow, []string{"serve"}, func() bool {
		resp, _ := call("GET", servers, "", http.Header{})
		if resp == nil || !e.reports() {
			return false
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("without a session: %d, want 401", resp.StatusCode)
		}
		for i, key := range keys {
			resp, body := call("POST", "/api/v1/auth/recover", `{"key":"`+key+`"}`, http.Header{})
			if resp == nil || resp.StatusCode != http.StatusOK || len(resp.Cookies()) == 0 {
				t.Errorf("key %d doesn't sign in: %s", i, body)
				continue
			}
			c := resp.Cookies()[0]
			resp, body = call("GET", servers, "", http.Header{"Cookie": {c.Name + "=" + c.Value}})
			if resp == nil || resp.StatusCode != http.StatusOK || !strings.Contains(body, `"srv-1"`) {
				t.Errorf("signed in with key %d: %s", i, body)
			}
		}
		for _, path := range []string{"/api/v1/auth/register", "/api/v1/auth/login"} {
			resp, body := call("POST", path, `{"email":"a@example.test","password":"correct horse battery"}`, http.Header{})
			if resp == nil || resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s is there: %s", path, body)
			}
		}
		if resp, body := call("GET", servers, "", http.Header{"Authorization": {"Bearer " + pat}}); resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("a PAT: %s", body)
		}
		return true
	})
	if code != 0 {
		t.Errorf("exit code %d", code)
	}
}

// leftPAT leaves a PAT in the local UI's database and answers it.
func leftPAT(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error"})
	deps, err := bootstrap.BootstrapConsole(ctx, membus.NewBus(log), bootstrap.ConsoleInput{Cfg: config.NewServerConfig("connected"), ServerID: "srv-1",
		Keys: recoverykeys.New(os.Getenv("AGENT_DATA_DIR"), recoverykeys.Of("srv-1")), Log: log})
	if err != nil {
		t.Fatal(err)
	}
	_, pat, err := deps.Authn.CreatePAT(ctx, deps.Console.UserID, "old", nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	<-deps.Console.Closed
	return pat
}
