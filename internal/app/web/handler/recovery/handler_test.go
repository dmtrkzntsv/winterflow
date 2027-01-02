package recovery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

type failing struct{ err error }

func (f failing) SignIn(context.Context, string, string) (string, int, error) { return "", 0, f.err }

// Whoever's key was used up for nothing is told how to get another one.
func TestRecoverKeySpent(t *testing.T) {
	key, err := recoverykeys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		err   error
		spent bool
	}{
		"spent":     {fmt.Errorf("%w: disk full", bootstrap.ErrKeySpent), true},
		"not spent": {fmt.Errorf("disk full"), false},
	} {
		h := NewHandler(&Deps{Logger: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "fatal"}), Cfg: config.NewServerConfig("connected"),
			Sessions: failing{tt.err}, Reconnected: func() bool { return false }, Command: "sudo /opt/wf/winterflow-agent recovery-key"})
		rec := httptest.NewRecorder()
		h.Recover(rec, httptest.NewRequest("POST", Path, strings.NewReader(`{"key":"`+key+`"}`)))
		const want = "make a new one on the server: sudo /opt/wf/winterflow-agent recovery-key"
		if body := rec.Body.String(); rec.Code != http.StatusServiceUnavailable || strings.Contains(body, want) != tt.spent || strings.Contains(body, "disk full") {
			t.Errorf("%s: %d %s", name, rec.Code, body)
		}
	}
}
