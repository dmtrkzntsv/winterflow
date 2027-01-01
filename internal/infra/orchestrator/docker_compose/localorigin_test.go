package dockercompose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// crooked are configurations that Go's decoder reads in one way as sent and in
// another once their keys were sorted again, or that the agent's own readers
// (by a struct, by a map) do not agree on. reads is what the stored one gives:
// its tunnel hostnames, and "marker".
var crooked = map[string]struct{ config, reads string }{
	"another ingress":     {`{"name":"app-1",FILES,"ingress":{"domains":[EVIL]},"Ingress":{"domains":[SHOP]}}`, "evil.example.com"},
	"ingress null":        {`{"name":"app-1",FILES,"ingress":null,"Ingress":{"domains":[SHOP]}}`, ""},
	"ingress twice":       {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"ingress":{"redirects":[]}}`, ""},
	"marker":              {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"instance":{"key":"k"},"Instance":null}`, "shop.example.com marker"},
	"marker, other s":     {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"instance":{"key":"k"},"inſtance":null}`, "shop.example.com"},
	"in a domain":         {`{"name":"app-1",FILES,"ingress":{"domains":[{"domain":"evil.example.com","Domain":"shop.example.com","expose":"web:8080","via":"cloudflare"}]}}`, "evil.example.com"},
	"one, other case":     {`{"name":"app-1",FILES,"Ingress":{"domains":[SHOP]}}`, "shop.example.com"},
	"ports, other case":   {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"Ports":{}}`, "shop.example.com"},
	"backups, other case": {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"Backups":[]}`, "shop.example.com"},
	"source, other case":  {`{"name":"app-1",FILES,"ingress":{"domains":[SHOP]},"Source":{}}`, "shop.example.com"},
}

func crookedConfig(text string) []byte {
	const domain = `{"domain":"NAME.example.com","expose":"web:8080","ssl":false,"via":"cloudflare"}`
	return []byte(strings.NewReplacer("FILES", `"files":[{"filename":"compose.yml","is_encrypted":false}],"variables":[]`,
		"SHOP", strings.Replace(domain, "NAME", "shop", 1), "EVIL", strings.Replace(domain, "NAME", "evil", 1)).Replace(text))
}

// readsAs is what the agent takes the app's stored configuration for.
func readsAs(t *testing.T, r *Repository) string {
	t.Helper()
	apps, complete := r.TunnelApps()
	if !complete || len(apps) != 1 {
		t.Fatalf("tunnel report: %+v, complete %v", apps, complete)
	}
	var out []string
	for _, route := range apps[0].Routes {
		out = append(out, route.Hostname)
	}
	var cfg struct{ Instance any }
	if err := json.Unmarshal([]byte(configOf(t, r, "app-1")), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Instance != nil {
		out = append(out, "marker")
	}
	return strings.Join(out, " ")
}

func TestLocalSaveOfCrookedConfig(t *testing.T) {
	for name, c := range crooked {
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, _ := baseRepo(t)
				app := exposePayload("app-1", tunnelCompose, viaIngress("shop.example.com"))
				cloudSave(t, r, app)
				head := headOf(t, r, "app-1")
				app.Config = crookedConfig(c.config)
				err := saveAs(ctx, r, app)
				if !local { // what the stored one would be read as
					if err != nil {
						t.Fatal(err)
					}
					if got := readsAs(t, r); got != c.reads {
						t.Errorf("stored, it reads as %q, want %q", got, c.reads)
					}
					return
				}
				wantErr(t, "save", err, unreadableText)
				if headOf(t, r, "app-1") != head || readsAs(t, r) != "shop.example.com" {
					t.Error("a refused save changed the app")
				}
			})
		})
	}
}

// Without an address, the marker is all that there is to find.
func TestLocalRollbackToHiddenMarker(t *testing.T) {
	origins(t, func(t *testing.T, ctx context.Context, local bool) {
		r, _ := baseRepo(t)
		app := exposePayload("app-1", tunnelCompose, "")
		cloudSave(t, r, app)
		dir := r.appDataDir("app-1")
		writeFileT(t, dir, configRel, string(crookedConfig(`{"name":"app-1",FILES,"instance":{"key":"k"},"Instance":null}`)))
		if _, err := gitCommitAll(dir, "by hand"); err != nil {
			t.Fatal(err)
		}
		version := headOf(t, r, "app-1")
		cloudSave(t, r, app)
		_, err := r.Rollback(ctx, "app-1", version)
		if !local {
			if err != nil {
				t.Fatal(err)
			}
			if got := readsAs(t, r); got != "marker" {
				t.Errorf("stored, it reads as %q, want the marker", got)
			}
			return
		}
		wantErr(t, "rollback", err, "The configuration of that version can't be read, so the local UI can't roll back to it.")
	})
}

// The version is judged as the rollback would leave it: of an ordinary app, none
// of these may come back.
func TestLocalRollbackToCrookedConfig(t *testing.T) {
	for name, c := range crooked {
		t.Run(name, func(t *testing.T) {
			origins(t, func(t *testing.T, ctx context.Context, local bool) {
				r, _ := baseRepo(t)
				app := exposePayload("app-1", tunnelCompose, "")
				cloudSave(t, r, app)
				dir := r.appDataDir("app-1")
				writeFileT(t, dir, configRel, string(crookedConfig(c.config)))
				if _, err := gitCommitAll(dir, "by hand"); err != nil {
					t.Fatal(err)
				}
				version := headOf(t, r, "app-1")
				cloudSave(t, r, app)
				head := headOf(t, r, "app-1")
				_, err := r.Rollback(ctx, "app-1", version)
				if !local {
					if err != nil {
						t.Fatal(err)
					}
					if got := readsAs(t, r); got != c.reads {
						t.Errorf("stored, it reads as %q, want %q", got, c.reads)
					}
					return
				}
				wantErr(t, "rollback", err, "The configuration of that version can't be read, so the local UI can't roll back to it.")
				if headOf(t, r, "app-1") != head || readsAs(t, r) != "" {
					t.Error("a refused rollback changed the app")
				}
			})
		})
	}
}

func TestCheckKeys(t *testing.T) {
	for config, ok := range map[string]bool{
		`{"a":{"x":1},"b":{"x":2},"c":[{"x":1},{"x":2}],"x":3}`:             true,
		`{"a":"a","b":["b","b","B"]}`:                                       true,
		`{"a":1,"b":{},"A":1}`:                                              false,
		`{"a":[[{"b":1,"c":[],"b":2}]]}`:                                    false,
		`{"k":1,"\u212a":2}`:                                                false,
		`{"a_b":1,"a-b":2}`:                                                 true,
		`{"ingress":{"domains":[{"Via":"x"}]}}`:                             false,
		`{"Whatever":1}`:                                                    true,
		`{"ports":{"Files:80/http":{"host":1},"files:80/http":{"host":2}}}`: true,
		`{"ports":{"Files":{"host":1}}}`:                                    true,
		`{"ports":{"web:80/http":{"host":1},"web:80/http":{"host":2}}}`:     false,
		`{"ports":{"web:80/http":{"host":1,"Host":2}}}`:                     false,
		`{"ports":{},"Ports":{}}`:                                           false,
		`{"Ports":{}}`:                                                      false,
		`{"a":{"ports":{"b":1,"B":2}}}`:                                     false,
		`[{"ports":{"b":1,"B":2}}]`:                                         false,
		strings.Repeat(`{"a":`, 20000) + "1" + strings.Repeat("}", 20000):   false,
	} {
		if _, err := readCloudOwned([]byte(config)); (err == nil) != ok {
			t.Errorf("%.60s: err = %v, want it read: %v", config, err, ok)
		}
	}
	// A large one costs no more than reading it.
	var b strings.Builder
	for i := range 200000 {
		fmt.Fprintf(&b, `,"key%d":1`, i)
	}
	start := time.Now()
	if _, err := readCloudOwned([]byte("{" + b.String()[1:] + "}")); err != nil || time.Since(start) > 10*time.Second {
		t.Errorf("200,000 keys: %v after %s", err, time.Since(start))
	}
}

// Two services whose names differ in letter case only are two services.
func TestLocalChangeOfServicesThatDifferInCase(t *testing.T) {
	const compose = `services:
  Files:
    image: nginx
  files:
    image: nginx
x-winterflow:
  expose:
    - { container: Files, port: 80 }
    - { container: files, port: 80 }
`
	r, _ := baseRepo(t)
	cloudSave(t, r, exposePayload("app-1", compose, ""))
	if cfg := configOf(t, r, "app-1"); !strings.Contains(cfg, `"Files:80/http"`) || !strings.Contains(cfg, `"files:80/http"`) {
		t.Fatalf("config = %s", cfg)
	}
	if err := saveAs(localCtx(), r, exposePayload("app-1", compose+"# edited\n", "")); err != nil {
		t.Errorf("save: %v", err)
	}
	if err := r.RenameApp(localCtx(), "app-1", "other"); err != nil {
		t.Errorf("rename: %v", err)
	}
	if _, err := r.DeleteApp(localCtx(), "app-1", false, false); err != nil {
		t.Errorf("delete: %v", err)
	}
}

// What is stored stays readable for the tunnel report: another letter case is
// kept in the old spelling, and what the report refuses is refused here.
func TestLocalSaveStaysInTheTunnelReport(t *testing.T) {
	const shop = `{"domain":"shop.example.com","expose":"web:8080","ssl":false,"via":"cloudflare"}`
	for name, c := range map[string]struct{ ingress, want string }{
		"letter case":  {`{"domains":[` + strings.Replace(shop, "shop.example", "Shop.Example", 1) + `],"redirects":[]}`, ""},
		"another via":  {`{"domains":[` + strings.Replace(shop, `"cloudflare"`, `"x"`, 1) + `],"redirects":[]}`, cloudOwnedText},
		"via, case":    {`{"domains":[` + strings.Replace(shop, `"cloudflare"`, `"Cloudflare"`, 1) + `],"redirects":[]}`, cloudOwnedText},
		"a redirect":   {`{"domains":[` + shop + `],"redirects":[{"domain":"shop.example.com","to":"https://example.com","code":301}]}`, "invalid ingress: redirects are not available on a Cloudflare tunnel hostname"},
		"a bad domain": {`{"domains":[` + shop + `,{"domain":"no host","expose":"web:8080","ssl":false}],"redirects":[]}`, `invalid ingress: domain: "no host" is not a valid lowercase hostname`},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := baseRepo(t)
			cloudSave(t, r, exposePayload("app-1", tunnelCompose, viaIngress("shop.example.com")))
			err := saveAs(localCtx(), r, exposePayload("app-1", tunnelCompose+"# edited\n", `"note":12345678901234567890,"ingress":`+c.ingress))
			if c.want != "" {
				wantErr(t, "save", err, c.want)
			} else if err != nil {
				t.Fatal(err)
			} else if config := configOf(t, r, "app-1"); strings.Contains(config, "Shop") {
				t.Errorf("stored: %s", config)
			}
			if got := readsAs(t, r); got != "shop.example.com" {
				t.Errorf("the report has %q", got)
			}
		})
	}
}

// The editor always says what its save was based on. Reloading, which the text
// for a stale one asks for, would not help here.
func TestLocalSaveOfUnreadableAppWithBase(t *testing.T) {
	for _, config := range []string{`null`, `{"name":`} {
		t.Run(config, func(t *testing.T) {
			r, _ := baseRepo(t)
			app := exposePayload("app-1", tunnelCompose, "")
			cloudSave(t, r, app)
			base := baseOf(t, r, "app-1")
			writeRaw(t, filepath.Join(r.appDataDir("app-1"), configRel), config)
			_, _, err := r.SaveAppChecked(localCtx(), command.SaveAppRequest{App: app, Base: base, SaveID: save1})
			wantErr(t, config, err, unreadableText)
		})
	}
}

// A local change that fails leaves the app as it was, and the mark that saves
// have to name their base may stay. What the running app wrote is its own.
func TestFailedLocalChangePutsBackTheApp(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anything")
	}
	changes := map[string]func(r *Repository, first string) error{
		"save":     func(r *Repository, _ string) error { return saveAs(localCtx(), r, filePayload("c")) },
		"rollback": func(r *Repository, first string) error { _, err := r.Rollback(localCtx(), "app-1", first); return err },
	}
	for name, change := range changes {
		for _, c := range []struct {
			why  string
			stop func(t *testing.T, dir string) (allow func())
		}{
			{"commit", noCommits},
			{"mark", func(t *testing.T, dir string) func() {
				writeFileT(t, dir, baseRequiredRel+".tmp/x", "in the way")
				return func() { _ = os.RemoveAll(filepath.Join(dir, baseRequiredRel+".tmp")) }
			}},
		} {
			t.Run(name+"/"+c.why, func(t *testing.T) {
				r, _ := baseRepo(t)
				saveOK(t, r, command.SaveAppRequest{App: filePayload("a")})
				first := headOf(t, r, "app-1")
				saveOK(t, r, command.SaveAppRequest{App: filePayload("b")})
				dir := r.appDataDir("app-1")
				writeFileT(t, dir, "live.db", "live")
				head := headOf(t, r, "app-1")
				allow := c.stop(t, dir)
				if err := change(r, first); err == nil {
					t.Fatal("the change went through")
				}
				wantIn(t, dir, map[string]string{"a.txt": "b", "live.db": "live"})
				if headOf(t, r, "app-1") != head || baseRequired(r, "app-1") != (c.why == "commit") {
					t.Errorf("head moved, or base required = %v", baseRequired(r, "app-1"))
				}
				allow()
				saveOK(t, r, command.SaveAppRequest{App: filePayload("d"), Base: baseOf(t, r, "app-1")})
			})
		}
	}
}
