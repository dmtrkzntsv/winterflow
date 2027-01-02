package agentleave

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"winterflow/internal/domain/model"
	"winterflow/internal/domain/usecase/agentauth"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/logger"
)

var now = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// fakeServers holds srv-1's certificate; left counts the disconnects.
type fakeServers struct {
	cert map[string]string
	left int
	err  error
}

func (f *fakeServers) LeaveCertificate(_ context.Context, id string) (string, error) {
	c, ok := f.cert[id]
	if !ok {
		return "", model.ErrNotFound
	}
	return c, nil
}

func (f *fakeServers) DisconnectServer(_ context.Context, id string) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	f.left++
	return f.left == 1, nil
}

func (f *fakeServers) GetServerUserIDs(context.Context, string) ([]string, error) {
	return []string{"u1", "u2"}, nil
}

// calls records what the leave told the rest of the API.
type calls struct {
	got       []string
	revokeErr error
}

func (c *calls) Revoke(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	c.got = append(c.got, "revoke "+id)
	return c.revokeErr
}
func (c *calls) Forget(id string) { c.got = append(c.got, "forget "+id) }
func (c *calls) Wake()            { c.got = append(c.got, "wake") }
func (c *calls) Publish(userID string, n model.Notification) {
	if p, ok := n.Payload.(model.ServerSettingsPayload); ok && n.Type == model.NotificationServerSettings {
		c.got = append(c.got, "tell "+userID+" "+p.ServerID)
	}
}

func newKeyCert(t *testing.T, notAfter time.Time) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "srv-1"}, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func newCase(t *testing.T) (*UseCase, *fakeServers, *calls, *ecdsa.PrivateKey) {
	t.Helper()
	key, cert := newKeyCert(t, now.Add(time.Hour))
	s, c := &fakeServers{cert: map[string]string{"srv-1": cert}}, &calls{}
	uc := New(Deps{Servers: s, Revoker: c, Caches: []Cache{c}, Publishing: c, Notifications: c,
		Log: logger.NewLogger(logger.LoggerConfiguration{LogLevel: "fatal"})})
	uc.now = func() time.Time { return now }
	return uc, s, c, key
}

func sign(t *testing.T, key *ecdsa.PrivateKey, id string, ts int64, nonce string) string {
	t.Helper()
	sig, err := agentsig.SignDisconnect(key, id, ts, nonce)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func TestDisconnect(t *testing.T) {
	uc, s, c, key := newCase(t)
	ts := now.Unix()
	// The agent hung up: what follows the stored date is done all the same.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := uc.Disconnect(ctx, "srv-1", ts, "n", sign(t, key, "srv-1", ts, "n")); err != nil {
		t.Fatal(err)
	}
	want := []string{"revoke srv-1", "forget srv-1", "wake", "tell u1 srv-1", "tell u2 srv-1"}
	if s.left != 1 || !slices.Equal(c.got, want) {
		t.Fatalf("left %d, calls %v", s.left, c.got)
	}
}

// Nobody but the holder of that server's key changes or learns anything.
func TestDisconnectRefused(t *testing.T) {
	ts := now.Unix()
	stranger, _ := newKeyCert(t, now.Add(time.Hour))
	for name, tc := range map[string]struct {
		ask  func(key *ecdsa.PrivateKey) (id string, ts int64, sig string)
		want error
	}{
		"unknown server": {func(k *ecdsa.PrivateKey) (string, int64, string) {
			return "srv-2", ts, sign(t, k, "srv-2", ts, "n")
		}, agentauth.ErrUnauthorized},
		"foreign key": {func(*ecdsa.PrivateKey) (string, int64, string) {
			return "srv-1", ts, sign(t, stranger, "srv-1", ts, "n")
		}, agentauth.ErrUnauthorized},
		"foreign key, old timestamp": {func(*ecdsa.PrivateKey) (string, int64, string) {
			return "srv-1", ts - 3600, sign(t, stranger, "srv-1", ts-3600, "n")
		}, agentauth.ErrUnauthorized},
		"old timestamp": {func(k *ecdsa.PrivateKey) (string, int64, string) {
			return "srv-1", ts - 301, sign(t, k, "srv-1", ts-301, "n")
		}, agentauth.ErrStaleRequest},
		"timestamp ahead": {func(k *ecdsa.PrivateKey) (string, int64, string) {
			return "srv-1", ts + 301, sign(t, k, "srv-1", ts+301, "n")
		}, agentauth.ErrStaleRequest},
	} {
		t.Run(name, func(t *testing.T) {
			uc, s, c, key := newCase(t)
			id, at, sig := tc.ask(key)
			if err := uc.Disconnect(t.Context(), id, at, "n", sig); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if s.left != 0 || len(c.got) != 0 {
				t.Fatalf("left %d, calls %v", s.left, c.got)
			}
		})
	}
}

// A signature made to ask for the hub's address takes no server out.
func TestHubSignatureDoesNotDisconnect(t *testing.T) {
	uc, s, _, key := newCase(t)
	ts := now.Unix()
	sig, err := agentsig.Sign(key, agentsig.Payload("srv-1", ts, "n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := uc.Disconnect(t.Context(), "srv-1", ts, "n", sig); !errors.Is(err, agentauth.ErrUnauthorized) || s.left != 0 {
		t.Fatalf("err = %v, left %d", err, s.left)
	}
}

func TestExpiredCertificateIsRefused(t *testing.T) {
	uc, s, _, _ := newCase(t)
	key, cert := newKeyCert(t, now.Add(-time.Second))
	s.cert["srv-1"] = cert
	ts := now.Unix()
	if err := uc.Disconnect(t.Context(), "srv-1", ts, "n", sign(t, key, "srv-1", ts, "n")); !errors.Is(err, agentauth.ErrUnauthorized) || s.left != 0 {
		t.Fatalf("err = %v, left %d", err, s.left)
	}
}

// The agent repeats a request whose answer it did not get: it succeeds, and
// the hubs are told again, since the first time may have been what failed.
func TestDisconnectTwice(t *testing.T) {
	uc, s, c, key := newCase(t)
	c.revokeErr = errors.New("redis: boom")
	ts := now.Unix()
	for range 2 {
		if err := uc.Disconnect(t.Context(), "srv-1", ts, "n", sign(t, key, "srv-1", ts, "n")); err != nil {
			t.Fatal(err)
		}
	}
	revokes := 0
	for _, g := range c.got {
		if g == "revoke srv-1" {
			revokes++
		}
	}
	if s.left != 2 || revokes != 2 {
		t.Fatalf("left %d, calls %v", s.left, c.got)
	}
}

func TestDisconnectStoreFailure(t *testing.T) {
	uc, s, c, key := newCase(t)
	ts := now.Unix()
	sig := sign(t, key, "srv-1", ts, "n")
	s.err = errors.New("boom")
	if err := uc.Disconnect(t.Context(), "srv-1", ts, "n", sig); err == nil || errors.Is(err, agentauth.ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
	// Removed between the look-up and the write: as an unknown server.
	s.err = model.ErrNotFound
	if err := uc.Disconnect(t.Context(), "srv-1", ts, "n", sig); !errors.Is(err, agentauth.ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
	if len(c.got) != 0 {
		t.Fatalf("calls %v", c.got)
	}
}
