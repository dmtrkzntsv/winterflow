package dockercompose

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"winterflow/internal/domain/backup/recipe"
	"winterflow/internal/domain/command"
	"winterflow/pkg/logger"
)

const (
	cloudOwnedText = "Change this in Winterflow cloud."
	unreadableText = "The app's configuration can't be read, so the app can't be changed in the local UI."

	instanceKey = `"template_id":"t1","instance":{"template_id":"t1","template_name":"Shop","revision":1,"key":"k"}`

	// twoCompose has the two http entries the addresses below lead to.
	twoCompose = `services:
  web:
    image: nginx
  admin:
    image: nginx
x-winterflow:
  expose:
    - { container: web, port: 8080 }
    - { container: admin, port: 9000 }
`
)

func localCtx() context.Context { return command.WithLocalOrigin(context.Background()) }

// origins runs a test as the cloud and as the local UI.
func origins(t *testing.T, f func(t *testing.T, ctx context.Context, local bool)) {
	t.Run("cloud", func(t *testing.T) { f(t, context.Background(), false) })
	t.Run("local", func(t *testing.T) { f(t, localCtx(), true) })
}

func saveAs(ctx context.Context, r *Repository, app command.AppPayload) error {
	_, _, err := r.SaveAppChecked(ctx, command.SaveAppRequest{App: app})
	return err
}

func cloudSave(t *testing.T, r *Repository, app command.AppPayload) {
	t.Helper()
	if _, _, err := r.SaveAppChecked(context.Background(), command.SaveAppRequest{App: app, Unchecked: true}); err != nil {
		t.Fatal(err)
	}
}

func configOf(t *testing.T, r *Repository, appID string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.appDataDir(appID), configRel))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func baseRequired(r *Repository, appID string) bool {
	_, err := os.Stat(filepath.Join(r.appDataDir(appID), baseRequiredRel))
	return err == nil
}

// appOps are the changes of an app that is there already. same is the app as
// the editor sends it back.
var appOps = map[string]func(ctx context.Context, r *Repository, same command.AppPayload, first string) error{
	"save": func(ctx context.Context, r *Repository, same command.AppPayload, _ string) error {
		return saveAs(ctx, r, same)
	},
	"rename": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		return r.RenameApp(ctx, "app-1", "other")
	},
	"rollback": func(ctx context.Context, r *Repository, _ command.AppPayload, first string) error {
		_, err := r.Rollback(ctx, "app-1", first)
		return err
	},
	"delete": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		_, err := r.DeleteApp(ctx, "app-1", false, false)
		return err
	},
	"update": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		return r.UpdateApp(ctx, "app-1")
	},
	"start": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		return r.StartApp(ctx, "app-1")
	},
	"stop": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		return r.StopApp(ctx, "app-1")
	},
	"restart": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		return r.RestartApp(ctx, "app-1")
	},
	"backups": func(ctx context.Context, r *Repository, _ command.AppPayload, _ string) error {
		_, err := r.UpdateBackups(ctx, "app-1", []recipe.BackupConfig{}, "")
		return err
	},
}

func TestLocalChangesOfCloudApps(t *testing.T) {
	kinds := map[string]struct {
		extra   string
		refused []string
	}{
		"ordinary": {"", nil},
		"instance": {instanceKey, []string{"save", "rename", "rollback", "delete", "update"}},
		"tunnel":   {viaIngress("shop.example.com"), []string{"rollback", "delete"}},
	}
	for kind, k := range kinds {
		for name, op := range appOps {
			t.Run(kind+"/"+name, func(t *testing.T) {
				origins(t, func(t *testing.T, ctx context.Context, local bool) {
					r, _ := baseRepo(t)
					app := exposePayload("app-1", tunnelCompose, k.extra)
					cloudSave(t, r, app)
					first := headOf(t, r, "app-1")
					if err := r.RenameApp(context.Background(), "app-1", "renamed"); err != nil {
						t.Fatal(err)
					}
					head, config := headOf(t, r, "app-1"), configOf(t, r, "app-1")
					var calls []string
					r.runCompose = func(_ context.Context, _ string, args []string) error {
						calls = append(calls, strings.Join(args, " "))
						return nil
					}
					err := op(ctx, r, app, first)
					refused := local && strings.Contains(" "+strings.Join(k.refused, " ")+" ", " "+name+" ")
					if !refused {
						if err != nil {
							t.Fatalf("err = %v", err)
						}
						return
					}
					wantErr(t, name, err, cloudOwnedText)
					if headOf(t, r, "app-1") != head || configOf(t, r, "app-1") != config || len(calls) != 0 || baseRequired(r, "app-1") {
						t.Errorf("a refused %s changed the app, or ran %v", name, calls)
					}
				})
			})
		}
	}
}

func TestLocalSaveKeepsTunnelAddresses(t *testing.T) {
	ingress := func(domains ...string) string {
		return `"ingress":{"domains":[` + strings.Join(domains, ",") + `],"redirects":[]}`
	}
	const (
		shop  = `{"domain":"shop.example.com","expose":"web:8080","ssl":false,"via":"cloudflare"}`
		stats = `{"domain":"stats.example.com","upstream_port":3000,"ssl":false,"via":"cloudflare"}`
		plain = `{"domain":"home.example.com","expose":"web:8080","ssl":true}`
	)
	same := ingress(shop, stats)
	for name, c := range map[string]struct {
		extra   string
		allowed bool
	}{
		"same":                                 {same, true},
		"order, case":                          {ingress(strings.Replace(stats, "stats", "STATS", 1), strings.Replace(shop, "shop.example", "Shop.Example", 1)), true},
		"another one that is not the tunnel's": {ingress(shop, plain, stats), true},
		"added":                                {ingress(shop, stats, strings.Replace(shop, "shop", "new", 1)), false},
		"removed":                              {ingress(shop), false},
		"no ingress at all":                    {``, false},
		"renamed":                              {ingress(strings.Replace(shop, "shop", "store", 1), stats), false},
		"another expose entry":                 {ingress(strings.Replace(shop, "web:8080", "admin:9000", 1), stats), false},
		"another port":                         {ingress(shop, strings.Replace(stats, "3000", "3001", 1)), false},
		"from a port to an entry":              {ingress(shop, strings.Replace(stats, `"upstream_port":3000`, `"expose":"admin:9000"`, 1)), false},
		"taken off the tunnel":                 {ingress(strings.Replace(shop, `,"via":"cloudflare"`, "", 1), stats), false},
		"its entry's port, pinned":             {same + `,"ports":{"web:8080/http":{"host":PORT,"pinned":true}}`, true},
		"its entry pinned away":                {same + `,"ports":{"web:8080/http":{"host":25000,"pinned":true}}`, false},
		"its port given to another":            {same + `,"ports":{"admin:9000/http":{"host":PORT,"pinned":true}}`, false},
		"another entry pinned":                 {same + `,"ports":{"admin:9000/http":{"host":25000,"pinned":true}}`, true},
		"made from a template":                 {same + "," + instanceKey, false},
	} {
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, _ := baseRepo(t)
				cloudSave(t, r, exposePayload("app-1", twoCompose, same))
				port := portsOf(t, r, "app-1")["web:8080/http"].Host
				head := headOf(t, r, "app-1")
				err := saveAs(ctx, r, exposePayload("app-1", twoCompose+"# edited\n", strings.ReplaceAll(c.extra, "PORT", strconv.Itoa(port))))
				if c.allowed || !local {
					if err != nil {
						t.Fatal(err)
					}
					if local && portsOf(t, r, "app-1")["web:8080/http"].Host != port {
						t.Error("the address leads to another port")
					}
					return
				}
				wantErr(t, name, err, cloudOwnedText)
				if headOf(t, r, "app-1") != head {
					t.Error("a refused save was committed")
				}
			})
		})
	}
}

func TestLocalSaveOfNewApp(t *testing.T) {
	for name, c := range map[string]struct {
		extra string
		want  string
	}{
		"ordinary":       {"", ""},
		"tunnel address": {viaIngress("shop.example.com"), cloudOwnedText},
		"instance":       {instanceKey, cloudOwnedText},
		"no marker":      {`"instance":null`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, _ := baseRepo(t)
				_, _, err := r.SaveAppChecked(ctx, command.SaveAppRequest{App: exposePayload("app-1", tunnelCompose, c.extra), Create: true, SaveID: save1})
				if c.want == "" || !local {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				wantErr(t, name, err, c.want)
				if r.appExists("app-1") {
					t.Error("a refused save left a folder")
				}
			})
		})
	}
}

// The comparison is with what is stored once the save has the app's lock, not
// with what was there when it was asked for.
func TestLocalSaveComparesUnderTheLock(t *testing.T) {
	for name, extra := range map[string]string{"address": viaIngress("shop.example.com"), "marker": instanceKey} {
		t.Run(name, func(t *testing.T) {
			r, _ := baseRepo(t)
			plain := exposePayload("app-1", tunnelCompose, "")
			cloudSave(t, r, plain)
			unlock := r.lockAppOp("app-1") // a save of the cloud is under way
			done := make(chan error, 1)
			go func() { done <- saveAs(localCtx(), r, plain) }()
			time.Sleep(50 * time.Millisecond)
			select {
			case err := <-done:
				t.Fatalf("the save did not wait: %v", err)
			default:
			}
			if _, err := r.saveWithoutDeploy(exposePayload("app-1", tunnelCompose, extra)); err != nil {
				t.Fatal(err)
			}
			unlock()
			wantErr(t, "save", <-done, cloudOwnedText)
		})
	}
}

// A version of an ordinary app from when the cloud owned a part of it, or one
// whose configuration can't be read, is not brought back.
func TestLocalRollbackChecksTheVersion(t *testing.T) {
	const revisionText = "The configuration of that version can't be read, so the local UI can't roll back to it."
	origins(t, func(t *testing.T, ctx context.Context, local bool) {
		r, _ := baseRepo(t)
		plain := exposePayload("app-1", tunnelCompose, "")
		at := map[string]string{}
		for _, v := range []struct{ name, extra string }{{"plain", ""}, {"address", viaIngress("shop.example.com")}, {"marker", instanceKey}} {
			cloudSave(t, r, exposePayload("app-1", tunnelCompose, v.extra))
			at[v.name] = headOf(t, r, "app-1")
		}
		dir := r.appDataDir("app-1")
		writeFileT(t, dir, configRel, "null")
		if _, err := gitCommitAll(dir, "by hand"); err != nil {
			t.Fatal(err)
		}
		at["unreadable"], at["unknown"] = headOf(t, r, "app-1"), strings.Repeat("ab", 20)
		cloudSave(t, r, plain)
		head := headOf(t, r, "app-1")
		for _, c := range []struct{ version, want string }{
			{"address", cloudOwnedText}, {"marker", cloudOwnedText}, {"unreadable", revisionText}, {"unknown", revisionText}, {"plain", ""},
		} {
			_, err := r.Rollback(ctx, "app-1", at[c.version])
			switch {
			case local && c.want != "":
				wantErr(t, c.version, err, c.want)
				if headOf(t, r, "app-1") != head || baseRequired(r, "app-1") {
					t.Errorf("%s: a refused rollback changed the app", c.version)
				}
			case err != nil && c.version != "unknown":
				t.Errorf("%s: %v", c.version, err)
			}
		}
	})
}

func TestLocalChangeOfUnreadableApp(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, path string){
		"null":    func(t *testing.T, path string) { writeRaw(t, path, "null") },
		"cut":     func(t *testing.T, path string) { writeRaw(t, path, `{"name":`) },
		"list":    func(t *testing.T, path string) { writeRaw(t, path, `[]`) },
		"ingress": func(t *testing.T, path string) { writeRaw(t, path, `{"name":"x","ingress":"none"}`) },
		"gone": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
		"no right": func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("file permissions do not stop root")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for op, run := range appOps {
			t.Run(name+"/"+op, func(t *testing.T) {
				origins(t, func(t *testing.T, ctx context.Context, local bool) {
					r, _ := baseRepo(t)
					app := exposePayload("app-1", tunnelCompose, "")
					cloudSave(t, r, app)
					first := headOf(t, r, "app-1")
					spoil(t, filepath.Join(r.appDataDir("app-1"), configRel))
					err := run(ctx, r, app, first)
					control := op == "start" || op == "stop" || op == "restart"
					if local && !control {
						wantErr(t, op, err, unreadableText)
						if headOf(t, r, "app-1") != first {
							t.Error("committed")
						}
					} else if err != nil && err.Error() == unreadableText {
						t.Errorf("refused: %v", err)
					}
				})
			})
		}
	}
}

func writeRaw(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// localCommits are the changes that end in a commit, with what it says.
func localCommits(t *testing.T) map[string]func(t *testing.T) (r *Repository, appID, subject string, run func(ctx context.Context) error) {
	app := func(t *testing.T) (*Repository, command.AppPayload) {
		r, _ := baseRepo(t)
		p := filePayload("one")
		cloudSave(t, r, p)
		return r, p
	}
	return map[string]func(t *testing.T) (*Repository, string, string, func(context.Context) error){
		"save": func(t *testing.T) (*Repository, string, string, func(context.Context) error) {
			r, _ := app(t)
			return r, "app-1", "save demo", func(ctx context.Context) error { return saveAs(ctx, r, filePayload("two")) }
		},
		"rename": func(t *testing.T) (*Repository, string, string, func(context.Context) error) {
			r, _ := app(t)
			return r, "app-1", "rename to other", func(ctx context.Context) error { return r.RenameApp(ctx, "app-1", "other") }
		},
		"rollback": func(t *testing.T) (*Repository, string, string, func(context.Context) error) {
			r, _ := app(t)
			first := headOf(t, r, "app-1")
			cloudSave(t, r, filePayload("two"))
			return r, "app-1", "rollback to " + first[:8], func(ctx context.Context) error { _, err := r.Rollback(ctx, "app-1", first); return err }
		},
		"source update": func(t *testing.T) (*Repository, string, string, func(context.Context) error) {
			r, _ := baseRepo(t)
			up, commit := newUpstream(t)
			commit("compose.yml", "services: {}\n")
			p := sourcePayload(up, "")
			cloudSave(t, r, p)
			news := commit("compose.yml", "services: {}\n# news\n")
			return r, p.AppID, "update source to " + news[:8], func(ctx context.Context) error { return r.UpdateApp(ctx, p.AppID) }
		},
		"backups": func(t *testing.T) (*Repository, string, string, func(context.Context) error) {
			r, _ := baseRepo(t)
			p := exposePayload("app-1", baseCompose, "")
			cloudSave(t, r, p)
			return r, "app-1", "update backups", func(ctx context.Context) error {
				_, err := r.UpdateBackups(ctx, "app-1", []recipe.BackupConfig{{Name: "db", Every: "12h"}}, "")
				return err
			}
		},
	}
}

func TestLocalCommitSaysSo(t *testing.T) {
	for name, setup := range localCommits(t) {
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, appID, subject, run := setup(t)
				if err := run(ctx); err != nil {
					t.Fatal(err)
				}
				if local {
					subject += " (local UI)"
				}
				if log, err := gitLog(r.appDataDir(appID)); err != nil || log[0].Subject != subject {
					t.Errorf("the commit says %q (%v), want %q", log[0].Subject, err, subject)
				}
				// The base leaves the backups out, so their change does not need it.
				if want := local && name != "backups"; baseRequired(r, appID) != want {
					t.Errorf("a base is required: %v, want %v", !want, want)
				}
			})
		})
	}
}

// The mark is there before the commit: a crash between the two must not let an
// old control plane save over the local change.
func TestLocalChangeRequiresBaseBeforeItsCommit(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root")
	}
	for name, setup := range localCommits(t) {
		if name == "backups" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, appID, _, run := setup(t)
				objects := filepath.Join(r.appDataDir(appID), ".git", "objects")
				lock := func(mode os.FileMode) {
					_ = filepath.WalkDir(objects, func(p string, d fs.DirEntry, _ error) error {
						if d != nil && d.IsDir() {
							_ = os.Chmod(p, mode)
						}
						return nil
					})
				}
				lock(0o500)
				t.Cleanup(func() { lock(0o700) })
				if err := run(ctx); err == nil || !strings.Contains(err.Error(), "commit") {
					t.Fatalf("err = %v, want a failed commit", err)
				}
				if baseRequired(r, appID) != local {
					t.Errorf("a base is required: %v", !local)
				}
			})
		})
	}
}

func TestLocalSourceUpdateWithoutNewsRequiresNoBase(t *testing.T) {
	r, _ := baseRepo(t)
	up, commit := newUpstream(t)
	commit("compose.yml", "services: {}\n")
	p := sourcePayload(up, "")
	cloudSave(t, r, p)
	if err := r.UpdateApp(localCtx(), p.AppID); err != nil {
		t.Fatal(err)
	}
	if baseRequired(r, p.AppID) {
		t.Error("nothing was changed, yet a base is required")
	}
}

func TestLocalControlIsLogged(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart", "update", "delete"} {
		t.Run(action, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, _ := baseRepo(t)
				app := exposePayload("app-1", tunnelCompose, "")
				cloudSave(t, r, app)
				var out bytes.Buffer
				r.log = &logger.Logger{Logger: slog.New(slog.NewTextHandler(&out, nil))}
				if err := appOps[action](ctx, r, app, ""); err != nil {
					t.Fatal(err)
				}
				line := "app_id=app-1 action=" + action + " origin=local"
				if strings.Contains(out.String(), line) != local {
					t.Errorf("log: %s", out.String())
				}
			})
		})
	}
}

// A restore of the folder with the app's own configuration would be a rollback
// by another way.
func TestLocalRestoreOfOwnFiles(t *testing.T) {
	r := newBackupRepo(t)
	data := r.cfg.GetAgentDataDir()
	app := r.appDataDir("app-1")
	other := t.TempDir()
	link := filepath.Join(other, "link")
	if err := os.Symlink(app, link); err != nil {
		t.Fatal(err)
	}
	for source, refused := range map[string]bool{
		filepath.Join(app, "media"):           false,
		other:                                 false,
		data + "-beside":                      false,
		app:                                   true,
		filepath.Join(app, ".winterflow"):     true,
		filepath.Join(app, ".git", "objects"): true,
		r.cfg.GetAppsDataDir():                true,
		filepath.Join(data, "vars"):           true,
		data:                                  true,
		filepath.Dir(data):                    true,
		"/":                                   true,
		link:                                  true,
		filepath.Join(link, ".winterflow", "nowhere"): true,
	} {
		config := strings.ReplaceAll(configJSON, "/data/apps-data/app-1/media", source)
		r.mountCache = map[string]mountCacheEntry{}
		(&fakeComposeConfig{out: config}).install(r.Repository)
		if err := r.CheckLocalRestore(context.Background(), "app-1", "media"); err != nil {
			t.Errorf("%s: the cloud was refused: %v", source, err)
		}
		err := r.CheckLocalRestore(localCtx(), "app-1", "media")
		if refused != errors.Is(err, errLocalRestore) || !refused && err != nil {
			t.Errorf("%s: err = %v, refused should be %v", source, err, refused)
		}
	}
	if err := r.CheckLocalRestore(localCtx(), "app-1", "database"); err != nil {
		t.Errorf("a volume: %v", err)
	}
}
