# Local Control Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** One program, `winterflow`, runs the agent and the web UI on every server, so a cloud-connected server can be managed from its own UI with a recovery key when the cloud is away.

**Architecture:** The agent wiring that exists twice becomes one runtime fed by two command sources: the hub's gRPC stream and an in-process bus with the standalone API on it. The agent's files stay the truth; both databases are indexes that follow a revision in every status report. Conflicting edits are caught by a digest (`base`) the agent checks, and what the cloud owns is refused by the agent itself for commands from the local side.

**Tech Stack:** Go 1.27, chi route tables, sqlc (SQLite + Postgres), React 19 + Vite + Vitest, bash installers.

**Spec:** `docs/superpowers/specs/2026-12-31-local-control-design.md`. Read it first; this plan does not repeat its reasoning. CLAUDE.md's "Security, stability, and resource invariants" bind too.

**Scope:** pull requests 1 to 5 of the spec's order of work, as stacked branches `local-control-1` ... `local-control-5`. Connecting a standalone already in use (6) gets its own plan; until then `connect` refuses there.

## Global Constraints

- Quoted texts in the spec and here are exact. Every other message is a whole plain sentence.
- `WEB_PORT`: unset = 7443 connected, 8080 otherwise; `0` = no UI, API or local database; a bad value = default plus a settings problem. New names win over `API_PORT`/`API_LISTEN_ADDR`; both set and different = one warning.
- Key: `WFR-` + 24 Crockford base32 characters (120 random bits) in groups of four; input ignores case, spaces and dashes; at most 20 usable per server; only its SHA-256 is stored. Neither key nor hash is ever logged.
- Connected mode never offers registration, password, OAuth, Bearer or Basic, whatever state the certificate or database is in.
- On a connected server nothing about the local UI may stop or exit the process (`log.Fatal` is forbidden on that path).
- The local side never sends `vars.sync`, `vars.reload` or `tunnel.set`, and the agent refuses them from it.
- Features: `app_base`, `recovery_keys`. Old peers keep working: unknown JSON fields are ignored by both sides today; keep it so.
- Migrations: one, Task 5's `server_index_revs`, with the next free number in both engines.
- `.env.example` with every env change, `make openapi` after route or response changes, all `scripts/*_test.sh` after a script change, 403 tests for server-addressed routes.
- Locally run only the touched packages' unit tests, the web typecheck and touched web tests. No `-race`, no full suites: CI runs them.
- Commit after each task, staging by path; Nothing private in commits: no names, hosts, sessions.

## Review Focus

1. **The data disk is not mounted after a reboot.** Expected: no app disappears in the cloud, and the agent says why. Test: Task 4 `TestListAppsUnmarkedEmptyFolder`, Task 5 `TestFailedListHidesNothing`.
2. **A browser tab left open overnight saves over a change made elsewhere.** Expected: refused, the user's text stays. Tests: Task 6 `TestSaveStaleBase`, Task 8 `keeps the text when the app changed meanwhile`.
3. **Certificate damaged, or `console.sqlite` corrupt, on a connected server.** Expected: nobody can claim it; agent keeps running. Tests: Task 14 `TestConnectedNeverClaimable`, `TestConsoleFailureKeepsAgent`.
4. **The last recovery key is used on two devices, then another is made.** Expected: both sessions stay, the old key stops. Test: Task 11 `TestLastKeyStaysUsableUntilAnotherExists`.
5. **The cloud stream hangs while somebody works locally.** Expected: local pages keep updating. Test: Task 16 `TestSlowReceiverDoesNotDelayOther`.

---

## File Structure

| Path | Responsibility |
|---|---|
| `pkg/config/config.go` | web port and address with old names, connected mode |
| `internal/app/agent/runtime/` (new) | the one agent wiring: `New`, `Run` |
| `internal/infra/orchestrator/docker_compose/appbase.go` (new) | digest, last-save record, save guard |
| `.../appsfolder.go` (new), `indexrev.go` (new) | apps folder mark; list revision |
| `.../localorigin.go` (new) | refusals for commands from the local UI |
| `internal/infra/bootstrap/listsync.go` (new) | follow the revision, read lists again |
| `internal/app/cli/` (new) | command line shared by `cmd/standalone` and `cmd/agent` |
| `internal/infra/recoverykeys/` (new) | key format, file, lock |
| `internal/infra/bootstrap/console.go` (new) | the local API of a connected server |
| `internal/app/agent/origin.go`, `fanout.go` (new) | local command guard; events to two receivers |
| `internal/app/web/console.go` (new) | routes and sign-in of the connected mode |
| `web/src/lib/instance.ts` (new) | what this UI may do, read at run time |
| `web/src/lib/recovery-keys.ts`, `components/server-settings/recovery-keys.tsx` (new) | keys in the UI |

---

# PR 1: one runtime, renamed variables

### Task 1: `WEB_PORT` and `WEB_LISTEN_ADDR`

**Files:** Modify `pkg/config/config.go`, `internal/app/web/bootstrap.go`, `internal/infra/ingress/caddy/manager.go` (`portClash`), `.env.example`, `deploy/ship/winterflow.env.example`, `deploy/ship/winterflow-api.env.example`, `winterflow-api.Dockerfile`, `docs/recipes/cloudflare-tunnel.md`. Test: `pkg/config/config_test.go`, `caddy/manager_test.go`.

**Interfaces — Produces:**
```go
type WebPort struct {
    Port    int    // 0: the UI is off
    Problem string // why a set value is not used, "" when fine
}
func (c *ServerConfig) GetWebPort() WebPort
func (c *ServerConfig) GetWebListenAddr() string // host:port
func (c *ServerConfig) WebEnvWarnings() []string // old and new names set and different
```
`GetApiPort` and `GetApiListenAddr` go.

- [ ] **Step 1: Write failing table tests** `TestGetWebPort`: unset → 8080; `WEB_PORT=9000` → 9000; `API_PORT=9000` alone → 9000; both → `WEB_PORT`, one warning naming both variables and no value; `0` → 0 without a problem; `abc`, `-1`, `70000` → 8080 with a problem; an empty `WEB_PORT` counts as unset. `TestGetWebListenAddr`: default `:8080`, `WEB_LISTEN_ADDR=127.0.0.1`, old name alone.
- [ ] **Step 2: Run** `go test ./pkg/config/` — FAIL (undefined).
- [ ] **Step 3: Implement.** Today an unset `API_PORT` gives a random port (`:`); the 8080 default replaces that. `portClash` uses `GetWebPort().Port` and names `WEB_PORT`. `cmd/standalone` and `cmd/api` log `WebEnvWarnings` and a `Problem`. With `0`, `cmd/api` refuses to start; standalone's behaviour with `0` comes in Task 2.
- [ ] **Step 4: Run** the two packages — PASS. Update the env examples and docs. Commit `feat: call the web port WEB_PORT`.

### Task 2: one agent runtime

**Files:** Create `internal/app/agent/runtime/runtime.go`, `runtime_test.go`. Modify `cmd/agent/main.go`, `cmd/standalone/main.go`, `internal/infra/bootstrap/standalone.go`.

**Interfaces — Produces:**
```go
type Runtime struct {
    Dispatcher   *appagent.Dispatcher
    Orchestrator *dockercompose.Repository
    Board        *agentsettings.Board
    // the rest unexported
}
// New wires everything and returns once commands may be served (the exec
// sweep is done). Goroutines that only queue or wait may already run.
func New(ctx context.Context, cfg *config.ServerConfig, sink appagent.EventSink, log *logger.Logger) *Runtime
// Run starts what talks upstream (settings service, tunnel, status reporter,
// source poller) and returns. Call it once the command path is up.
func (r *Runtime) Run(ctx context.Context)
func (r *Runtime) Capabilities() map[string]string // with public_key, go_version
func (r *Runtime) Features() map[string]bool
// pkg/crypto: the encryption point from the private key itself
func PublicKeyPointFromKeyPath(keyPath string) (string, error)
```

- [ ] **Step 1: Write failing tests** with a temp `AGENT_DATA_DIR`, `INGRESS_ENABLED` unset and no Docker: `TestNewServesSettings` (dispatch `settings.get` through `Dispatcher` succeeds right after `New`), `TestRunSendsSettingsEvent` (the sink sees `agent.settings` only after `Run`), `TestCapabilitiesPublicKey` (equals `PublicKeyPointFromCertPath` of the test identity, also once `agent.crt` is gone; a value encrypted with it opens with `agent.key`).
- [ ] **Step 2: Run** `go test ./internal/app/agent/runtime/` — FAIL.
- [ ] **Step 3: Implement** by moving the code from `cmd/agent/main.go`, with its comments. Order: orchestrator, settings `Init`, board, ingress `Start`, exec events and `EnableExec`, reload worker, dispatcher, backups, status snapshot, processes, monitor `Start`, settings service, tunnel. `SetTunnel` and `SetSettings` precede any command.
- [ ] **Step 4: Use it in both callers.** The agent's sink is `SendEvent`; standalone's is the bus sink, and `publishEmbeddedCapabilities` takes the runtime's maps. `cmd/standalone` with port 0 logs a warning that the apps cannot be managed, skips database, API and bridge, and runs the runtime with a sink that drops events.
- [ ] **Step 5: Run** `go build ./... && go vet ./cmd/... ./internal/app/... ./internal/infra/bootstrap/` and the tests of `internal/app/agent/...` and `internal/infra/bootstrap` — PASS. Commit `refactor: one agent runtime for both programs`.

### Task 3: installers write the new names

**Files:** Modify `scripts/install.sh`, `scripts/install-control-plane.sh` and their tests, `scripts/shared_helpers_test.sh`, `CLAUDE.md`, `docs/install-control-plane.md`.

- [ ] **Step 1: Write failing script tests:** a fresh install writes `WEB_PORT=8080` and no `API_PORT`; a rerun over a file with `API_PORT=9000` and `API_LISTEN_ADDR=127.0.0.1` renames both lines, keeping the values and every other line; a `--version` install writes both names with the same values; a rerun without `--version` drops the old ones; a file with only old names shows port 9000 in the final address; `--port` over an existing file still does what it does today.
- [ ] **Step 2: Run** both tests — FAIL.
- [ ] **Step 3: Implement** as a shared block `web-port-names` copied into both scripts, modelled on `legacy-jwt-secret` (temp file, mode and owner kept). The control plane's state file reads `WEB_PORT`, else `API_PORT`. `install.sh` gains `--listen ADDR` (an IP), written as `WEB_LISTEN_ADDR`.
- [ ] **Step 4: Run** every `scripts/*_test.sh` — PASS. Commit `feat: installers use WEB_PORT`.

**PR 1:** push, draft PR, CI green.

---

# PR 2: safe edits and complete lists

### Task 4: complete lists and their revision (agent)

**Files:** Create `docker_compose/appsfolder.go`, `indexrev.go` and tests. Modify `repository.go`, `operations.go` (`ListApps`, `save`), `tunnel.go` (`appCommitted`), `lifecycle.go`, `storages.go`, `status.go`, `internal/domain/command/app.go`, `dispatcher.go`, `runtime.go`.

**Interfaces — Produces:**
```go
// command
type IndexRev struct { Epoch int64 `json:"epoch"`; Seq int64 `json:"seq"` }
func (a IndexRev) Before(b IndexRev) bool // by epoch, then seq
// GetAppsStatusResponse: IndexRev *IndexRev `json:"index_rev,omitempty"`
// ListAppsResponse, ListDomainsResponse, ListStoragesResponse: IndexRev *IndexRev `json:"index_rev,omitempty"`
// ListAppsRequest: Partial bool `json:"partial,omitempty"` // the caller understands Unreadable
// ListAppsResponse: Unreadable []string `json:"unreadable,omitempty"` // app ids
// dockercompose
func (r *Repository) IndexChanged()                     // bump, then nudge
func (r *Repository) IndexRev() command.IndexRev
func (r *Repository) IndexChanges() <-chan struct{}     // capacity 1
func (r *Repository) ListApps(ctx) (apps []model.App, unreadable []string, err error)
```

- [ ] **Step 1: Write failing tests.** `TestAppsFolderMarkFirstStart`: both marks are made, `{HUB_CERT_DIR}/apps-folder.mark` and `apps-data/.mark`, one random id. `TestUpgradeMarksExistingApps`: a folder with apps and no marks gets both. `TestListAppsMissingFolder` and `TestListAppsUnmarkedEmptyFolder` (first mark there; folder gone, or empty without its mark): `NewRepository` does not make the folder again, `ListApps` and a save answer `ErrAppsFolderMissing`. `TestUnmarkedFolderWithAppsIsMarkedAgain`. `TestListAppsNamesUnreadable`: bad JSON in one config → with `partial` its id in `unreadable` and the other app listed; without it (an older API, which would hide the app) an error naming it. `TestEpochGrows`: the epoch is the start's Unix milliseconds or the one kept in `{AGENT_DATA_DIR}/index-epoch` plus 1, whichever is higher, and is kept before use, so a clock that runs back at boot never lowers it. `TestIndexRevBumps`: save, draft save, rename, delete, rollback, source update, storage save and delete bump `Seq`; start and stop do not. `TestListCarriesRevReadBefore`: the answer's rev is the one before the read began.
- [ ] **Step 2: Run** `go test ./internal/infra/orchestrator/docker_compose/ -run 'AppsFolder|ListApps|IndexRev|Unmarked|Upgrade'` — FAIL.
- [ ] **Step 3: Implement.** `RunStatusReporter` takes one nudge channel: merge `backups.Changed()` and `IndexChanges()` in the runtime. Domain create and delete bump from the dispatcher. Folder entries whose name starts with `.` are not apps.
- [ ] **Step 4: Run** the package and `internal/app/agent/...` — PASS. Commit `feat: agent lists are complete or an error, and carry a revision`.

### Task 5: the API follows the revision

**Files:** Create `internal/infra/bootstrap/listsync.go`, `listsync_test.go`, `internal/infra/db/repository/serverindex/`, migration and queries (`make sqlc`). Modify `events.go`, `core.go`, `indexsync.go` (domain and storage syncs stay for agents without `index_rev`), `internal/domain/port/app.go`, `repository/app/repo.go`, `repository/appdomain`, `usecase/app/usecase.go`, `domains.go`, `storages.go`.

**Interfaces — Consumes:** Task 4's fields; every `apps.list` sends `partial: true`. **Produces:** table `server_index_revs(server_id PK, cascading; epoch, seq)`, the revision the stored lists came from, and
```go
// port.ServerIndexRepository, internal/infra/db/repository/serverindex
Rev(ctx context.Context, serverID string) (*command.IndexRev, error) // nil: unknown
// Apply replaces the app, app-domain, domain and storage lists and the
// revision in one transaction that first locks the server's row.
Apply(ctx context.Context, serverID string, l Lists) (applied bool, err error)
type Lists struct { Rev command.IndexRev; Apps []model.App; Keep []string; Domains []model.RegisteredDomain; Storages []model.StorageSummary }
Forget(ctx context.Context, serverID string) error // used inside a mutation callback's transaction
SyncApps(ctx context.Context, serverID string, apps []model.App, keep []string) error          // keep: never hidden
ReplaceForServer(ctx context.Context, serverID string, apps []model.App, keep []string) error  // app domains
func (s *listSync) report(serverID string, rev *command.IndexRev) // from apps.status
```
The order is kept in the database, so it holds over several API processes: under the row lock `Apply` refuses, before any effect, every list whose revision is before the stored one. `Forget` therefore keeps the revision and only marks it as to be read again (column `dirty`), which the next report or the writer's own process does. The three answers of one read must carry one revision; otherwise they are read again. The index writes of save, rename and delete callbacks, and a create or delete of a domain or storage, call `Forget` in their own transaction: a late one may be older than the lists, and they are then read afresh. Late writes are harmless until then: a save's or rename's is undone by that read, and a delete is final, since a deleted app's id never comes back (Task 6 refuses a late save of it). With an agent that has `index_rev`, a page's own refresh of any of the three lists starts the same read instead of writing its answer to the index.

- [ ] **Step 1: Write failing tests.** `TestKeptAppIsNotHidden` and `TestKeptAppKeepsDomains` (repository). `TestFailedListHidesNothing`. `TestReportWithNewRevReadsLists`: one `apps.list`, `domain.list` and `storage.list`; the stored rev again reads nothing. `TestOneReadAtATime`: three newer reports during a read cause one more. `TestOlderListIsDropped`: seq 7 then 5 of one epoch keep 7's. `TestTwoProcessesOneDatabase`: two syncs; the slower one's older list, of the same and of the earlier epoch, is refused and leaves a newer app's alert states and history alone. `TestLateSaveCallbackHeals`: a save's callback after a newer list, then a report → the lists are read again and right. `TestFailedReadTriesAgain` with a pause of 30 s doubling to 10 min, as `runsSync`. `TestRefreshGoesThroughSync` for each of the three lists.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement** after `runsSync`: in-memory state per server (latest report, read under way, pause) under a mutex, goroutine bounded by the process context, pruned after a day by an hourly job. On success the organization gets the existing app list notice; if none exists, a new SSE type `app_list` (`model.AppListPayload{server_id}`) with an `api.EventPayload` entry, and `apps-context.tsx` reads the list again on it.
- [ ] **Step 4: Run** the touched packages, `make openapi`, the web test of the notice — PASS. Commit `feat: app, domain and storage lists follow the agent`.

### Task 6: `base` on the agent

**Files:** Create `docker_compose/appbase.go`, `appbase_test.go`. Modify `operations.go`, `lifecycle.go` (`GetApp`), `store.go` (gitignore lines), `source.go`, `command/app.go`, `capabilities.go`, `internal/app/agent/dispatcher.go` (`app.save` calls `SaveAppChecked`, `app.rename` passes its base).

**Interfaces — Produces:**
```go
// command.GetAppResponse: Base string `json:"base,omitempty"`
// command.SaveAppRequest:
Base      string `json:"base,omitempty"`
SaveID    string `json:"save_id,omitempty"`   // ^[A-Za-z0-9-]{8,64}$
After     []string `json:"after,omitempty"` // the editor's earlier saves since it read the app, whatever became of them; at most 50
Unchecked bool   `json:"unchecked,omitempty"` // the control plane's own saves
Create    bool   `json:"create,omitempty"`    // the app must not exist yet, unless After names its last save
// RenameAppRequest: Base string `json:"base,omitempty"`; RenameAppResponse: Base, the digest after it
const FeatureAppBase = "app_base"
const StaleAppText = "This app was changed meanwhile. Reload and try again."
// dockercompose
func (r *Repository) SaveAppChecked(ctx context.Context, in command.SaveAppRequest) (string, []string, error)
func (r *Repository) RenameAppChecked(ctx context.Context, appID, newName, base string) (string, error)
func (r *Repository) requireBase(appID string) error // writes the lasting mark; Task 17 calls it
var ErrStaleApp = errors.New(command.StaleAppText)
```
Digest: hex SHA-256 over JSON with sorted keys of: the config without `backups` and with only the pinned `ports`; files and plain variables by name; stored ciphertexts of secret variables, files and the source token. Record: `.winterflow/last-save.json` `{save_id, digest, after}`, gitignored, 0600, written after the commit. A save whose own id is in the record's `after` is an older one arriving late and is refused. Lasting mark: `.winterflow/base-required`, gitignored, written (and synced) before the first change made from the local UI is committed, never removed: from then on a save without a `base` is refused.

- [ ] **Step 1: Write failing tests.** `TestSaveStaleBase` (refused, nothing written or committed, no git fetch made). `TestBaseIgnoresBackupsPortsAndSource` (backup update, port allocation, source poll leave it alone; a pin, a rename, a secret change it). `TestRetryAfterFailedDeploy` (old base + `after` naming the last `save_id` accepted, also with refused, busy or lost saves in between). `TestDelayedOlderSaveRefused` (save 1 delayed, save 2 applied, save 1 refused). `TestOtherEditorRefusedAfterFailedDeploy`. `TestSaveWithoutBase`: accepted (older control plane) unless the mark is there, then the error says to update the control plane; still refused after a checked save went through and after a restart; `unchecked` is accepted. `TestRenameStaleBase`. `TestLateEditOfDeletedApp` (no folder, commit or deploy). `TestCreateRetryAfterDelete` (create, answer lost, delete, restart, retry: refused, nothing made). `TestCreateTwice` (the same id again: refused; with `after` of the first: one app, corrected; the first never arrived: created). `TestDispatcherChecksSaves` in `internal/app/agent`: stale, retried and unchecked saves as real `app.save` envelopes. `TestGetAppReadsOneState` (a save blocked on the file lock is either fully in the answer or not at all). `TestGitSaveOffline`: fetch fails, same repository and branch → saved at the locked commit with a warning; changed branch → error.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** The check runs right after `lockForMutation` and `beginOp`, before `save`. `GetApp` reads under `lockApp`. A save with `base`, or with `after` but without `create`, of an app that does not exist is refused ("This app no longer exists.") before any folder is made; one with `create`, or a baseless one of an older control plane, makes it. `create` on an app that exists is refused ("This app was already created. Open it to change it.") unless `after` names its last save and the app is unchanged. A delete writes the app's id to `{AGENT_DATA_DIR}/deleted-apps.json` (0600, atomic, the newest 1000) before it removes the folder, and every save of such an id is refused with "This app no longer exists.", `create` included, checked under the operation lock; a delete that fails before removing anything takes the id out again. A rollback, rename or backup update leaves the record in place: its digest then no longer matches, which is enough.
- [ ] **Step 4: Run** the package — PASS. Commit `feat: the agent refuses a save based on an old read`.

### Task 7: the API and MCP send and require it

**Files:** Modify `usecase/app/usecase.go`, `handler/app/save_app.go`, `usecase/templates` (`Unchecked`), `usecase/cloudflare/claims.go`, `port/cloudflare.go`, `mcp/tools/apps.go`, `docs/mcp-setup.md`, `contract/apps_test.go`, `contract/cloudflare_test.go`, `contract/fakeagent_test.go`.

**Interfaces — Produces:** `appuc.SaveCheck{Base, SaveID string; After []string; Unchecked bool}`, a parameter of `CheckSave`; save-app's body fields `base`, `save_id`, `after`, `new_app_id`; rename-app's `base` (required like a save's); MCP `save_app` input `base`, `get_app` output `base`; `var ErrReloadPage = model.Conflict("Reload the page and try again.")` in the package's existing 409 form.

- [ ] **Step 1: Write failing tests.** Existing app, agent with `app_base`: no `base` and no `after` → 409, nothing dispatched; with one → passed on. Without the feature, or a new app → as today. `unchecked` in a request body is ignored, not passed. `new_app_id` (a UUID the form makes; only without `app_id`; 400 for another shape, 409 when the id belongs to another server) is the new app's id and sends `create`; without it the API makes the id as today, and sends `create` too. Template update and upgrade send `Unchecked`. MCP without `base` on an existing app answers that `get_app` gives it; after a failed save it says to call `get_app` again. Claims: `TestRefusedSaveKeepsEarlierGrace` (a save the agent refuses does not end the grace of addresses it left out); success ends it; a lost answer ends nothing.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** `ClaimTunnel` no longer ends grace; the save's `OnResult` calls `EndGraceTunnel(serverID, appID, hosts)` on success. `endCreateGrace` stays. An app is existing when `AppServer` knows it on this server.
- [ ] **Step 4: Run** the touched packages and `make openapi` — PASS. Commit `feat: saves say what they were based on`.

### Task 8: the editor

**Files:** Modify `web/src/context/apps-context-base.ts`, `apps-context.tsx`, `components/app-editor-panel.tsx`, `lib/app-details-save.ts`, `lib/app-editor-io.ts`, `hooks/use-create-app.ts`, with their tests.

- [ ] **Step 1: Write failing tests.** The editor sends `base` from the read it shows and a new `save_id` per save; every save carries `after`, the ids of all this editor's saves since it read the app (the newest 50), whether they were refused, lost or deployed; `keeps the text when the app changed meanwhile`: a refusal with `StaleAppText` leaves the form as it is, drops the kept read and shows a notice with a "Reload" button, which loads the app afresh; `saveAppDetails` starts from the base its form was filled from: it reads the app, stops as stale when that read's base differs, renames with it, and saves with the base the rename answered; two stale forms changing the same field, and a rename made elsewhere in between, are refused; the create form keeps one `new_app_id` for its life and sends `after` on a retry, and a committed create whose answer was lost, with the list unreachable too, then corrected and sent again, gives exactly one app; after a failed create that left an app the page opens it as today.
- [ ] **Step 2: Run** `pnpm --dir web exec vitest run` on those files — FAIL. **Step 3: Implement**, using the panel's existing `stale` notice. **Step 4:** tests and `pnpm --dir web exec tsc -b` — PASS. Commit `feat: the editor notices changes made elsewhere`.

**PR 2:** push, draft PR on PR 1's branch, CI green.

---

# PR 3: one program

### Task 9: shared command line

**Files:** Create `internal/app/cli/cli.go`, `serve.go`, `mode.go` and tests. Modify `cmd/standalone/main.go`, `cmd/agent/main.go` (each one line), `pkg/config/config.go`, `docker_compose/updater.go`.

**Interfaces — Produces:**
```go
type Program struct { Name string; Connected bool } // what the binary was built as
var Winterflow = Program{Name: "winterflow"}
var Agent = Program{Name: "winterflow-agent", Connected: true}
func Main(p Program, args []string, stdout, stderr io.Writer) int
// connected: p.Connected, CLOUD_CONNECTED=true|1, or {AGENT_DATA_DIR}/hub.json exists
func connected(p Program, cfg *config.ServerConfig) bool
// config: NewServerConfig("connected"): IsStandalone() and IsConnected() are true
func (c *ServerConfig) IsConnected() bool
```
The release name is fixed at build time, not read from `argv[0]`: ship renames files.

- [ ] **Step 1: Write failing tests.** `TestDispatch`: `serve`, `version`, `help`, `backup`, `connect` and `enroll` (same function) exist in both programs; no arguments → `Agent` serves, `Winterflow` prints usage and exits 2; unknown command exits 2. `TestConnected`: table over the three signs; a missing or broken certificate does not change the answer; only `agent.key`/`agent.crt` present is not connected. `TestEnvFile`: `Agent` loads only `./.env`, as today; `Winterflow` keeps its fallback. `TestConnectRefusesStandaloneInUse`: not connected and `apps-data` has an app or the database has a user → exit 1, "Connecting a server that is already in use is not available yet."
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement** by moving both mains. Connected `serve` is today's agent for now, without a local UI. `updater.go` asks for the `agent` asset when built as `Agent`, else `winterflow`. `GetRedisTLS`, `GetDbURL`, registration and server claiming must never treat connected as a claimable standalone: `IsRegistrationEnabled` is false for it.
- [ ] **Step 4: Run** the tests, build both, run `release_test.sh` — PASS. `.goreleaser.yaml` and the Makefile keep their two entries; change their comments. Commit `feat: one command line for winterflow and the agent`.

### Task 10: re-enrolling keeps the key

**Files:** Modify `internal/app/agent/enroll/enroll.go`, `enroll_test.go`, `grpc/agent` (`HubStore`), `internal/app/cli/mode.go`, `scripts/install-agent.sh`, `install_agent_test.sh`, `deploy/ship/winterflow-agent.env.example`, `docs/`.

- [ ] **Step 1: Write failing tests.** Go: an existing `agent.key` is used for the CSR and not rewritten; a broken one is an error, never replaced; no key while the data folder has an app, registry or storage → refused, naming what would be unreadable; `--new-key` with a terminal asks, without one needs `--yes`, and keeps the old key as `agent.key.old-<timestamp>`; no key and no data → a new key. `TestEnrollWithoutDataDir`: without `--data-dir` the folder is `AGENT_DATA_DIR` of the process or of the env file in use, else the program's default, so `hub.json` is always written, before the certificate; then, without `CLOUD_CONNECTED` and with the certificate deleted, a start is still connected. A folder that cannot be written fails the enrollment before anything else changes. Script: `--reenroll` sets aside `agent.crt`, `ca.crt`, `hub.json` but not `agent.key`; `--reenroll --new-key` passes it on; `agent.env` gets `CLOUD_CONNECTED=true` on install and rerun, written by the script. `--version` of a release whose `enroll --help` does not list `--new-key` refuses to enroll while an `agent.key` or stored data is there, since that release replaces the key; the test uses a stub of an old binary and checks that the key file is unchanged.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** `enroll`'s env file keeps its four lines exactly: installers already out there refuse any other line.
- [ ] **Step 4: Run** the package and all script tests — PASS. Commit `fix: re-enrolling keeps the key that opens stored secrets`.

**PR 3:** push, draft PR, CI green.

---

# PR 4: recovery keys and the local UI

### Task 11: the key file

**Files:** Create `internal/infra/recoverykeys/key.go`, `store.go`, tests.

**Interfaces — Produces:**
```go
type Key struct { ID, Label, Hash, MadeBy string; Gen string /* random, made by Create; what sessions carry */; CreatedAt time.Time; UsedAt *time.Time }
func Generate() (string, error)              // as shown to the user
func Hash(typed string) (string, bool)       // false: not a key's shape
func New(dataDir string) *Store              // recovery-keys.json, recovery-keys.lock
func (s *Store) List() ([]Key, error)
func (s *Store) Create(k Key) error          // ErrTooMany, ErrExists
func (s *Store) Delete(id string) error
func (s *Store) Clear() error
// Use checks hash under the lock, marks the key used, then calls session.
func (s *Store) Use(hash string, session func(k Key) error) (left int, err error) // ErrNoKey
func (s *Store) Exists(gen string) (bool, error) // read per request; cached by the file's mtime, size and inode
func (s *Store) Forget(live map[string]bool) error // drops used keys without a live session
```

- [ ] **Step 1: Write failing tests.** `TestHashNormalises` (case, spaces, dashes, Crockford `o`→`0`, `i`/`l`→`1`). `TestKeyOpensOnce`. `TestTwoSignInsOneKey` (not the last: one wins). `TestLastKeyStaysUsableUntilAnotherExists`. `TestUsedKeysDoNotCount` (20 usable). `TestDeleteRacesUse` (after `Delete` returns, `Exists` is false for every later request). `TestRecreatedIDIsAnotherKey` (delete, create with the same id: `Exists` of the old `Gen` stays false; a `Gen` in the input is ignored). `TestFailedSessionKeepsOrWastesKey` (`session` error: no session, the error returned). `TestOtherProcessSeesChange` (two stores on one folder). `TestFileModeAndOwner` (0600; a root writer keeps the folder's owner). A broken file is an error everywhere, never "no keys".
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement** with `flock` on the sibling file, never replaced, and `fsutil.WriteFileAtomic`. Compare hashes in constant time. **Step 4:** PASS. Commit `feat: recovery key store`.

### Task 12: commands, routes, command line

**Files:** Create `internal/domain/command/recovery.go`, `internal/app/agent/recovery.go`, `internal/domain/usecase/app/recovery.go`, `internal/app/web/handler/server/recovery.go`, `internal/app/cli/recovery.go`, tests. Modify `dispatcher.go`, `capabilities.go`, `runtime.go`, `handler/server/routes.go`, `contract/server_test.go`.

**Interfaces — Produces:** types `recovery.list|create|delete`; `RecoveryKey{id,label,made_by,created_at,used_at}`; `RecoveryListResponse{keys, console ConsoleInfo}`; `ConsoleInfo{enabled bool, urls []string, fingerprint string}`; `RecoveryCreateRequest{id,label,hash,made_by}`. Routes, all 202: `GET /api/v1/server/get-recovery-keys`, `POST .../create-recovery-key` (`server_id,id,label,hash`), `POST .../delete-recovery-key` (`server_id,id`). Runtime: `SetConsole(func() command.ConsoleInfo)`.

- [ ] **Step 1: Write failing tests.** 403 for another organization's server; `ErrAgentTooOld` without `recovery_keys`; `made_by` is the caller's email whatever the body says; a hash that is not 64 lower-case hex is a 400; no answer holds a hash; neither key nor hash in any log line of a create (capture the logger); the command results table stores no hash. CLI: `recovery-key` prints key, label, address and, when the UI is off, says so; `list`; `delete <id>`; works with no agent running; not root and no write access → a message naming `sudo`; on a server that is not connected it refuses.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement**, `make openapi`. The CLI finds the data folder from the env files `/etc/winterflow/winterflow.env` and `/etc/winterflow/agent.env`, or `--env-file`. **Step 4:** PASS. Commit `feat: make recovery keys in the cloud and on the server`.

### Task 13: TLS for the local UI

**Files:** Create `pkg/cert/consolecert.go`, test. Modify `pkg/config/config.go`, `.env.example`.

**Interfaces — Produces:** `cert.EnsureConsole(dir string) (tls.Certificate, string, error)` (files `console.key` 0600 and `console.crt`, P-256, 10 years, the string is the SHA-256 fingerprint; made again only when missing, expired or unreadable); `cfg.WebTLS() bool` (`WEB_TLS=off` → false; default true connected, false otherwise); `GetWebPort` default 7443 when connected.

- [ ] **Step 1: Failing tests:** kept over restarts; never equals or touches `agent.key`; expired is remade; names `localhost`, the hostname and the machine's addresses; the three config rules. **Step 2:** FAIL. **Step 3:** implement. **Step 4:** PASS. Commit `feat: a certificate for the local UI`.

### Task 14: the local API of a connected server

**Files:** Create `internal/infra/bootstrap/console.go`, `internal/app/web/console.go`, `internal/app/cli/console.go`, tests. Modify `core.go` (option), `internal/app/web/routes.go`, `internal/app/cli/serve.go`.

**Interfaces — Consumes:** `runtime.Runtime`, `cert.EnsureConsole`, `recoverykeys.Store`. **Produces:**
```go
// internal/app/agent/identity.go: AGENT_ID, else the certificate's name,
// else "". Never generates one and never reads agent-id.
func ConnectedServerID(cfg *config.ServerConfig) string
func WithoutCloudOwned() CoreOption // no vars driver, alert evaluator, rollouts, catalog, Cloudflare
type ConsoleInput struct { Cfg *config.ServerConfig; ServerID string; Keys *recoverykeys.Store; Vars func() (sharedvars.Snapshot, error); CloudState func() CloudState; Log *logger.Logger }
func BootstrapConsole(ctx context.Context, b bus.Bus, in ConsoleInput) (*Deps, error)
func NewConsoleServer(ctx context.Context, d *bootstrap.Deps) *http.Server
```
`sharedvars.Snapshot` is this task's read-only view of the agent's snapshot: name, scope (`org`/`server`), plain value or `secret`.

- [ ] **Step 1: Write failing tests.** `TestConnectedNeverClaimable`: with a good, missing and broken certificate and an empty database, `register`, `login`, every `/auth/oauth/*` and OAuth server route answer 404, and no request makes a user. `TestConsoleFailureKeepsAgent`: port taken, unwritable database folder, failed migration, no server id → `console.running` on the board, runtime running, no exit. `TestCorruptIndexIsSetAsideOnce`: `console.sqlite` garbage → renamed `console.sqlite.broken`, a new one works; a second failure in the same start reports. `TestConsoleOwnDatabase`: `DATABASE_URL` is not opened. `TestNoServerID`: neither id, an old `agent-id` file present → `console.running`, no id made. `TestSecretsWithoutCertificate`: `agent.crt` gone, `AGENT_ID` set → the public key route answers `agent.key`'s point, and a secret saved with it opens on the agent. `TestNoCrossOrigin`: `CORS_ALLOW_ORIGINS` names a foreign origin and, in a second run, `*` → its preflight and its request with a cookie get no `Access-Control-*` header. `TestPortZeroOpensNothing`: no listener, no `console.sqlite`. `TestVariablesSurviveEmptyDatabase`: agent snapshot at revision 7, empty database, capabilities and status events sent → no `vars.sync` dispatched and the snapshot file is unchanged.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** The database is `{AGENT_DATA_DIR}/console.sqlite`. At start, one organization and one user ("Recovery key", no email or password) are made if missing; a database that holds another server id is removed and made again first. The server is registered and claimed under `ServerID`. The CORS middleware is not mounted on the console. `web/util/public_key.go` uses `PublicKeyPointFromKeyPath` there; where registration wants a certificate and `agent.crt` cannot be read, it gets `console.crt`, for the record only. Nothing in `WireCore`'s path may call `log.Fatal` here: return errors instead. `CheckSave` gets a `TunnelClaims` that accepts everything, since the agent checks. Only routes from an allowlist of tags and paths are registered, so a new route is off by default; the others answer 404 with "This is managed in Winterflow cloud.". Shared-variable reads answer from `Vars`; writes are not registered.
- [ ] **Step 4:** PASS. Commit `feat: a local API on connected servers`.

### Task 15: signing in with a key

**Files:** Create `internal/app/web/handler/recovery/` (handler, routes, tests). Modify `usecase/authn/sessions.go`, `model/access_token.go` (`Principal.Name`), `middleware/authn`, `handler/auth` (`StateResponse`), `internal/app/web/console.go`.

**Interfaces — Produces:** `POST /api/v1/auth/recover` `{key}` → `{keys_left}` and the session cookie, behind `authn.RequireAppRequest` and `g.AuthLimit`; `authn.IssueNamedSession(ctx, userID, name, userAgent string)` (name = the key's `Gen`, stored in `access_tokens.name`); `authn.Options.CookieOnly`; `StateResponse.Recovery *RecoveryState{usable_keys bool, server_name string}`, null unless connected.

- [ ] **Step 1: Write failing tests.** A good key signs in; a wrong, used or malformed one gets one same 401; the 11th try in a burst gets 429; without the request header 403. Bearer and Basic with a valid session token get 401. Deleting the key turns the next request into 401 and ends an open SSE stream within its re-check. The cookie is Secure under TLS whatever `WEB_URL` says, and under `WEB_TLS=off` only with `X-Forwarded-Proto: https` from loopback. Signing out frees a used key from the list. `Store.Clear` ends every session.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** Every `Authenticate` in connected mode goes through one wrapper that checks `Keys.Exists(principal.Name)`; an error there is a 401. `Forget` runs hourly and at sign-out. **Step 4:** PASS, `make openapi`. Commit `feat: sign in with a recovery key`.

### Task 16: two receivers, two sources

**Files:** Create `internal/app/agent/fanout.go`, `origin.go`, tests. Modify `internal/app/cli/serve.go`, `inprocess.go` (only its `CommandRunner` changes), `runtime.go`.

**Interfaces — Produces:**
```go
// Fanout delivers each event to every receiver through a bounded queue of its
// own (64; the oldest is dropped), in order.
func NewFanout(log *logger.Logger, sinks ...EventSink) *Fanout
func (f *Fanout) Send(kind bus.EventKind, payload []byte) error // never blocks
func (f *Fanout) Run(ctx context.Context)
func WithLocalOrigin(ctx context.Context) context.Context
func IsLocalOrigin(ctx context.Context) bool
func NewLocalRunner(next CommandRunner) CommandRunner // allowlist of command types, marks the context
```

- [ ] **Step 1: Write failing tests.** `TestSlowReceiverDoesNotDelayOther`. `TestNoStreamDoesNotFailLocal`. `TestLocalRunnerRefusesCloudCommands`: a table over every `command.Type` constant, each listed as allowed or refused, so a new type fails the test until decided; `vars.sync`, `vars.reload`, `tunnel.set` and an unknown type are refused. `TestReplyGoesToAsker`. Reports that count a send error (status, tunnel) still send again after the cloud stream returns: on a new stream the runtime sends status, settings and tunnel state at once.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement.** Put the origin key in a leaf package (`internal/domain/command`) if the orchestrator would otherwise import the agent package. **Step 4:** PASS. Commit `feat: the cloud and the local UI share one agent`.

### Task 17: what the cloud owns stays the cloud's

**Files:** Create `docker_compose/localorigin.go`, test. Modify `operations.go`, `lifecycle.go`, `gitrepo.go` (commit message), `appbase.go`.

- [ ] **Step 1: Write failing tests**, each run with the local mark and without (without it all pass as today). An app with the `instance` marker: save, rename, rollback, delete refused; start, stop, restart, backup run allowed. An app with `via: cloudflare` addresses: a save with the same set in another order or letter case allowed; adding, removing, renaming, re-pointing one (`expose`, `upstream_port`) refused; rollback and delete refused; a new app with a tunnel address refused. A save that drops or adds the `instance` marker is refused. Text: "Change this in Winterflow cloud." The comparison reads the stored config after the operation lock is held (test with a save waiting on it). A local commit's message ends with " (local UI)" and every local change (save, rename, rollback, source update) calls `requireBase` before it commits, tested with a commit that fails right after; a start, stop or restart from there is logged with its origin.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement** as one function `checkLocal(ctx, appID, op, next *command.AppPayload) error` called by each mutator right after its lock. **Step 4:** PASS. Commit `feat: the agent refuses local changes to what the cloud owns`.

### Task 18: a server removed from the cloud lives on

**Files:** Modify `internal/app/cli/serve.go`, `grpc/agent/agent.go`, `internal/app/agent/enroll/enroll.go`, `scripts/install-agent.sh` (unit comment), `docs/`.

**Interfaces — Produces:** `CloudState{State string, Since time.Time}`, state `connected|connecting|refused|off`, served as `GET /api/v1/console/get-cloud-state`.

- [ ] **Step 1: Failing tests:** `ErrRevoked` with the local UI on → no exit, state `refused`, no further dial; with `WEB_PORT=0` the same, and the refusal is logged at once and every hour; in both a scheduled backup still runs afterwards; a missing certificate → state `off` with a reason, no dialing, local UI on; enrolling removes recovery keys and `console.sqlite` (with its `-wal` and `-shm`; it is only an index) before the new certificate is written, and a failed enrollment after that leaves no old key working; re-enrolled over a filled `console.sqlite`, every app shows under the new server id and an old cookie opens nothing. **Step 2:** FAIL. **Step 3:** implement. **Step 4:** PASS. Commit `feat: apps stay manageable after the server is removed`.

### Task 19: the UI

**Files:** Create `web/src/lib/instance.ts`, `lib/recovery-keys.ts`, `components/recovery-sign-in.tsx`, `components/server-settings/recovery-keys.tsx`, `components/cloud-state.tsx`, tests. Modify `config.ts` and every user of `isStandalone`, `pages/login.tsx`, `pages/register.tsx`, `lib/settings-nav.ts`, `lib/palette.ts`, `layouts/app-layout.tsx`, `routes.tsx`, `pages/server-settings.tsx`, `pages/settings-shared-variables.tsx`, app page header and settings tab, `pages/org-members.tsx`, `test/`.

**Interfaces — Produces:** `useInstance(): { mode: "standalone" | "distributed" | "connected"; oneServer: boolean; canEditApp(app): boolean; ... }` from `/auth/state` (loaded once; the build-time mode until it answers); `generateRecoveryKey(): { shown: string; hash: string }` (Web Crypto; on a page without it, plain HTTP, creating is off with a sentence saying why).

- [ ] **Step 1: Write failing tests.** Connected: the login page shows one key field; without usable keys it says "Make one in Winterflow cloud, or run `sudo winterflow recovery-key` on the server."; `/register` goes to login; after sign-in a line says how many keys are left and offers another. Menu and palette leave out Templates, Inbox, Members, Cloudflare, Notifications, password, tokens, identities, connected apps, Add server; their addresses show "This is managed in Winterflow cloud."; shared variables are read-only. Template and tunnel apps show what is refused before it is tried. The cloud state shows in the layout when it is not `connected`. Cloud UI: the page lists, adds (shown once; Copy, Download, "I saved it" before closing) and deletes keys with address and fingerprint; the browser sends only the hash; a server without a key shows the reminder there and on its page; removing a member offers to delete the keys they made on connected servers, and says which servers were offline. The JS and Go hashes agree on one fixed key.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement** in the existing page style (frontend rules in CLAUDE.md). **Step 4:** touched tests, typecheck, lint — PASS; look at sign-in, home, an app, keys and a cloud-managed page in a browser at desktop and phone width, light and dark. Commit `feat: the local UI on connected servers`.

### Task 20: whole-path check

**Files:** Create `internal/app/web/contract/console_test.go`; `scripts/dev-local-control.sh` only if needed to run hub, API and server together.

- [ ] **Step 1:** Contract test on a real runtime with the fake Docker used elsewhere: sign in with a key, list, edit, restart; stop the hub, the same again; the app edited locally is right in the cloud's list after reconnecting; created, renamed and deleted locally likewise.
- [ ] **Step 2:** By hand against a local control plane under `/tmp`: the spec's "Checks that matter", each with its result in the PR. Measure idle memory and CPU for five minutes with the UI on and with `WEB_PORT=0`.
- [ ] **Step 3:** `.env.example`, `CLAUDE.md` (an architecture paragraph **Local control**), user docs `docs/local-control.md`. Commit `docs: local control`.

**PR 4:** push, draft PR, CI green.

---

# PR 5: installers and names

### Task 21: one installer behaviour

**Files:** Modify `scripts/install-agent.sh`, `scripts/install.sh`, `scripts/shared_helpers_test.sh` and tests, `deploy/ship/*`, `scripts/release_test.sh`, `README.md`, `docs/`, `CLAUDE.md`, the install command in `web/src/lib/install-command.ts` only if its text changes.

- [ ] **Step 1: Write failing script tests.** A fresh `install-agent.sh` installs `/usr/local/bin/winterflow`, unit `winterflow.service` with `ExecStart=... serve`, env `/etc/winterflow/winterflow.env` with `CLOUD_CONNECTED=true`, and prints the address, the key command and, on a machine with a public address, that the sign-in page is reachable from the internet. `--port` (0 allowed) and `--listen` write `WEB_PORT` and `WEB_LISTEN_ADDR`. A rerun over a `winterflow-agent` install: the env is copied with its absolute data and certificate paths, the old unit stopped before the new one starts, the old unit, binary and env removed only once the new unit is active; a new unit that does not come up is stopped and the old one enabled and started again, exit 1. A drop-in folder of the old unit is carried over. Both installs present, or `install.sh` on a connected server and `install-agent.sh` over a standalone: nothing is written, exit 1, the message names both. `/usr/local/bin/winterflow-agent` stays as a link so `winterflow-agent enroll` works. `--uninstall`, `--purge`, `--reenroll` find either name. A `--version` older than this release installs the old names.
- [ ] **Step 2: Run** — FAIL. **Step 3: Implement**; paths prefixed with `WF_INSTALL_ROOT`. `RestartPreventExitStatus=78` stays for pinned older releases. Ship's `winterflow/agent` keeps its name and unit, with `CLOUD_CONNECTED=true`, `WEB_PORT=7443` and `WEB_LISTEN_ADDR` in its env example; its help names the key command.
- [ ] **Step 4:** every script test — PASS. Try fresh install, move, failed move and uninstall in a throwaway systemd container under `/tmp`. Commit `feat: the installer moves agents to winterflow`.
- [ ] **Step 5:** Release notes text in `docs/upgrading-local-control.md`: rerun the installer, what listens afterwards, how to turn it off, and that the update button does not replace an installed program.

**PR 5:** push, draft PR, CI green. Then the `agent-review` skill over each PR before reporting done.
