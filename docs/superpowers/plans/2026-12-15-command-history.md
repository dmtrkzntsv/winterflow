# Command History, Runs Page and Run Variables Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Keep every app command run in the API's database, show and stop runs of all apps on one page, and let a run take variables and secrets without recording a secret.

**Architecture:** The agent's run registry publishes each run's start and end as `exec.run` events stamped with a revision; `apps.status` carries the same revision, and the API pulls `exec.history` whenever it sees a gap. The API writes `command_runs` by idempotent upsert and tells browsers to read again. Variables travel with `app.exec` (secrets as ECIES ciphertext); the agent keeps what it executes apart from what it records.

**Tech Stack:** Go 1.27, sqlc (SQLite + Postgres), chi route tables, go-sdk MCP, React 19 + Vite + shadcn/ui.

**Spec:** `docs/superpowers/specs/2026-12-15-command-history-design.md`. Read it first; this plan does not repeat its reasoning. CLAUDE.md's "App commands", "MCP" and "Security, stability, and resource invariants" bind too.

## Global Constraints

- A secret's value never reaches a run record, an event, a log line, an error text, the API's database or an answer. The one accepted exposure is the host's process list when a secret is used as `{NAME}` or `{param}` in an argument.
- Raw env: names `^[A-Z][A-Z0-9_]*$`, at most 128 bytes, not `model.ReservedVariableName`, unique; at most 50 entries; names and decrypted values at most 65536 bytes in total; no NUL. The same totals hold for a declared command's resolved env.
- Argv limits (256 items, 16384 bytes, no NUL) hold after replacement and are enforced while replacing.
- Env limits have two checks: on the wire (names, count, ciphertext shape by `crypto.CheckCiphertext`, 256 KiB in all) and after decryption (the 65536 bytes above).
- Record copies in events, `exec.history` and `exec.list`: argv cut to 512 bytes (`cutArgv`), variable values cut to 256 bytes each and 2048 bytes in all, container and exec ids blanked.
- `exec.history` page: at most 1 MiB encoded. Event queue: 64, dropped when full.
- `command_runs`: newest 1,000 ended runs per app. History route: 50 per page, at most 100. The app's tab shows 20.
- Fixed text for Docker errors of a run with secrets: `Docker could not run the command; its message is hidden because this run uses secrets`.
- Feature `exec_env` (`command.FeatureExecEnv`), always true from current agents. Without it: `appuc.ErrAgentTooOld`.
- Times in `command_runs` are integer Unix milliseconds (`types.DateTime` keeps whole seconds only). An execution is identified by app id, run id **and** `started_at`. The registry truncates `StartedAt` to milliseconds when it sets it, and every comparison goes through Unix milliseconds (older records have nanoseconds).
- Every server-addressed route checks org ownership; tests assert 403. History is scoped in SQL to the servers the user may use.
- Migration `0026_command_runs.sql`, identical name in `sqlite/` and `pgsql/`, ASCII. `make sqlc` after queries, `make openapi` after route or response changes.
- Local testing: only the unit tests of touched packages and the web typecheck; no local `-race` (a hook blocks it); CI runs the rest.
- Commit after each task, staging by path; messages end with `Co-Authored-By: Claude Fable 5.2 <noreply@anthropic.com>`.

## Review Focus

1. **A run whose start and end events were both dropped.** Expected: listed as ended after the next status report. Tests: Task 5 `TestRunsSyncGapTriggersCatchUp`.
2. **An event for an app deleted a moment ago.** Expected: no row comes back. Test: Task 4 `TestUpsertRunsUnknownApp`.
3. **A secret that Docker quotes in an error.** Expected: the fixed text in record, answer and log. Test: Task 2 `TestSecretRunHidesDockerErrors`.
4. **A command line with braces that are not variables** (`awk '{print $1}'`, `{NAME}` with no such entry). Expected: passed as typed. Test: Task 1 `TestExpandArgv`.
5. **A secret edited, or its row removed and added again, after a start with unknown outcome.** Expected: a new run id; unchanged input reuses the old one. Test: Task 7 `reuses the run id only for unchanged input`.

---

## File Structure

| Path | Responsibility |
|---|---|
| `internal/domain/command/exec.go`, `execenv.go` (new) | env, history and event types, `ExpandArgv` |
| `internal/domain/compose/xwinterflow/commands.go` | `secret`, `env`, `Resolve` |
| `internal/infra/execrun/registry.go`, `watch.go`, `publish.go` (new) | execution apart from record, hidden errors, revision, publishing, history snapshot |
| `internal/infra/orchestrator/docker_compose/exec.go` | decrypt, resolve, glue |
| `internal/app/agent/exec_events.go` (new), `dispatcher.go`, `capabilities.go` | event queue, `exec.history` |
| `internal/infra/sysmetrics/processes.go` | hide command lines of containers with a secret in a run's arguments |
| `internal/infra/db/.../commandrun/` (new), migration 0026 | history table |
| `internal/infra/bootstrap/runssync.go` (new), `events.go` | event sink, gaps, catch-up |
| `internal/domain/usecase/app/exec.go`, `history.go` (new) | gates, history read |
| `internal/app/web/handler/app/exec.go`, `internal/app/web/mcp/tools/exec.go`, `secrets.go` | routes, tools |
| `web/src/lib/app-commands.ts`, `web/src/lib/run-env.ts` (new), `web/src/components/runs/` (new), `web/src/pages/runs.tsx` (new), `app-commands-tab.tsx` | UI |

---

### Task 1: Types, argument replacement, declared `secret` and `env`

**Files:**
- Create: `internal/domain/command/execenv.go`, `execenv_test.go`
- Modify: `internal/domain/command/exec.go`, `command.go` (`TypeExecHistory`, `OffBridge`), `app.go` (`GetAppsStatusResponse`), `internal/domain/compose/xwinterflow/commands.go` and tests, `internal/domain/usecase/app/usecase.go` (`CheckSave`, near line 599), `api/openapi.yaml`

**Interfaces — Produces** (snake_case json tags throughout):

```go
const FeatureExecEnv = "exec_env"
const TypeExecHistory Type = "exec.history" // OffBridge() true

type ExecEnv struct { Name, Value string; Secret bool } // secret: Value is ECIES ciphertext
type RunVariable struct { Name string; Value string `json:"value,omitempty"`; Secret bool }

// ExecRequest gains:
//   Env           []ExecEnv         `json:"env,omitempty"`     raw runs only
//   Secrets       map[string]string `json:"secrets,omitempty"` declared runs only: param -> ciphertext
//   StartedByUser string            `json:"started_by_user,omitempty"`
// Run gains:
//   Variables     []RunVariable `json:"variables,omitempty"`
//   StartedByUser string        `json:"started_by_user,omitempty"`
//   StartFailed   bool          `json:"start_failed,omitempty"`
//   SecretArgs    bool          `json:"secret_args,omitempty"` a secret is in the executed argv; agent-side, blanked by outward()
func (r ExecRequest) UsesEnv() bool // len(Env) > 0 || len(Secrets) > 0

type RunsRev struct { Epoch string; Seq int64 }
// GetAppsStatusResponse gains RunsRev *RunsRev `json:"runs_rev,omitempty"`
type RunKey struct { AppID, RunID string; StartedAt time.Time }
type ExecRunEvent struct { Run Run; Rev RunsRev }
type ExecHistoryRequest struct { Cursor string `json:"cursor,omitempty"` }
type ExecHistoryResponse struct {
    Runs       []Run
    Live       []RunKey // first page only
    Rev        RunsRev  // first page only
    NextCursor string   `json:"next_cursor,omitempty"`
}

func ValidateEnv(env []ExecEnv) error      // wire: names, count, NUL, ciphertext shape, 256 KiB
func ValidatePlainEnv(env []ExecEnv) error // decrypted: names + values at most 65536 bytes, NUL
// ExpandArgv replaces {NAME} by the value of the entry of that name, once;
// usesSecret reports that a secret entry was replaced into an argument.
func ExpandArgv(argv []string, env []ExecEnv) (out []string, usesSecret bool, err error)
```

```go
// xwinterflow
// CommandParam gains Secret bool `json:"secret,omitempty"`
// DeclaredCommand gains Env []CommandEnv `json:"env,omitempty"` (sorted by name)
type CommandEnv struct { Name, Value string } // Value with {param} placeholders
type ResolvedCommand struct {
    Argv, RecordArgv []string            // RecordArgv: plain values filled in, secret ones left as {param}
    Env              []ResolvedEnv       // Secret when its value uses a secret parameter
    UsesSecret       bool                // any secret value is given
    SecretArgs       bool                // one is in Argv
}
type ResolvedEnv struct { Name, Value string; Secret bool }
func (c DeclaredCommand) Resolve(params, secrets map[string]string) (ResolvedCommand, error) // secrets decrypted
func (c DeclaredCommand) NeedsEnvFeature() bool // has env or a secret parameter
```

`ResolveArgv` stays until Task 2 converts its caller, then goes.

Rules: `Validate` refuses `env` beside `command` and `secrets` beside `service`/`argv`, plain and secret names that overlap, and a secret value that is not ciphertext-shaped (`crypto.CheckCiphertext`). `env` names in YAML follow the raw env name rule; every placeholder in `env` must be a declared parameter; a parameter used in argv or env counts as used; `secret: true` with a `default` is an error. `Resolve`: a secret parameter in `params`, or a plain one in `secrets`, is `ErrParams`: `<name> is a secret parameter; reload the app's commands and try again` / `<name> is not a secret parameter; reload the app's commands and try again`. No error quotes a secret's value or, for a secret, the pattern mismatch's value. The whole-argument leading-dash rule stays, for argv only.

Budget: both replacements check the running total against the limit before appending, so an oversized result is never built.

`CheckSave`: a compose file whose commands `NeedsEnvFeature()` requires `FeatureExecEnv` as well as `FeatureExec`.

- [ ] **Step 1: Write failing tests:** `TestValidateEnv` (table: bad name, lower case, `WF_X`, `COMPOSE_PROJECT_NAME`, duplicate, 51 entries, over 256 KiB, NUL, a secret that is no ciphertext → errors; two good, and a 60 KiB secret's ciphertext → nil) and `TestValidatePlainEnv` (65536 passes, 65537 fails); `TestExpandArgv`:

```go
env := []ExecEnv{{Name: "PASS", Value: "a b{USER}", Secret: true}, {Name: "USER", Value: "ann"}}
out, sec, err := ExpandArgv([]string{"t", "--p={PASS}", "{USER}", "{NOPE}", "{print $1}"}, env)
// out == {"t", "--p=a b{USER}", "ann", "{NOPE}", "{print $1}"}, sec == true, err == nil
// 200 x "{BIG}" with a 10 KiB value -> error; the internal expander (which takes the limit) is asserted to
// stop after the second replacement, by counting the replacements it made
```

  `TestExecRequestValidateEnv`; `TestParseCommandSecretsAndEnv` (the spec's `reset-password` example); `TestParseCommandEnvErrors`; `TestResolve` (argv, record argv, env secrecy, classification mismatch both ways, no value in any error); `TestCheckSaveExecEnv` (feature missing → `ErrAgentTooOld`).
- [ ] **Step 2:** `go test ./internal/domain/command/ ./internal/domain/compose/xwinterflow/ ./internal/domain/usecase/app/` → FAIL.
- [ ] **Step 3: Implement.** Run `make openapi`.
- [ ] **Step 4:** same command plus `go test ./internal/domain/... ./internal/app/web/api/...` → PASS.
- [ ] **Step 5: Commit** `feat(command): variables and secrets for a run`.

### Task 2: The agent runs with variables and records no secret

**Files:**
- Modify: `internal/infra/execrun/registry.go`, `watch.go`, `sweep.go`, tests; `internal/infra/orchestrator/docker_compose/exec.go` and tests; `internal/infra/sysmetrics/processes.go` and tests; `internal/app/agent/` process lister wiring; `cmd/agent/main.go`, `internal/infra/bootstrap/standalone.go`

**Interfaces:**
- Consumes: Task 1.
- Produces:

```go
// execrun.StartInput gains:
type StartInput struct {
    Run     command.Run // the record: argv as typed, Variables without secret values
    Argv    []string    // what is executed
    Env     []string    // NAME=value, without WF_RUN_ID (the registry appends it last)
    UsesSecret bool     // hide Docker's error texts
    // Run.SecretArgs says a secret is in Argv. Project, Limits, Hold unchanged
}
func (g *Registry) SecretContainers(since time.Time) []string // ids with a SecretArgs run live at any time since then
// docker_compose.Repository
func (r *Repository) ExecSecretContainers(since time.Time) []string // nil when exec is off
// sysmetrics.Processes
func (p *Processes) HideContainers(f func(since time.Time) []string)
```

Behaviour:
- `execRun` decrypts with `crypto.DecryptWithPrivateKey(r.cfg.GetAgentKeyPath(), ct)`; a failure is `<NAME>: the secret could not be decrypted; reload the page and try again`, without the cause's text in the answer. `ValidatePlainEnv` runs on the decrypted values. A known run id is still answered before anything is decrypted.
- For a run with `UsesSecret`, every error of `ExecCreate` and `ExecStart` (the call and the stream) is replaced by the fixed text before it reaches a record, an answer or a logger. Errors from `FindServiceContainer` stay.
- `StartFailed` is set on a run that ends without ever having been `running` and without an exit code (a failed start, a sweep's "before the command started"). One that ends from `starting` with an exit code did run: it is an ordinary ended run. An exec that was accepted and later proves never started was `running` already: it ends `lost` as today, not `StartFailed`. A `starting` record the sweep adopts becomes `running`.
- `SecretContainers`: the containers of live and adopted runs with `SecretArgs`, plus an in-memory map of container id to the last end of such a run, kept for an hour and filled by the sweep from ended records younger than that. Processes in those containers show `(hidden: a command with a secret runs in this container)` instead of their command line. The lister asks once, after the enumeration, with the enumeration's start minus one minute; an enumeration that took more than 50 minutes hides every command line. A process whose cgroup could not be read after its command line was shows no command line.
- `exec.list` answers the cut record too (Global Constraints), so its answer stays far under 4 MiB.

- [ ] **Step 1: Write failing tests:** `TestStartPassesEnvAndArgv` (the fake engine sees the expanded argv, `PASS=...` and `WF_RUN_ID=` last; the record file holds `{PASS}` and no value); `TestSecretRunHidesDockerErrors` (create error, start error before acceptance, stream error after it, each quoting the value: record, returned error and captured log hold the fixed text only); `TestStartFailedMark` (failed start, sweep of a never-started run; not: a run killed later, one that ended before its acceptance was seen, one accepted and never started); `TestSecretContainers` (live, ended after and before `since`, adopted after a restart whose kill fails, ended just before a restart); `TestListCutsVariables`; in docker_compose `TestExecRunEnv` (raw and declared, undecryptable secret, known id with a broken ciphertext answers its record); in sysmetrics `TestHideContainers` (all command lines of the container hidden, others shown, `since` is the start minus a minute, a command line whose cgroup file is gone left out).
- [ ] **Step 2:** `go test ./internal/infra/execrun/ ./internal/infra/orchestrator/docker_compose/ ./internal/infra/sysmetrics/ ./internal/app/agent/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** same command → PASS.
- [ ] **Step 5: Commit** `feat(agent): run commands with variables and secrets`.

### Task 3: The agent publishes runs and answers `exec.history`

**Files:**
- Create: `internal/infra/execrun/publish.go`, `publish_test.go`, `internal/app/agent/exec_events.go`, `exec_events_test.go`
- Modify: `internal/app/agent/capabilities.go` (`FeatureExecEnv: true`, now that all of it exists); `internal/infra/execrun/registry.go`, `watch.go`, `sweep.go`; `internal/infra/orchestrator/docker_compose/exec.go`, `operations.go` (`StatusReport`, both return paths); `internal/app/agent/dispatcher.go`; `internal/infra/transport/bus/bus.go` (`EventExecRun EventKind = "exec.run"`); `cmd/agent/main.go`, `internal/infra/bootstrap/standalone.go`

**Interfaces:**
- Consumes: Task 1 types, Task 2's `StartFailed`.
- Produces:

```go
// execrun
func (g *Registry) OnChange(f func(command.ExecRunEvent)) // set before Sweep; f must not block
func (g *Registry) Rev() command.RunsRev                  // Epoch: util.GenerateID() at NewRegistry
func (g *Registry) History(cursor string) (command.ExecHistoryResponse, error)
// docker_compose.Repository
func (r *Repository) OnExecChange(f func(command.ExecRunEvent)) // before EnableExec
func (r *Repository) ExecHistory(ctx context.Context, in command.ExecHistoryRequest) (command.ExecHistoryResponse, error)
// appagent
type ExecEvents struct{ /* chan of 64 */ }
func NewExecEvents(log *logger.Logger) *ExecEvents
func (e *ExecEvents) Publish(ev command.ExecRunEvent)            // drops when full, with a debug log
func (e *ExecEvents) Run(ctx context.Context, sink EventSink)    // one goroutine
```

Behaviour:
- A change is: `markRunning` moving a run from starting to running, `end` of a run without `StartFailed`, an adopted run in the sweep, and a sweep's final `lost` without `StartFailed`. Each takes `seq++` and calls `f` under `g.mu`, so the order of events is the order of states.
- Events and history records go through one function that applies `outward`, `cutArgv` and the variable cuts.
- `History("")`: reads `Rev` and `Live` (running and adopted runs, not starting ones) under one lock, then the records. Apps in name order, an app's runs newest first (start time, then run id). The cursor is a keyset: epoch, app id, start time, run id of the last record answered, so a pruned cursor record changes nothing. A cursor of another epoch is refused (`ErrHistoryRestart`). A page opens only the app folders from the cursor on, until it is full; never `Store.All()`. `StartFailed` and `starting` records are left out; unsaved final records are in. Waits for the sweep like `List`. Page cut by the encoded size, always at least one record.
- `ExecHistory` when exec is off answers an empty response with the zero `Rev` (an error for a non-empty cursor), and `StatusReport` then carries no `RunsRev`.
- `StatusReport` adds `RunsRev` from memory, no file read.
- The dispatcher gets one line for `TypeExecHistory`; both topologies wire `ExecEvents` with the sink their status reporter uses.

- [ ] **Step 1: Write failing tests:** `TestChangesCarryConsecutiveRevs` (start+end = 2 events, seq 1 and 2, same epoch; a failed start = none; a second registry has another epoch); `TestHistoryPages` (3 apps, small page cap: every record once, `Live` and `Rev` only on the first page, failed starts left out; the cursor's record pruned between two pages; a cursor of another registry refused); `TestHistoryVariableCuts`; `TestHistoryAfterSweep`; `TestExecEventsDropsWhenFull` (a blocked sink: `Publish` returns at once); `TestStatusReportRunsRev`; a dispatcher test for `exec.history`.
- [ ] **Step 2:** `go test ./internal/infra/execrun/ ./internal/app/agent/ ./internal/infra/orchestrator/docker_compose/` → FAIL.
- [ ] **Step 3: Implement.** Check that the hub passes an unknown event kind through unchanged (`internal/infra/transport/grpc/hub/hub.go`); if it filters, add the kind there with a test.
- [ ] **Step 4:** same command plus `go test ./internal/infra/transport/... ./internal/infra/bootstrap/` → PASS.
- [ ] **Step 5: Commit** `feat(agent): publish command runs with a revision`.

### Task 4: `command_runs`, app deletion by server, secret request purpose

**Files:**
- Create: `internal/infra/db/migrations/{sqlite,pgsql}/0026_command_runs.sql`, `internal/infra/db/sqlc/query/{sqlite,pgsql}/command_runs.sql`, `internal/domain/port/command_run.go`, `internal/infra/db/repository/commandrun/{repo,sqlite,pgsql,repo_test}.go`
- Modify: `internal/domain/port/app.go`, `internal/infra/db/repository/app/*`, `repository/appdomain/*`, `sqlc/query/*/{apps,metrics,alerts,app_domains}.sql`, `internal/domain/usecase/app/usecase.go`, `internal/infra/db/repository/secretreq/*`, `sqlc/query/*/secret_requests.sql` (the insert and both reads list their columns), `internal/domain/model/secret_request.go`, `sqlc/shapes_test.go`, every `DeleteApp`/`DeleteForApp` fake

**Interfaces — Produces:**

```go
// port (model cannot import command: command imports model)
type CommandRun struct {
    ServerID string `json:"server_id"`
    command.Run // without ContainerID, ExecID, StartFailed, SecretArgs
}
type CommandRunFilter struct {
    UserID, ServerID, AppID string // UserID required
    Live   bool
    Cursor string
    Limit  int
}
type CommandRunRepository interface {
    // UpsertRuns applies agent records of one server; unknownApp reports
    // that a record was dropped because the server has no such app.
    UpsertRuns(ctx context.Context, serverID string, runs []command.Run) (unknownApp bool, err error)
    LiveRuns(ctx context.Context, serverID string) ([]command.RunKey, error)
    MarkLost(ctx context.Context, serverID string, keys []command.RunKey, at time.Time) error
    ListRuns(ctx context.Context, f CommandRunFilter) (runs []CommandRun, next string, err error)
}
// changed signatures
DeleteApp(ctx context.Context, serverID, appID string) error       // AppRepository
DeleteForApp(ctx context.Context, serverID, appID string) error    // domain rows
// model.SecretRequest gains Purpose SecretPurpose ("save" | "run")
```

Table: primary key `(server_id, app_id, run_id)`, foreign keys to `apps (app_id)` and `servers (server_id)` with `ON DELETE CASCADE`, `started_at` and `ended_at` as BIGINT milliseconds, `run_id` as text (not always a UUID), `argv` and `variables` as JSON text, an `argv_truncated` flag, nullable `exit_code` and `ended_at`, indexes `(server_id, app_id, started_at)` and one for live rows by server. `secret_requests` gains `purpose VARCHAR(8) NOT NULL DEFAULT 'save'`.

Rules: the upsert inserts only where `apps` has the row with that `app_id` **and** `server_id`. On conflict: same `started_at` — an ended record overwrites, a live one changes nothing when the row is ended; a later `started_at` replaces the whole row; an earlier one changes nothing. `MarkLost` touches only rows still live with the same `started_at`, sets `ended_at` and the error `the agent no longer knows this run; its end was not seen`. After a batch with ended runs, and after `MarkLost`, rows beyond the newest 1,000 ended of each touched app are deleted in the same transaction. Each transaction first locks the `apps` rows it touches in app id order (`FOR UPDATE` on Postgres, a plain read on SQLite): that is the existence check, and it serializes the pruning per app. Deleting an app scopes every statement by server: first read the `apps` row by app id and server id, and stop when there is none, before samples, alerts, domains or the row are touched. `ReplaceForApp` keeps its own domain query. `ListRuns` scopes to the user's servers with the join `UserOwnsServer` uses, orders by `started_at, server_id, app_id, run_id` descending, and its cursor is opaque base64 of those four; a malformed one is `model.Rejected`.

- [ ] **Step 1: Write failing tests** with `dbtest.Open`: `TestUpsertRuns` (table over the conflict rules, with nanosecond input times and two starts within one second), `TestUpsertRunsUnknownApp` (unknown app; an app of another server: dropped, `unknownApp` true, the other run of the batch stored), `TestRunsDeletedWithApp` (by `DeleteApp`, by `SyncApps`, by deleting the server), `TestDeleteAppOtherServer` (wrong server id: app, samples, alerts, domains and runs stay), `TestPruneRuns` (after ended batches and after `MarkLost`; on Postgres also two transactions ending different runs at 999 rows), `TestMarkLost`, `TestListRuns` (another org's runs absent, filters, equal times across a page border: every row exactly once, bad cursor), `TestSecretRequestPurpose` (`run` survives create, read by token, submit, read by id; existing rows read `save`). A use case test runs the successful delete callback with another server's app id: nothing is removed.
- [ ] **Step 2:** `go test ./internal/infra/db/...` → FAIL.
- [ ] **Step 3: Implement**; `make sqlc`.
- [ ] **Step 4:** `go test ./internal/infra/db/... ./internal/domain/usecase/... ./internal/infra/bootstrap/` and `make sqlc-check` → PASS.
- [ ] **Step 5: Commit** `feat(db): command run history; delete an app's rows by server`.

### Task 5: The API stores, catches up and serves history

**Files:**
- Create: `internal/infra/bootstrap/runssync.go`, `runssync_test.go`, `internal/domain/usecase/app/history.go`, `history_test.go`, contract tests in `internal/app/web/contract`
- Modify: `internal/infra/bootstrap/events.go`, `core.go`; `internal/domain/usecase/app/exec.go`; `internal/app/web/handler/app/exec.go` and routes; `internal/domain/model/notification.go` (`NotificationCommandRun = "command_run"`); `handler/notification/routes.go`; `api/openapi.yaml`

**Interfaces:**
- Consumes: Tasks 1, 3, 4.
- Produces:

```go
// SSE payload
type CommandRunPayload struct { ServerID, AppID string } // app_id "" after a catch-up
// usecase
func (uc *UseCase) ListRunHistory(ctx context.Context, f port.CommandRunFilter) ([]port.CommandRun, string, error)
// bootstrap
type runsSync struct{ ... }
func (s *runsSync) event(ctx context.Context, serverID string, ev command.ExecRunEvent)
func (s *runsSync) report(serverID string, rev *command.RunsRev) // from apps.status
```

`GET /api/v1/app/exec/get-history?server_id=&app_id=&live=&cursor=&limit=` → 200 `{"runs": [...], "next_cursor": ""}`. A given `server_id` passes `webutil.RequireServerAccess`. `POST /api/v1/app/exec/run` takes `env` and `secrets`.

Behaviour:
- `RunCommand`: `req.UsesEnv()` requires `FeatureExecEnv`. The UI handler sets `StartedByUser` to the user's email; `StartedBy` stays `ui:<...>`.
- `event`: a live record whose revision is at or below the known one (same epoch) is dropped: a catch-up already covered it. A live record of another epoch than the known one (or with none known) is dropped too and starts a catch-up, as `report` would. Else upsert, then notify the org whatever the upsert did. The known revision moves only when the epoch is the same, `Seq == known+1` **and** the upsert stored the record (no error, no unknown app).
- `report`: nil → nothing. Same epoch and `Seq <= known` → nothing. Else a catch-up, unless one runs for that server. A catch-up that failed (no answer, an error answer such as `ErrHistoryRestart`, the zero `Rev`, a database error, a cursor that does not advance) is tried again by later reports after a pause of 30 s, doubling to 10 minutes, without end. One that met an unknown app is tried again at most 5 times per revision, then the revision counts as seen. A restarted API knows no revision, so its first report triggers one.
- Catch-up: `LiveRuns` first; then pages dispatched for no user and awaited 30 s each on a goroutine of its own, never on the event subscriber's; upsert each page; `MarkLost` for the candidates not in `Live`, compared by app, run and start time. Candidates are the rows noted before plus the live events this process received during the catch-up with a revision at or below the answer's; known revision becomes the answer's if it is newer or of another epoch; notify with an empty `app_id`.
- The per-server state is dropped when the server is deleted or after a day without a report.
- Standalone: the in-process bridge answers `exec.history` the same way; make sure the first catch-up is not lost when it is asked before the bridge subscribed (the retry on the next report covers it; test it).

- [ ] **Step 1: Write failing tests:** `TestRunsSyncContiguousEvents` (no catch-up), `TestRunsSyncGapTriggersCatchUp` (both events of a run dropped, next report → the run is stored), `TestRunsSyncNewEpoch` (a live row not in `Live` → lost), `TestRunsSyncKeepsRunStartedMeanwhile` (a run stored after `LiveRuns` is not marked; nor is one whose agent record has nanoseconds), `TestRunsSyncIncompletePages` (the second page fails → nothing marked lost, tried again after the pause, also after the sixth failure), `TestRunsSyncFailedUpsertNotSeen` (a database error, and an unknown app, on the last event: the next report still catches up), `TestRunsSyncLateStart` (a delayed start, of this epoch and of an older one, delivered during and after a catch-up that covers it: no live row stays), `TestRunsSyncReusedRunID` (a later start replaces the noted row: not marked), `TestRunsSyncUnknownAppRetries` (5 at most), `TestRunsSyncOneAtATime`; use case test for the feature gate; contract tests: history happy path, another org's server 403, another org's runs absent, `env` on a server without the feature 400, probes for the new input.
- [ ] **Step 2:** `go test ./internal/infra/bootstrap/ ./internal/domain/usecase/app/ ./internal/app/web/...` → FAIL.
- [ ] **Step 3: Implement**; `make openapi`; update `TestParity`'s golden.
- [ ] **Step 4:** same command → PASS.
- [ ] **Step 5: Commit** `feat(api): command run history`.

### Task 6: MCP variables, secrets and who ran it

**Files:**
- Modify: `internal/app/web/mcp/tools/exec.go`, `secrets.go`, `apps.go`, tests; `internal/domain/usecase/app/exec.go`; `internal/app/web/contract/secret_requests_test.go`; `internal/domain/usecase/secretreq/secretreq.go` and tests; `internal/app/web/handler/secretreq/*` (the view's purpose); `web/src/pages/secret-request.tsx` and test; `docs/mcp-setup.md`; `api/openapi.yaml`

**Interfaces:**
- Consumes: Tasks 1, 4, 5.
- Produces: `request_secrets` input gains `purpose` (`save` default, `run`); `run_app_command` gains `variables map[string]string` and `secrets_from string`. `secretreq.Create(..., purpose)`, `secretreq.Consume(ctx, userID, serverID, appID, id, purpose)`. `appuc.RunCommandGated(ctx, userID, serverID, req, observe, before func(context.Context) error)`: validation and the feature check, then `before`, then the dispatch, the way the save path gates its send; `RunCommand` calls it with nil.

Behaviour:
- `purpose: run` requires `app_id` and accepts names matching the variable rule or the parameter rule `^[a-z][a-z0-9_]{0,63}$`. A mismatch at `Consume`: `secrets_from: this request is for saving an app, not for running a command; ask again with request_secrets and purpose run`, and its mirror.
- `run_app_command` with a service: `variables` become plain `Env`, the request's ciphertexts secret `Env`; a name in both is refused. With a command: `variables` is refused (use `params`), ciphertexts become `Secrets`. A secret parameter given in `params` is refused by the agent; the tool adds that secrets go through `request_secrets`.
- Order with `secrets_from`: when `run_id` was passed, first `ReadRun` it: found → follow that run, claiming nothing; `no such run` → go on; any other error → answer it with the run id, claiming nothing. Then `Consume`, `RunCommandGated` with `Claim.Dispatch` as `before`, `Commit(true)` after it, `Commit(false)` on every earlier exit, as `save_app` does. Factor the shared part out of `apps.go` rather than copying it.
- Every answer after the send that is not a started run says the secret request was used and a new one is needed.
- `startedBy` also sets `StartedByUser` to the user's email.

- [ ] **Step 1: Write failing tests:** purpose rules both ways (create and consume); run with variables and secrets reaches the dispatcher as `Env`/`Secrets`; refused before the send → the request is submitted again; agent refusal → used, and the text says so; repeated `run_id` of a known run claims nothing; a ciphertext appears in no tool answer; the page shows `To run a command in <app>`.
- [ ] **Step 2:** `go test ./internal/app/web/mcp/... ./internal/domain/usecase/secretreq/ ./internal/domain/usecase/app/ ./internal/app/web/handler/secretreq/ ./internal/app/web/contract/` → FAIL.
- [ ] **Step 3: Implement**; `make openapi`.
- [ ] **Step 4:** same command, `pnpm --dir web exec vitest run src/pages/secret-request.test.tsx` → PASS.
- [ ] **Step 5: Commit** `feat(mcp): variables and secret links for app commands`.

### Task 7: Commands tab: stored history and variables

**Files:**
- Create: `web/src/lib/run-env.ts`, `run-env.test.ts`, `web/src/components/runs/{run-row,use-run-history,run-env-fields}.tsx` with tests
- Modify: `web/src/lib/app-commands.ts`, `web/src/components/app-page/app-commands-tab.tsx`, `run-output-panel.tsx`, `web/src/pages/app-details.tsx`, tests

**Interfaces — Produces:**

```ts
export type RunVariable = { name: string; value?: string; secret: boolean };
// Run gains variables?: RunVariable[]; started_by_user?: string; HistoryRun = Run & { server_id: string }
export function getRunHistory(f: { serverId?: string; appId?: string; live: boolean; cursor?: string; limit?: number }): Promise<{ runs: HistoryRun[]; next_cursor: string }>;
export function runWho(run: Run): string; // "ana@x", "ana@x via Claude Code"; older records as they are
// useRunHistory reads on mount, on a command_run event in scope, every 30 s
// while the page is visible, on becoming visible and on SSE reconnect.
export function useRunHistory(f: { serverId?: string; appId?: string; live: boolean; limit?: number }): { runs: HistoryRun[] | null; error: string; more: (() => void) | null; reload: () => void };
// run-env.ts
export type EnvRow = { id: string; name: string; value: string; secret: boolean; rev: number };
export function nextRev(): number; // module-wide counter; a row or secret field takes a new one on creation and every edit
export function envRowError(rows: EnvRow[], row: EnvRow): string;
export function placeholders(argv: string[]): string[]; // {UPPER_CASE} names, in order, once
export function inputKey(req: unknown, secrets: EnvRow[]): string; // no secret value: name + rev
export function encryptEnv(rows: EnvRow[], publicKey: string): Promise<{ name: string; value: string; secret: boolean }[]>;
```

Behaviour:
- The tab is never disabled. No running container, an offline server or an old agent: the run forms are replaced by the existing hint, the history stays. A server without `exec_env` shows `Update the server's agent to see its command history` in place of the list and no variable rows.
- The list is the live runs, then the newest ended ones up to 20 rows in all, from `getRunHistory`, with a link `All runs` to `/runs?server=<id>&app=<id>`. `getRuns` stays for limits and live counts and for finding a start of unknown outcome.
- Opening a run the agent no longer has shows the record and `The output of this run is no longer kept`; on an offline server `The server is offline, so the output can't be read`.
- Variable rows under the free-form line: `Add variable`, name, value, `Secret` switch, remove. Secret inputs are `type="password"`, `autoComplete="new-password"`. Warnings as in the spec: a secret used as `{NAME}`; a `{NAME}` no row defines (a warning, it does not block).
- Declared commands: a `secret` parameter is a masked field sent in `secrets`; the confirm step shows `••••••`; the warning about the process list appears when the declared argv uses it.
- The public key is read when a start with secrets begins; without one: `This server has no encryption key yet, so secrets can't be sent`.
- Secret values are cleared once a start was accepted; the held input key never contains one. A declared command's secret fields take their `rev` from the same counter, so closing and reopening the dialog never repeats a key.

- [ ] **Step 1: Write failing tests** for `run-env` and `runWho`, and component tests: history readable while the app is stopped; old agent text; encrypted value sent and the plaintext absent from the request body; `reuses the run id only for unchanged input` (edited, removed and added again, dialog reopened); confirm masks; secret cleared after a start; both warnings; output no longer kept.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/lib/run-env.test.ts src/components/runs src/components/app-page` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** same command and `pnpm --dir web exec tsc -b` → PASS.
- [ ] **Step 5: Commit** `feat(web): command history and variables in the Commands tab`.

### Task 8: Runs page

**Files:**
- Create: `web/src/pages/runs.tsx`, `runs.test.tsx`
- Modify: `web/src/lib/routes.ts` (`RUNS_PATH = "/runs"`), `web/src/lib/nav.ts`, `web/src/routes.tsx`, `web/src/context/servers-context.tsx` (pages outside a server), their tests

**Interfaces:** consumes Task 7's `useRunHistory`, `run-row`, `runWho`.

Behaviour: as the spec's section 2 and sketch. `Running` (all live runs: every page is read) above `Earlier` (ended, `Load more`). Filters `?server=` and `?app=`; changing the server clears the app; the app list is the chosen server's, read with the existing get-apps route (the apps context holds only the active server's). An answer for filters that changed meanwhile is dropped. A refresh of `Earlier` re-reads the first page and merges it into the pages already loaded, by server, app and run id; a refresh of `Running` reads every live page into a fresh list and replaces the old one in one step. The server column shows only with more than one server. Stop calls the existing `stopRun` with the run's server; state is keyed by server, app and run id. A live run on an offline server reads `Running when the server went offline`, without Stop. Opening a run shows `RunOutputPanel` under its row. A line names the servers whose agent is too old. Empty: `No commands have run yet`. Nav item `Runs` with the `TerminalSquare` icon, placed after Inbox. Phone width: one column, Stop stays visible.

- [ ] **Step 1: Write failing tests:** both sections; stop on one of two runs with the same run id on two servers; filters from and to the URL; load more appends once, and a refresh keeps the loaded pages; 60 live runs all shown with Stop, and one of the second page that ended is gone after a refresh; a late answer for old filters ignored; offline live run; old-agent line; a `command_run` event re-reads.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/pages/runs.test.tsx src/routes.test.tsx src/lib/nav.test.ts` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** same command, `pnpm --dir web exec tsc -b`, `pnpm --dir web run lint` → PASS.
- [ ] **Step 5: Commit** `feat(web): runs page`.

### Task 9: Docs and end-to-end check

**Files:** Modify `CLAUDE.md` (App commands, MCP, Secret links, the x-winterflow block, the command list, the event list), `docs/` where app commands or secret links are described.

- [ ] **Step 1: Write the docs.** Replace what is no longer true: the API storing no run data, the disabled tab, "Secret parameters" as missing, `exec.get` and `exec.list` as the only reads. Commit `docs: command history and run variables`.
- [ ] **Step 2: Check by hand** on a throwaway standalone instance with real Docker (own port and data folder, removed afterwards): the spec's "Checks that prove it", plus an app with a custom `container_name`, the Runs page on phone width and in the dark theme, and a search of the data folder, log, database and Processes answer for a known secret value used both ways.
- [ ] **Step 3:** `make lint`; push; CI green.
