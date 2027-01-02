package leave

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

// left is a server with a disconnect, and the API it talks to.
func left(t *testing.T, api http.HandlerFunc) *config.ServerConfig {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	data, certs := t.TempDir(), t.TempDir()
	t.Setenv("WINTERFLOW_API_URL", srv.URL+"/")
	t.Setenv("AGENT_DATA_DIR", data)
	t.Setenv("HUB_CERT_DIR", certs)
	t.Setenv("AGENT_ID", "a-leftover")
	if _, _, err := cert.EnsureAgentIdentity(certs, "srv-1"); err != nil {
		t.Fatal(err)
	}
	d := serverstate.Disconnected{ID: "d-1", ServerID: "srv-1", Email: "owner@example.com", PasswordHash: "the-hash", At: time.Now()}
	if err := serverstate.Commit(data, d, filepath.Join(certs, cert.AgentKeyFile)); err != nil {
		t.Fatal(err)
	}
	return config.NewServerConfig("disconnected")
}

func TestTellingTwiceIsHarmless(t *testing.T) {
	var certs string
	var nonces []string
	cfg := left(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ServerID  string `json:"server_id"`
			Timestamp int64  `json:"timestamp"`
			Nonce     string `json:"nonce"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Method != http.MethodPost || r.URL.Path != "/api/v1/agent/disconnect" {
			t.Errorf("%s %s: %v", r.Method, r.URL.Path, err)
		}
		pem, _ := os.ReadFile(filepath.Join(certs, cert.AgentCertFile))
		if err := agentsig.VerifyDisconnect(string(pem), in.ServerID, in.Timestamp, in.Nonce, r.Header.Get(agentsig.Header)); err != nil {
			t.Error(err)
		}
		if in.ServerID != "srv-1" || time.Since(time.Unix(in.Timestamp, 0)).Abs() > time.Minute {
			t.Errorf("asked for %q at %d", in.ServerID, in.Timestamp)
		}
		nonces = append(nonces, in.Nonce)
		_, _ = w.Write([]byte(`{}`))
	})
	certs = cfg.GetHubCertDir()
	for range 2 {
		if err := Tell(context.Background(), cfg); err != nil {
			t.Fatal(err)
		}
	}
	if len(nonces) != 2 || nonces[0] == "" || nonces[0] == nonces[1] {
		t.Errorf("nonces %q", nonces)
	}
}

func TestTellAnswers(t *testing.T) {
	for status, ok := range map[int]bool{200: true, 204: true, 404: true, 401: false, 500: false} {
		cfg := left(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			if status != 204 {
				_, _ = w.Write([]byte(`{"message":"the reason"}`))
			}
		})
		err := Tell(context.Background(), cfg)
		if (err == nil) != ok {
			t.Errorf("%d: %v", status, err)
		}
		if !ok && !strings.Contains(err.Error(), "the reason") {
			t.Errorf("%d doesn't say why: %v", status, err)
		}
	}
}

func TestTellGivesUp(t *testing.T) {
	defer func(d time.Duration) { timeout = d }(timeout)
	timeout = 50 * time.Millisecond
	var asked atomic.Int32
	end := make(chan struct{})
	cfg := left(t, func(http.ResponseWriter, *http.Request) { asked.Add(1); <-end })
	defer close(end)
	began := time.Now()
	if err := Tell(context.Background(), cfg); err == nil || asked.Load() != 1 {
		t.Errorf("%v after %d requests", err, asked.Load())
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
	t.Setenv("AGENT_DATA_DIR", t.TempDir())
	if err := Tell(context.Background(), cfg); err == nil || asked.Load() != 1 {
		t.Errorf("a server that wasn't disconnected: %v, %d requests", err, asked.Load())
	}
}
