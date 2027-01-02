package dockercompose

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/model"
	"winterflow/internal/infra/appsfolder"
	agentvars "winterflow/internal/infra/vars"
	"winterflow/pkg/config"
)

// CloudUse is what the apps of a server have from Winterflow cloud.
type CloudUse struct {
	// Addresses are the hostnames that go through the Cloudflare tunnel.
	Addresses []string
	// Unread are the apps whose addresses can't be read.
	Unread []string
	// Variables are the apps with a variable that the cloud gave its value:
	// a shared one they were rendered with, or a built-in one about the server or
	// its organization.
	Variables []string
}

// ReadCloudUse reads the files of the apps and changes nothing. It doesn't need
// the agent, which may run.
func ReadCloudUse(cfg *config.ServerConfig) (CloudUse, error) {
	var use CloudUse
	folder, err := appsfolder.Read(cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return use, nil // no app was ever made
	}
	if err != nil {
		return use, err
	}
	r := &Repository{cfg: cfg}
	// Those without a value as long as the cloud sent nothing.
	var fromCloud []string
	for name, value := range agentvars.ServerBuiltins(command.SyncVarsRequest{}, "set", "set") {
		if value == "" {
			fromCloud = append(fromCloud, name)
		}
	}
	for _, e := range folder.Apps {
		dir := filepath.Join(cfg.GetAppsDataDir(), e.Name())
		_, raw, err := r.readAppConfig(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // not an app
		}
		var ingress *model.Ingress
		if err == nil {
			ingress, err = model.ParseIngress(raw)
		}
		if err != nil {
			use.Unread = append(use.Unread, e.Name())
		}
		if ingress != nil {
			for _, d := range ingress.Domains {
				if d.Via == model.ViaCloudflare {
					use.Addresses = append(use.Addresses, strings.ToLower(d.Domain))
				}
			}
		}
		if r.usesAny(dir, fromCloud) {
			use.Variables = append(use.Variables, e.Name())
		}
	}
	slices.Sort(use.Addresses)
	use.Addresses = slices.Compact(use.Addresses)
	return use, nil
}

// usesAny reports whether the app in dir refers to one of names, or to a shared
// variable: one that it was rendered with. One with a file that can't be read
// may.
func (r *Repository) usesAny(dir string, names []string) bool {
	for _, rel := range append([]string{envRel, envSharedRel, envSharedSecretsRel}, r.appComposeFiles(dir)...) {
		f, err := os.Open(filepath.Join(dir, rel))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if err == nil {
			_ = f.Close()
		}
	}
	refs := r.scanRefs(dir)
	if slices.ContainsFunc(names, func(name string) bool { return refs[name] }) {
		return true
	}
	for _, rel := range []string{envSharedRel, envSharedSecretsRel} {
		raw, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			continue
		}
		for name := range parseEnv(raw) {
			if refs[name] && !strings.HasPrefix(name, "WF_") {
				return true
			}
		}
	}
	return false
}

// RestoreRecorded reports whether a restore of a backup runs on the server with
// that data folder, or was cut short and not looked at since.
func RestoreRecorded(dataDir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(dataDir, "backups", restoreMarkName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
