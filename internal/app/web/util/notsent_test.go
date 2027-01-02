package util

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"winterflow/internal/domain/model"
)

func TestNotSent(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		want   string
	}{
		"left the cloud":  {fmt.Errorf("dispatch: %w", model.ErrServerDisconnected), http.StatusConflict, model.ErrServerDisconnected.Error()},
		"another failure": {errors.New("redis: boom"), http.StatusServiceUnavailable, "failed to run command"},
	} {
		w := httptest.NewRecorder()
		NotSent(w, tc.err, http.StatusServiceUnavailable, "failed to run command")
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"`+tc.want+`"`) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}
