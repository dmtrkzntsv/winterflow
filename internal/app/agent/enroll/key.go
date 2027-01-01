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
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	// kept is the key to put in this place first, if it was set aside; replace
	// says that another key is there, which is then set aside itself.
	kept    *keptKey
	replace bool
}

// chooseKey is the key that opens what is stored here, or a new one where
// there is nothing, or the user gives the old one up with --new-key. It
// changes nothing.
func chooseKey(ctx context.Context, o options) (agentKey, error) {
	path := filepath.Join(o.certDir, "agent.key")
	// Lstat: a link whose disk is not mounted is a key too.
	_, err := os.Lstat(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return agentKey{}, err
	}
	if !o.newKey {
		return rightKey(o, path, missing)
	}
	stored := sealedData(o)
	lost := stored.what
	if stored.unread != nil {
		lost = allSecrets
	}
	if !missing || lost != "" {
		if err := confirmNewKey(ctx, o, lost); err != nil {
			return agentKey{}, err
		}
	}
	return newAgentKey(path)
}

// allSecrets are the stored secrets where it isn't known which there are.
const allSecrets = "the secrets stored on this server"

const newKeyHint = "to go on without those secrets, run this again with --new-key (install-agent.sh: --reenroll --new-key)."

// oldKeyHint says how to get a missing key back, as the start of a sentence
// that newKeyHint ends.
func oldKeyHint(path string) string {
	// The installers of older releases set the key aside when they re-enroll.
	kept, _ := keptFiles(path)
	if len(kept) == 0 {
		return "Put a copy of the key back, or "
	}
	return fmt.Sprintf("An earlier key is in %s: rename it to agent.key and run this again, or ", kept[0])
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

// Variables for the tests.
var (
	moveNew    = fsutil.MoveNew
	matchOwner = fsutil.MatchOwner
)

// loadKey reads a key the API signs and secrets are sealed for.
func loadKey(path string) (*ecdsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseKey(raw)
}

func parseKey(raw []byte) (*ecdsa.PrivateKey, error) {
	key, err := agentsig.ParseKey(raw)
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

// installKey writes a key to path. A key that is there is set aside as
// path.old-<time> when replace says so, else it is an error: it came while the
// code was waited for. The new key is on disk before the old one moves, no
// step can overwrite a key, and the old one goes back when the new one can't
// take its place.
func installKey(path string, key []byte, replace bool, now time.Time) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent.key-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // gone once it has its name
	_, err = tmp.Write(key)
	if err == nil {
		err = matchOwner(tmp)
	}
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
	if replace {
		if kept, err = setAside(path, now); err != nil {
			return err
		}
	}
	if err := moveNew(tmp.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s was put there meanwhile and is not replaced; run this again to use it", path)
		}
		if kept != "" {
			if back := moveNew(kept, path); back != nil {
				return fmt.Errorf("%w; the old key is in %s: %w", err, kept, back)
			}
		}
		return err
	}
	fsutil.SyncDir(filepath.Dir(path))
	return nil
}

// setAside moves the key at path to path.old-<time>, with -2, -3, ... after it
// when that is taken, and answers the name; "" when there is no key.
func setAside(path string, now time.Time) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	// Somebody may have put it there readable for all. Not being allowed to
	// change that is no reason to stop.
	if f, err := fsutil.OpenRegular(path); err == nil {
		_ = f.Chmod(0o600)
		f.Close()
	}
	base := path + ".old-" + now.UTC().Format("20060102T150405Z")
	for n, name := 2, base; ; n++ {
		err := moveNew(path, name)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		name = fmt.Sprintf("%s-%d", base, n)
	}
}

// sealed is what is stored on the server that only its key opens.
type sealed struct {
	what  string   // in words, "" for nothing
	texts []string // the ciphertexts that could be read
	// unread says why there may be more of it.
	unread error
}

// sealedData finds what is stored on the server that only its key opens. What
// can't be read is in unread, never left out.
// Registry passwords and the keys of uploaded certificates are sealed only on
// their way here, and the cloud sends the tunnel's token again.
func sealedData(o options) sealed {
	// appsfolder finds the apps and their marks through the configuration.
	_ = os.Setenv("AGENT_DATA_DIR", o.dataDir)
	_ = os.Setenv("HUB_CERT_DIR", o.certDir)
	cfg := config.NewServerConfig("connected")
	storesDir := filepath.Join(o.dataDir, "storages")

	apps, appsErr := appsfolder.Read(cfg)
	if errors.Is(appsErr, fs.ErrNotExist) {
		appsErr = notThere(cfg.GetAppsDataDir())
	}
	stores, unreadable, storesErr := storages.NewRegistry(storesDir).ListPartial()
	if storesErr == nil {
		storesErr = notThere(storesDir)
	}
	if len(unreadable) > 0 {
		storesErr = errors.Join(storesErr, fmt.Errorf("storages that can't be read: %s", strings.Join(unreadable, ", ")))
	}
	shared, sharedErr := sharedSecrets(filepath.Join(o.dataDir, "vars", "snapshot.json"))

	found := sealed{unread: errors.Join(appsErr, storesErr, sharedErr)}
	for _, app := range apps.Apps {
		texts, err := appSecrets(filepath.Join(cfg.GetAppsDataDir(), app.Name(), ".winterflow", "secrets.json"))
		found.texts = append(found.texts, texts...)
		found.unread = errors.Join(found.unread, err)
	}
	for _, s := range stores {
		if s.S3 != nil {
			found.texts = append(found.texts, s.S3.SecretAccessKey)
		}
	}
	found.texts = append(found.texts, shared...)
	found.texts = slices.DeleteFunc(found.texts, func(text string) bool { return text == "" })

	var words []string
	if n := len(apps.Apps); n > 0 {
		words = append(words, "the secrets of "+plural(n, "app", "apps"))
	}
	if n := len(stores) + len(unreadable); n > 0 {
		words = append(words, "the secrets of "+plural(n, "storage", "storages"))
	}
	if n := len(shared); n > 0 {
		words = append(words, plural(n, "shared secret", "shared secrets"))
	}
	found.what = inWords(words)
	return found
}

// inWords is "a, b and c".
func inWords(items []string) string {
	n := len(items)
	if n < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:n-1], ", ") + " and " + items[n-1]
}

// notThere is nil when path exists, or nothing says that it should: an error
// means that it is, or is below, a link to something that is not there, such
// as a disk that is not mounted.
func notThere(path string) error {
	for {
		_, err := os.Lstat(path)
		if err == nil {
			_, err = os.Stat(path)
			return err
		}
		if up := filepath.Dir(path); errors.Is(err, fs.ErrNotExist) && up != path {
			path = up
			continue
		}
		return err
	}
}

// appSecrets are the ciphertexts in an app's secrets.json.
func appSecrets(path string) ([]string, error) {
	var stored struct {
		Variables   map[string]string `json:"variables"`
		Files       map[string]string `json:"files"`
		SourceToken string            `json:"source_token"`
	}
	if err := readJSON(path, &stored); err != nil {
		return nil, err
	}
	texts := slices.Collect(maps.Values(stored.Variables))
	texts = slices.AppendSeq(texts, maps.Values(stored.Files))
	return append(texts, stored.SourceToken), nil
}

// sharedSecrets are the organization's and the server's secrets in the agent's
// copy. With another key the cloud drops its own copies for this server.
func sharedSecrets(path string) ([]string, error) {
	var snap command.SyncVarsRequest
	if err := readJSON(path, &snap); err != nil {
		return nil, err
	}
	var texts []string
	for _, v := range slices.Concat(snap.Org, snap.Server) {
		if v.IsSecret && v.Ciphertext != "" {
			texts = append(texts, v.Ciphertext)
		}
	}
	return texts, nil
}

// readJSON reads the file at path into v, and leaves v when there is none.
func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return notThere(path)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
