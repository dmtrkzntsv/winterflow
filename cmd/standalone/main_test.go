package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"winterflow/pkg/config"
	"winterflow/pkg/logger"
)

// lockedBuffer is a log the test reads while goroutines write it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// removeAtEnd removes dir, a folder the agent writes in, after the test. The
// agent's goroutines end by themselves shortly after the test's stop, and
// one may still write, or make the folder again, while it is removed: it is
// removed until it stays away for 50 ms. Call it after the last t.Setenv, so
// that the real environment is back only once they have ended.
func removeAtEnd(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		for gone, tries := 0, 0; gone < 5; tries++ {
			if tries == 200 {
				t.Errorf("%s can't be removed", dir)
				return
			}
			if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
				gone++
			} else {
				gone = 0
				_ = os.RemoveAll(dir)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// WEB_PORT=0 runs the agent alone: no database, no API, a warning that says
// so, and a stop that returns.
func TestRunWithoutWebPort(t *testing.T) {
	bin := t.TempDir()
	dir, err := os.MkdirTemp("", "winterflow-test-")
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(bin, "calls")
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\necho \"$*\" >>"+calls+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dbFile := filepath.Join(dir, "winterflow.sqlite")
	for name, value := range map[string]string{
		"PATH":            bin,
		"DOCKER_HOST":     "unix://" + filepath.Join(bin, "none.sock"),
		"AGENT_DATA_DIR":  filepath.Join(dir, "data"),
		"HUB_CERT_DIR":    filepath.Join(dir, "certs"),
		"DATABASE_URL":    "sqlite://" + dbFile,
		"INGRESS_ENABLED": "false",
		"WEB_PORT":        "0",
		"API_PORT":        "",
	} {
		t.Setenv(name, value)
	}
	removeAtEnd(t, dir)
	logs := &lockedBuffer{}
	log := &logger.Logger{Logger: slog.New(slog.NewTextHandler(logs, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, config.NewServerConfig("standalone"), log)
	}()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), "Winterflow is running without the web UI."); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the agent did not start:\n%s", logs.String())
		}
	}
	select {
	case <-done:
		t.Fatalf("run returned before the stop:\n%s", logs.String())
	default:
	}
	if !strings.Contains(logs.String(), "level=WARN msg=\"WEB_PORT=0 switches the web UI off") {
		t.Errorf("no warning:\n%s", logs.String())
	}
	// The agent's own work goes on: the status reporter, which Run starts,
	// asks Docker for every app's containers.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if raw, _ := os.ReadFile(calls); strings.Contains(string(raw), "ps --all --no-trunc") {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("no status report; docker calls:\n%s", raw)
		}
	}
	if _, err := os.Stat(dbFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a database was made: %v", err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the stop")
	}
}
