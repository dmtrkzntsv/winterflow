package recoverykeys

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"winterflow/pkg/fsutil"
)

const (
	// MaxUsable is how many keys that still open a server it can have.
	MaxUsable = 20

	fileName = "recovery-keys.json"
	// lockName is never replaced: every process locks the same file.
	lockName = "recovery-keys.lock"

	// File and LockFile are those names, in the agent's data folder.
	File     = fileName
	LockFile = lockName

	// tempPattern names the files written before they take fileName's place.
	tempPattern = ".recovery-keys-*.tmp"

	// maxFile bounds what is read. Create stops at half of it, so that what
	// is written later always fits.
	maxFile  = 1 << 20
	lockWait = 5 * time.Second
	// settled is how old a file must be for its stamp to tell it from the
	// next one written. It is far more than any file system's clock tick.
	settled = 2 * time.Second
)

var (
	ErrNoKey   = errors.New("This recovery key does not exist or was already used.")
	ErrTooMany = errors.New("This server already has 20 unused recovery keys. Delete one first.")
	ErrExists  = errors.New("This recovery key was already added.")
	ErrIDTaken = errors.New("This server already has another recovery key with the same id. Make a new one.")
	ErrNoID    = errors.New("This server has no recovery key with this id.")
	// ErrSignedOut: a key made now would be nobody's.
	ErrSignedOut = errors.New("The recovery key you signed in with was deleted. Sign in with another one first.")
	ErrBusy      = errors.New("The recovery keys are in use. Try again in a moment.")
	ErrNoServer  = errors.New("This server's id is not known, because its certificate is missing or damaged. Without it a recovery key opens nothing.")

	// errDamaged never says what was read: it could be anything root was led to.
	errDamaged = errors.New("The recovery key file is damaged.")
	errFull    = errors.New("The recovery key file is full. Delete some keys first.")
	errInvalid = errors.New("A recovery key needs an id and the SHA-256 of the key.")
)

// Key is one recovery key as stored: never the key itself.
type Key struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Hash   string `json:"hash"`
	MadeBy string `json:"made_by"`
	// MadeByID is the id of the cloud's user whose key it is, "" for one made
	// with the command. MadeBy is only what people see.
	MadeByID string `json:"made_by_id"`
	// ServerID is the id the server had when the key was made, set by Create.
	// Under another one, as after the server was connected again, the key
	// opens nothing and is not shown.
	ServerID string `json:"server_id"`
	// Gen is made by Create and is what sessions carry, so that a key made
	// again under the same id revives none.
	Gen       string    `json:"gen"`
	CreatedAt time.Time `json:"created_at"`
	// UsedAt is set once the key opens nothing any more.
	UsedAt *time.Time `json:"used_at,omitempty"`
	// HeldAt is only read: earlier builds kept the server's last key working
	// and set this instead of UsedAt. To read it is a used key.
	HeldAt *time.Time `json:"held_at,omitempty"`
}

// of reports whether it is a key of the server with that id.
func (k Key) of(serverID string) bool { return serverID != "" && k.ServerID == serverID }

type file struct {
	Keys []Key `json:"keys"`
}

// Store is the keys of one server id. The agent's process and the command line
// each have their own on the same folder. The file may hold keys of an earlier
// id too. To everything but Clear and DropOthers these are not there, but they
// are kept: a process from before the server was connected again may still use
// them, and the other way round its changes must not cost the new id its keys.
type Store struct {
	path     string
	lockPath string
	serverID func() string
	wait     time.Duration
	now      func() time.Time

	// mu guards the cache of summary only; the file is guarded by the lock file.
	mu     sync.Mutex
	cached stamp
	last   *summary
}

// summary is what is asked often: every key by its Gen, and whether any still
// opens the server.
type summary struct {
	gens   map[string]bool
	usable bool
}

// stamp tells one written file from another.
type stamp struct {
	mtime int64
	size  int64
	inode uint64
}

func stampOf(fi fs.FileInfo) stamp {
	s := stamp{mtime: fi.ModTime().UnixNano(), size: fi.Size()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.inode = st.Ino
	}
	return s
}

// Of is the id of a server that is known, for New.
func Of(serverID string) func() string { return func() string { return serverID } }

// New is the store in the agent's data folder for the keys of the server with
// the id that serverID answers, "" while it isn't known. It touches nothing yet.
func New(dataDir string, serverID func() string) *Store {
	return &Store{
		path:     filepath.Join(dataDir, fileName),
		lockPath: filepath.Join(dataDir, lockName),
		serverID: serverID,
		wait:     lockWait,
		now:      time.Now,
	}
}

// List answers every key, used ones included, in the order they were made.
func (s *Store) List() ([]Key, error) {
	id := s.serverID()
	var keys []Key
	err := s.locked(func() (err error) {
		keys, _, err = s.read()
		keys = slices.DeleteFunc(keys, func(k Key) bool { return !k.of(id) })
		return err
	})
	return keys, err
}

// Create adds a key from its id, label, hash and maker. Its Gen and ServerID are
// set here and it is unused, whatever k says. The same id and hash again changes
// nothing and is no error: the caller did not hear of the first time.
func (s *Store) Create(k Key) error { return s.create(k, nil) }

// CreateSignedIn is Create for a session in the local UI. Its key, named by Gen,
// says who makes this one, whatever k says: somebody removed from the
// organization must not keep a key under another name. ErrSignedOut when the
// session's key is gone.
func (s *Store) CreateSignedIn(k Key, sessionGen string) error { return s.create(k, &sessionGen) }

// create takes the maker from the key with the Gen sessionGen, unless that is
// nil.
func (s *Store) create(k Key, sessionGen *string) error {
	if k.ID == "" || !isHash(k.Hash) {
		return errInvalid
	}
	if k.ServerID = s.serverID(); k.ServerID == "" {
		return ErrNoServer
	}
	gen := make([]byte, 16)
	if _, err := rand.Read(gen); err != nil {
		return err
	}
	k.Gen, k.UsedAt, k.HeldAt = hex.EncodeToString(gen), nil, nil
	if k.CreatedAt.IsZero() {
		k.CreatedAt = s.now().UTC()
	}
	if err := fsutil.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	keys, _, err := s.read()
	if err != nil {
		return err
	}
	usable, hasMaker := 0, sessionGen == nil
	for i := range keys {
		old := &keys[i]
		switch {
		case !old.of(k.ServerID):
			continue
		case old.ID == k.ID && old.Hash == k.Hash:
			return nil
		case old.ID == k.ID:
			return ErrIDTaken
		case old.Hash == k.Hash:
			return ErrExists
		}
		if sessionGen != nil && old.Gen == *sessionGen {
			k.MadeBy, k.MadeByID, hasMaker = old.MadeBy, old.MadeByID, true
		}
		if old.UsedAt == nil {
			usable++
		}
	}
	if !hasMaker {
		return ErrSignedOut
	}
	if usable >= MaxUsable {
		return ErrTooMany
	}
	data, err := encode(append(keys, k))
	if err != nil {
		return err
	}
	if len(data) > maxFile/2 {
		return errFull
	}
	return s.write(data)
}

// Delete removes a key, which ends its sessions. ErrNoID when there is none.
func (s *Store) Delete(id string) error {
	found, server := false, s.serverID()
	err := s.locked(func() error {
		keys, _, err := s.read()
		if err != nil {
			return err
		}
		n := len(keys)
		keys = slices.DeleteFunc(keys, func(k Key) bool { return k.ID == id && k.of(server) })
		if found = len(keys) < n; !found {
			return nil
		}
		return s.save(keys)
	})
	if err == nil && !found {
		return ErrNoID
	}
	return err
}

// empty reports whether there is nothing to remove.
func (s *Store) empty() (bool, error) {
	_, err := os.Lstat(s.path)
	if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	temps, err := tempFiles(filepath.Dir(s.path))
	return len(temps) == 0, err
}

// CheckClear reports whether Clear could take the lock now. It leaves nothing.
func (s *Store) CheckClear() error {
	if empty, err := s.empty(); empty || err != nil {
		return err
	}
	if _, err := os.Lstat(s.lockPath); errors.Is(err, fs.ErrNotExist) {
		return fsutil.CheckWritable(filepath.Dir(s.lockPath))
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	unlock()
	return nil
}

// Clear removes every key, those of other server ids too, and the temporary
// files a crash left. It reads nothing, so a damaged file goes too.
func (s *Store) Clear() error {
	dir := filepath.Dir(s.path)
	// Asked first, so that nothing is made where there is nothing to remove.
	if empty, err := s.empty(); empty || err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	temps, err := tempFiles(dir)
	errs := []error{err}
	for _, path := range append(temps, s.path) {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	fsutil.SyncDir(dir)
	s.dropCache()
	return errors.Join(errs...)
}

// DropOthers removes the keys of every other server id. Call it at a start, when
// it is certain which server this is: nobody uses them any more.
func (s *Store) DropOthers() error {
	server := s.serverID()
	if server == "" {
		return ErrNoServer
	}
	return s.locked(func() error {
		keys, _, err := s.read()
		if err != nil {
			return err
		}
		n := len(keys)
		keys = slices.DeleteFunc(keys, func(k Key) bool { return !k.of(server) })
		if len(keys) == n {
			return nil
		}
		return s.save(keys)
	})
}

// tempFiles are the files write makes before it renames them.
func tempFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []string
	for _, e := range entries {
		if ok, _ := filepath.Match(tempPattern, e.Name()); ok {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, err
}

// Use signs in with the key whose hash this is: it marks the key used, then
// calls session, and answers how many keys still open the server. The mark
// stays when session fails, so no key ever opens two sessions. Once ctx has ended
// no key is marked.
//
// session runs under the lock that every reader and writer of the keys waits
// for: it must be short and must not call the store.
func (s *Store) Use(ctx context.Context, hash string, session func(k Key) error) (left int, err error) {
	ran, server := false, s.serverID()
	err = s.locked(func() error {
		ran = true
		keys, _, rerr := s.read()
		if rerr != nil {
			return rerr
		}
		at, others := -1, 0
		for i, k := range keys {
			if !k.of(server) {
				continue
			}
			// Every hash is compared, in constant time.
			switch {
			case subtle.ConstantTimeCompare([]byte(k.Hash), []byte(hash)) == 1 && k.UsedAt == nil:
				at = i
			case k.UsedAt == nil:
				others++
			}
		}
		if at < 0 {
			return ErrNoKey
		}
		// Whoever waited and left would get no session for their key.
		if err := ctx.Err(); err != nil {
			return err
		}
		now := s.now().UTC()
		keys[at].UsedAt = &now
		if err := s.save(keys); err != nil {
			return err
		}
		if err := session(keys[at]); err != nil {
			return err
		}
		left = others
		return nil
	})
	if err == nil && !ran {
		err = ErrNoKey // no file
	}
	return left, err
}

// Exists reports whether the key that made a session is still in the file. It
// is asked on every signed-in request: one stat while nothing changed, but for
// the first seconds of a new file.
func (s *Store) Exists(gen string) (bool, error) {
	sum, err := s.summary()
	return err == nil && sum.gens[gen], err
}

// Usable reports whether any key still opens the server, at the cost of Exists:
// anybody may ask the sign-in page.
func (s *Store) Usable() (bool, error) {
	sum, err := s.summary()
	return err == nil && sum.usable, err
}

func (s *Store) summary() (summary, error) {
	server := s.serverID()
	if server == "" { // not cached: it may become known
		return summary{}, nil
	}
	fi, err := os.Lstat(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return summary{}, nil
	}
	if err != nil {
		return summary{}, err
	}
	s.mu.Lock()
	last, cached := s.last, s.cached
	s.mu.Unlock()
	if last != nil && cached == stampOf(fi) {
		return *last, nil
	}
	sum := summary{gens: map[string]bool{}}
	var read stamp
	err = s.locked(func() error {
		keys, fi, err := s.read()
		if err != nil || fi == nil {
			return err
		}
		for _, k := range keys {
			if !k.of(server) {
				continue
			}
			sum.gens[k.Gen] = true
			sum.usable = sum.usable || k.UsedAt == nil
		}
		// Another file as new as this one could have the same stamp.
		if s.now().Sub(fi.ModTime()) >= settled {
			read = stampOf(fi)
		}
		return nil
	})
	if err != nil {
		return summary{}, err
	}
	s.mu.Lock()
	s.last, s.cached = nil, read
	if read != (stamp{}) {
		s.last = &sum
	}
	s.mu.Unlock()
	return sum, nil
}

// Forget drops the used keys that no live session came from. live answers the
// keys, by Gen, that have one. It runs under the lock, so that no sign-in comes
// in between, and must not call the store; when it fails nothing changes.
func (s *Store) Forget(live func() (map[string]bool, error)) error {
	server := s.serverID()
	return s.locked(func() error {
		keys, _, err := s.read()
		if err != nil {
			return err
		}
		gens, err := live()
		if err != nil {
			return err
		}
		n := len(keys)
		keys = slices.DeleteFunc(keys, func(k Key) bool { return k.of(server) && k.UsedAt != nil && !gens[k.Gen] })
		if len(keys) == n {
			return nil
		}
		return s.save(keys)
	})
}

func (s *Store) dropCache() {
	s.mu.Lock()
	s.last = nil
	s.mu.Unlock()
}

// locked runs fn under the lock. With no file there are no keys: fn does not
// run, and nothing is made in the folder.
func (s *Store) locked(fn func() error) error {
	if _, err := os.Lstat(s.path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// lock takes the lock file, waiting a bounded time for whoever has it. It is
// only ever opened for reading, and no link is followed to it.
func (s *Store) lock() (unlock func(), err error) {
	f, err := fsutil.OpenRegular(s.lockPath)
	if errors.Is(err, fs.ErrNotExist) {
		if err := s.makeLock(); err != nil {
			return nil, err
		}
		f, err = fsutil.OpenRegular(s.lockPath)
	}
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(s.wait); ; time.Sleep(10 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil // closing lets go
		}
		if errors.Is(err, syscall.EWOULDBLOCK) && time.Now().After(deadline) {
			err = ErrBusy
		} else if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
			continue
		} else {
			err = fmt.Errorf("lock %s: %w", lockName, err)
		}
		_ = f.Close()
		return nil, err
	}
}

// makeLock puts the lock file there, already the service's when root makes it.
// Only a file made here changes owner: what is found is left as it is.
func (s *Store) makeLock() error {
	f, err := os.CreateTemp(filepath.Dir(s.lockPath), ".recovery-lock-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already after a successful move
	err = errors.Join(f.Chmod(0o600), fsutil.MatchOwner(f), f.Close())
	if err == nil {
		err = fsutil.MoveNew(f.Name(), s.lockPath)
	}
	if errors.Is(err, fs.ErrExist) {
		return nil // another process made it
	}
	return err
}

// read is the file as it is now, with what it was read from; nil for both when
// there is none. Anything else that can't be read whole is an error.
func (s *Store) read() ([]Key, fs.FileInfo, error) {
	f, err := fsutil.OpenRegular(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return nil, nil, err
	}
	var in file
	if len(data) > maxFile || json.Unmarshal(data, &in) != nil || in.Keys == nil {
		return nil, nil, errDamaged
	}
	for i := range in.Keys {
		k := &in.Keys[i]
		if k.ID == "" || k.Gen == "" || !isHash(k.Hash) {
			return nil, nil, errDamaged
		}
		if k.UsedAt == nil {
			k.UsedAt = k.HeldAt
		}
		k.HeldAt = nil
	}
	return in.Keys, fi, nil
}

func encode(keys []Key) ([]byte, error) {
	if keys == nil {
		keys = []Key{} // no keys, which is not a damaged file
	}
	return json.Marshal(file{Keys: keys})
}

func (s *Store) save(keys []Key) error {
	data, err := encode(keys)
	if err != nil {
		return err
	}
	return s.write(data)
}

// write replaces the file; the caller holds the lock.
func (s *Store) write(data []byte) error {
	// Two files written within one tick of the clock could look the same.
	defer s.dropCache()
	return fsutil.WriteFileOwned(s.path, data, 0o600, tempPattern)
}

func isHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
