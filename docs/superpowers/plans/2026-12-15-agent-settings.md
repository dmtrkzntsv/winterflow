# Agent Settings Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Backups, monitoring, app ports and ingress are set on a server's Settings pages, apply without an agent restart, and anything wrong with them is logged and shown in the UI and the Inbox.

**Architecture:** The agent's `settings.json` gains four sections, copied once from env and protected by a last good copy. An agent-side settings service saves, applies (ingress manager, monitoring supervisor) and collects problems on one board; it announces a hash of its full answer in an `agent.settings` event on every change and once a minute. The API keeps the last answer, reads it again when the hash differs, derives the `ingress` feature from it and turns its problems into Inbox entries.

**Tech Stack:** Go 1.27, embedded Caddy v2.11.7, sqlc (SQLite + Postgres), chi route tables, React 19 + Vite + shadcn/ui + Vitest.

**Spec:** `docs/superpowers/specs/2026-12-15-agent-settings-design.md`. Read it first; this plan doesn't repeat its reasoning or its message wording. CLAUDE.md's "Security, stability, and resource invariants" bind too.

## Global Constraints

- Sections, keys, defaults and bounds are exactly the spec's table "The settings". Bounds live in `internal/domain/command` and are checked by both API and agent.
- `acme_email` with `{` or `}` is refused everywhere (Caddy expands placeholders).
- Env is read for the moved options in one place only, `agentsettings.FromEnv`. Its values are used only until the copy has succeeded; later starts use it only to name leftover lines. A report names an env variable, never its value.
- No backup copy is deleted automatically, by any retention rule, unless `retention_days` was read cleanly from `settings.json` itself.
- A save replaces whole sections, so every key of a section it carries must be present and not null, and unknown keys in it are refused. A missing key must never read as `false` or `0`.
- A settings value never becomes "not saved" because it couldn't be applied.
- The settings store's lock and the problem board's lock are leaf locks: nothing is called while holding them. Certificate events only touch the board.
- Files: `settings.json` and `settings.last-good.json`, both 0600, written with `fsutil.WriteFileAtomic`.
- Problem messages are whole sentences without times or counters. Text from Caddy or a certificate authority goes through `command.ExternalText` (300 bytes, no control characters, URLs removed). The agent tracks and sends at most 500 problems, all in full; the UI shows the first 50 of a section and "N more".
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

// Settings gains, as pointers with omitempty (nil: not reported):
//   Backups *BackupSettings; Monitoring *MonitoringSettings; Ports *PortSettings; Ingress *IngressSettings
// SettingsSaveRequest gains the same four as *BackupSettingsInput etc., plus
//   Bases map[string]string `json:"bases,omitempty"`
type BackupSettingsInput BackupSettings // and Monitoring, Port, Ingress
// Each Input's UnmarshalJSON refuses a missing, null or unknown key, naming it. SettingsSaveRequest's own
// UnmarshalJSON refuses an unknown top-level key and a section given as null (a null never reaches the
// section's decoder). Only requests are strict: Settings reads what a newer agent answers.
// The keys carry `required:"true"` for the OpenAPI schema.
func (r SettingsSaveRequest) Validate() error      // at least one section; each section's bounds, prefixed "<section>: "
func (r SettingsSaveRequest) ServerSections() bool // any section but exec

type Severity string // "error" | "warning" | "info"
type Problem struct { ID, Section, Key string; Severity Severity; Message string } // key omitempty
func ExternalText(s string) string
func TrustsEveryone(proxies []string) bool // a /0 of either family

type IngressStatus struct { Running bool; HTTPPort, HTTPSPort int }
type MonitoringStatus struct { Metrics, DiskScan bool } // what runs, not what is stored; json metrics, disk_scan
// SettingsResponse gains Problems []Problem, Bases map[string]string, Rev string,
// Ingress *IngressStatus, Monitoring *MonitoringStatus (json ingress, monitoring; beside "settings")
func (r SettingsResponse) WithRev() SettingsResponse // Rev = first 16 hex of SHA-256 over the JSON with Rev ""
type AgentSettingsEvent struct { Rev string; Metrics, DiskScan bool } // json rev, metrics, disk_scan
```

`bus.EventAgentSettings EventKind = "agent.settings"`. `TypeSettingsSave` joins `OffBridge` and `OutlivesStream`.

- [ ] **Step 1: Failing tests.** `TestSettingsBounds` (table: both ends and one past each bound of every key; `low > high`; burst 0; rps `NaN`, `-1`, `0`, `0.5`, `100001`; 201 proxies; proxies `10.0.0.1`, `10.0.0.0/8`, `::1`, `nope`; email empty, `a@b.co`, `A <a@b.co>`, `a@b.co,c@d.co`, `{env.X}@b.co`, 255 bytes). `TestSaveRequestValidate` (empty refused). `TestSaveRequestNeedsEveryKey` (each key of each new section left out, then null, then an extra key → refused by name; explicit `false`, `0`, `""`, `[]` accepted; a null section beside a valid one refused; `exec` unchanged). `TestExternalText` (control characters, a URL, 301 bytes cut on a rune). `TestRevIgnoresItself` (`r.WithRev().WithRev()` equal; a changed problem message changes it). `TestSettingsSaveOffBridge` (`exec_test.go:188-211` expects the opposite today: turn it round).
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

type EnvCopy struct { Values Values; Set []string; Changed []command.Problem } // Set: names present and not blank, sorted; Values always pass Validate
func FromEnv(lookup func(string) (string, bool)) EnvCopy

func (s *Store) Init(lookup func(string) (string, bool)) // once, before anything reads a setting
func (s *Store) Load() Snapshot
func (s *Store) Retention() (days int, clean bool)
func (s *Store) Save(in command.SettingsSaveRequest) (Snapshot, error)
var ErrStale = errors.New("These settings were changed meanwhile. Reload and try again.")
// Exec() and Get() stay, built on Load.
```

**Rules the tests pin:**
- `FromEnv` carries over the parsing of today's `pkg/config` getters, so it gives what the agent runs with today, then fits it to the new bounds and reports each change: retention above 36500 → 36500; interval under 5 minutes → 5, above a year → 525600, seconds rounded up to minutes (rounding alone isn't reported); rate above 100000 → 100000, infinite or NaN → 50; burst above 1000000 → 1000000; an unusable email → empty; an unusable proxy dropped alone; proxies past the 200th dropped.
- Copying, decided anew each time the file is read until it is settled for this store:

| `settings.json` | last good copy | What happens |
|---|---|---|
| reads, any of the four sections there | any | settled: env is never used |
| missing, or reads without all four | none | copy all four from env in one write; settled once written |
| missing, or reads without all four | exists, even corrupt | settled: last good values, else defaults |
| doesn't parse | exists, even corrupt | settled: last good values, else defaults |
| doesn't parse, or the copy can't be written | none | pending: env values apply from memory, `file.copy` is reported |

  While pending, a `Load` or `Save` that finds the file repaired goes by the table again: sections someone wrote win and the env values are dropped; still without all four, `Save` writes the env values with the saved section.
- Value order per key once settled: `settings.json`, last good copy, default. Pending: env value. `exec` keeps default-or-clamp, and its warnings become `value.exec.<key>` problems.
- A base is the first 16 hex of SHA-256 over the section's canonical JSON (decoded and re-encoded), over `null` when absent. `Save` refuses a new section whose base is missing or different with `ErrStale`, changing nothing. Unknown keys and sections are kept.
- The last good copy is written from `Load`, `Init` and `Save` when the four sections read clean and the bytes differ from it. A bad `exec` doesn't prevent it: `exec` never falls back to the copy, and without the copy a later accident would switch ingress off.

**Problem ids:** `file.read` (error), `file.copy` (error, the first copy failed: keep the env lines), `file.last_good` (warning, the copy can't be written), `file.created` (info, this process did the copy), `section.<section>` and `value.<section>.<key>` (warning), `backups.cleanup` (error, section `backups`, whenever `!RetentionClean`), `env.<NAME>` (warning: "`NAME` in the server's environment can't be used as written and isn't used any more. Check the setting here, then remove that line."; worked out again at each start from the line itself), `env.unused` (info, the spec's sentence with the names still set that have no `env.<NAME>` warning; only after a successful copy).

- [ ] **Step 1: Failing tests.** `TestFromEnvMatchesToday` (table per variable: unset, blank, good, past each new bound, infinite, garbage → value and whether `Changed` names it; every result passes `Validate` and encodes as JSON; no message contains the raw value, also for a secret pasted into a proxy list); `TestInitCopiesOnce` (a second `Store` on the same folder with other env changes nothing); `TestNoSecondCopy` (last good copy deleted and one section removed; `exec` invalid from the start; both with other env → env not used); `TestRepairedFileWinsOverPendingEnv` (failed first copy, file repaired with its own ingress, then an `exec` save; the same seen first by `Load`); `TestBrokenFileAndCorruptLastGood` (changed env isn't used); `TestLeftoverReportsAfterRestart` (and gone once the line is removed); `TestInitKeepsExecAndUnknown`; `TestInitBrokenFile`, `TestInitUnwritable` (env values apply, `file.copy`, `RetentionClean` false; next `Init` after repair copies); `TestBrokenFileUsesLastGood` (ingress stays on); `TestSectionRemovedLater` (last good, not env); `TestBothFilesRemoved` (copies again, `file.created`); `TestBadValueNeverBecomesLastGood`; `TestRetentionClean` (bad, missing, broken file → false; good → true); `TestSaveStaleBase`; `TestSaveTwoSectionsKeepsBoth`; `TestSaveRefusedWhileBroken` (bytes unchanged); `TestFilesAre0600`.
  Existing cases in `store_test.go:50-82,120-126` read `saved.Exec`, expect one file and use `ingress` as the unknown section: adapt them.
- [ ] **Step 2:** `go test ./internal/infra/agentsettings/` → FAIL.
- [ ] **Step 3:** Implement. `docker_compose/exec.go:345-350` calls `Save`: adapt it here with `snapshot.Values.Settings()`. Generalise `intField` to take the section name and the fallback value; split `mergeExec` into `mergeSection(old json.RawMessage, v any)`.
- [ ] **Step 4:** `go test ./internal/infra/agentsettings/ ./internal/infra/orchestrator/docker_compose/` → PASS; `go build ./...` → ok.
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
func (b *Board) List() []command.Problem // errors, warnings, info; then by id
// The board holds at most 500. A new one past that is only logged, and List ends with "problems.more" (info,
// section file, "Some problems aren't shown here; see the agent's log."). Those already held stay held.
func (b *Board) Changed() <-chan struct{} // buffered 1, never blocks a writer

func (r *Repository) Settings() *agentsettings.Store
```

- Both mains call `orchestrator.Settings().Init(os.LookupEnv)` right after `NewRepository`, before ingress starts.
- Retention: while `clean` is false a backup run skips `layout.Prune` altogether (it has three more age rules beside the ceiling: tiers, pre-restore and incomplete copies) and `SweepDeleted` returns without deleting. The refresh check, the shown expiry, `ListOrphans` and `resp.RetentionDays` use the effective days.
- A lost `apps-data`: saving an app creates the folder with `MkdirAll` today (`operations.go:106-135`), so after a lost mount one save would leave a folder with one app, and the reload after it would drop every other site. `NewRepository` creates `apps-data` once; from then on a save refuses to recreate it ("The apps folder is missing; check that its disk is mounted.").
- Ports: the range comes from `Load().Values.Ports`; the exhausted-range error says to widen the range in the server's Settings, Agent, App ports.

- [ ] **Step 1: Failing tests.** Board: `TestBoardLogsOncePerChange` (appear, same again, changed text, clear → 3 log lines), `TestBoardCap` (500 held, one more → the 500 unchanged plus `problems.more`; clear one → room again), `TestBoardChangedNeverBlocks`. Orchestrator: `TestRetentionUnreadableDeletesNothing` (a backup run and `SweepDeleted`, for a broken file, a bad value, and no last good copy, with manual and scheduled points past the ceiling, a scheduled point no tier keeps, an old pre-restore and an old incomplete point: all still there; the same points go once the file is repaired), `TestRetentionAppliesToNextRun` (change the file between runs), `TestSaveRefusedWhenAppsFolderMissing` (through the dispatcher: nothing recreated), `TestPortRangeFromSettings` (next port from the new range, held ports unchanged). Existing tests that set `BACKUP_RETENTION_DAYS` or `EXPOSE_PORT_RANGE` write `settings.json` instead.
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
func (m *Manager) Stop()
func (c *ServerConfig) IngressPortIssues() []string // names of the two port variables outside 1..65535; the getters
// use the same parser and then answer 80 and 443 (today they accept any positive number)

// domains: List keeps its signature
func (s *Store) Read() (regs []Registration, unreadable []string, missing bool, err error)
// caddy
type built struct { JSON []byte; Warnings []string; ACMEHosts []string }
func build(apps []AppIngress, regs []domains.Registration, opts Options) (built, error) // BuildConfig wraps it
```

`port.IngressManager.Enabled()` stays and means "running". `CreateDomain` and `DeleteDomain` return `ErrIngressDisabled` when `!Applied().Enabled` (on but not running still lets a domain be added, as today).

**Concurrency: one worker owns Caddy.** `Start` launches a single goroutine for the agent's lifetime; only it calls `caddy.Load` and `caddy.Stop`.
- `mu` guards the fields below and is never held across a Caddy call, a file read or a board call: the wanted settings, the applied settings, the status, a `dirty` flag, and the list of waiters (each a buffered channel).
- `Apply` and `Reload` register under `mu` (wanted settings or `dirty`, plus a waiter), then wake the worker through a channel of capacity 1. The worker takes everything registered in one step under `mu`, does it, and answers exactly those waiters. Work registered meanwhile is the next round, so none is lost and several reloads become one.
- `Start` and `Apply` wait for their answer. `Reload` waits at most 30 s (`reloadWait`, a field so tests shorten it) or until its ctx ends, then returns "The reverse proxy is busy; the change applies as soon as it is free.". Its work is already registered, so it still runs.
- A `Reload` that gives up removes its waiter; its registered work stays.
- The worker checks the lifetime before taking a round and again, with `caddyMu` held, right before a load, so a wake that was already queued never starts anything. When the lifetime ends it first marks the manager closed under `mu` (nothing registers any more), then stops Caddy if this manager started it, answers every waiter and returns. `Apply` and `Reload` on a closed manager return at once.
- `Stop()` stays for tests and shutdown: it ends the lifetime and waits for the worker.
- `caddy.Stop` returns before the listeners are necessarily closed, so after turning ingress off the worker waits (at most 5 s) until its ports no longer accept a connection; otherwise a quick off and on could trip over its own old listener.
- `caddyMu` stays for several managers in one test process.

**Reload is refused,** keeping the routing, when reading `apps-data` or `domains` fails, when either folder is missing although the loaded configuration had apps or domains from it, or when a `*.json` with a valid registration name doesn't give a registration. Files with other names are still ignored. At a start there is nothing to keep: the proxy starts with what can be read and reports the same problem.

**A domain change must not hide a lost folder.** `CreateDomain` would recreate a missing `domains` folder, and the reload after it would then drop every other domain. So `CreateDomain` and `DeleteDomain` are refused, changing nothing, while `domains`, a registration in it or `apps-data` can't be read, or `domains` or `apps-data` is missing although the loaded configuration had entries from it ("The server's domain list can't be read; nothing was changed."). Seeding at the first start stays as it is.

**Problem ids** (source `ingress`): `ingress.running` (error; today's `startFailureReason` and `checkPortSeparation` texts as sentences), `ingress.reload` (error), `ingress.ports` (warning), `ingress.trusted_proxies` (warning). All but `ingress.ports` clear when ingress is off.

- [ ] **Step 1: Failing tests.** `TestApplyOnOffOnManyTimes` (10 rounds; port closed after each off; goroutine count back to the start ±2), `TestApplyPortTaken` (`ingress.running`, `Status().Running` false), `TestApplySameSettingsRetriesFailedStart` (free the port, `Apply` the same value → running, problem gone), `TestApplyChangesReachCaddy` (requests are throttled by the new limit and a newly trusted proxy's client address counts; the email in the loaded JSON), `TestReloadKeepsRoutingWhenFoldersMissing` and `TestReloadKeepsRoutingWhenUnreadable` (apps-data, domains, one domain file; a request still reaches the app), `TestReloadOneBadAppStillLeftOut`, `TestReloadBusyWaitsThenRuns` (block the worker past `reloadWait`; the warning comes back and the route appears afterwards), `TestReloadRegisteredDuringRoundRunsNext`, `TestReloadsCoalesce` (20 during one round → one more), `TestStopClosesConnections` (an open WebSocket is closed, both ports refuse new connections, an ordinary response in progress finishes), `TestNothingStartsAfterShutdown` (an `Apply` queued before the cancel, and a cancel while a configuration is being built: both return and Caddy stays stopped), `TestReloadTimeoutsLeaveNoWaiters`, `TestOldManagerStopLeavesNewOneRunning`, `TestDomainChangeRefusedWhenFolderMissing` (through the dispatcher: remove `domains`, add a domain → refused, not recreated, old routes answer; the same for a delete with `apps-data` gone), `TestDomainCommandsFollowSetting`.
- [ ] **Step 2:** `go test ./internal/infra/ingress/... ./internal/app/agent/` → FAIL.
- [ ] **Step 3:** Implement; the mains pass `Load().Values.Ingress` to `Start`.
- [ ] **Step 4:** Same command → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: ingress turns on, off and reloads without an agent restart`.

---

### Task 5: Certificate problems

**Files:** Create `internal/infra/ingress/caddy/certevents.go`, `certevents_test.go`. Modify `config.go` (adds the app), `manager.go`.

**Produces:** Caddy app module `winterflow_certs` (empty `Start`/`Stop`), in the config whenever `ACMEHosts` isn't empty. In `Provision` it gets the `events` app with `ctx.App("events")` and subscribes to `cert_failed` and `cert_obtained` (subscriptions close once that app has started). Handlers read `identifier` and `error` from the event data, always return nil, and go to a package-level sink the manager sets in `Start`. Caddy starts a new configuration before it drops the old one, and the new one may still fail. So each module instance has a small mutex over its state and its writes to the board, and starts out as a candidate that only remembers the last event per host. After a successful load the worker activates the newest instance (registered by `Start`; loads are serial), which writes what it remembers; a candidate whose load failed is dropped unheard. `Stop` and `Cleanup` close an instance. **A failure from a closed instance is dropped; a success always counts,** since the certificate exists whoever obtained it and CertMagic's storage lock keeps attempts for one host in order. Blank-import `modules/caddyevents` if it isn't linked already.

Problem `ingress.cert.<host>` (source `certs`, error): "No certificate for <host>: <ExternalText>". `cert_obtained` clears it; after every successful load `Retain` keeps only the current `ACMEHosts`; after turning ingress off all are cleared. Both run after Caddy returned, so after the old instance closed.

- [ ] **Step 1: Failing tests.** `TestCertEventsReachBoard` (load a config with the module, emit both events through the provisioned events app), `TestCertProblemDropsWithHost`, `TestCertProblemsClearWhenOff`, `TestOldCertHandlerCannotReopen` (keep a handler, then remove its host, turn ingress off, replace the configuration: its failure changes nothing; after a failed reload the still running one's failure counts), `TestLateCertSuccessClears`, `TestFailedCandidateStaysUnheard` (it reports a failure, then its load fails), `TestCandidateEventsCountOnceActive`, `TestCertHandlerTakesNoManagerLock` (emit while the worker is blocked and `mu` is held; returns within 1 s), `TestConfigHasCertsAppOnlyWithACME`.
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

**Two goroutines for the agent's lifetime,** one reporting and one scanning, started by `Start` and never again. `Apply` only changes the wanted settings under the monitor's mutex, moves the generation of what changed, cancels a scan that is no longer wanted, clears its last result (a new `MetricsReporter.ClearDiskScan()`) and wakes them; it waits for nothing. So nothing can pile up: a blocked event sink or a scan that ignores its cancel delays only its own goroutine.
- Equal settings change nothing; a new interval concerns only the scan. Turning metrics on sends a first sample at once, and a fresh `sysmetrics` reader primes its counters again.
- A sample is sent, and a scan's result or warning written, only if its generation is still the wanted one when it is ready. The mutex is never held during a sink call. A sample already handed to a blocked sink may still arrive late; the API ignores it (Task 11).
- Metrics off implies the scan is off. `Running()` is what is wanted.
- A failed scan sets `monitoring.disk_scan` (warning, source `monitoring`); a good one or turning it off clears it.

- [ ] **Step 1: Failing tests.** `TestMonitorOnOffOn`, `TestMonitorIntervalRestartsScanOnly`, `TestMonitorScanOffDropsLastScan` (a scan returning after the stop included), `TestMonitorDiskScanProblem`, `TestMonitorBlockedScanner` (it ignores its ctx: 10 toggles, `Apply` returns at once each time, the goroutine count doesn't grow; released later, it leaves no measurement and no warning), `TestMonitorBlockedSink` (the same for a sink, also with only the scan switched). Port the existing `StartMetrics` cases.
- [ ] **Step 2:** `go test ./internal/app/agent/ -run Monitor` → FAIL.
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** `go test ./internal/app/agent/` → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: monitoring turns on and off without an agent restart`.

---

### Task 7: The agent's settings service

**Files:** Create `internal/app/agent/settings_service.go`, `settings_service_test.go`. Modify `dispatcher.go:348-353`, `capabilities.go`, `docker_compose/exec.go:339-351` (drop `GetSettings`/`SaveSettings`), `exec_test.go:498-519` there (those cases move to the service's tests), `dispatcher_exec_test.go:27-48` (give its dispatcher a service), `pkg/config/config.go` and `config_test.go:145-171,402-412,448-469,488-500` (delete the getters no one calls any more with their tests, whose cases must be in Task 2's table; `IsMetricsEnabled` stays for the API), both mains.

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

- Lock order `saveMu`, `viewMu`, leaf locks. `Save` holds `saveMu` throughout. Under `viewMu` it writes the file and marks its sections as applying, in one step for readers; it releases `viewMu`, runs `Apply` for `ingress` and `monitoring` when the request carries them, with the values just saved, then takes `viewMu` again, unmarks them and builds the answer with the private `getLocked`. An apply runs to its end whatever happened to the request. A finished save always wakes `Run`.
- `Get` and the minute tick take `viewMu` and call `getLocked`: `store.Load`, the statuses, the board's `store` and `pending` sources, the list. So an older read can never overwrite a newer one. A status changing between two of these calls wakes `Run` through the board and is sent right after.
- Hand edits: `ingress.pending` or `monitoring.pending` when the stored section differs from `Applied()`. A section being applied is left as it was; every other one is always compared, so saving one section neither hides nor keeps another's warning.
- The answer carries `ingress` and `monitoring` as what runs now.
- `Warning` keeps today's text for an older API. The answer passes `WithRev`.
- `Run` sends `agent.settings` at start, when `board.Changed()` or a save changed the rev or the running flags, and every 60 s. A failed send is dropped; the next tick repeats it.
- `Features()` gains `settings_server: true`; `ingress` at registration is `Status().Running`.

- [ ] **Step 1: Failing tests** with fake controls and a temp store. `TestSaveAppliesOnlyItsSections` (a pending hand edit of ingress survives an `exec` save unapplied, with the warning), `TestSaveKeepsValueThatCannotApply`, `TestSaveOutlivesRequest` (in `internal/infra/transport/grpc/agent`, through its real request path: end the stream while the fake `Apply` blocks; the apply finishes and the answer goes out on the next stream), `TestSavesAreSerial` (block the first `Apply`: the second save has neither written nor applied), `TestSlowReadCannotUndoNewerOne`, `TestNoPendingWarningDuringSave` (a read while `Apply` blocks), `TestOtherPendingEditSurvivesSave`, `TestGetWhileApplyBlocks` (answers within 1 s), `TestPendingClearsAfterSave`, `TestRunSendsOnChangeAndEachMinute` (injected ticker), `TestEventRevEqualsGetRev`, `TestFeaturesSettingsServer`.
- [ ] **Step 2:** `go test ./internal/app/agent/` → FAIL.
- [ ] **Step 3:** Implement and wire both mains. Order: `Init`, board, ingress `Start`, dispatcher, monitor `Start`, service `Run`.
- [ ] **Step 4:** `go test ./internal/app/agent/ ./internal/infra/transport/grpc/agent/ ./pkg/config/ ./cmd/...` → PASS; `go vet ./...` → clean.
- [ ] **Step 5:** Commit `feat: settings apply at once and report their problems`.

---

### Task 8: API: stored answer, save, routes, features

**Files:** Modify `internal/domain/port/settings.go`, `repository/serversettings/repo.go`, `usecase/app/settings.go`, `handler/server/settings.go` and `routes.go`, `repository/server/repo.go` with `query/{sqlite,pgsql}/server_settings.sql` and the server repo's `querier`, `sqlite.go` and `pgsql.go`, `internal/domain/port/command.go`, `internal/infra/transport/dispatch/manager.go`, `pkg/config/config.go`, `bootstrap/core.go:82,109`, `app/web/routes.go:224`, contract tests and `fakeagent_test.go`, `api/openapi.yaml`; the old types' other users: `repository/timestamps_test.go:208`, `serversettings/repo_test.go:34-46`, `usecase/app/exec_test.go:26-62,255-294` (compare answers with `reflect.DeepEqual`; they hold maps now).

**Produces:**

```go
// port.DispatchInput gains: Check, if set, judges a successful result; its error turns it into a failure
// before OnResult, the recorded result and SSE see it.
Check func(payload []byte) error

// port.ServerSettingsRepository
Put(ctx context.Context, serverID string, answer command.SettingsResponse) error
Get(ctx context.Context, serverID string) (answer command.SettingsResponse, updatedAt time.Time, ok bool, err error)

func (uc *UseCase) CachedSettings(ctx context.Context, serverID string) (command.SettingsResponse, *time.Time, error)
func (c *ServerConfig) StoresMetrics() bool // standalone: true; else IsMetricsEnabled()
```

- The row stays flat: sections at the top level as today, with `problems`, `bases`, `rev`, `ingress_status` and `monitoring_status` beside them (`ingress` and `monitoring` are the sections there), so old rows read and an older replica's write simply lacks the rest.
- `UpdateSettingsRequest` has `server_id` beside the input sections and `bases`. Its own `UnmarshalJSON` takes `server_id` and passes the rest to `SettingsSaveRequest`, so both ends refuse the same things; the handler answers 400 with that error's text (`webutil`'s shared decoder hides it) and refuses trailing data.
- `Check` runs in `HandleResult` after `take` and before `OnResult`; a refusal sets status and error and clears the payload.
- `SaveSettings` runs `req.Validate()`, then `requireFeature` with `FeatureSettings` for `exec` and `FeatureSettingsServer` for `ServerSections()`. The dispatcher's default wait (10 minutes) is enough. For a save of new sections, `Check` fails an answer without `rev` with `ErrAgentTooOld`'s text, so every client sees a failure and nothing is stored.
- `get-settings` answers `settings`, `problems`, `bases`, `ingress`, `monitoring`, `updated_at`; a section the agent never reported is absent. `update-settings` accepts every section plus `bases`.
- `GetServers`: for a server with `settings_server` whose row has an ingress status, `features.ingress` is its `running`. New query `ListServerSettingsByUser`.
- `core.go` and the monitoring handler use `StoresMetrics`.

- [ ] **Step 1: Failing tests.** Repo: `TestOldRowReads`, `TestRowRoundTrip`. Use case: `TestSaveNeedsSettingsServer`, `TestExecSaveStillWorksOnOlderAgent`, `TestAnswerWithoutRevFails` (row unchanged; `exec` alone still succeeds). Dispatch: `TestCheckFailsResult` (SSE and `OnResult` both see the failure, without a payload). Server repo: `TestIngressFeatureFollowsSettings` (three cases: no feature, no row, running changes). Config: `TestStoresMetrics`. Contract: save and read each section; unknown, empty, incomplete and out-of-range requests 400, also with a valid section beside the bad one, marked as schema-invalid the way `client_test.go:109-111` does; the generated schema requires every key; an agent answering without `rev` gives a failed `operation_result`; another org's server 403.
- [ ] **Step 2:** `go test ./internal/infra/db/repository/... ./internal/domain/usecase/app/ ./internal/infra/transport/dispatch/ ./internal/app/web/contract/` → FAIL.
- [ ] **Step 3:** Implement; `make sqlc && make openapi`; update the parity golden with `-update`.
- [ ] **Step 4:** Same command → PASS; `go test ./internal/infra/db/sqlc/... ./api/... ./cmd/openapi/...` → PASS.
- [ ] **Step 5:** Commit `feat: API routes for the agent's server settings`.

---

### Task 9: API: keep the copy current

**Files:** Create `internal/infra/bootstrap/settingssync.go`, `settingssync_test.go`. Modify `events.go`, `core.go`, `indexsync.go`, `internal/domain/model` (notification), `handler/notification/routes.go` and `routes_test.go:30-46` (the exact set of payloads), `api/openapi.yaml`.

**Produces:**

```go
func newSettingsWatch(ctx context.Context, repo port.ServerSettingsRepository, read func(ctx context.Context, serverID string) error, reconcile reconcileFunc, notify func(ctx context.Context, serverID string) error, log *logger.Logger) *settingsWatch
func (w *settingsWatch) event(ctx context.Context, serverID string, ev command.AgentSettingsEvent)
func (w *settingsWatch) stored(ctx context.Context, serverID string, answer command.SettingsResponse)
func (w *settingsWatch) downgraded(ctx context.Context, serverID string)
func (w *settingsWatch) prune(ctx context.Context) error // hourly, like runsSync.prune: servers gone or silent for a day
// applied: the stored row still had rev and the server still has settings_server.
type reconcileFunc func(ctx context.Context, serverID string, answer command.SettingsResponse) (applied bool, err error)
// watchedSettings wraps the repository: Put, then stored. Every user of the repository gets the wrapper.

const NotificationServerSettings = "server_settings"
type ServerSettingsPayload struct { ServerID string `json:"server_id"` }
```

- `event` remembers the newest announced rev, then compares it with the row. Equal: the answer is current. Different: a read.
- `read` dispatches `settings.get` for no user with its own result channel and waits for that answer (`port.NewResultChan`, `port.AwaitResult`, 30 s), as `runsSync.fetch` does; only its return ends the read, never some other `Put`. One read per server at a time. If the announced rev changed during it and the row still differs, one more follows at once; after a failure the next event tries again.
- `stored` treats an answer as current only when its rev is the newest announced.
- A current answer is handled once per process: `reconcile`, then `notify`. It counts as handled, under the row's `rev` **and** `updated_at`, only when `reconcile` reported `applied` and `notify` gave no error (the fan-out gets a variant that returns its look-up error); otherwise the next event tries again. Because any write changes `updated_at`, a row that was overwritten and repaired, by whichever replica, is handled and announced again. `stored` reads the row back for it. Until Task 10 `reconcile` is a function answering `true, nil`.
- Database calls have 10 s; the read runs on its own goroutine, ended by the process context.
- The connect-time settings sync skips servers with `settings_server`. A capabilities event without that feature calls `downgraded`, which forgets the server's state.

- [ ] **Step 1: Failing tests.** `TestChangedRevReadsOnce` (dispatch returning early doesn't end the read; a save's answer meanwhile doesn't either), `TestRevChangedDuringRead`, `TestExpiredReadAnswersLate`, `TestSameRevReadsNothing`, `TestFailedReadRetriedByNextEvent`, `TestAnswerBeforeItsEvent` (save answer first, event second → handled once, no read), `TestLateAnswerRepaired` (R1 written between the comparison and the reconcile, with a barrier: R2 is not handled, the next event repairs the row, handles R2 and notifies again), `TestOlderReplicaWriteRepaired`, `TestTwoProcessesBothNotify` (two watches on one database, each with its own fan-out), `TestDowngradeForgets`, `TestWatchPrunes`, `TestRepairByAnotherReplicaNotifies`, `TestFailedNotifyRetried`, `TestConnectSyncSkipsNewAgents`. Contract `sse_test.go`: `server_settings` reaches the org's members only.
- [ ] **Step 2:** `go test ./internal/infra/bootstrap/ -run Settings` → FAIL.
- [ ] **Step 3:** Implement; `make openapi`.
- [ ] **Step 4:** `go test ./internal/infra/bootstrap/ ./internal/app/web/handler/notification/ ./internal/app/web/contract/` → PASS.
- [ ] **Step 5:** Commit `feat: the API follows the agent's settings`.

---

### Task 10: Problems in the Inbox (API)

**Files:** Create migrations `0027_server_problems.sql` (both engines), `repository/alert/problems.go`, `problems_test.go`. Modify `query/*/alerts.sql`, the alert repo's `querier` and shims, `repository/server/repo.go:217-239` (`SaveCapabilities`), the alert repo's `events.go` (inserted and returned fields are mapped by hand) and `states.go` (active rows, counts), `sqlc/shapes_test.go`, `repository/timestamps_test.go:45-50,294-305` (every timestamp column must be filled there), `internal/domain/alert/model.go`, `internal/domain/port/alert.go`, `handler/alerts/history.go`, `settingssync.go`, `core.go`, contract tests.

**Schema:** `server_problems(server_id, problem_id VARCHAR(300), section VARCHAR(16), severity VARCHAR(8), message TEXT, since TIMESTAMP)`, key `(server_id, problem_id)`, cascading with `servers`. `alert_events` gains `severity VARCHAR(8) NOT NULL DEFAULT ''`. `alert_events.rule_id` is `UUID NOT NULL` on Postgres, so an event without a rule is stored with `00000000-0000-0000-0000-000000000000` on both engines; `events.go` turns `""` into it on insert and back into `""` on read, and no caller sees it.

**Produces:**

```go
func (r *Repo) ReconcileProblems(ctx context.Context, serverID, rev string, probs []command.Problem, now time.Time) (events []alert.Event, applied bool, err error)
// alert.Event gains Severity. alert.Active gains ProblemID, Severity, Title. alert.Notice gains Severity.
```

- `ReconcileProblems`, in one transaction, every query through the transaction's ctx: one new query answers the settings JSON, the server's name and organization and whether `settings_server` is on, locking both the `server_features` row and the settings row (`FOR UPDATE` on Postgres, the feature row first). Unless the JSON's `rev` is `rev` and the feature is on, it answers `applied` false and changes nothing. Then, ignoring `info`: insert the new ones, update changed text, section or severity in place, and delete those no longer in `probs`. Each insert or delete that changed a row writes one event and is returned.
- Event: `rule_id` `''`, `target_kind` `server`, `metric` `settings.<section>`, `title` and `message` the problem's text, `kind` fired or resolved.
- A downgrade: `SaveCapabilities` deletes the server's problems in its own transaction when the report lacks `settings_server`, after it changed the feature rows. With the lock above, a late answer either finishes first and is cleaned up, or sees the feature off; a crash can't leave half of it.
- `ListActive` adds the org's problems through a join with `servers` on the organization (the existing query joins `alert_rules`, which problems don't have), newest first together with the alerts. `CountFiring` adds each server's problems of severity error. `FiringStates` stays rules only.
- `settingsWatch` reconciles through it and publishes an `alert` notice for each returned event, then `server_settings`; `downgraded` sends `server_settings` too, so browsers drop the entries.

- [ ] **Step 1: Failing tests** (`dbtest.Open`). `TestReconcileFiresOnce` (two repositories at the same time on one database → one row, one fired event, later one resolved event; a failing event insert leaves no row), `TestReconcileTextChangeNoEntry`, `TestReconcileResolves`, `TestReconcileOldRevDoesNothing` (`applied` false), `TestReconcileWithoutFeatureDoesNothing`, `TestRulelessEventRoundTrip` (insert, list, filter by server and kind; `rule_id` reads `""`), `TestReconcileInfoIgnored`, `TestProblemsGoWithServer`, `TestActiveAndCountIncludeProblems`, `TestProblemsOtherOrgHidden` (unfiltered active list, history and counts), `TestDowngradeRemovesProblemsWithoutEvent`, `TestDowngradeDuringReconcile` (Postgres, with a barrier after the feature check: nothing left over; skipped on SQLite, which has one connection). Bootstrap: `TestProblemSurvivesRestartWithoutNewEntry`. Contract: `get-active` and `get-events` with a problem, filtered by server and kind, unfiltered from another org, and its SSE stream.
- [ ] **Step 2:** `go test ./internal/infra/db/repository/... ./internal/infra/bootstrap/ ./internal/app/web/contract/` → FAIL.
- [ ] **Step 3:** Implement; `make sqlc && make openapi`.
- [ ] **Step 4:** Same command → PASS. `make test-pg` → PASS if Docker is available locally; otherwise CI's job is the check, and say so in the report.
- [ ] **Step 5:** Commit `feat: settings problems are Inbox entries`.

---

### Task 11: Monitoring off ends its alerts

**Files:** Modify `internal/domain/service/alerting/evaluator.go`, `evaluator_test.go`, `internal/domain/alert/window.go`, `internal/infra/bootstrap/events.go`, `alerts_test.go:41-60` (its `fakeObserver`), `alerting/fakes_test.go:109-137`, the alert repo (`states.go`, queries, shims).

**Produces:** `func (e *Evaluator) ObserveMonitoring(ctx context.Context, serverID string, metricsOn, diskScanOn bool)`, added to `alertObserver` and called for every `agent.settings` event before `settingsWatch.event`. `func (r *Repo) ClearServerStates(ctx context.Context, serverID string, appDiskOnly bool) error` (and in `alerting.Store`): deletes the server's firing states of every metric but `down`, or only `disk` on apps; the metric comes from `alert_rules`, since `alert_states` has none. `func (b *alert.Buffer) Drop(m Metric)`.

- The event sink keeps each server's last reported flags. While metrics are off, `storeMetrics` treats a sample as a heartbeat only: nothing is stored, set as latest or evaluated, so a restart can't load it back. With only the scan off it strips the apps' disk and image values first.
- Metrics off: `ClearServerStates`, the same keys leave the local firing map, and the buffers of the server and its apps are dropped (no event, no notification). The delete repeats with every off event, so once a minute, whether or not this process knew of a firing alert: a lagging replica may write one after the first clear. Without rows it costs one indexed read. A clear that failed is run again before an on event takes effect.
- Only the scan off: the same for `MetricDisk` on app targets, with `Drop(MetricDisk)` instead of dropping the buffers, so CPU and memory windows go on. The server's own disk alert stays.
- The state is in memory, unknown means on; a capabilities event without `settings_server` resets it. It is pruned like `heard`. A `loadFiring` that succeeds only after the off event skips what is off.

- [ ] **Step 1: Failing tests.** `TestMonitoringOffClearsSilently`, `TestMonitoringOffIgnoresLateSample` (bootstrap: not stored, latest unchanged, the server still counts as heard), `TestMonitoringOnAgainStartsFresh`, `TestDiskScanOffClearsAppDiskOnly` (a CPU rule's half-full window still fires on time), `TestMonitoringOffKeepsDownAlerts`, `TestMonitoringOffAfterRestart` (firing state loaded from the store), `TestMonitoringOffTwoEvaluators` (the one that never saw the alert fire clears the stored state), `TestMonitoringOffClearRetried` (a store error; the next event clears it, also when that event says on), `TestMonitoringOffClearsLateFiring` (a state written after the first clear goes with the next identical event), `TestClearServerStates` (both scopes, on the database).
- [ ] **Step 2:** `go test ./internal/domain/... ./internal/infra/bootstrap/ ./internal/infra/db/repository/alert/` → FAIL.
- [ ] **Step 3:** Implement; `make sqlc`.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `feat: turning monitoring off clears its alerts`.

---

### Task 12: Web: the settings pages

**Files:** Create `web/src/lib/server-settings.ts` (the settings types and calls move there from `app-commands.ts`), `web/src/hooks/use-server-settings.ts`, `web/src/components/server-settings/{ingress,backups,monitoring,ports}-settings.tsx`, `problem-list.tsx`, with tests. Modify `commands-settings.tsx`, `pages/server-settings.tsx`, `lib/settings-nav.ts`, `hooks/use-settings-sections.ts`, `lib/routes.ts` (`"agent"` in `ServerSettingsSection`), `routes.tsx:62-74` (each section is registered there), `context/servers-context.tsx:235`.

**Produces:**

```ts
export type Problem = { id: string; section: string; key?: string; severity: "error" | "warning" | "info"; message: string };
export type ServerSettingsAnswer = { settings: ServerSettings; problems: Problem[]; bases: Record<string, string>; ingress: IngressStatus | null; monitoring: MonitoringStatus | null; updated_at: string | null };
export function updateSettings(waitFor: WaitFor, serverId: string, change: SettingsChange, bases: Record<string, string>): Promise<SavedSettings>;
export function problemPath(serverId: string, section: string): string; // ingress -> domains, else agent
export function useServerSettings(serverId: string): { answer: ServerSettingsAnswer | null; error: string | null; reload(): Promise<void> };
```

- `updateSettings` sends whole sections; the API refuses partial ones and fails an agent too old to know them.
- The hook reads again on `server_settings` for its server, on stream reconnect and when the page becomes visible.
- Domains is always in the menu; its page follows the spec's "The UI". Agent holds Commands, Backups, Monitoring, App ports, each with its own Save; file and env problems on top, the rest above their section.
- A form keeps the base it was loaded with. While it has unsaved changes, a new answer shows "These settings changed on the server." with "Reload" instead of replacing the fields. A lost answer says "The server didn't confirm the change. These are the settings it last reported." and reads again.
- "Try again" under `ingress.running` or `ingress.reload` saves the stored ingress section unchanged.
- Confirmations use the spec's texts. Shortening is `next > 0 && (current === 0 || next < current)`; going to 0 never asks.
- No `settings_server`: the new sections say "Update the server's agent to change these settings here." Offline, or a section not reported: read-only.

- [ ] **Step 1: Failing tests.** Per form: loads, validates the bounds, sends its section and base, shows a refusal. Also: `asks before turning ingress off`, `asks before shortening retention, also from no limit`, `does not ask when lengthening or removing the limit`, `keeps unsaved changes when the settings change`, `shows the reported settings after a lost answer`, `try again resends the stored ingress`, `the Agent page opens at its address` (through the real router), `reads a stale page again when visible`, `offline is read-only`, `an older agent gets the update hint`, `Domains is in the menu without ingress`.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/components/server-settings src/lib src/hooks` → FAIL.
- [ ] **Step 3:** Implement with the existing `Section`, `FormField`, `ErrorText` and the repo's confirm dialog. Match the muted look of the neighbouring pages.
- [ ] **Step 4:** Same command → PASS; `pnpm --dir web exec tsc -b` and `pnpm --dir web run lint` → clean.
- [ ] **Step 5:** Commit `feat: server settings pages for ingress, backups, monitoring and ports`.

---

### Task 13: Web: Inbox, charts and the app editor

**Files:** Modify `lib/alerts.ts`, `lib/alert-text.ts`, `components/alerts/{inbox-rows,firing-banner,active-alerts,alert-toasts}.tsx`, `hooks/{use-alerts,use-alert-events,use-inbox-unread-state}.ts`, `pages/inbox.tsx`, `context/servers-context.tsx`, `components/app-editor.tsx`, `app-editor-panel.tsx`, the server's monitoring page, with tests.

**Consumes:** Task 10's `problem_id`, `severity`, `title`; Task 12's `problemPath`, `useServerSettings`.

- A problem's row shows its message, server and duration; error red, warning amber; it opens `problemPath(server_id, <metric after "settings.">)`. An active row's React key is server plus `problem_id` (`rule_id` is empty for every problem); history rows keep the event's `id`.
- Filters, unread marks and "Mark all as read" treat it like an alert. The Monitoring banner lists a server's errors, not its warnings.
- `server_settings` re-reads active alerts, the history, the sidebar's unread count and the server list (the `ingress` feature). Only the API process that recorded a change sends `alert`, so browsers on another one depend on this. The unread count also reads again on stream reconnect and when the page becomes visible.
- An app editor that opened with ingress on keeps its hostnames and sends them when the feature goes off meanwhile.
- With metrics not running (`monitoring.metrics` of the answer, not the stored switch, which may be a hand edit that isn't applied), a server's charts keep their history under "Monitoring is off for this server." with a link to the Agent page.

- [ ] **Step 1: Failing tests.** `lists two problems of one server`, `opens the settings page`, `warning is amber and not in the banner`, `resolved problem reads as resolved`, `counts as unread`, `server_settings alone updates the Inbox, the sidebar count and the servers`, `editor keeps hostnames when ingress goes off`, `charts say monitoring is off` (and not for an unapplied hand edit, in both directions).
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
