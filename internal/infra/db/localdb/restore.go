package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"winterflow/internal/infra/db/sqlite"
)

// ErrNoCopy: no copy can take the database's place.
var ErrNoCopy = errors.New("there is no copy that can be used")

// kind is who decided a restore. Each has names of its own, so that a start
// that finishes one still knows.
type kind struct {
	ready string // what the prepared database is called
	aside string // what the one that was there is called, before the time
	keep  int    // how many of these are kept, 0 for all
}

var (
	automatic = kind{ready: ".restore", aside: ".broken-", keep: 2}
	// Somebody may have replaced a sound one, so nothing of it is ever deleted.
	byHand = kind{ready: ".restore-by-hand", aside: ".replaced-"}
)

// checkCopy is a variable for the tests, which have no bad disk.
var checkCopy = sqlite.Check

// errUnfit: this copy can't be used, an older one may.
var errUnfit = errors.New("this copy can't be used")

// Restore is for somebody who decided it: what was there is kept for good.
func Restore(ctx context.Context, path string, accept func(CopyInfo, *sql.DB) error, clean func(*sql.DB) error) (CopyInfo, error) {
	return restore(ctx, path, byHand, accept, clean)
}

// restore puts the newest sound copy in the place of the database at path,
// which nobody may have open, and sets that one aside. accept may refuse a
// copy, and the one before it is tried; clean changes what is put in place.
// Nobody stays signed in: the copy's credentialTables are always emptied. Both
// may be nil. ErrNoCopy means that there is none, or that each was read and is
// no good; one that the disk can't read may be read another time.
//
// Once the prepared file has its name the restore is decided: a crash or an
// error after that is made up for by the next Open. The copy is then answered
// with the error.
func restore(ctx context.Context, path string, k kind, accept func(CopyInfo, *sql.DB) error, clean func(*sql.DB) error) (CopyInfo, error) {
	path, err := resolve(path)
	if err != nil {
		return CopyInfo{}, err
	}
	removeTemps(path)
	all, lookErr := copies(path)
	var why []error
	for _, c := range all {
		for _, err := range why {
			c.Skipped = append(c.Skipped, err.Error())
		}
		file, err := prepare(ctx, path, c, accept, clean)
		if errors.Is(err, errUnfit) || sqlite.Corrupt(err) {
			err = &fileError{text: c.Path + ": " + strings.TrimPrefix(err.Error(), errUnfit.Error()+": "), kinds: []error{err}}
			why = append(why, err)
			if sqlite.Unreadable(err) {
				lookErr = errors.Join(lookErr, err)
			}
			continue
		}
		if err != nil {
			return CopyInfo{}, err
		}
		if err := os.Rename(file, path+k.ready); err != nil {
			_ = remove(file)
			return CopyInfo{}, err
		}
		did("prepared")
		if err := syncDir(filepath.Dir(path)); err != nil {
			return c, err
		}
		_, err = finish(path)
		return c, err
	}
	if lookErr != nil {
		return CopyInfo{}, cantRead(lookErr)
	}
	if len(why) == 0 {
		return CopyInfo{}, ErrNoCopy
	}
	return CopyInfo{}, fmt.Errorf("%w: %w", ErrNoCopy, errors.Join(why...))
}

// cantRead is why nothing is decided without a copy. The cause is only text: a
// link that leads nowhere must not read as a database that isn't there.
func cantRead(err error) error {
	return fmt.Errorf("The copies of the database can't be read: %v. If this stays, move that copy to another folder and it starts without it.", err)
}

// prepare writes what the copy becomes to a temporary file.
func prepare(ctx context.Context, path string, c CopyInfo, accept func(CopyInfo, *sql.DB) error, clean func(*sql.DB) error) (string, error) {
	from := c.Path
	size, err := sizeOf(from)
	if err == nil {
		err = room(filepath.Dir(path), from, size)
	}
	if err != nil {
		return "", err
	}
	src, done, err := openReadOnly(ctx, from, path)
	if err == nil {
		defer done()
		err = checkCopy(ctx, src)
	}
	if sqlite.Unreadable(err) { // a bad spot on the disk
		return "", fmt.Errorf("%w: %w", errUnfit, err)
	}
	if err != nil {
		return "", err
	}
	if ours, err := migrated(ctx, src); err != nil {
		return "", err
	} else if !ours {
		return "", fmt.Errorf("%w: it has no tables", errUnfit)
	}
	if accept != nil {
		err := accept(c, src)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			return "", fmt.Errorf("%w: %w", errUnfit, err)
		}
	}
	return write(ctx, src, path, func(file string) error {
		c, err := sqlite.Open(ctx, sqlite.Scheme+file, sqlite.Hardy)
		if err != nil {
			return err
		}
		err = dropCredentials(ctx, c)
		if err == nil && clean != nil {
			err = clean(c)
		}
		// Closing it also writes its -wal back.
		if cerr := c.Close(); err == nil {
			err = cerr
		}
		return err
	})
}

// credentialTables are what somebody could sign in with, finish a sign-in with
// or use once: a copy may bring back what was revoked or used since. Passwords
// are not among them, nor cloudflare_grants, which is how the server publishes.
var credentialTables = []string{
	"access_tokens",
	"user_tokens", // in a copy from before migration 21, which moves them over
	"oauth_codes",
	"oauth_refresh_tokens_spent",
	"oauth_grants",
	"oauth_login_states",
	"cloudflare_oauth_flows",
	"hub_join_tokens",
	"agent_enrollments",
	"server_registrations", // a start makes its own again
	"secret_requests",
}

// dropCredentials empties credentialTables. A copy may be older than some.
func dropCredentials(ctx context.Context, c *sql.DB) error {
	for _, table := range credentialTables {
		if has, err := hasTable(ctx, c, table); err != nil {
			return err
		} else if !has {
			continue
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return err
		}
	}
	return nil
}

// Finish puts a database in its place that an earlier restore prepared, and
// reports whether there was one.
func Finish(path string) (bool, error) {
	path, err := resolve(path)
	if err != nil {
		return false, err
	}
	return finish(path)
}

// finish is Finish of a resolved path. What is there is damaged, or its owner
// gave it up, and may already have lost its -wal.
func finish(path string) (done bool, err error) {
	if has, err := exists(path); err != nil {
		return false, err
	} else if !has { // whatever was set aside is whole
		if err := remove(moving(path)); err != nil {
			return false, err
		}
	}
	for _, k := range []kind{automatic, byHand} {
		if ready, err := exists(path + k.ready); err != nil {
			return done, err
		} else if !ready {
			continue
		}
		if has, err := exists(path); err != nil {
			return done, err
		} else if has {
			if _, err := setAsideAs(path, k); err != nil {
				return done, err
			}
		}
		if err := place(path+k.ready, path); err != nil {
			return done, err
		}
		done = true
	}
	return done, nil
}

// File is a file with its size.
type File struct {
	Path string
	Size uint64
}

// SetAside lists the files of the databases that were set aside from path, also
// those whose database is gone.
func SetAside(path string) ([]File, error) {
	path, err := resolve(path)
	if err != nil {
		return nil, err
	}
	var out []File
	for _, k := range []kind{byHand, automatic} {
		times, err := asideAt(path, k)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, at := range times {
			found, err := files(asideName(path, k, at))
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
	}
	return out, nil
}

// setAsideAs renames the database at path to a name of k with the time, which it
// answers, and forgets the oldest of these when only some are kept.
func setAsideAs(path string, k kind) (string, error) {
	found, err := asideAt(path, k)
	if err != nil {
		return "", err
	}
	// Never below an earlier one: a clock may have been wrong.
	at := time.Now().Unix()
	if len(found) > 0 {
		at = max(at, found[0]+1)
	}
	to, err := setAside(path, asideName(path, k, at))
	if err != nil {
		return "", err
	}
	if k.keep == 0 {
		return to, nil
	}
	if found, err = asideAt(path, k); err != nil {
		return "", err
	}
	kept := 0
	for _, old := range found {
		name := asideName(path, k, old)
		if whole, err := exists(name); err != nil {
			return "", err
		} else if !whole { // somebody else's leftover
			continue
		}
		if kept++; kept <= k.keep {
			continue
		}
		if err := errors.Join(removeSides(name), remove(name)); err != nil {
			return "", err
		}
	}
	return to, nil
}

func asideName(path string, k kind, at int64) string {
	return fmt.Sprintf("%s%s%d", path, k.aside, at)
}

// asideAt lists the times of the databases set aside, newest first, also of one
// of which only a -wal is left.
func asideAt(path string, k kind) ([]int64, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), filepath.Base(path)+k.aside)
		if !ok {
			continue
		}
		digits, _, _ := strings.Cut(rest, "-")
		if at, err := strconv.ParseInt(digits, 10, 64); err == nil && !slices.Contains(out, at) {
			out = append(out, at)
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out, nil
}
