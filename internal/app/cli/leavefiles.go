package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"winterflow/internal/infra/recoverykeys"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
	"winterflow/pkg/fsutil"
)

// A server that is disconnected never goes back once its database is copied, so
// whether it can write and remove what the steps after that do has to be known
// before. Only the service itself can tell, under its own user and in its unit's
// sandbox.

// tryFiles does, as the user this runs as, what shows that those steps can be
// done: it makes files in the folders, which it removes again, and takes the
// recovery keys' lock. The database's folder has the copy for that. hasKey: the
// settings have an encryption key, so that the file with one is never read.
func tryFiles(dataDir, certDir, serverID string, hasKey bool) error {
	for _, dir := range []string{certDir, dataDir} {
		if err := fsutil.CheckWritable(dir); err != nil {
			return cantWrite(dir, err)
		}
	}
	if err := recoverykeys.New(dataDir, recoverykeys.Of(serverID)).CheckClear(); err != nil {
		return fmt.Errorf("the recovery keys couldn't be removed afterwards: %w", err)
	}
	if hasKey {
		return nil
	}
	return checkEncryptionKey(dataDir)
}

func cantWrite(dir string, err error) error {
	// Without the name of the file that was tried.
	if at := (*fs.PathError)(nil); errors.As(err, &at) {
		err = at.Err
	}
	return fmt.Errorf("Winterflow can't write to the folder %s, which a standalone has to: %w", dir, err)
}

// checkEncryptionKey refuses a file that a standalone would take for its key and
// couldn't use.
func checkEncryptionKey(dataDir string) error {
	path := filepath.Join(dataDir, config.EncryptionKeyFile)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fsutil.Absent(path)
	}
	if err != nil {
		return fmt.Errorf("the encryption key can't be read: %w", err)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return fmt.Errorf("the encryption key %s is empty. Remove that file", path)
	}
	return nil
}

// serviceUser is the user that the service of a server runs as, as far as its
// files say: the owner of its key, or else of its data folder.
func serviceUser(dataDir, certDir string) (uid int, err error) {
	for _, path := range []string{filepath.Join(certDir, cert.AgentKeyFile), dataDir} {
		fi, err := os.Stat(path)
		if err != nil {
			return 0, err
		}
		if uid, _ := ownerOf(fi); uid != 0 {
			return uid, nil
		}
	}
	return 0, nil
}

func ownerOf(fi fs.FileInfo) (uid, gid int) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0
	}
	return int(st.Uid), int(st.Gid)
}

// checkFilesOf looks at the owners and modes of what the later steps use, for a
// service that doesn't run and has another user than this command.
func checkFilesOf(uid int, dataDir, certDir, dbDir string, hasKey bool) error {
	groups := groupsOf(uid)
	for _, dir := range []string{certDir, dataDir, dbDir} {
		for up := finalPath(dir); up != filepath.Dir(up); {
			up = filepath.Dir(up)
			if err := allows(up, uid, groups, 1); err != nil {
				return fmt.Errorf("Winterflow can't enter the folder %s: %w", up, err)
			}
		}
		if err := allows(dir, uid, groups, 3); err != nil {
			return cantWrite(dir, err)
		}
	}
	files := []string{filepath.Join(certDir, cert.AgentKeyFile), filepath.Join(dataDir, recoverykeys.LockFile)}
	if !hasKey {
		files = append(files, filepath.Join(dataDir, config.EncryptionKeyFile))
	}
	for _, file := range files {
		if err := allows(file, uid, groups, 4); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("Winterflow can't read %s: %w", file, err)
		}
	}
	// What says that the server was disconnected gets this owner, and is for
	// nobody else to read.
	key := filepath.Join(certDir, cert.AgentKeyFile)
	fi, err := os.Stat(key)
	if err != nil {
		return err
	}
	if owner, _ := ownerOf(fi); owner != uid {
		return fmt.Errorf("%s doesn't belong to Winterflow's user. Make %s its owner", key, userName(uid))
	}
	return nil
}

// allows reports why the user may not do with path what the mode bits want say.
func allows(path string, uid int, groups []int, want fs.FileMode) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	owner, group := ownerOf(fi)
	mode := fi.Mode().Perm()
	switch {
	case uid == 0:
		return nil
	case owner == uid:
		mode >>= 6
	case slices.Contains(groups, group):
		mode >>= 3
	}
	if mode&want != want {
		return fmt.Errorf("its owner and mode don't let the user %s", userName(uid))
	}
	return nil
}

func groupsOf(uid int) (gids []int) {
	u, err := user.LookupId(strconv.Itoa(uid))
	if err != nil {
		return nil
	}
	ids, _ := u.GroupIds()
	for _, id := range append(ids, u.Gid) {
		if gid, err := strconv.Atoi(id); err == nil {
			gids = append(gids, gid)
		}
	}
	return gids
}

func userName(uid int) string {
	if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
		return u.Username
	}
	return fmt.Sprintf("#%d", uid) // as sudo takes it
}

// finalPath is where path leads: a full path without links, also when what the
// last one names, or the folder it is in, is not there.
func finalPath(path string) string {
	if full, err := filepath.Abs(path); err == nil {
		path = full
	}
	for links := 0; links < 40; links++ {
		at, rest := firstLink(path)
		if at == "" {
			break
		}
		to, err := os.Readlink(at)
		if err != nil {
			break
		}
		if !filepath.IsAbs(to) {
			to = filepath.Join(filepath.Dir(at), to)
		}
		path = filepath.Join(to, rest)
	}
	return path
}

// firstLink is the first part of a full path that is a link, and what follows it.
func firstLink(path string) (at, rest string) {
	for i := 1; i <= len(path); i++ {
		if i < len(path) && path[i] != filepath.Separator {
			continue
		}
		fi, err := os.Lstat(path[:i])
		if err != nil {
			return "", ""
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return path[:i], path[i:]
		}
	}
	return "", ""
}

// emptyFileCommand makes an empty file at path, which is a final one, that the
// user uid can write, in a folder it can write too. It works typed anywhere.
func emptyFileCommand(path string, uid int) string {
	dir := filepath.Dir(path)
	// As the service sees it, or from its owner and mode.
	writable := allows(dir, uid, groupsOf(uid), 3) == nil
	if uid == os.Geteuid() {
		writable = syscall.Access(dir, 2) == nil // W_OK
	}
	mkdir, touch := "sudo mkdir -p ", "sudo touch "
	if uid != 0 {
		as := shellWord(userName(uid))
		mkdir, touch = "sudo install -d -o "+as+" ", "sudo -u "+as+" touch "
	}
	if writable {
		return touch + shellWord(path)
	}
	return mkdir + shellWord(dir) + " && " + touch + shellWord(path)
}

// whatToDo is for the steps that are tried until they are done: nothing else
// brings a server there any further.
func (c *conversion) whatToDo(step int) string {
	dataDir := finalPath(c.cfg.GetAgentDataDir())
	folders := []string{dataDir}
	switch step {
	case stepCopy:
		folders = []string{filepath.Dir(finalPath(c.cfg.DatabasePath())), dataDir, finalPath(c.certDir())}
	case stepIdentity:
		folders = []string{finalPath(c.certDir()), dataDir}
	case stepTell, stepKeys, stepFinish:
	default:
		return ""
	}
	slices.Sort(folders)
	return fmt.Sprintf(" Check that the user %s can write to %s, that the unit of the service allows it, and that there is free space.", userName(os.Geteuid()), strings.Join(slices.Compact(folders), " and "))
}

// keysInTheWay is err, with the way out that always works.
func keysInTheWay(dataDir string, err error) error {
	return fmt.Errorf("the recovery keys can't be removed: %s Removing %s by hand does it too", sentence(err.Error()), filepath.Join(finalPath(dataDir), recoverykeys.File))
}

// hasKey: an encryption key is in the settings, which goes before the file's.
func (l *leaving) hasKey() bool {
	return l.s.env[config.EncryptionKeyEnv] != "" || l.s.env[config.LegacyEncryptionKeyEnv] != ""
}

func (l *leaving) certDir() string { return cmp.Or(l.cfg.GetHubCertDir(), ".") }
