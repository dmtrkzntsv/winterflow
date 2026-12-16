// Package agentsettings is the agent's settings file,
// {AGENT_DATA_DIR}/settings.json: one JSON object per section. exec holds
// the limits for commands run inside app containers; backups, monitoring,
// ports and ingress are the server's own options, copied once from the
// server's environment (FromEnv) when the agent first has none.
//
// The file is the truth. Sections and keys the agent does not know are
// kept as they are on a save. After a read in which the four server
// sections were all clean, the file is also kept as
// settings.last-good.json: a value that is missing or unusable later (or a
// file that no longer parses) takes its last good value, then its default,
// so one typo never switches ingress off or shortens backup retention.
package agentsettings

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"winterflow/internal/domain/command"
	"winterflow/pkg/fsutil"
)

// FileName is the settings file's name inside the agent's data directory.
const FileName = "settings.json"

// LastGoodFileName is the copy of the last settings file that read clean.
const LastGoodFileName = "settings.last-good.json"

const (
	sectionExec       = "exec"
	sectionBackups    = "backups"
	sectionMonitoring = "monitoring"
	sectionPorts      = "ports"
	sectionIngress    = "ingress"
	sectionFile       = "file"
)

// serverSections are the sections copied from env, in their fixed order.
var serverSections = []string{sectionBackups, sectionMonitoring, sectionPorts, sectionIngress}

// ErrStale refuses a save of a section changed since it was read.
var ErrStale = errors.New("These settings were changed meanwhile. Reload and try again.")

// Values are the settings in use, every section filled in.
type Values struct {
	Exec       command.ExecSettings
	Backups    command.BackupSettings
	Monitoring command.MonitoringSettings
	Ports      command.PortSettings
	Ingress    command.IngressSettings
}

// Settings answers the values with every section set.
func (v Values) Settings() command.Settings {
	backups, monitoring, ports, ingress := v.Backups, v.Monitoring, v.Ports, v.Ingress
	return command.Settings{Exec: v.Exec, Backups: &backups, Monitoring: &monitoring, Ports: &ports, Ingress: &ingress}
}

func defaultValues() Values {
	return Values{
		Exec:       command.DefaultExecSettings(),
		Backups:    command.DefaultBackupSettings(),
		Monitoring: command.DefaultMonitoringSettings(),
		Ports:      command.DefaultPortSettings(),
		Ingress:    command.DefaultIngressSettings(),
	}
}

// Snapshot is one read of the settings.
type Snapshot struct {
	Values Values
	// Bases holds, per section, a hash of the section as stored in
	// settings.json; nil while the file does not parse.
	Bases    map[string]string
	Problems []command.Problem
	// RetentionClean is true only when backups.retention_days was read
	// cleanly from settings.json itself. No backup copy is deleted by a
	// retention rule otherwise.
	RetentionClean bool
}

// Store reads and saves the settings file. One mutex serializes every read
// and save (read, merge, check and rename), so the last save wins. Nothing
// outside the package is called while it is held.
type Store struct {
	path, lastGood string

	mu sync.Mutex
	// inited is set by Init; before it nothing is copied from env.
	inited bool
	// settled: the copy from env is decided for this store and env values
	// are never used again. While inited && !settled the copy is pending:
	// env values apply from memory and every read tries again.
	settled bool
	env     EnvCopy
	// created: this store wrote the copy from env.
	created bool
}

// New returns the store of {dataDir}/settings.json.
func New(dataDir string) *Store {
	return &Store{path: filepath.Join(dataDir, FileName), lastGood: filepath.Join(dataDir, LastGoodFileName)}
}

// Init reads the moved env variables and, when the agent has never had
// the server sections (neither settings.json nor the last good copy holds
// them), writes them from env in one write. It runs once, before anything
// reads a setting; later calls do nothing.
func (s *Store) Init(lookup func(string) (string, bool)) {
	env := FromEnv(lookup) // before the lock: lookup is the caller's
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inited {
		return
	}
	s.inited = true
	s.env = env
	f := s.readFile()
	if s.settle(&f, true) {
		s.keepLastGood(f)
	}
}

// Load answers the settings in use.
func (s *Store) Load() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.readFile()
	s.settle(&f, true)
	snap := s.snapshot(f)
	if s.isSettled() {
		if p, failed := s.keepLastGood(f); failed {
			snap.Problems = append(snap.Problems, p)
		}
	}
	return snap
}

// Retention answers backups.retention_days and whether it was read cleanly
// from settings.json.
func (s *Store) Retention() (days int, clean bool) {
	snap := s.Load()
	return snap.Values.Backups.RetentionDays, snap.RetentionClean
}

// Get answers the settings with defaults filled in. The warning is "" when
// the file and its exec section read cleanly; otherwise it names what was
// wrong.
func (s *Store) Get() (command.Settings, string) {
	snap := s.Load()
	return snap.Values.Settings(), snap.Warning()
}

// Warning is the text an older API shows for the snapshot: "" when the file
// and its exec section read cleanly; otherwise what was wrong.
func (snap Snapshot) Warning() string {
	var warns []string
	for _, p := range snap.Problems {
		if p.ID == "file.read" || p.Section == sectionExec {
			warns = append(warns, p.Message)
		}
	}
	return strings.Join(warns, "; ")
}

// Exec answers the exec section, defaults filled in.
func (s *Store) Exec() command.ExecSettings {
	return s.Load().Values.Exec
}

// Save replaces the sections given in the request and answers the settings
// as saved. A new section needs its base from the last read (ErrStale when
// missing or different). A value out of range, a stale base, or a file that
// does not parse fails the save and leaves the file as it was.
func (s *Store) Save(in command.SettingsSaveRequest) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.readFile()
	// A copy still due is written by this save, with the saved sections.
	pendingCopy := !s.settle(&f, false) && f.state != fileBroken
	if f.state == fileBroken {
		return Snapshot{}, f.err
	}
	if in.Exec == nil && !in.ServerSections() { // nothing to replace
		return s.snapshot(f), nil
	}
	if err := in.Validate(); err != nil {
		return Snapshot{}, err
	}
	given := map[string]any{}
	if in.Exec != nil {
		given[sectionExec] = *in.Exec
	}
	if in.Backups != nil {
		given[sectionBackups] = command.BackupSettings(*in.Backups)
	}
	if in.Monitoring != nil {
		given[sectionMonitoring] = command.MonitoringSettings(*in.Monitoring)
	}
	if in.Ports != nil {
		given[sectionPorts] = command.PortSettings(*in.Ports)
	}
	if in.Ingress != nil {
		given[sectionIngress] = command.IngressSettings(*in.Ingress)
	}
	for _, name := range serverSections {
		if _, ok := given[name]; ok && in.Bases[name] != sectionBase(f.top[name]) {
			return Snapshot{}, ErrStale
		}
	}

	top := cloneTop(f.top)
	if pendingCopy { // still none of the four: env fills the ones not saved
		for name, v := range s.envSections() {
			if _, ok := given[name]; !ok {
				given[name] = v
			}
		}
	}
	for _, name := range append([]string{sectionExec}, serverSections...) {
		v, ok := given[name]
		if !ok {
			continue
		}
		raw, err := mergeSection(top[name], v)
		if err != nil {
			return Snapshot{}, fmt.Errorf("encode %s: %w", name, err)
		}
		top[name] = raw
	}
	data, err := encode(top)
	if err != nil {
		return Snapshot{}, fmt.Errorf("encode %s: %w", s.path, err)
	}
	if err := fsutil.WriteFileAtomic(s.path, data, 0o600, ".settings-*.tmp"); err != nil {
		return Snapshot{}, fmt.Errorf("write %s: %w", s.path, err)
	}
	if pendingCopy {
		s.settled, s.created = true, true
	}
	f = fileRead{state: fileParsed, top: top, data: data}
	snap := s.snapshot(f)
	if s.isSettled() {
		if p, failed := s.keepLastGood(f); failed {
			snap.Problems = append(snap.Problems, p)
		}
	}
	return snap, nil
}

// isSettled reports whether the file alone decides the values: always
// before Init, and after it once the copy from env is decided.
func (s *Store) isSettled() bool { return !s.inited || s.settled }

type fileState int

const (
	fileMissing fileState = iota
	fileParsed
	fileBroken // unreadable or not a JSON object
)

type fileRead struct {
	state fileState
	top   map[string]json.RawMessage // fileParsed
	data  []byte                     // fileParsed: the bytes read
	err   error                      // fileBroken: names the file
}

// readFile reads settings.json; only a file that does not exist is
// missing, any other failure is broken.
func (s *Store) readFile() fileRead {
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileRead{state: fileMissing, top: map[string]json.RawMessage{}}
	}
	if err != nil {
		return fileRead{state: fileBroken, err: fmt.Errorf("read %s: %w", s.path, err)}
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return fileRead{state: fileBroken, err: fmt.Errorf("%s does not parse: %w", s.path, err)}
	}
	if top == nil { // the file holds null
		top = map[string]json.RawMessage{}
	}
	return fileRead{state: fileParsed, top: top, data: data}
}

// readLastGood reads the last good copy's sections; nil when it is
// missing, unreadable or does not parse.
func (s *Store) readLastGood() map[string]json.RawMessage {
	data, err := os.ReadFile(s.lastGood)
	if err != nil {
		return nil
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return nil
	}
	return top
}

// lastGoodExists is true unless the last good copy provably does not
// exist: an unreadable or corrupt copy still counts.
func (s *Store) lastGoodExists() bool {
	_, err := os.Lstat(s.lastGood)
	return !errors.Is(err, fs.ErrNotExist)
}

// settle decides the copy from env while it is pending (inited, not
// settled). When neither file holds the server sections and write is set,
// it copies them from env in one write and replaces f by what was written.
// It answers whether the store is settled.
func (s *Store) settle(f *fileRead, write bool) bool {
	if s.isSettled() {
		return true
	}
	if f.state == fileParsed && hasServerSection(f.top) {
		s.settled = true
		return true
	}
	if s.lastGoodExists() {
		s.settled = true
		return true
	}
	if f.state == fileBroken || !write {
		return false
	}
	top := cloneTop(f.top)
	for name, v := range s.envSections() {
		raw, err := mergeSection(top[name], v)
		if err != nil {
			return false
		}
		top[name] = raw
	}
	data, err := encode(top)
	if err != nil {
		return false
	}
	if fsutil.WriteFileAtomic(s.path, data, 0o600, ".settings-*.tmp") != nil {
		return false
	}
	s.settled, s.created = true, true
	*f = fileRead{state: fileParsed, top: top, data: data}
	return true
}

func (s *Store) envSections() map[string]any {
	v := s.env.Values
	return map[string]any{
		sectionBackups:    v.Backups,
		sectionMonitoring: v.Monitoring,
		sectionPorts:      v.Ports,
		sectionIngress:    v.Ingress,
	}
}

// envTop is env's four server sections as settings.json would hold them.
func (s *Store) envTop() map[string]json.RawMessage {
	top := map[string]json.RawMessage{}
	for name, v := range s.envSections() {
		if raw, err := json.Marshal(v); err == nil {
			top[name] = raw
		}
	}
	return top
}

// hasServerSection reports whether top holds any of the four server
// sections (null counts as absent).
func hasServerSection(top map[string]json.RawMessage) bool {
	for _, name := range serverSections {
		if raw, ok := top[name]; ok && !isNull(raw) {
			return true
		}
	}
	return false
}

// keepLastGood writes the file's bytes as the last good copy when its four
// server sections read clean and the copy differs. failed is true, with
// the file.last_good warning, when that write failed.
func (s *Store) keepLastGood(f fileRead) (p command.Problem, failed bool) {
	if f.state != fileParsed {
		return command.Problem{}, false
	}
	if _, clean := readServer(f.top, nil, fromLastGood); !clean {
		return command.Problem{}, false
	}
	if old, err := os.ReadFile(s.lastGood); err == nil && bytes.Equal(old, f.data) {
		return command.Problem{}, false
	}
	if err := fsutil.WriteFileAtomic(s.lastGood, f.data, 0o600, ".settings-last-good-*.tmp"); err != nil {
		return command.Problem{
			ID: "file.last_good", Section: sectionFile, Severity: command.SeverityWarning,
			Message: "The last good copy of the settings, " + s.lastGood + ", can't be written, " +
				"so a later mistake in settings.json would fall back to older settings or the defaults.",
		}, true
	}
	return command.Problem{}, false
}

// snapshot builds the values, bases and problems from one read.
func (s *Store) snapshot(f fileRead) Snapshot {
	snap := Snapshot{Values: defaultValues()}
	pending := !s.isSettled()
	// The last good copy stands in for what settings.json lacks. When it
	// exists but can't be used, the copy from env was made once already and
	// env's values stand in for it in memory instead.
	fallback, src := s.readLastGood(), fromLastGood
	lost := !pending && s.inited && s.lastGoodExists() && !hasServerSection(fallback)
	if lost {
		fallback, src = s.envTop(), fromEnv
	}
	var probs []command.Problem
	if f.state == fileBroken {
		applies := "The last good settings apply where there are any"
		if lost {
			applies = "The environment's values apply where it sets them"
		}
		probs = append(probs, command.Problem{
			ID: "file.read", Section: sectionFile, Severity: command.SeverityError,
			Message: "The settings file can't be used (" + f.err.Error() + "). " + applies +
				", and saving is refused until the file is fixed.",
		})
	} else {
		snap.Bases = map[string]string{}
		for _, name := range append([]string{sectionExec}, serverSections...) {
			snap.Bases[name] = sectionBase(f.top[name])
		}
		var execProbs []command.Problem
		snap.Values.Exec, execProbs = readExec(f.top)
		probs = append(probs, execProbs...)
	}

	srvClean := false
	if pending {
		env := s.env.Values
		snap.Values.Backups, snap.Values.Monitoring = env.Backups, env.Monitoring
		snap.Values.Ports, snap.Values.Ingress = env.Ports, env.Ingress
		probs = append(probs, command.Problem{
			ID: "file.copy", Section: sectionFile, Severity: command.SeverityError,
			Message: "The settings couldn't be copied from the server's environment into " + s.path +
				", so the environment's values are used. Keep those lines in the environment until this is fixed.",
		})
	} else {
		if s.created {
			msg := "The settings were just created from the server's environment."
			if len(s.env.Set) == 0 {
				msg = "The settings were just created with the default values."
			}
			probs = append(probs, command.Problem{ID: "file.created", Section: sectionFile, Severity: command.SeverityInfo, Message: msg})
		}
		var top map[string]json.RawMessage
		if f.state != fileBroken {
			top = f.top
		}
		srv, clean := readServer(top, fallback, src)
		srvClean = clean
		snap.Values.Backups, snap.Values.Monitoring = srv.values.Backups, srv.values.Monitoring
		snap.Values.Ports, snap.Values.Ingress = srv.values.Ports, srv.values.Ingress
		snap.RetentionClean = srv.retentionClean
		if f.state != fileBroken {
			probs = append(probs, srv.problems...)
		}
	}
	// env stands in for part of the settings, so its lines must stay.
	envInUse := lost && !srvClean
	if envInUse {
		fix := "Keep those lines, then check and save each section here."
		if f.state == fileBroken {
			fix = "Keep those lines, then fix settings.json or remove it (the environment's values still apply without it), " +
				"and check and save each section here."
		}
		probs = append(probs, command.Problem{
			ID: "file.lost", Section: sectionFile, Severity: command.SeverityError,
			Message: "Neither settings.json nor its last good copy can be used, so the environment's values are used where they are set. " + fix,
		})
	}
	if !snap.RetentionClean {
		probs = append(probs, command.Problem{
			ID: "backups.cleanup", Section: sectionBackups, Key: "retention_days", Severity: command.SeverityError,
			Message: "Old backups aren't deleted while the backup retention can't be read from " + FileName +
				". Backups keep running.",
		})
	}
	if s.inited && !pending {
		for _, p := range s.env.Changed {
			if envInUse {
				p = envStandsIn(p)
			}
			probs = append(probs, p)
		}
		if p, ok := unusedProblem(s.env); ok && !envInUse {
			probs = append(probs, p)
		}
	}
	snap.Problems = probs
	return snap
}

// serverRead is the four server sections read key by key.
type serverRead struct {
	values         Values
	problems       []command.Problem
	retentionClean bool
}

// fallbackSource names where a value settings.json lacks comes from.
type fallbackSource int

const (
	fromLastGood fallbackSource = iota // settings.last-good.json
	fromEnv                            // env, standing in for an unusable last good copy
)

// readServer reads the four server sections from top (nil when the file
// does not parse), each key falling back to lastGood's (nil when there is
// none; env's sections when src is fromEnv), then its default. clean is
// true when every key of the four sections came from top.
func readServer(top, lastGood map[string]json.RawMessage, src fallbackSource) (serverRead, bool) {
	var out serverRead
	clean := top != nil
	r := func(name string) sectionReader {
		cur := newSectionReader(top, name)
		if top != nil && !cur.ok {
			clean = false
			used := "the defaults are used"
			switch {
			case src == fromEnv:
				used = "the environment's values are used, or the defaults where it sets none"
			case newSectionReader(lastGood, name).ok:
				used = "the last good values are used"
			}
			out.problems = append(out.problems, command.Problem{
				ID: "section." + name, Section: name, Severity: command.SeverityWarning,
				Message: "The " + name + " section is missing from " + FileName + " or isn't an object, so " + used + ".",
			})
		}
		return cur
	}
	key := func(name, key string, cur sectionReader, lastGood map[string]json.RawMessage, check func(json.RawMessage) bool) json.RawMessage {
		if v, ok := cur.fields[key]; ok && check(v) {
			return v
		}
		lg := newSectionReader(lastGood, name)
		v, lgOK := lg.fields[key]
		lgOK = lgOK && check(v)
		if cur.ok {
			clean = false
			used := "the default is used"
			switch {
			case src == fromEnv:
				used = "the environment's value is used, or the default where it sets none"
			case lgOK:
				used = "the last good value is used"
			}
			out.problems = append(out.problems, command.Problem{
				ID: "value." + name + "." + key, Section: name, Key: key, Severity: command.SeverityWarning,
				Message: "The " + key + " value in the " + name + " section of " + FileName +
					" is missing or can't be used, so " + used + ".",
			})
		}
		if lgOK {
			return v
		}
		return nil
	}
	def := defaultValues()
	out.values = def

	// backups
	b := r(sectionBackups)
	if raw := key(sectionBackups, "retention_days", b, lastGood, intIn(0, command.MaxRetentionDays)); raw != nil {
		out.values.Backups.RetentionDays = mustInt(raw)
	}
	out.retentionClean = intIn(0, command.MaxRetentionDays)(b.fields["retention_days"])

	// monitoring
	m := r(sectionMonitoring)
	if raw := key(sectionMonitoring, "enabled", m, lastGood, isBool); raw != nil {
		out.values.Monitoring.Enabled = string(bytes.TrimSpace(raw)) == "true"
	}
	if raw := key(sectionMonitoring, "disk_interval_minutes", m, lastGood, diskInterval); raw != nil {
		out.values.Monitoring.DiskIntervalMinutes = mustInt(raw)
	}

	// ports: low above high makes both unusable
	p := r(sectionPorts)
	pCur := p
	if lo, hi := p.fields["low"], p.fields["high"]; lo != nil && hi != nil &&
		intIn(1, command.MaxPort)(lo) && intIn(1, command.MaxPort)(hi) && mustInt(lo) > mustInt(hi) {
		pCur.fields = withoutKeys(p.fields, "low", "high")
	}
	if raw := key(sectionPorts, "low", pCur, lastGood, intIn(1, command.MaxPort)); raw != nil {
		out.values.Ports.Low = mustInt(raw)
	}
	if raw := key(sectionPorts, "high", pCur, lastGood, intIn(1, command.MaxPort)); raw != nil {
		out.values.Ports.High = mustInt(raw)
	}
	if out.values.Ports.Validate() != nil { // a mix of file and last good
		out.values.Ports = def.Ports
		if lg := newSectionReader(lastGood, sectionPorts); lg.ok {
			var whole command.PortSettings
			lo, hi := lg.fields["low"], lg.fields["high"]
			if intIn(1, command.MaxPort)(lo) && intIn(1, command.MaxPort)(hi) {
				whole = command.PortSettings{Low: mustInt(lo), High: mustInt(hi)}
				if whole.Validate() == nil {
					out.values.Ports = whole
				}
			}
		}
	}

	// ingress
	g := r(sectionIngress)
	if raw := key(sectionIngress, "enabled", g, lastGood, isBool); raw != nil {
		out.values.Ingress.Enabled = string(bytes.TrimSpace(raw)) == "true"
	}
	if raw := key(sectionIngress, "acme_email", g, lastGood, ingressKey(func(s *command.IngressSettings, raw json.RawMessage) error {
		return json.Unmarshal(raw, &s.ACMEEmail)
	})); raw != nil {
		_ = json.Unmarshal(raw, &out.values.Ingress.ACMEEmail)
	}
	if raw := key(sectionIngress, "rate_limit_rps", g, lastGood, ingressKey(func(s *command.IngressSettings, raw json.RawMessage) error {
		return json.Unmarshal(raw, &s.RateLimitRPS)
	})); raw != nil {
		_ = json.Unmarshal(raw, &out.values.Ingress.RateLimitRPS)
	}
	if raw := key(sectionIngress, "rate_limit_burst", g, lastGood, intIn(1, command.MaxRateLimitBurst)); raw != nil {
		out.values.Ingress.RateLimitBurst = mustInt(raw)
	}
	if raw := key(sectionIngress, "trusted_proxies", g, lastGood, ingressKey(func(s *command.IngressSettings, raw json.RawMessage) error {
		if err := json.Unmarshal(raw, &s.TrustedProxies); err != nil {
			return err
		}
		if s.TrustedProxies == nil {
			return errors.New("null")
		}
		return nil
	})); raw != nil {
		var proxies []string
		_ = json.Unmarshal(raw, &proxies)
		out.values.Ingress.TrustedProxies = proxies
	}
	return out, clean
}

// sectionReader is one section's keys; ok when the section is an object.
type sectionReader struct {
	fields map[string]json.RawMessage
	ok     bool
}

func newSectionReader(top map[string]json.RawMessage, name string) sectionReader {
	raw, ok := top[name]
	if !ok || isNull(raw) {
		return sectionReader{}
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return sectionReader{}
	}
	return sectionReader{fields: fields, ok: true}
}

func withoutKeys(fields map[string]json.RawMessage, keys ...string) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(fields))
	for k, v := range fields {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// intIn checks a JSON integer within [lo, hi].
func intIn(lo, hi int) func(json.RawMessage) bool {
	return func(raw json.RawMessage) bool {
		v, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
		return err == nil && v >= int64(lo) && v <= int64(hi)
	}
}

func diskInterval(raw json.RawMessage) bool {
	if !intIn(0, command.MaxDiskIntervalMinutes)(raw) {
		return false
	}
	return command.MonitoringSettings{DiskIntervalMinutes: mustInt(raw)}.Validate() == nil
}

func isBool(raw json.RawMessage) bool {
	v := string(bytes.TrimSpace(raw))
	return v == "true" || v == "false"
}

// ingressKey checks one ingress key by setting it on the defaults and
// validating the section.
func ingressKey(set func(*command.IngressSettings, json.RawMessage) error) func(json.RawMessage) bool {
	return func(raw json.RawMessage) bool {
		if isNull(raw) {
			return false
		}
		s := command.DefaultIngressSettings()
		return set(&s, raw) == nil && s.Validate() == nil
	}
}

// mustInt reads a raw integer already checked by intIn.
func mustInt(raw json.RawMessage) int {
	v, _ := strconv.Atoi(string(bytes.TrimSpace(raw)))
	return v
}

// readExec fills the exec section from the file: a missing section or key
// takes its default, a value out of range is clamped, a value of the wrong
// type takes its default; each of the last two is a value.exec.<key>
// warning.
func readExec(top map[string]json.RawMessage) (command.ExecSettings, []command.Problem) {
	e := command.DefaultExecSettings()
	raw, ok := top[sectionExec]
	if !ok || isNull(raw) {
		return e, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return e, []command.Problem{{
			ID: "section.exec", Section: sectionExec, Severity: command.SeverityWarning,
			Message: "exec is not an object; using defaults",
		}}
	}
	var probs []command.Problem
	def := command.DefaultExecSettings()
	intField(fields, sectionExec, "timeout_seconds", &e.TimeoutSeconds, 1, command.MaxExecTimeoutSeconds, def.TimeoutSeconds, &probs)
	intField(fields, sectionExec, "output_bytes", &e.OutputBytes, command.MinExecOutputBytes, command.MaxExecOutputBytes, def.OutputBytes, &probs)
	intField(fields, sectionExec, "per_app", &e.PerApp, 1, command.MaxExecPerApp, def.PerApp, &probs)
	intField(fields, sectionExec, "per_server", &e.PerServer, 1, command.MaxExecPerServer, def.PerServer, &probs)
	return e, probs
}

// intField reads <section>.<name> into *dst: absent or null takes fallback,
// a non-integer takes fallback with a warning, a value outside [lo, hi] is
// clamped with a warning.
func intField[T int | int64](fields map[string]json.RawMessage, section, name string, dst *T, lo, hi, fallback T, probs *[]command.Problem) {
	*dst = fallback
	raw, ok := fields[name]
	if !ok || isNull(raw) {
		return
	}
	warn := func(msg string) {
		*probs = append(*probs, command.Problem{
			ID: "value." + section + "." + name, Section: section, Key: name,
			Severity: command.SeverityWarning, Message: msg,
		})
	}
	v, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if errors.Is(err, strconv.ErrRange) { // an integer too large for int64: clamp by its sign
		v, err = math.MaxInt64, nil
		if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("-")) {
			v = math.MinInt64
		}
	}
	if err != nil {
		warn(fmt.Sprintf("%s.%s is not an integer; using %d", section, name, fallback))
		return
	}
	switch {
	case v < int64(lo):
		warn(fmt.Sprintf("%s.%s %d is below %d; using %d", section, name, v, lo, lo))
		*dst = lo
	case v > int64(hi):
		warn(fmt.Sprintf("%s.%s %d is above %d; using %d", section, name, v, hi, hi))
		*dst = hi
	default:
		*dst = T(v)
	}
}

// sectionBase is the first 16 hex digits of the SHA-256 of the section's
// canonical JSON (decoded and encoded again), or of null when it is absent.
func sectionBase(raw json.RawMessage) string {
	canon := []byte("null")
	if len(raw) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if dec.Decode(&v) == nil {
			if data, err := encode(v); err == nil {
				canon = data
			}
		}
	}
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])[:16]
}

// mergeSection writes v's keys over the section's and keeps its other keys;
// a section that is not an object is replaced.
func mergeSection(old json.RawMessage, v any) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(old) > 0 && !isNull(old) {
		if err := json.Unmarshal(old, &fields); err != nil || fields == nil {
			fields = map[string]json.RawMessage{}
		}
	}
	known, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var kv map[string]json.RawMessage
	if err := json.Unmarshal(known, &kv); err != nil {
		return nil, err
	}
	for k, v := range kv {
		fields[k] = v
	}
	return encode(fields)
}

func cloneTop(top map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(top)+len(serverSections))
	for k, v := range top {
		out[k] = v
	}
	return out
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// encode marshals v without HTML escaping, so <, > and & in sections the
// agent does not know are written back as they were.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
