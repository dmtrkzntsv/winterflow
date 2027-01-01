package enroll

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/infra/appsfolder"
	"winterflow/internal/infra/backup/storages"
	"winterflow/pkg/agentsig"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
)

// agentKey is the key to ask a certificate for. It opens every secret stored
// on the server, so the one on disk is used as it is. A new one stays in
// memory (fresh, PEM) until the code was claimed, so that an enrollment that
// comes to nothing leaves the old one in use.
type agentKey struct {
	path  string
	key   *ecdsa.PrivateKey
	fresh []byte
}

// chooseKey is the key in the certificate folder, or a new one where nothing
// needs the old, or the user gives it up with --new-key. It changes nothing.
func chooseKey(ctx context.Context, o options) (agentKey, error) {
	path := filepath.Join(o.certDir, "agent.key")
	// Lstat: a link whose disk is not mounted is a key too.
	_, err := os.Lstat(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return agentKey{}, err
	}
	if !missing && !o.newKey {
		key, err := loadKey(path)
		if errors.Is(err, fs.ErrPermission) {
			return agentKey{}, fmt.Errorf("%s can't be read: permission denied. Run this as the user that owns it", path)
		}
		if err != nil {
			return agentKey{}, fmt.Errorf("%s can't be used: %w. It opens the secrets stored on this server, so it is not replaced. Put a copy of it back, or %s", path, err, newKeyHint)
		}
		return agentKey{path: path, key: key}, nil
	}
	lost, err := sealedData(o)
	if !o.newKey {
		switch {
		case err != nil:
			return agentKey{}, fmt.Errorf("%s is missing, and whether this server has secrets that only it opens can't be checked: %w %s%s", path, err, oldKeyHint(path), newKeyHint)
		case lost != "":
			return agentKey{}, fmt.Errorf("%s is missing. Only that key opens %s. %s%s", path, lost, oldKeyHint(path), newKeyHint)
		}
	} else if !missing || lost != "" || err != nil {
		if err != nil {
			lost = "the secrets stored on this server"
		}
		if err := confirmNewKey(ctx, o, lost); err != nil {
			return agentKey{}, err
		}
	}
	return newAgentKey(path)
}

const newKeyHint = "to go on without those secrets, run this again with --new-key (install-agent.sh: --reenroll --new-key)."

// oldKeyHint says how to get a missing key back, as the start of a sentence
// that newKeyHint ends.
func oldKeyHint(path string) string {
	// The installers of older releases set the key aside when they re-enroll.
	kept, _ := filepath.Glob(path + ".old-*")
	if len(kept) == 0 {
		return "Put a copy of the key back, or "
	}
	// The names end in a time, so the last is the newest.
	return fmt.Sprintf("An earlier key is in %s: rename it to agent.key and run this again, or ", kept[len(kept)-1])
}

// confirmNewKey says what a new key makes unreadable, and asks.
func confirmNewKey(ctx context.Context, o options, lost string) error {
	if o.yes {
		return nil
	}
	if !o.terminal {
		return errors.New("--new-key makes the secrets stored on this server unreadable; to do that without a terminal to ask on, add --yes")
	}
	if lost == "" {
		lost = "anything sealed for the old one"
	}
	fmt.Fprintf(o.out, "A new key can't open %s: they have to be entered again.\nThe old key, if there is one, is kept as agent.key.old-<time>.\nMake a new key? [y/N] ", lost)
	answer := make(chan string, 1)
	go func() { // a read can't be interrupted, Ctrl-C must work
		line, _ := bufio.NewReader(o.in).ReadString('\n')
		answer <- line
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case line := <-answer:
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return nil
		}
		return errors.New("Nothing was changed.")
	}
}

// loadKey reads a key the API signs and secrets are sealed for.
func loadKey(path string) (*ecdsa.PrivateKey, error) {
	key, err := agentsig.LoadKey(path)
	if err != nil {
		return nil, err
	}
	if key.Curve != elliptic.P256() {
		return nil, errors.New("key is not P-256")
	}
	return key, nil
}

func newAgentKey(path string) (agentKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return agentKey{}, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return agentKey{}, err
	}
	return agentKey{path: path, key: key, fresh: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})}, nil
}

// request is the PEM certificate request for the key.
func (k agentKey) request(hostname string) (string, error) {
	if hostname == "" {
		hostname = "winterflow-agent"
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: hostname},
	}, k.key)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})), nil
}

// installKey writes a new key to path. A key that is there is set aside as
// path.old-<time> when replace says so, else it is an error: it came while the
// code was waited for. The new key is on disk before the old one moves, and
// the old one goes back when the new one can't take its place.
func installKey(path string, key []byte, replace bool, now time.Time) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent.key-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone after the rename
	_, err = tmp.Write(key)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	kept := ""
	if _, err := os.Lstat(path); err == nil {
		if !replace {
			return fmt.Errorf("%s was put there meanwhile and is not replaced; run this again to use it", path)
		}
		if kept, err = freeName(path + ".old-" + now.UTC().Format("20060102T150405Z")); err != nil {
			return err
		}
		if err := os.Rename(path, kept); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		if kept != "" {
			err = errors.Join(err, os.Rename(kept, path))
		}
		return err
	}
	fsutil.SyncDir(filepath.Dir(path))
	return nil
}

// freeName is name, or with -2, -3, ... after it when that is taken.
func freeName(name string) (string, error) {
	for n, try := 2, name; ; n++ {
		if _, err := os.Lstat(try); errors.Is(err, fs.ErrNotExist) {
			return try, nil
		} else if err != nil {
			return "", err
		}
		try = fmt.Sprintf("%s-%d", name, n)
	}
}

// sealedData names what is stored on the server that only its key opens, ""
// for nothing. Registry passwords and the keys of uploaded certificates are
// sealed only on their way here, and the cloud sends the tunnel's token again.
func sealedData(o options) (string, error) {
	// appsfolder finds the apps and their marks through the configuration.
	_ = os.Setenv("AGENT_DATA_DIR", o.dataDir)
	_ = os.Setenv("HUB_CERT_DIR", o.certDir)
	apps, err := appsfolder.Read(config.NewServerConfig("connected"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	stores, unreadable, err := storages.NewRegistry(filepath.Join(o.dataDir, "storages")).ListPartial()
	if err != nil {
		return "", err
	}
	shared, err := sharedSecrets(filepath.Join(o.dataDir, "vars", "snapshot.json"))
	if err != nil {
		return "", err
	}
	var found []string
	if n := len(apps.Apps); n > 0 {
		found = append(found, "the secrets of "+plural(n, "app", "apps"))
	}
	if n := len(stores) + len(unreadable); n > 0 {
		found = append(found, "the secrets of "+plural(n, "storage", "storages"))
	}
	if shared > 0 {
		found = append(found, plural(shared, "shared secret", "shared secrets"))
	}
	if n := len(found); n > 1 {
		return strings.Join(found[:n-1], ", ") + " and " + found[n-1], nil
	}
	return strings.Join(found, ""), nil
}

// sharedSecrets counts the organization's and the server's secrets in the
// agent's copy. With another key the cloud drops its own copies for this server.
func sharedSecrets(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var snap command.SyncVarsRequest
	if err := json.Unmarshal(raw, &snap); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	n := 0
	for _, list := range [][]command.SharedVar{snap.Org, snap.Server} {
		for _, v := range list {
			if v.IsSecret && v.Ciphertext != "" {
				n++
			}
		}
	}
	return n, nil
}
