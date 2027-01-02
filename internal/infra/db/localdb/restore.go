package localdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// keptBroken is how many damaged databases are kept.
const keptBroken = 2

// checkCopy is a variable for the tests, which have no bad disk.
var checkCopy = sqlite.Check

// errUnfit: this copy can't be used, an older one may.
var errUnfit = errors.New("this copy can't be used")

// Restore puts the newest sound copy in the place of the database at path,
// which nobody may have open, and sets that one aside. accept may refuse a
// copy, and the one before it is tried; clean changes what is put in place.
// Nobody stays signed in: the copy's credentialTables are always emptied. Both
// may be nil. ErrNoCopy means that there is none, or that each was read and is
// no good; one that the disk can't read may be read another time.
//
// Once the prepared file has its name the restore is decided: a crash or an
// error after that is made up for by the next Open. The copy is then answered
// with the error.
func Restore(ctx context.Context, path string, accept func(CopyInfo, *sql.DB) error, clean func(*sql.DB) error) (CopyInfo, error) {
	path, err := resolve(path)
	if err != nil {
		return CopyInfo{}, err
	}
	removeTemps(path)
	all, lookErr := copies(path)
	var why []error
	for _, c := range all {
		file, err := prepare(ctx, path, c, accept, clean)
		if errors.Is(err, errUnfit) || sqlite.Corrupt(err) {
			err = fmt.Errorf("%s: %w", c.Path, err)
			why = append(why, err)
			if sqlite.Unreadable(err) {
				lookErr = errors.Join(lookErr, err)
			}
			continue
		}
		if err != nil {
			return CopyInfo{}, err
		}
		if err := os.Rename(file, prepared(path)); err != nil {
			_ = remove(file)
			return CopyInfo{}, err
		}
		did("prepared")
		if err := syncDir(filepath.Dir(path)); err != nil {
			return c, err
		}
		return c, finish(path)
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

func prepared(path string) string { return path + ".restore" }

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

// finish puts a prepared database in its place, if there is one. What is there
// is damaged, or its owner gave it up, and may already have lost its -wal.
func finish(path string) error {
	if ready, err := exists(prepared(path)); err != nil || !ready {
		return err
	}
	if has, err := exists(path); err != nil {
		return err
	} else if has {
		if _, err := setAsideBroken(path); err != nil {
			return err
		}
	}
	return place(prepared(path), path)
}

// setAsideBroken renames the database at path to .broken-<time>, which it
// answers, and forgets all but the newest ones of these.
func setAsideBroken(path string) (string, error) {
	found, err := broken(path)
	if err != nil {
		return "", err
	}
	// Never below an earlier one: a clock may have been wrong.
	at := time.Now().Unix()
	if len(found) > 0 {
		newest := found[0]
		at = max(at, newest+1)
		// A crash left this one without its database, which is the one at path.
		if whole, err := exists(brokenName(path, newest)); err != nil {
			return "", err
		} else if !whole {
			at = newest
		}
	}
	to := brokenName(path, at)
	if err := setAside(path, to); err != nil {
		return "", err
	}
	if found, err = broken(path); err != nil {
		return "", err
	}
	for _, old := range found[min(keptBroken, len(found)):] {
		name := brokenName(path, old)
		if err := errors.Join(removeSides(name), remove(name)); err != nil {
			return "", err
		}
	}
	return to, nil
}

func brokenName(path string, at int64) string { return fmt.Sprintf("%s.broken-%d", path, at) }

// broken lists the times of the databases set aside, newest first, also of one
// of which only a part was renamed.
func broken(path string) ([]int64, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), filepath.Base(path)+".broken-")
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
