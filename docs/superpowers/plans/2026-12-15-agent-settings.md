# Agent Settings Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Backups, monitoring, app ports and ingress are set on a server's Settings pages, apply without an agent restart, and anything wrong with them is logged and shown in the UI and the Inbox.

**Architecture:** The agent's `settings.json` gains four sections, copied once from env and protected by a last good copy. An agent-side settings service saves, applies (ingress manager, monitoring supervisor) and collects problems on one board; it announces a hash of its full answer in an `agent.settings` event on every change and once a minute. The API keeps the last answer, reads it again when the hash differs, derives the `ingress` feature from it and turns its problems into Inbox entries.

**Tech Stack:** Go 1.27, embedded Caddy v2.11.7, sqlc (SQLite + Postgres), chi route tables, React 19 + Vite + shadcn/ui + Vitest.

**Spec:** `docs/superpowers/specs/2026-12-15-agent-settings-design.md`. Read it first; this plan doesn't repeat its reasoning or its message wording. CLAUDE.md's "Security, stability, and resource invariants" bind too.

## Global Constraints

- Sections, keys, defaults and bounds are exactly the spec's table "The settings". Bounds live in `internal/domain/command` and are checked by both API and agent.
- `acme_email` with `{` or `}` is refused everywhere (Caddy expands placeholders).
- Env is read for the moved options in one place only, `agentsettings.FromEnv`, and only until the copy has succeeded. A report names an env variable, never its value.
- No backup is deleted for its age unless `retention_days` was read cleanly from `settings.json` itself.
- A settings value never becomes "not saved" because it couldn't be applied.
- The settings store's lock and the problem board's lock are leaf locks: nothing is called while holding them. Certificate events only touch the board.
- Files: `settings.json` and `settings.last-good.json`, both 0600, written with `fsutil.WriteFileAtomic`.
- Problem messages are whole sentences without times or counters. Text from Caddy or a certificate authority goes through `command.ExternalText` (300 bytes, no control characters, URLs removed). At most 50 problems are sent.
- Event `agent.settings`: on every change and every 60 s. Feature: `settings_server`.
- Old peers: an older API ignores the new event and fields; an agent without `settings_server` is refused for the new sections with `appuc.ErrAgentTooOld`; `exec` saves keep working without a base.
- Server-addressed routes check org ownership (403 asserted). Problems are read only through the caller's organization.
- Migration `0027_server_problems.sql`, same name in `sqlite/` and `pgsql/`, ASCII. `make sqlc` after query changes, `make openapi` after route or response changes, `.env.example` with every env change.
- Local testing: unit tests of touched packages, web typecheck and touched web tests. No local `-race` (a hook blocks it; don't work around it); CI runs it and the rest.
- Commit after each task, staging by path; messages end with `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`.

## Review Focus

1. **Settings saved from a page opened before ingress was turned on.** Expected: refused, nothing changed. Test: Task 2 `TestSaveStaleBase`.
2. **The data disk isn't mounted when something triggers a reload.** Expected: sites stay up, the problem is reported. Test: Task 4 `TestReloadKeepsRoutingWhenFoldersMissing`.
3. **The owner types a broken `settings.json` by hand and the server reboots.** Expected: ingress on as before, no backup deleted, the UI names the file. Tests: Task 2 `TestBrokenFileUsesLastGood`, Task 3 `TestRetentionUnreadableDeletesNothing`.
4. **The browser or stream drops while ingress is being switched.** Expected: the switch finishes and the page shows what applies now. Tests: Task 7 `TestSaveOutlivesRequest`, Task 12 `shows the reported settings after a lost answer`.
5. **Port 80 is freed after ingress failed to start.** Expected: "Try again" without changing anything starts it and the Inbox entry resolves. Tests: Task 4 `TestApplySameSettingsRetriesFailedStart`, Task 10 `TestReconcileResolves`.

---

## File Structure

| Path | Responsibility |
|---|---|
| `internal/domain/command/settings.go` (new) | section types, bounds, `Problem`, answer, event |
| `internal/infra/agentsettings/store.go`, `env.go` (new), `problems.go` (new) | file, last good copy, bases; env copy; problem board |
| `internal/infra/ingress/caddy/manager.go`, `certevents.go` (new), `config.go`; `internal/infra/ingress/domains/store.go` | apply/reload/stop, certificate problems, strict reads |
| `internal/app/agent/monitor.go` (new), `metrics_reporter.go` | start/stop of reporter and disk scan |
| `internal/app/agent/settings_service.go` (new) | save, apply, answer, announce |
| `internal/domain/usecase/app/settings.go`, `handler/server/settings.go`, `repository/serversettings/` | save checks, routes, stored answer |
| `internal/infra/bootstrap/settingssync.go` (new) | event, re-read, reconcile, SSE |
| `repository/alert/problems.go` (new), migration 0027, `handler/alerts/history.go` | Inbox entries |
| `internal/domain/service/alerting/evaluator.go` | monitoring off |
| `web/src/lib/server-settings.ts` (new), `components/server-settings/*`, `pages/server-settings.tsx`, `components/alerts/*` | UI |

---

### Task 1: Types and bounds

**Files:** Create `internal/domain/command/settings.go`, `settings_test.go` (move `ExecSettings`, `Settings*` there from `exec.go`). Modify `command.go` (`OffBridge`, `OutlivesStream`), `internal/infra/transport/bus/bus.go`.

**Produces:**

```go
const FeatureSettingsServer = "settings_server"

type BackupSettings struct { RetentionDays int `json:"retention_days"` }
type MonitoringSettings struct { Enabled bool `json:"enabled"`; DiskIntervalMinutes int `json:"disk_interval_minutes"` }
type PortSettings struct { Low, High int }              // json low, high
type IngressSettings struct {
    Enabled bool; ACMEEmail string; RateLimitRPS float64; RateLimitBurst int; TrustedProxies []string
} // json enabled, acme_email, rate_limit_rps, rate_limit_burst, trusted_proxies ([] never null)
func DefaultBackupSettings() BackupSettings // and Monitoring, Port, Ingress
func (s BackupSettings) Validate() error    // and the other three

// Settings and SettingsSaveRequest both gain, as pointers with omitempty:
//   Backups *BackupSettings; Monitoring *MonitoringSettings; Ports *PortSettings; Ingress *IngressSettings
// In Settings a nil section means "not reported". SettingsSaveRequest also gains
//   Bases map[string]string `json:"bases,omitempty"`
func (r SettingsSaveRequest) Validate() error      // at least one section; each section's bounds, prefixed "<section>: "
func (r SettingsSaveRequest) ServerSections() bool // any section but exec

type Severity string // "error" | "warning" | "info"
type Problem struct { ID, Section, Key string; Severity Severity; Message string } // key omitempty
func ExternalText(s string) string
func TrustsEveryone(proxies []string) bool // a /0 of either family

type IngressStatus struct { Running bool; HTTPPort, HTTPSPort int }
// SettingsResponse gains Problems []Problem, Bases map[string]string, Rev string,
// Ingress *IngressStatus `json:"ingress,omitempty"` (beside "settings")
func (r SettingsResponse) WithRev() SettingsResponse // Rev = first 16 hex of SHA-256 over the JSON with Rev ""
type AgentSettingsEvent struct { Rev string; Metrics, DiskScan bool } // json rev, metrics, disk_scan
```

`bus.EventAgentSettings EventKind = "agent.settings"`. `TypeSettingsSave` joins `OffBridge` and `OutlivesStream`.

- [ ] **Step 1: Failing tests.** `TestSettingsBounds` (table: both ends and one past each bound of every key; `low > high`; burst 0; rps `NaN`, `-1`, `0`, `0.5`, `100001`; 201 proxies; proxies `10.0.0.1`, `10.0.0.0/8`, `::1`, `nope`; email empty, `a@b.co`, `A <a@b.co>`, `a@b.co,c@d.co`, `{env.X}@b.co`, 255 bytes). `TestSaveRequestValidate` (empty refused). `TestExternalText` (control characters, a URL, 301 bytes cut on a rune). `TestRevIgnoresItself` (`r.WithRev().WithRev()` equal; a changed problem message changes it). `TestSettingsSaveOffBridge`.
- [ ] **Step 2:** `go test ./internal/domain/command/` → FAIL (undefined).
- [ ] **Step 3:** Implement. One plain address: `mail.ParseAddress` whose `.Address` equals the input.
- [ ] **Step 4:** Same command → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: types and bounds of the agent's server settings`.

---

### Task 2: The settings store

**Files:** Modify `internal/infra/agentsettings/store.go`, `store_test.go`. Create `env.go`, `env_test.go`.

**Produces:**

```go
type Values struct { Exec command.ExecSettings; Backups command.BackupSettings; Monitoring command.MonitoringSettings; Ports command.PortSettings; Ingress command.IngressSettings }
func (v Values) Settings() command.Settings // every section set
type Snapshot struct { Values Values; Bases map[string]string; Problems []command.Problem; RetentionClean bool }

type EnvCopy struct { Values Values; Set []string; Changed []command.Problem } // Set: names present and not blank, sorted
func FromEnv(lookup func(string) (string, bool)) EnvCopy

func (s *Store) Init(lookup func(string) (string, bool)) // once, before anything reads a setting
func (s *Store) Load() Snapshot
func (s *Store) Retention() (days int, clean bool)
func (s *Store) Save(in command.SettingsSaveRequest) (Snapshot, error)
var ErrStale = errors.New("These settings were changed meanwhile. Reload and try again.")
// Exec() and Get() stay, built on Load.
```

**Rules the tests pin:**
- `FromEnv` carries over the parsing of today's `pkg/config` getters, so it gives what the agent runs with today; minutes are rounded up, 1..4 become 5. An unusable trusted proxy is dropped alone.
- `Init`: with a last good copy present (even a corrupt one) nothing is copied. Without one, every one of the four sections absent from `settings.json` is copied in one write. If `settings.json` doesn't parse or the write fails, the env values stay in memory as this process's fallback and `Save` writes them with the saved section once the file parses.
- Value order per key: `settings.json`, last good copy, pending env value, default. `exec` keeps default-or-clamp, and its warnings become `value.exec.<key>` problems.
- A base is the first 16 hex of SHA-256 over the section's canonical JSON (decoded and re-encoded), over `null` when absent. `Save` refuses a new section whose base is missing or different with `ErrStale`, changing nothing. Unknown keys and sections are kept.
- The last good copy is written from `Load`, `Init` and `Save` when every section, `exec` included, read clean and the bytes differ from it.

**Problem ids:** `file.read` (error), `file.copy` (error, the first copy failed: keep the env lines), `file.created` (info, this process did the copy), `section.<section>` and `value.<section>.<key>` (warning), `backups.cleanup` (error, section `backups`, whenever `!RetentionClean`), `env.<NAME>` (warning, value changed or left out), `env.unused` (info, the spec's sentence with the names still set that have no `env.<NAME>` warning; only after a successful copy).

- [ ] **Step 1: Failing tests.** `TestFromEnvMatchesToday` (table per variable: unset, blank, good, out of range, garbage → value and whether `Changed` names it; assert no `Changed` message contains the raw value); `TestInitCopiesOnce` (second `Init` with other env changes nothing); `TestInitKeepsExecAndUnknown`; `TestInitBrokenFile`, `TestInitUnwritable` (env values apply, `file.copy`, `RetentionClean` false; next `Init` after repair copies); `TestBrokenFileUsesLastGood` (ingress stays on); `TestSectionRemovedLater` (last good, not env); `TestBothFilesRemoved` (copies again, `file.created`); `TestBadValueNeverBecomesLastGood`; `TestRetentionClean` (bad, missing, broken file → false; good → true); `TestSaveStaleBase`; `TestSaveTwoSectionsKeepsBoth`; `TestSaveRefusedWhileBroken` (bytes unchanged); `TestFilesAre0600`.
- [ ] **Step 2:** `go test ./internal/infra/agentsettings/` → FAIL.
- [ ] **Step 3:** Implement. Generalise `intField` to take the section name and the fallback value; split `mergeExec` into `mergeSection(old json.RawMessage, v any)`.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `feat: settings.json holds backups, monitoring, ports and ingress`.

---

### Task 3: Problem board, retention and app ports

**Files:** Create `internal/infra/agentsettings/problems.go`, `problems_test.go`. Modify `docker_compose/repository.go` (expose the store), `backuprun.go:142`, `lifecycle.go:349`, `backups.go:98`, `backupfolders.go:349,427`, `ports.go:159`, their tests, `cmd/agent/main.go`, `internal/infra/bootstrap/standalone.go`.

**Produces:**

```go
func NewBoard(log *logger.Logger) *Board
func (b *Board) Replace(source string, probs []command.Problem) // a source owns its whole list
func (b *Board) Set(source string, p command.Problem)           // add or change one by id
func (b *Board) Clear(source, id string)
func (b *Board) Retain(source string, keep func(id string) bool)
func (b *Board) List() []command.Problem // errors, warnings, info; then by id; at most 50, the last then being "problems.more"
func (b *Board) Changed() <-chan struct{} // buffered 1, never blocks a writer

func (r *Repository) Settings() *agentsettings.Store
```

- Both mains call `orchestrator.Settings().Init(os.LookupEnv)` right after `NewRepository`, before ingress starts.
- Retention: `layout.Prune` gets `CeilingDays` 0 and `SweepDeleted` returns without deleting when `clean` is false. The refresh check, the shown expiry, `ListOrphans` and `resp.RetentionDays` use the effective days. Thinning by tiers goes on.
- Ports: the range comes from `Load().Values.Ports`; the exhausted-range error says to widen the range in the server's Settings, Agent, App ports.

- [ ] **Step 1: Failing tests.** Board: `TestBoardLogsOncePerChange` (appear, same again, changed text, clear → 3 log lines), `TestBoardCap` (60 set → 50 listed, last is `problems.more`, errors kept first), `TestBoardChangedNeverBlocks`. Orchestrator: `TestRetentionUnreadableDeletesNothing` (a backup run and `SweepDeleted` with points past the ceiling, for a broken file, a bad value, and no last good copy), `TestRetentionAppliesToNextRun` (change the file between runs), `TestPortRangeFromSettings` (next port from the new range, held ports unchanged). Existing tests that set `BACKUP_RETENTION_DAYS` or `EXPOSE_PORT_RANGE` write `settings.json` instead.
- [ ] **Step 2:** `go test ./internal/infra/agentsettings/ ./internal/infra/orchestrator/docker_compose/` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Same command → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: retention and app ports come from settings.json`.

---

### Task 4: Ingress switches while the agent runs

**Files:** Modify `internal/infra/ingress/caddy/manager.go`, `domains.go`, `config.go`, `internal/infra/ingress/domains/store.go`, `internal/domain/port/app.go`, `pkg/config/config.go` (`IngressPortIssues`), both mains, and tests (`manager_test.go`, `ratelimit_test.go`, `domains_test.go`, `dispatcher_domains_test.go`, which stop using `INGRESS_*` env).

**Consumes:** `command.IngressSettings`, `agentsettings.Board`.

**Produces:**

```go
func NewManager(cfg *config.ServerConfig, board *agentsettings.Board, log *logger.Logger) *Manager
func (m *Manager) Start(ctx context.Context, s command.IngressSettings) // once; ctx is the agent's lifetime
func (m *Manager) Apply(s command.IngressSettings)                       // start, stop or reload; reports, never fails
func (m *Manager) Reload(ctx context.Context) []string
func (m *Manager) Status() command.IngressStatus
func (m *Manager) Applied() command.IngressSettings
func (c *ServerConfig) IngressPortIssues() []string // names of the two port variables with an unusable value

// domains: List keeps its signature
func (s *Store) Read() (regs []Registration, unreadable []string, missing bool, err error)
// caddy
type built struct { JSON []byte; Warnings []string; ACMEHosts []string }
func build(apps []AppIngress, regs []domains.Registration, opts Options) (built, error) // BuildConfig wraps it
```

`port.IngressManager.Enabled()` stays and means "running". `CreateDomain` and `DeleteDomain` return `ErrIngressDisabled` when `!Applied().Enabled` (on but not running still lets a domain be added, as today).

**Concurrency:**
- One operation slot (`chan struct{}`, capacity 1) serialises start, stop, apply and reload. `mu` guards fields only and is never held across a Caddy call. `caddyMu` stays.
- `Reload` waits at most 30 s (`reloadWait`, a field so tests shorten it) for the slot, also ended by its ctx. On giving up it marks `reloadWanted` and returns "The reverse proxy is busy; the change applies as soon as it is free." Whoever holds the slot runs a wanted reload before releasing it, and checks again after releasing so a late mark isn't lost.
- `caddy.Stop` returns before the listeners are necessarily closed, so turning ingress off waits (at most 5 s) until its ports no longer accept a connection before giving the slot back; otherwise a quick off and on could trip over its own old listener.
- `Start` launches the one shutdown watcher. After the lifetime ends, `Apply` and `Reload` start nothing.

**Reload is refused,** keeping the routing, when reading `apps-data` or `domains` fails, when either folder is missing although the loaded configuration had apps or domains from it, or when a `*.json` with a valid registration name doesn't give a registration. Files with other names are still ignored. At a start there is nothing to keep: the proxy starts with what can be read and reports the same problem.

**Problem ids** (source `ingress`): `ingress.running` (error; today's `startFailureReason` and `checkPortSeparation` texts as sentences), `ingress.reload` (error), `ingress.ports` (warning), `ingress.trusted_proxies` (warning). All but `ingress.ports` clear when ingress is off.

- [ ] **Step 1: Failing tests.** `TestApplyOnOffOnManyTimes` (10 rounds; port closed after each off; goroutine count back to the start ±2), `TestApplyPortTaken` (`ingress.running`, `Status().Running` false), `TestApplySameSettingsRetriesFailedStart` (free the port, `Apply` the same value → running, problem gone), `TestApplyChangesReachCaddy` (email, rate, burst, proxies in the loaded JSON), `TestReloadKeepsRoutingWhenFoldersMissing` and `TestReloadKeepsRoutingWhenUnreadable` (apps-data, domains, one domain file; a request still reaches the app), `TestReloadOneBadAppStillLeftOut`, `TestReloadBusyWaitsThenRuns` (hold the slot past `reloadWait`; the warning comes back and the route appears after release), `TestStopClosesWebSocketWithinBound` (off returns within 5 s with an open WebSocket and an idle keep-alive), `TestNothingStartsAfterShutdown`, `TestDomainCommandsFollowSetting`.
- [ ] **Step 2:** `go test ./internal/infra/ingress/... ./internal/app/agent/` → FAIL.
- [ ] **Step 3:** Implement; the mains pass `Load().Values.Ingress` to `Start`.
- [ ] **Step 4:** Same command → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: ingress turns on, off and reloads without an agent restart`.

---

### Task 5: Certificate problems

**Files:** Create `internal/infra/ingress/caddy/certevents.go`, `certevents_test.go`. Modify `config.go` (adds the app), `manager.go`.

**Produces:** Caddy app module `winterflow_certs` (empty `Start`/`Stop`), in the config whenever `ACMEHosts` isn't empty. In `Provision` it gets the `events` app with `ctx.App("events")` and subscribes to `cert_failed` and `cert_obtained` (subscriptions close once that app has started). Handlers read `identifier` and `error` from the event data, always return nil, and go to `certSink atomic.Pointer[func(host string, err error)]`, which the running manager sets at load and clears at stop. Blank-import `modules/caddyevents` if it isn't linked already.

Problem `ingress.cert.<host>` (source `certs`, error): "No certificate for <host>: <ExternalText>". `cert_obtained` clears it; after every successful load `Retain` keeps only the current `ACMEHosts`; turning ingress off clears all.

- [ ] **Step 1: Failing tests.** `TestCertEventsReachBoard` (load a config with the module, emit both events through the provisioned events app), `TestCertProblemDropsWithHost`, `TestCertProblemsClearWhenOff`, `TestCertHandlerTakesNoManagerLock` (emit while the operation slot and `mu` are held; returns within 1 s), `TestConfigHasCertsAppOnlyWithACME`.
- [ ] **Step 2:** `go test ./internal/infra/ingress/caddy/ -run 'Cert|Config'` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `feat: report certificates that could not be issued`.

---

### Task 6: Monitoring switches while the agent runs

**Files:** Create `internal/app/agent/monitor.go`, `monitor_test.go`. Modify `metrics_reporter.go` (remove `StartMetrics`), its tests, both mains.

**Produces:**

```go
func NewMonitor(dataDir string, status *StatusSnapshot, scanner DiskScanner, sink EventSink, board *agentsettings.Board, log *logger.Logger) *Monitor
func (m *Monitor) Start(ctx context.Context, s command.MonitoringSettings) // ctx: agent lifetime
func (m *Monitor) Apply(s command.MonitoringSettings)
func (m *Monitor) Applied() command.MonitoringSettings
func (m *Monitor) Running() (metrics, diskScan bool)
```

A change of the interval restarts only the disk scan; applying equal settings restarts nothing. Stopping cancels and waits at most 5 s. A scan that ends after its cancel is discarded, and stopping the scan calls `SetDiskScan(nil)`, so samples stop carrying app disk usage. A failed scan sets `monitoring.disk_scan` (warning, source `monitoring`); a good one or turning it off clears it.

- [ ] **Step 1: Failing tests.** `TestMonitorOnOffOn`, `TestMonitorIntervalRestartsScanOnly`, `TestMonitorScanOffDropsLastScan` (a scan returning after the stop included), `TestMonitorDiskScanProblem`, `TestMonitorStopBounded` (a scanner ignoring its ctx). Port the existing `StartMetrics` cases.
- [ ] **Step 2:** `go test ./internal/app/agent/ -run Monitor` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `go test ./internal/app/agent/` → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: monitoring turns on and off without an agent restart`.

---

### Task 7: The agent's settings service

**Files:** Create `internal/app/agent/settings_service.go`, `settings_service_test.go`. Modify `dispatcher.go:348-353`, `capabilities.go`, `docker_compose/exec.go:339-351` (drop `GetSettings`/`SaveSettings`) and the orchestrator interface, `pkg/config/config.go` (delete the getters no one calls any more; `IsMetricsEnabled` stays for the API), both mains.

**Consumes:** Tasks 2 to 6.

**Produces:**

```go
type IngressControl interface { Apply(command.IngressSettings); Applied() command.IngressSettings; Status() command.IngressStatus }
type MonitorControl interface { Apply(command.MonitoringSettings); Applied() command.MonitoringSettings; Running() (metrics, diskScan bool) }
func NewSettingsService(store *agentsettings.Store, ingress IngressControl, monitor MonitorControl, board *agentsettings.Board, log *logger.Logger) *SettingsService
func (s *SettingsService) Get() command.SettingsResponse
func (s *SettingsService) Save(req command.SettingsSaveRequest) (command.SettingsResponse, error)
func (s *SettingsService) Run(ctx context.Context, sink EventSink)
func (d *Dispatcher) SetSettings(s *SettingsService)
```

- `Save`: one at a time under its own mutex: `store.Save`, then `Apply` for `ingress` and `monitoring` only when the request carries them, with the values just saved, then `Get`. An apply runs to its end whatever happened to the request.
- `Get` and every minute tick put the store's problems on the board (source `store`) and the hand-edit warnings (source `pending`): `ingress.pending` or `monitoring.pending` when the stored section differs from `Applied()`. While a `Save` is applying, the pending check is skipped.
- `Warning` keeps today's text for an older API. The answer passes `WithRev`.
- `Run` sends `agent.settings` at start, when `board.Changed()` or a save changed the rev or the running flags, and every 60 s. A failed send is dropped; the next tick repeats it.
- `Features()` gains `settings_server: true`; `ingress` at registration is `Status().Running`.

- [ ] **Step 1: Failing tests** with fake controls and a temp store. `TestSaveAppliesOnlyItsSections` (a pending hand edit of ingress survives an `exec` save unapplied, with the warning), `TestSaveKeepsValueThatCannotApply`, `TestSaveOutlivesRequest` (through the gRPC agent's dispatch path with the stream ended), `TestSavesAreSerial` (two sections at once keep both), `TestGetWhileApplyBlocks` (answers within 1 s), `TestPendingClearsAfterSave`, `TestRunSendsOnChangeAndEachMinute` (injected ticker), `TestEventRevEqualsGetRev`, `TestFeaturesSettingsServer`.
- [ ] **Step 2:** `go test ./internal/app/agent/` → FAIL.
- [ ] **Step 3:** Implement and wire both mains. Order: `Init`, board, ingress `Start`, dispatcher, monitor `Start`, service `Run`.
- [ ] **Step 4:** `go test ./internal/app/agent/ ./internal/infra/transport/grpc/agent/ ./pkg/config/ ./cmd/...` → PASS; `go vet ./...` → clean.
- [ ] **Step 5:** Commit `feat: settings apply at once and report their problems`.

---

### Task 8: API: stored answer, save, routes, features

**Files:** Modify `internal/domain/port/settings.go`, `repository/serversettings/repo.go`, `usecase/app/settings.go`, `handler/server/settings.go` and `routes.go`, `repository/server/repo.go` with `query/{sqlite,pgsql}/server_settings.sql`, `pkg/config/config.go`, `bootstrap/core.go:82,109`, `app/web/routes.go:224`, contract tests and `fakeagent_test.go`, `api/openapi.yaml`.

**Produces:**

```go
// port.ServerSettingsRepository
Put(ctx context.Context, serverID string, answer command.SettingsResponse) error
Get(ctx context.Context, serverID string) (answer command.SettingsResponse, updatedAt time.Time, ok bool, err error)

func (uc *UseCase) CachedSettings(ctx context.Context, serverID string) (command.SettingsResponse, *time.Time, error)
func (c *ServerConfig) StoresMetrics() bool // standalone: true; else IsMetricsEnabled()
```

- The row stays flat: sections at the top level as today, with `problems`, `bases`, `rev` and `ingress_status` beside them (`ingress` is the section there), so old rows read and an older replica's write simply lacks the rest.
- `SaveSettings` runs `req.Validate()`, then `requireFeature` with `FeatureSettings` for `exec` and `FeatureSettingsServer` for `ServerSections()`. Its dispatch has `Wait: 2 * time.Minute`. An answer without `rev` to a save of new sections is logged and not stored.
- `get-settings` answers `settings`, `problems`, `bases`, `ingress`, `updated_at`; a section the agent never reported is absent. `update-settings` accepts every section plus `bases`.
- `GetServers`: for a server with `settings_server` whose row has an ingress status, `features.ingress` is its `running`. New query `ListServerSettingsByUser`.
- `core.go` and the monitoring handler use `StoresMetrics`.

- [ ] **Step 1: Failing tests.** Repo: `TestOldRowReads`, `TestRowRoundTrip`. Use case: `TestSaveNeedsSettingsServer`, `TestExecSaveStillWorksOnOlderAgent`, `TestAnswerWithoutRevNotStored`. Server repo: `TestIngressFeatureFollowsSettings` (three cases: no feature, no row, running changes). Config: `TestStoresMetrics`. Contract: save and read each section; unknown, empty and out-of-range requests 400; another org's server 403.
- [ ] **Step 2:** `go test ./internal/infra/db/repository/... ./internal/domain/usecase/app/ ./internal/app/web/contract/` → FAIL.
- [ ] **Step 3:** Implement; `make sqlc && make openapi`; update the parity golden with `-update`.
- [ ] **Step 4:** Same command → PASS; `go test ./internal/infra/db/sqlc/... ./api/... ./cmd/openapi/...` → PASS.
- [ ] **Step 5:** Commit `feat: API routes for the agent's server settings`.

---

### Task 9: API: keep the copy current

**Files:** Create `internal/infra/bootstrap/settingssync.go`, `settingssync_test.go`. Modify `events.go`, `core.go`, `indexsync.go`, `internal/domain/model` (notification), `handler/notification/routes.go`, `api/openapi.yaml`.

**Produces:**

```go
func newSettingsWatch(ctx context.Context, repo port.ServerSettingsRepository, read func(ctx context.Context, serverID string) error, notify func(ctx context.Context, serverID string), log *logger.Logger) *settingsWatch
func (w *settingsWatch) event(ctx context.Context, serverID string, ev command.AgentSettingsEvent)
func (w *settingsWatch) stored(ctx context.Context, serverID string, answer command.SettingsResponse)
func (w *settingsWatch) downgraded(ctx context.Context, serverID string)
// watchedSettings wraps the repository: Put, then stored. Every user of the repository gets the wrapper.

const NotificationServerSettings = "server_settings"
type ServerSettingsPayload struct { ServerID string `json:"server_id"` }
```

- `event` remembers the newest announced rev. Row rev equal: the answer is current. Different: one `SyncSettings` in flight per server, for at most 30 s. An event with another rev during it asks for one more read when the answer comes back older.
- `stored` treats an answer as current only when its rev is the newest announced.
- A current answer whose rev this process hasn't handled is reconciled (hook for Task 10, a no-op here), then `notify` runs; a failed reconcile is retried by the next event and doesn't notify.
- Database calls have 10 s; the read runs on its own goroutine.
- The connect-time settings sync skips servers with `settings_server`. A capabilities event without that feature calls `downgraded`, which forgets the server's state.

- [ ] **Step 1: Failing tests.** `TestChangedRevReadsOnce`, `TestSameRevReadsNothing`, `TestFailedReadRetriedByNextEvent`, `TestAnswerBeforeItsEvent` (save answer first, event second → handled once, no read), `TestLateAnswerRepaired` (R1 stored after R2), `TestOlderReplicaWriteRepaired`, `TestTwoProcessesBothNotify`, `TestDowngradeForgets`, `TestConnectSyncSkipsNewAgents`. Contract `sse_test.go`: `server_settings` reaches the org's members only.
- [ ] **Step 2:** `go test ./internal/infra/bootstrap/ -run Settings` → FAIL.
- [ ] **Step 3:** Implement; `make openapi`.
- [ ] **Step 4:** `go test ./internal/infra/bootstrap/ ./internal/app/web/contract/` → PASS.
- [ ] **Step 5:** Commit `feat: the API follows the agent's settings`.

---

### Task 10: Problems in the Inbox (API)

**Files:** Create migrations `0027_server_problems.sql` (both engines), `repository/alert/problems.go`, `problems_test.go`. Modify `query/*/alerts.sql`, the alert repo's `querier` and shims, `sqlc/shapes_test.go`, `internal/domain/alert/model.go`, `internal/domain/port/alert.go`, `handler/alerts/history.go`, `settingssync.go`, `core.go`, contract tests.

**Schema:** `server_problems(server_id, problem_id VARCHAR(300), section VARCHAR(16), severity VARCHAR(8), message TEXT, since TIMESTAMP)`, key `(server_id, problem_id)`, cascading with `servers`. `alert_events` gains `severity VARCHAR(8) NOT NULL DEFAULT ''`.

**Produces:**

```go
func (r *Repo) ReconcileProblems(ctx context.Context, serverID, rev string, probs []command.Problem, now time.Time) ([]alert.Event, error)
func (r *Repo) DropProblems(ctx context.Context, serverID string) error
// alert.Event gains Severity. alert.Active gains ProblemID, Severity, Title. alert.Notice gains Severity.
```

- `ReconcileProblems`, in one transaction: lock the server's `server_settings` row (`FOR UPDATE` on Postgres), do nothing unless its rev is `rev`, ignore `info`, then insert the new ones, update changed text, section or severity in place, and delete the gone. Each insert or delete that changed a row writes one event and is returned.
- Event: `rule_id` `''`, `target_kind` `server`, `metric` `settings.<section>`, `title` and `message` the problem's text, `kind` fired or resolved.
- `ListActive` adds the org's problems, newest first together with the alerts. `CountFiring` counts errors, not warnings.
- `settingsWatch` reconciles through it and publishes an `alert` notice for each returned event, then `server_settings`; `downgraded` also calls `DropProblems`.

- [ ] **Step 1: Failing tests** (`dbtest.Open`). `TestReconcileFiresOnce` (called twice → one event), `TestReconcileTextChangeNoEntry`, `TestReconcileResolves`, `TestReconcileOldRevDoesNothing`, `TestReconcileInfoIgnored`, `TestProblemsGoWithServer`, `TestActiveAndCountIncludeProblems`, `TestProblemsOtherOrgHidden`, `TestDropProblemsWritesNoEvent`. Bootstrap: `TestProblemSurvivesRestartWithoutNewEntry`. Contract: `get-active` and `get-events` with a problem, filtered by server and kind, and from another org.
- [ ] **Step 2:** `go test ./internal/infra/db/repository/alert/ ./internal/infra/bootstrap/ ./internal/app/web/contract/` → FAIL.
- [ ] **Step 3:** Implement; `make sqlc && make openapi`.
- [ ] **Step 4:** Same command → PASS. `make test-pg` → PASS if Docker is available locally; otherwise CI's job is the check, and say so in the report.
- [ ] **Step 5:** Commit `feat: settings problems are Inbox entries`.

---

### Task 11: Monitoring off ends its alerts

**Files:** Modify `internal/domain/service/alerting/evaluator.go`, `evaluator_test.go`, `internal/infra/bootstrap/events.go`.

**Produces:** `func (e *Evaluator) ObserveMonitoring(ctx context.Context, serverID string, metricsOn, diskScanOn bool)`, added to `alertObserver` and called for every `agent.settings` event before `settingsWatch.event`.

- Metrics off: every firing non-`down` key of the server and its apps goes through `clear` (no event, no notification), their buffers are dropped, and `ObserveMetrics` returns after `hear` while off.
- Only the scan off: the same for `MetricDisk` on app targets. The server's own disk alert stays.
- The state is in memory, unknown means on; a capabilities event without `settings_server` resets it. It is pruned with the directory like `heard`.

- [ ] **Step 1: Failing tests.** `TestMonitoringOffClearsSilently`, `TestMonitoringOffIgnoresLateSample`, `TestMonitoringOnAgainStartsFresh`, `TestDiskScanOffClearsAppDiskOnly`, `TestMonitoringOffKeepsDownAlerts`, `TestMonitoringOffAfterRestart` (firing state loaded from the store), `TestMonitoringOffTwoEvaluators`, `TestMonitoringOffClearRetried` (a store error; the next event clears it).
- [ ] **Step 2:** `go test ./internal/domain/service/alerting/` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `go test ./internal/domain/service/alerting/ ./internal/infra/bootstrap/` → PASS.
- [ ] **Step 5:** Commit `feat: turning monitoring off clears its alerts`.

---

### Task 12: Web: the settings pages

**Files:** Create `web/src/lib/server-settings.ts` (the settings types and calls move there from `app-commands.ts`), `web/src/hooks/use-server-settings.ts`, `web/src/components/server-settings/{ingress,backups,monitoring,ports}-settings.tsx`, `problem-list.tsx`, with tests. Modify `commands-settings.tsx`, `pages/server-settings.tsx`, `lib/settings-nav.ts`, `hooks/use-settings-sections.ts`, `lib/routes.ts` (`"agent"` in `ServerSettingsSection`), `context/servers-context.tsx:235`.

**Produces:**

```ts
export type Problem = { id: string; section: string; key?: string; severity: "error" | "warning" | "info"; message: string };
export type ServerSettingsAnswer = { settings: ServerSettings; problems: Problem[]; bases: Record<string, string>; ingress: IngressStatus | null; updated_at: string | null };
export function updateSettings(waitFor: WaitFor, serverId: string, change: SettingsChange, bases: Record<string, string>): Promise<SavedSettings>;
export function problemPath(serverId: string, section: string): string; // ingress -> domains, else agent
export function useServerSettings(serverId: string): { answer: ServerSettingsAnswer | null; error: string | null; reload(): Promise<void> };
```

- `updateSettings` rejects an answer without `rev` to a change of new sections ("Update the server's agent to change these settings.").
- The hook reads again on `server_settings` for its server, on stream reconnect and when the page becomes visible.
- Domains is always in the menu; its page follows the spec's "The UI". Agent holds Commands, Backups, Monitoring, App ports, each with its own Save; file and env problems on top, the rest above their section.
- A form keeps the base it was loaded with. While it has unsaved changes, a new answer shows "These settings changed on the server." with "Reload" instead of replacing the fields. A lost answer says "The server didn't confirm the change. These are the settings it last reported." and reads again.
- "Try again" under `ingress.running` or `ingress.reload` saves the stored ingress section unchanged.
- Confirmations use the spec's texts. Shortening means a smaller number, or any number from 0.
- No `settings_server`: the new sections say "Update the server's agent to change these settings here." Offline, or a section not reported: read-only.

- [ ] **Step 1: Failing tests.** Per form: loads, validates the bounds, sends its section and base, shows a refusal. Also: `asks before turning ingress off`, `asks before shortening retention, also from no limit`, `does not ask when lengthening`, `keeps unsaved changes when the settings change`, `shows the reported settings after a lost answer`, `try again resends the stored ingress`, `rejects an answer without rev`, `reads a stale page again when visible`, `offline is read-only`, `an older agent gets the update hint`, `Domains is in the menu without ingress`.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/components/server-settings src/lib src/hooks` → FAIL.
- [ ] **Step 3:** Implement with the existing `Section`, `FormField`, `ErrorText` and the repo's confirm dialog. Match the muted look of the neighbouring pages.
- [ ] **Step 4:** Same command → PASS; `pnpm --dir web exec tsc -b` and `pnpm --dir web run lint` → clean.
- [ ] **Step 5:** Commit `feat: server settings pages for ingress, backups, monitoring and ports`.

---

### Task 13: Web: Inbox, charts and the app editor

**Files:** Modify `lib/alerts.ts`, `lib/alert-text.ts`, `components/alerts/{inbox-rows,firing-banner,active-alerts,alert-toasts}.tsx`, `hooks/{use-alerts,use-alert-events}.ts`, `pages/inbox.tsx`, `context/servers-context.tsx`, `components/app-editor.tsx`, `app-editor-panel.tsx`, the server's monitoring page, with tests.

**Consumes:** Task 10's `problem_id`, `severity`, `title`; Task 12's `problemPath`, `useServerSettings`.

- A problem's row shows its message, server and duration; error red, warning amber; it opens `problemPath(server_id, <metric after "settings.">)`. Its React key is server plus `problem_id`, never `rule_id` alone (empty for every problem).
- Filters, unread marks and "Mark all as read" treat it like an alert. The Monitoring banner lists a server's errors, not its warnings.
- `server_settings` also re-reads active alerts, the history and the server list (the `ingress` feature).
- An app editor that opened with ingress on keeps its hostnames and sends them when the feature goes off meanwhile.
- With monitoring off, a server's charts keep their history under "Monitoring is off for this server." with a link to the Agent page.

- [ ] **Step 1: Failing tests.** `lists two problems of one server`, `opens the settings page`, `warning is amber and not in the banner`, `resolved problem reads as resolved`, `counts as unread`, `server_settings refreshes alerts and servers`, `editor keeps hostnames when ingress goes off`, `charts say monitoring is off`.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/components/alerts src/pages src/context src/components` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Same command → PASS; typecheck and lint → clean.
- [ ] **Step 5:** Commit `feat: settings problems in the Inbox`.

---

### Task 14: Docs, env examples and installer

**Files:** Modify `.env.example`, `deploy/ship/winterflow.env.example` (and the agent's if it lists a moved option), `scripts/install.sh:498-509`, `scripts/install_test.sh:119-126`, `README.md`, `docs/recipes/cloudflare-tunnel.md`, `CLAUDE.md`, and the route description and comments that name `BACKUP_RETENTION_DAYS`, `EXPOSE_PORT_RANGE`, `METRICS_*` or `INGRESS_*` as the live source (`git grep` them).

- `.env.example` keeps each moved variable, marked as copied once at the first start and then ignored, with where to change it. The installer lists only the ingress ports.
- An upgrade note in `docs/` covers the spec's "Upgrade notes", with the downgrade warning about ingress.
- CLAUDE.md: the settings paragraph, "To add a setting" and the ingress, backups and monitoring paragraphs match the code.

- [ ] **Step 1:** Change `install_test.sh` to expect no moved option but the two ports → `bash scripts/install_test.sh` FAILS.
- [ ] **Step 2:** Make the changes; `make openapi`.
- [ ] **Step 3:** `for t in install install_agent install_control_plane install_hub shared_helpers release; do bash scripts/${t}_test.sh || break; done` → all pass; `go test ./cmd/openapi/... ./api/...` → PASS.
- [ ] **Step 4:** Commit `docs: server settings replace their env options`.

---

## After the tasks

1. Whole-branch review, then push and wait for CI (race, Postgres, Redis, coverage).
2. By hand in a browser, against a throwaway data folder and ports above 1024: ingress on with the port free, off, on with the port taken, "Try again" after freeing it, and the Inbox entry appearing and resolving; monitoring off and on; a broken `settings.json` with a restart.
3. One distributed run (API, hub, agent, Postgres, Redis): a save, a problem, a hub restart during a save.
4. `agent-review`, fix, CI green. Merging is the owner's decision.
