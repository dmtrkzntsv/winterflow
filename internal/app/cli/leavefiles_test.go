package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"winterflow/internal/infra/bootstrap"
	"winterflow/internal/infra/db/localdb"
	"winterflow/internal/infra/db/sqlite"
	"winterflow/internal/infra/recoverykeys"
	"winterflow/internal/infra/serverstate"
	"winterflow/pkg/cert"
	"winterflow/pkg/config"
)

// What the service could never write or remove afterwards is found before
// anybody is asked: by the service itself, or without one by the command.
func TestDisconnectTriesTheLaterStepsFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
	shut := func(dir func(l *leftServer) string) func(t *testing.T, l *leftServer) {
		return func(t *testing.T, l *leftServer) {
			if err := os.Chmod(dir(l), 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir(l), 0o700) })
		}
	}
	for name, tt := range map[string]struct {
		setup func(t *testing.T, l *leftServer)
		want  string
	}{
		"the certificate folder": {shut((*leftServer).certs), "certs"},
		"the recovery keys' lock": {func(t *testing.T, l *leftServer) {
			lock := filepath.Join(l.data(), "recovery-keys.lock")
			if err := os.Rename(lock, lock+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(lock+".real", lock); err != nil {
				t.Fatal(err)
			}
		}, "recovery keys"},
		"an empty encryption key": {func(t *testing.T, l *leftServer) {
			write(t, filepath.Join(l.data(), config.EncryptionKeyFile), "\n")
		}, config.EncryptionKeyFile},
	} {
		for _, running := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", running", false: ", stopped"}[running], func(t *testing.T) {
				l := connectedWith(t, nil)
				if running {
					l.runs(Winterflow)
					l.until("the local UI", l.answers)
				}
				tt.setup(t, l)
				typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
				code, stdout, stderr := disconnecting(Winterflow)
				if code != 1 || !strings.Contains(stderr, tt.want) || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
					t.Errorf("exit code %d: %s%s", code, stdout, stderr)
				}
				for _, path := range []string{l.db() + serverstate.RehearsalSuffix, filepath.Join(l.data(), serverstate.CopyRequestFile), filepath.Join(l.data(), serverstate.CopyAnswerFile)} {
					if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("%s is there: %v", path, err)
					}
				}
			})
		}
	}
}

// The service answers for itself: a command that root runs could write anyway.
func TestServiceTriesTheLaterStepsFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
	l := connectedWith(t, nil)
	l.runs(Winterflow)
	l.until("the local UI", l.answers)
	shut := filepath.Join(l.dir, "shut")
	if err := os.Mkdir(shut, 0o500); err != nil {
		t.Fatal(err)
	}
	request, answer := filepath.Join(l.data(), serverstate.CopyRequestFile), filepath.Join(l.data(), serverstate.CopyAnswerFile)
	asked := func(certDir string, mode fs.FileMode) string {
		t.Helper()
		raw, err := json.Marshal(copyRequest{Database: l.db(), CertDir: certDir, ServerID: "srv-1"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(request+".new", raw, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(request+".new", request); err != nil {
			t.Fatal(err)
		}
		l.until("the answer", func() bool { _, err := os.Lstat(request); return errors.Is(err, fs.ErrNotExist) })
		why, err := readAnswer(answer)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
		_, err = os.Lstat(l.db() + serverstate.RehearsalSuffix)
		if (err == nil) != (why == "") {
			t.Errorf("answer %q, and the copy: %v", why, err)
		}
		return why
	}
	if why := asked(shut, 0o600); !strings.Contains(why, "can't write to the folder "+shut) {
		t.Errorf("a closed folder: %q", why)
	}
	if why := asked(l.certs(), 0); !strings.Contains(why, "the owner of the server's key") {
		t.Errorf("a file of another user: %q", why)
	}
	if why := asked(l.certs(), 0o600); why != "" {
		t.Errorf("nothing wrong: %q", why)
	}
}

// It ended after it was done: nothing is left that happens at its next start.
func TestWaitForAServiceThatEndedWhenDone(t *testing.T) {
	l := connectedWith(t, nil)
	l.leave()
	if err := serverstate.Finish(l.data()); err != nil {
		t.Fatal(err)
	}
	hooked(t, &comesBack, 50*time.Millisecond)
	leaving, d, err := findLeaving(Winterflow, []string{systemEnvFile}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	err = leaving.wait(t.Context(), d, "", true)
	if err == nil || !strings.Contains(err.Error(), "is a standalone now, but Winterflow isn't running") {
		t.Errorf("%v", err)
	}
}

// With "| head" the command still removes what it made.
func TestDisconnectOutlivesItsReader(t *testing.T) {
	ctx, stop := interruptible()
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGPIPE); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Error("it goes on")
	}
}

// The service runs with the settings from before an edit.
func TestDisconnectOfAnotherDatabase(t *testing.T) {
	l := connectedWith(t, nil)
	was := l.db()
	l.runs(Winterflow)
	l.until("the local UI", l.answers)
	l.setting("DATABASE_URL=" + sqlite.Scheme + filepath.Join(l.dir, "other.sqlite"))
	typing(t, func() (string, error) { t.Error("it asks"); return "", io.EOF })
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, was) || !strings.Contains(stderr, "settings") || !strings.Contains(stderr, "Restart Winterflow") {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
	if _, err := os.Lstat(was + serverstate.RehearsalSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a copy is left: %v", err)
	}
}

// What can't be typed in a browser, or not in the same way again, would lock the
// owner out.
func TestDisconnectRefusesWhatCantBeTypedAgain(t *testing.T) {
	l := connectedWith(t, nil)
	before := l.now()
	for name, tt := range map[string]struct{ answers, want string }{
		"an arrow key in the address":  {"sam\x1b[D@example.com\n" + leaverPass + "\n" + leaverPass + "\n", "address"},
		"Latin-1 in the address":       {"s\xe4m@example.com\n" + leaverPass + "\n" + leaverPass + "\n", "address"},
		"an arrow key in the password": {leaverMail + "\npass\x1b[Dword\npass\x1b[Dword\n", "password"},
		"Latin-1 in the password":      {leaverMail + "\np\xe4ssword\np\xe4ssword\n", "password"},
	} {
		t.Run(name, func(t *testing.T) {
			answering(t, tt.answers, false)
			l := *l
			l.t = t
			code, stdout, stderr := disconnecting(Winterflow, "--yes")
			l.unchanged(before, code, stdout, stderr, tt.want)
		})
	}
}

// The question may be open for hours: what was checked before it is checked
// again.
func TestDisconnectChecksAgainAfterTheQuestions(t *testing.T) {
	l := connectedWith(t, nil)
	mark := filepath.Join(l.data(), "backups", "restoring.json")
	hooked(t, &rehearsed, func(*bootstrap.Database) { write(t, mark, `[{"app":"shop"}]`) })
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "restore") || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

// So are the files that the later steps need.
func TestDisconnectTriesTheFilesAgainAfterTheQuestions(t *testing.T) {
	l := connectedWith(t, nil)
	hooked(t, &rehearsed, func(*bootstrap.Database) { write(t, filepath.Join(l.data(), config.EncryptionKeyFile), "") })
	answering(t, "y\n"+theAccount, true)
	code, stdout, stderr := disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, config.EncryptionKeyFile) || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

// The file isn't read when the settings have a key.
func TestDisconnectWithAKeyInTheSettings(t *testing.T) {
	for _, running := range []bool{false, true} {
		l := connectedWith(t, nil)
		l.setting("ENCRYPTION_KEY=made-up-key")
		write(t, filepath.Join(l.data(), config.EncryptionKeyFile), "")
		stop := func() {}
		if running {
			_, stop = l.runs(Winterflow)
			l.until("the local UI", l.answers)
		}
		answering(t, "y\n"+theAccount, true)
		if code, stdout, stderr := disconnecting(Winterflow); code != 0 || l.left() == nil {
			t.Errorf("running %v: exit code %d: %s%s", running, code, stdout, stderr)
		}
		stop()
	}
}

// What the rehearsal tries on the copy, one by one.
func TestRehearsalTriesTheSignInAndTheCertificate(t *testing.T) {
	l := connectedWith(t, nil)
	rehearsing := func() (*rehearsal, *serverstate.Disconnected) {
		t.Helper()
		leaving, before, err := findLeaving(Winterflow, []string{systemEnvFile}, io.Discard, io.Discard)
		if err != nil || before != nil {
			t.Fatalf("%+v, %v", before, err)
		}
		if err := leaving.check(); err != nil {
			t.Fatal(err)
		}
		r, err := leaving.rehearse(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.close() })
		return r, &serverstate.Disconnected{ID: "leave-1", ServerID: "srv-1", Email: leaverMail, PasswordHash: leaverHash()}
	}
	r, d := rehearsing()
	if err := r.convert(t.Context(), d, leaverPass); err != nil {
		t.Errorf("the right password: %v", err)
	}
	r, d = rehearsing()
	if err := r.convert(t.Context(), d, "another password"); err == nil || !strings.Contains(err.Error(), "couldn't sign in") {
		t.Errorf("another password: %v", err)
	}
	// The apps' secrets could be read with this key, but no certificate is made
	// with it.
	r, d = rehearsing()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(l.certs(), cert.AgentKeyFile), string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})))
	if err := r.convert(t.Context(), d, leaverPass); err == nil || !strings.Contains(err.Error(), "prime256v1") {
		t.Errorf("another kind of key: %v", err)
	}
}

// With the service stopped, and the command run as root, only owners and modes
// tell what the service's user can do.
func TestCheckFilesOfAnotherUser(t *testing.T) {
	me := os.Getuid()
	other := me + 54321
	dir := filepath.Join(t.TempDir(), "above")
	data, certs := filepath.Join(dir, "data"), filepath.Join(dir, "certs")
	key, lock := filepath.Join(certs, cert.AgentKeyFile), filepath.Join(data, recoverykeys.LockFile)
	write(t, key, "x")
	write(t, lock, "")
	modes := func(folders, files fs.FileMode) {
		t.Helper()
		for path, mode := range map[string]fs.FileMode{data: folders, certs: folders, key: files, lock: files} {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	// t.TempDir's own parent is closed.
	if err := os.Chmod(filepath.Dir(filepath.Dir(dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	modes(0o700, 0o600)
	if err := checkFilesOf(me, data, certs, data, false); err != nil {
		t.Errorf("their owner: %v", err)
	}
	if uid, err := serviceUser(data, certs); uid != me || err != nil {
		t.Errorf("the service's user: %d, %v", uid, err)
	}
	if err := checkFilesOf(other, data, certs, data, false); err == nil || !strings.Contains(err.Error(), "can't write to the folder "+certs) {
		t.Errorf("closed folders: %v", err)
	}
	modes(0o777, 0o600)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkFilesOf(other, data, certs, data, false); err == nil || !strings.Contains(err.Error(), "can't enter the folder "+dir) {
		t.Errorf("a closed folder above: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkFilesOf(other, data, certs, data, false); err == nil || !strings.Contains(err.Error(), "can't read "+key) {
		t.Errorf("closed files: %v", err)
	}
	// What the command writes would be the key's owner's alone.
	modes(0o777, 0o644)
	if err := checkFilesOf(other, data, certs, data, false); err == nil || !strings.Contains(err.Error(), "its owner") {
		t.Errorf("another's key: %v", err)
	}
	if got, want := emptyFileCommand(filepath.Join(data, "w.sqlite"), other), fmt.Sprintf("sudo -u '#%d' touch %s", other, filepath.Join(data, "w.sqlite")); got != want {
		t.Errorf("%s, want %s", got, want)
	}
	modes(0o755, 0o644)
	if got := emptyFileCommand(filepath.Join(data, "w.sqlite"), other); !strings.HasPrefix(got, "sudo install -d -o ") {
		t.Errorf("a folder that isn't its: %s", got)
	}
}

// What the service can't do after all says what it needs.
func TestStuckConversionSaysWhatToDo(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
	for name, tt := range map[string]struct {
		spoil func(l *leftServer)
		want  []string
	}{
		"the certificate folder": {func(l *leftServer) {
			if err := os.Chmod(l.certs(), 0o500); err != nil {
				t.Fatal(err)
			}
		}, []string{"can write to ", "certs"}},
		"the recovery keys": {func(l *leftServer) {
			lock := filepath.Join(l.data(), recoverykeys.LockFile)
			_ = os.Remove(lock)
			if err := os.Symlink("nowhere", lock); err != nil {
				t.Fatal(err)
			}
		}, []string{"Removing ", recoverykeys.File + " by hand does it too."}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLeftServer(t, nil)
			l.leave()
			tt.spoil(l)
			t.Cleanup(func() { _ = os.Chmod(l.certs(), 0o700) })
			log := captureLog(t)
			l.serveUntil(t, Winterflow, []string{"serve"}, func() bool { return strings.Contains(log(), "isn't a standalone yet") })
			for _, want := range tt.want {
				if !strings.Contains(log(), want) {
					t.Errorf("without %q:\n%s", want, log())
				}
			}
			if name != "the recovery keys" {
				return
			}
			// What it says works.
			if err := os.Remove(filepath.Join(l.data(), recoverykeys.File)); err != nil {
				t.Fatal(err)
			}
			if code := l.serveUntil(t, Winterflow, []string{"serve"}, l.answers); code != 0 || !l.finished() {
				t.Errorf("after that: exit code %d", code)
			}
		})
	}
}

// What an older release's local UI had is kept, so there is something to keep.
func TestDisconnectWithOnlyTheOldDatabase(t *testing.T) {
	l := connectedWith(t, nil)
	if err := os.Rename(l.db(), l.console()); err != nil {
		t.Fatal(err)
	}
	answering(t, theAccount, false)
	code, stdout, stderr := disconnecting(Winterflow, "--yes")
	if code != 0 || strings.Contains(stdout, "There is no database") || l.left() == nil {
		t.Errorf("exit code %d: %s%s", code, stdout, stderr)
	}
}

// The commands it prints name the service that is enabled.
func TestUnitNameOfTheEnabledService(t *testing.T) {
	connectedWith(t, nil)
	units := filepath.Join(shipRoot, "etc/systemd/system")
	s := &settings{path: agentEnvFile}
	for _, name := range []string{"winterflow-agent", "winterflow"} {
		write(t, filepath.Join(units, name+".service"), "")
	}
	if got := unitName(Agent, s); got != "winterflow-agent" {
		t.Errorf("none is enabled: %s", got)
	}
	write(t, filepath.Join(units, "multi-user.target.wants", "winterflow.service"), "")
	if got := unitName(Agent, s); got != "winterflow" {
		t.Errorf("winterflow is enabled: %s", got)
	}
}

// Without a database, or with one that came while it was asked, what was tried
// is not what would be converted.
func TestDisconnectNeedsTheDatabaseItTried(t *testing.T) {
	l := connectedWith(t, nil)
	if err := os.Rename(l.db(), l.db()+".away"); err != nil {
		t.Fatal(err)
	}
	before := l.now()
	answering(t, theAccount, false)
	code, stdout, stderr := disconnecting(Winterflow, "--yes")
	l.unchanged(before, code, stdout, stderr, "There is no database at "+l.db())

	typing(t, func() (string, error) { return "y\n", os.WriteFile(l.db(), []byte("no database"), 0o600) }, typed(leaverMail), typed(leaverPass), typed(leaverPass))
	code, stdout, stderr = disconnecting(Winterflow)
	if code != 1 || !strings.Contains(stderr, "was not there") || !strings.Contains(stderr, "Nothing was changed.") || l.left() != nil {
		t.Errorf("there meanwhile: exit code %d: %s%s", code, stdout, stderr)
	}
}

// The command that the service names works as it is, typed in any folder.
func TestTheWayOutWorks(t *testing.T) {
	// Never the real one.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\n[ \"$1\" = -u ] && shift 2\nexec \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		url   string
		setup func(t *testing.T, dir, disk string)
	}{
		"relative":              {"w.sqlite", func(*testing.T, string, string) {}},
		"relative, in a folder": {"db/it's.sqlite", func(*testing.T, string, string) {}},
		"a link": {"w.sqlite", func(t *testing.T, dir, disk string) {
			symlink(t, filepath.Join(disk, "w.sqlite"), filepath.Join(dir, "w.sqlite"))
		}},
		"a folder that is a link": {"db/w.sqlite", func(t *testing.T, dir, disk string) { symlink(t, disk, filepath.Join(dir, "db")) }},
		"a link that is relative": {"w.sqlite", func(t *testing.T, dir, disk string) { symlink(t, "../disk/w.sqlite", filepath.Join(dir, "w.sqlite")) }},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir, disk := filepath.Join(root, "service"), filepath.Join(root, "disk")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			tt.setup(t, dir, disk)
			t.Setenv("AGENT_DATA_DIR", filepath.Join(dir, "data"))
			t.Setenv("DATABASE_URL", sqlite.Scheme+tt.url)
			t.Chdir(dir)
			c := &conversion{cfg: config.NewServerConfig("disconnected")}
			d := &serverstate.Disconnected{HadDatabase: true}
			err := c.waitForDatabase(d)
			if !errors.As(err, new(databaseGone)) {
				t.Fatalf("it doesn't wait: %v", err)
			}
			_, command, ok := strings.Cut(err.Error(), "an empty file in its place: ")
			command, _, ended := strings.Cut(command, " - and ")
			if !ok || !ended {
				t.Fatalf("no command in %q", err)
			}
			cmd := exec.CommandContext(context.Background(), "sh", "-c", command)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: %v: %s", command, err, out)
			}
			if gone, err := localdb.Gone(c.cfg.DatabasePath()); gone || err != nil {
				t.Errorf("after %q it is still missing: %v, %v", command, gone, err)
			}
			if err := c.waitForDatabase(d); err != nil {
				t.Errorf("it still waits: %v", err)
			}
		})
	}
}
