package enroll

import (
	"bytes"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"winterflow/pkg/cert"
	"winterflow/pkg/crypto"
	"winterflow/pkg/fsutil"
)

// keptKey is a key that was set aside together with its certificate, as the
// installers of older releases did when they enrolled again: a key that was in
// use. One without its certificate proves nothing.
type keptKey struct {
	path string
	pem  []byte
	key  *ecdsa.PrivateKey
}

// keptFiles are the files set aside under base's name, the newest first: the
// names end in a time.
func keptFiles(base string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(base))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var kept []string
	for _, e := range slices.Backward(entries) {
		if strings.HasPrefix(e.Name(), filepath.Base(base)+".old-") {
			kept = append(kept, filepath.Join(filepath.Dir(base), e.Name()))
		}
	}
	return kept, err
}

// keptKeys are the keys set aside beside path, the last one in use first.
func keptKeys(path string) ([]keptKey, error) {
	files, err := keptFiles(path)
	if err != nil {
		return nil, err
	}
	var kept []keptKey
	for _, file := range files {
		crt := certBeside(path, strings.TrimPrefix(file, path))
		if _, err := os.Lstat(crt); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		raw, err := readKept(file)
		if err != nil {
			return nil, err // it may be the one
		}
		key, err := parseKey(raw)
		if err != nil || !cert.IsFor(crt, &key.PublicKey) {
			continue
		}
		kept = append(kept, keptKey{file, raw, key})
	}
	return kept, nil
}

// uidOf is a variable for the tests, which can't give files away.
var uidOf = func(fi fs.FileInfo) uint32 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return st.Uid
}

// readKept reads a key that was set aside. It becomes the service's, so when
// root enrolls it must not be a file the service could not have read: it has
// to be a file, no link, of root or of the folder's owner.
func readKept(path string) ([]byte, error) {
	f, err := fsutil.OpenRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	if uid := uidOf(fi); uid != 0 && uid != uidOf(dir) {
		return nil, fmt.Errorf("%s belongs neither to root nor to the owner of its folder", path)
	}
	return io.ReadAll(f)
}

// certBeside is the certificate of the key at path, set aside with suffix.
func certBeside(path, suffix string) string {
	return filepath.Join(filepath.Dir(path), "agent.crt"+suffix)
}

// openedBy reports whether the key opens a stored secret.
func (s sealed) openedBy(key *ecdsa.PrivateKey) bool {
	return slices.ContainsFunc(s.texts, func(text string) bool {
		_, err := crypto.Decrypt(key, text)
		return err == nil
	})
}

// pick is the kept key that opens a stored secret, the last one in use first;
// nil when none does.
func (s sealed) pick(kept []keptKey) *keptKey {
	for i := range kept {
		if s.openedBy(kept[i].key) {
			return &kept[i]
		}
	}
	return nil
}

// useKept is a key that was set aside, for the place of agent.key.
func useKept(path string, k *keptKey, replace bool) agentKey {
	return agentKey{path: path, key: k.key, kept: k, replace: replace}
}

// rightKey is the key in place, or the one that was set aside for it. The
// installers of older releases made another key before they showed a code: when
// nobody entered it, that one stayed, and it opens nothing. Only a secret that
// opens, or a certificate, tells the two apart.
func rightKey(o options, path string, key *ecdsa.PrivateKey) (agentKey, error) {
	current := agentKey{path: path, key: key}
	if cert.IsFor(certBeside(path, ""), &key.PublicKey) {
		return current, nil // a standalone's: in use until now
	}
	kept, err := keptKeys(path)
	if err != nil {
		return agentKey{}, err
	}
	others := slices.DeleteFunc(kept, func(k keptKey) bool { return k.key.PublicKey.Equal(&key.PublicKey) })
	if len(others) == 0 {
		return current, nil
	}
	stored, err := sealedData(o)
	other := stored.pick(others)
	if stored.openedBy(key) {
		if other != nil {
			fmt.Fprintf(o.out, "Using the key %s. Some of the stored secrets open only with %s.\n", path, other.path)
		}
		return current, nil
	}
	err = errors.Join(err, stored.unread)
	if other != nil && err == nil {
		return useKept(path, other, true), nil
	}
	if last, lerr := lastCertificate(path); lerr == nil && cert.IsFor(last, &key.PublicKey) {
		fmt.Fprintf(o.out, "Using the key %s, the last one in use. An earlier one is kept in %s.\n", path, others[0].path)
		return current, nil
	}
	switch {
	case err != nil:
		return agentKey{}, fmt.Errorf("%s and %s are different keys, and which one opens the secrets stored on this server can't be told: %w. %s", path, others[0].path, err, twoKeysHint)
	case stored.what == "":
		fmt.Fprintf(o.out, "Using the key %s. No stored secret needs the earlier one, kept in %s.\n", path, others[0].path)
		return current, nil
	}
	return agentKey{}, fmt.Errorf("%s and %s are different keys, and which one opens %s can't be told. %s", path, others[0].path, stored.what, twoKeysHint)
}

const twoKeysHint = "Keep the right one as agent.key, move the other to another folder and run this again; or, " + newKeyHint

// lastCertificate is the certificate that was set aside last.
func lastCertificate(path string) (string, error) {
	files, err := keptFiles(certBeside(path, ""))
	if err != nil || len(files) == 0 {
		return "", errors.Join(err, fs.ErrNotExist)
	}
	return files[0], nil
}

// putBack puts a key that was set aside back in its place and says so. That
// does not wait for the code: it is the right key whether or not it comes.
func (k agentKey) putBack(o options) error {
	if k.kept == nil {
		return nil
	}
	if err := installKey(k.path, k.kept.pem, k.replace, time.Now()); err != nil {
		return err
	}
	if raw, err := os.ReadFile(k.path); err != nil || !bytes.Equal(raw, k.kept.pem) {
		return errors.Join(fmt.Errorf("%s is not the key from %s", k.path, k.kept.path), err)
	}
	fmt.Fprintf(o.out, "Using the key from %s, which an installer set aside: it is %s again.\n", k.kept.path, k.path)
	return nil
}
