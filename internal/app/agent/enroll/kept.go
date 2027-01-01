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
	key  *ecdsa.PrivateKey // nil when it, or its certificate, can't be read
	err  error             // why not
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

// keptKeys are the keys set aside beside path, the last one in use first. Each
// is there once, and not when it is the one in place. One that can't be read
// may be the right one, so it is there too. The error says why there may be
// more.
func keptKeys(path string, inPlace *ecdsa.PrivateKey) ([]keptKey, error) {
	files, err := keptFiles(path)
	var kept []keptKey
	for _, file := range files {
		crt := certBeside(path, strings.TrimPrefix(file, path))
		if _, err := os.Lstat(crt); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		k, belongs, err := readPair(file, crt)
		if err != nil {
			kept = append(kept, keptKey{path: file, err: err})
			continue
		}
		known := inPlace != nil && k.key.Equal(inPlace) ||
			slices.ContainsFunc(kept, func(other keptKey) bool { return other.key != nil && other.key.Equal(k.key) })
		if belongs && !known {
			kept = append(kept, k)
		}
	}
	return kept, err
}

// readPair reads a key that was set aside, and whether crt is for it.
func readPair(file, crt string) (k keptKey, belongs bool, err error) {
	raw, err := readKept(file)
	if err != nil {
		return k, false, err
	}
	key, err := parseKey(raw)
	if err != nil {
		return k, false, fmt.Errorf("%s: %w", file, err)
	}
	belongs, err = cert.IsFor(crt, &key.PublicKey)
	return keptKey{path: file, pem: raw, key: key}, belongs, err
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

// openedBy counts the stored secrets that the key opens.
func (s sealed) openedBy(key *ecdsa.PrivateKey) int {
	n := 0
	for _, text := range s.texts {
		if _, err := crypto.Decrypt(key, text); err == nil {
			n++
		}
	}
	return n
}

// keyState is what is known about a key.
type keyState int

const (
	keyMissing    keyState = iota
	keyUnreadable          // or broken
	keyOpens               // it opens a stored secret
	keyInUse               // opens none, but the last certificate is for it
	keyOpensNone
)

// keyFacts is what decides which key to use.
type keyFacts struct {
	inPlace keyState
	// kept are the keys that were in use and set aside, the last one first:
	// keyUnreadable, keyOpens or keyOpensNone.
	kept     []keyState
	stored   bool // there is data that may hold secrets
	secrets  bool // there are ciphertexts
	dataRead bool // all of it, and which keys there are
}

type decision int

const (
	refuse decision = iota
	useInPlace
	makeNew
	takeBack // the kept key with the number answered
)

// decide says which key to ask a certificate for. Installers of older releases
// set the key aside and made another before they showed a code. When nobody
// entered it, that one stayed, and it opens nothing. So a key is right when it
// opens a secret. Where no secret exists, the last one that was enrolled and
// can be read is, and a new one does where nothing is stored. Otherwise what
// could not be read speaks for no key: then the user has to tell.
func decide(f keyFacts) (decision, int) {
	opens := slices.Index(f.kept, keyOpens)
	readable := slices.IndexFunc(f.kept, func(k keyState) bool { return k != keyUnreadable })
	allRead := f.dataRead && !slices.Contains(f.kept, keyUnreadable)
	noSecrets := f.dataRead && !f.secrets
	switch {
	case f.inPlace == keyUnreadable:
		return refuse, 0
	case f.inPlace == keyOpens:
		return useInPlace, 0
	case len(f.kept) == 0 && f.inPlace != keyMissing:
		return useInPlace, 0 // no other to choose
	case allRead && opens >= 0:
		return takeBack, opens
	case f.inPlace == keyInUse:
		return useInPlace, 0
	case noSecrets && readable >= 0:
		return takeBack, readable
	case noSecrets && f.inPlace != keyMissing:
		return useInPlace, 0
	case noSecrets && !f.stored:
		return makeNew, 0
	case f.inPlace == keyMissing && opens == 0:
		return takeBack, 0
	case f.inPlace == keyMissing && len(f.kept) == 1 && f.kept[0] == keyOpensNone && !f.secrets:
		return takeBack, 0
	}
	return refuse, 0
}

// rightKey finds the key to use and says what the user should know about it.
func rightKey(o options, path string, missing bool) (agentKey, error) {
	var key *ecdsa.PrivateKey
	var keyErr error
	if !missing {
		key, keyErr = loadKey(path)
	}
	stored := sealedData(o)
	kept, err := keptKeys(path, key)
	stored.unread = errors.Join(stored.unread, err)

	facts := keyFacts{stored: stored.what != "", secrets: len(stored.texts) > 0, dataRead: stored.unread == nil}
	switch {
	case missing:
		facts.inPlace = keyMissing
	case keyErr != nil:
		facts.inPlace = keyUnreadable
	case stored.openedBy(key) > 0:
		facts.inPlace = keyOpens
	case inUse(path, key):
		facts.inPlace = keyInUse
	default:
		facts.inPlace = keyOpensNone
	}
	for _, k := range kept {
		state := keyOpensNone
		if k.key == nil {
			state = keyUnreadable
		} else if stored.openedBy(k.key) > 0 {
			state = keyOpens
		}
		facts.kept = append(facts.kept, state)
	}

	verdict, n := decide(facts)
	if verdict != refuse && facts.inPlace != keyOpens {
		for _, k := range kept {
			if k.err != nil {
				fmt.Fprintf(o.out, "The key %s was passed over, it can't be read: %v\n", k.path, k.err)
			}
		}
	}
	switch verdict {
	case useInPlace:
		if facts.inPlace == keyInUse && len(kept) > 0 {
			fmt.Fprintf(o.out, "Using the key %s, the last one in use. An earlier one is kept in %s.\n", path, kept[0].path)
		}
		stored.sayUnopened(o, path, key, kept)
		return agentKey{path: path, key: key}, nil
	case makeNew:
		return newAgentKey(path)
	case takeBack:
		k := &kept[n]
		if stored.unread != nil {
			fmt.Fprintf(o.out, "Whether %s opens all the secrets stored on this server can't be checked: %v\n", k.path, stored.unread)
		}
		stored.sayUnopened(o, k.path, k.key, kept)
		return agentKey{path: path, key: k.key, kept: k, replace: !missing}, nil
	}
	switch {
	case errors.Is(keyErr, fs.ErrPermission):
		return agentKey{}, fmt.Errorf("%s can't be read: permission denied. Run this as the user that owns it", path)
	case keyErr != nil:
		return agentKey{}, fmt.Errorf("%s can't be used: %w. It opens the secrets stored on this server, so it is not replaced. %s %s", path, keyErr, oldKeyHint(path), newKeyHint)
	}
	return agentKey{}, stored.refusal(path, missing, kept)
}

// sayUnopened says how many of the secrets the key in file does not open, and
// which of the others opens some of them.
func (s sealed) sayUnopened(o options, file string, key *ecdsa.PrivateKey, others []keptKey) {
	rest := sealed{}
	for _, text := range s.texts {
		if _, err := crypto.Decrypt(key, text); err != nil {
			rest.texts = append(rest.texts, text)
		}
	}
	if len(rest.texts) == 0 {
		return
	}
	fmt.Fprintf(o.out, "The key %s can't open %d of %s.", file, len(rest.texts), plural(len(s.texts), "stored secret", "stored secrets"))
	for _, k := range others {
		if k.key == nil {
			continue
		}
		if n := rest.openedBy(k.key); n > 0 {
			fmt.Fprintf(o.out, " %d of them can be opened with %s.", n, k.path)
		}
	}
	fmt.Fprintln(o.out)
}

// refusal says why no key can be taken, and what to do.
func (s sealed) refusal(path string, missing bool, kept []keptKey) error {
	what := s.what
	if what == "" {
		what = allSecrets
	}
	if len(kept) == 0 {
		if s.what == "" {
			return fmt.Errorf("%s is missing, and whether this server has secrets that only it opens can't be checked: %w. %s %s", path, s.unread, oldKeyHint(path), newKeyHint)
		}
		if s.unread != nil {
			what += fmt.Sprintf(" (and not everything can be read: %v)", s.unread)
		}
		return fmt.Errorf("%s is missing. Only that key opens %s. %s %s", path, what, oldKeyHint(path), newKeyHint)
	}
	var files []string
	start, unread := "", s.unread
	if missing {
		start = path + " is missing. "
	} else {
		files = append(files, path)
	}
	for _, k := range kept {
		files = append(files, k.path)
		unread = errors.Join(unread, k.err)
	}
	names := inWords(files)
	hint := "If you know the right key, name it agent.key, move the others to another folder and run this again. " + newKeyHint
	if len(files) == 1 {
		hint = "To use it anyway, rename it to agent.key and run this again. " + newKeyHint
	}
	switch {
	case unread != nil && len(files) == 1:
		return fmt.Errorf("%sWhether %s opens %s can't be told: %w. Mend that and run this again. %s", start, names, what, unread, hint)
	case unread != nil:
		return fmt.Errorf("%sWhich of %s opens %s can't be told: %w. Mend that and run this again. %s", start, names, what, unread, hint)
	case len(files) == 1:
		return fmt.Errorf("%s%s does not open %s. %s", start, names, what, hint)
	}
	return fmt.Errorf("%sNone of %s opens %s. %s", start, names, what, hint)
}

// inUse reports whether the last certificate is for the key: the one in place,
// which a standalone signed itself, or the one that was set aside last.
func inUse(path string, key *ecdsa.PrivateKey) bool {
	if ok, _ := cert.IsFor(certBeside(path, ""), &key.PublicKey); ok {
		return true
	}
	last, err := lastCertificate(path)
	if err != nil {
		return false
	}
	ok, _ := cert.IsFor(last, &key.PublicKey)
	return ok
}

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
