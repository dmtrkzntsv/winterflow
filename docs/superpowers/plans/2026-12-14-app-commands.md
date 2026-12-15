# App Commands Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Run a command inside a running container of an existing app from the web UI and MCP, as an asynchronous run (start, read output, stop), with commands declarable in `x-winterflow.commands` and limits in an agent-owned `settings.json`.

**Architecture:** Four new agent commands (`app.exec`, `exec.get`, `exec.stop`, `exec.list`) plus two general ones (`settings.get`, `settings.save`) ride the existing envelope. On the agent a run registry starts each run through the Docker Engine API on its unix socket (no CLI process per run), keeps records and capped output on disk, and stops runs with a pid-namespace helper container. The API adds routes, MCP tools, a `server_settings` cache table and a Commands tab; it never stores output.

**Tech Stack:** Go 1.27 (`net/http` over a unix socket, no Docker SDK), sqlc (SQLite + Postgres), chi route tables, go-sdk MCP, React 19 + Vite + shadcn/ui.

**Spec:** `docs/superpowers/specs/2026-12-14-app-commands-design.md` — read it first; this plan does not repeat its reasoning.

## Global Constraints

- Defaults / ceilings (minimum 1 each): timeout 300 s / 86400 s; output 1 MiB / 64 MiB; per app 5 / 50; per server 50 / 50.
- `exec.get` returns at most 256 KiB (262144 bytes) of raw output per call.
- Ended runs kept: newest 20 per app. Files 0600, replaced by rename.
- Stop: SIGTERM, SIGKILL after 10 s; failed kill retried every 60 s. Every Docker API call except the stream read has a 30 s deadline.
- Helper image `alpine:3.20`; marker env `WF_RUN_ID=<run_id>`.
- Docker args are `[]string`, never shell strings; app ids go through `filepath.Base`.
- Every server-addressed route checks org ownership (`webutil.RequireServerAccess`, the app handlers' `authorize`); tests assert 403.
- No per-app fork in polled paths; nothing polls while no run is open.
- Features reported by the agent: `exec`, `settings`.
- Run `make openapi` after route changes, `make sqlc` after queries/migrations; keep `.sql` ASCII; migration is `0025_server_settings.sql`, identical name in `sqlite/` and `pgsql/`.
- Local testing: only the unit tests of the packages a task touches and the web typecheck; full suites run in CI.
- Commit after each task; messages end with the repo's Co-Authored-By line.

## Review Focus

1. **A command that prints faster than it is read, past the cap.** Expected: old bytes dropped, offsets stay absolute, a poller sees `dropped_bytes` and never a re-read or a gap it is not told about. Test in Task 5 (`TestOutputDropsOldestKeepsOffsets`).
2. **A binary that does not exist in the container** (`argv: ["nope"]`). Expected: the run ends `exited` with the daemon's non-zero code and the error text in output, never exit 0 and never stuck `running`. Test in Task 6 (`TestRunMissingBinary`).
3. **Docker's connection dropping mid-run.** Expected: run stays `running`, is followed by inspect, record says output was lost, ends with the real exit code. Test in Task 6 (`TestRunSurvivesBrokenStream`).
4. **A parameter value that looks like an option or carries spaces** (`--admin`, `a b`). Expected: a whole-argument placeholder refuses a leading `-`; a value with spaces stays one argument. Test in Task 2 (`TestResolveArgvValues`).
5. **A hand-edited `settings.json` that does not parse, or holds 0 / huge values.** Expected: get answers defaults with a warning, save refuses and leaves the file; out-of-range values are clamped on read and refused on save. Test in Task 3 (`TestSettingsBadFile`).

---

## File Structure

| Path | Responsibility |
|---|---|
| `internal/domain/command/exec.go` (new) | exec + settings command types and payloads |
| `internal/domain/compose/xwinterflow/commands.go` (new) | parse `commands`, resolve argv |
| `internal/infra/agentsettings/` (new) | `settings.json` store |
| `internal/infra/dockerapi/` (new) | unix-socket Engine API client |
| `internal/infra/execrun/` (new) | run registry, output log, stop helper |
| `internal/infra/orchestrator/docker_compose/exec.go` (new) | glue: resolve app/service/declared command, guards |
| `internal/app/agent/dispatcher.go` | six handler registrations |
| `internal/infra/db/migrations/*/0025_server_settings.sql`, `sqlc/query/*/server_settings.sql`, `repository/serversettings/` (new) | cache table |
| `internal/domain/usecase/app/exec.go`, `settings.go` (new) | API-side dispatch, feature gate, mirror |
| `internal/app/web/handler/app/exec.go`, `handler/server/settings.go` (new) | routes |
| `internal/app/web/mcp/tools/exec.go` (new) | five MCP tools |
| `web/src/components/app-page/app-commands-tab.tsx`, `web/src/lib/argv.ts`, server settings section (new) | UI |

---

### Task 1: Command catalog

**Files:**
- Create: `internal/domain/command/exec.go`, `internal/domain/command/exec_test.go`
- Modify: `internal/domain/command/command.go` (constants, `OffBridge`)

**Interfaces — Produces:**

```go
const (
    TypeAppExec      Type = "app.exec"
    TypeExecGet      Type = "exec.get"
    TypeExecStop     Type = "exec.stop"
    TypeExecList     Type = "exec.list"
    TypeSettingsGet  Type = "settings.get"
    TypeSettingsSave Type = "settings.save"
)
const ( FeatureExec = "exec"; FeatureSettings = "settings" )

type RunStatus string // "starting","running","exited","timed_out","stopped","lost"

type Run struct {
    RunID, AppID, Service, Command string
    ContainerID, ExecID            string `json:",omitempty"` // agent-side, not sent to browsers
    Argv           []string
    User, Workdir  string
    Status         RunStatus
    ExitCode       *int
    StartedAt      time.Time
    EndedAt        *time.Time
    TimeoutSeconds int
    OutputBytes    int64   // total bytes the command wrote
    Truncated      bool    // oldest output dropped at the cap
    OutputLost     bool    // stream broke; later output missing
    StartedBy      string
    Error          string
} // json tags snake_case

type ExecRequest struct {
    AppID, RunID   string
    Command        string            // declared name, or ""
    Params         map[string]string
    Service        string
    Argv           []string
    User, Workdir  string
    TimeoutSeconds int
    StartedBy      string
}
func (r ExecRequest) Validate() error // app_id, run_id required; exactly one of Command or Service+Argv; argv ≤ 256 items, ≤ 64 KiB total; no NUL bytes

type ExecGetRequest struct{ AppID, RunID string; Offset int64; MaxBytes int }
type ExecGetResponse struct{ Run Run; Output string; NextOffset, DroppedBytes int64 }
type ExecStopRequest struct{ AppID, RunID string }
type ExecListRequest struct{ AppID string }
type ExecListResponse struct{ Runs []Run; Limits ExecSettings; RunningApp, RunningServer int }

type ExecSettings struct{ TimeoutSeconds int; OutputBytes int64; PerApp, PerServer int }
func DefaultExecSettings() ExecSettings          // 300, 1<<20, 5, 50
func (s ExecSettings) Validate() error           // each ≥ 1 and ≤ ceiling (86400, 64<<20, 50, 50)
type Settings struct{ Exec ExecSettings `json:"exec"` }
type SettingsGetRequest struct{}
type SettingsSaveRequest struct{ Exec *ExecSettings `json:"exec,omitempty"` }
type SettingsResponse struct{ Settings Settings; Warning string }
```

`OffBridge()` additionally returns true for `TypeAppExec` and `TypeExecStop`. `Detached()` is unchanged.

- [ ] **Step 1: Write failing tests** in `exec_test.go`: `TestExecRequestValidate` (table: missing ids; both `Command` and `Argv`; neither; NUL in argv; 257 args → errors; a valid raw and a valid declared request → nil), `TestExecSettingsValidate` (0 and ceiling+1 for each field fail; defaults pass), `TestOffBridgeExec` (`TypeAppExec.OffBridge()`, `TypeExecStop.OffBridge()` true; `TypeExecGet`, `TypeExecList`, `TypeSettingsGet` false).
- [ ] **Step 2:** `go test ./internal/domain/command/ -run 'Exec|OffBridge'` → FAIL (undefined).
- [ ] **Step 3: Implement** the types above.
- [ ] **Step 4:** same command → PASS.
- [ ] **Step 5: Commit** `feat(command): exec and settings command types`.

### Task 2: `x-winterflow.commands`

**Files:**
- Create: `internal/domain/compose/xwinterflow/commands.go`, `commands_test.go`
- Modify: `internal/domain/compose/xwinterflow/xwinterflow.go` (`Spec.Commands`, the allowed-keys set in `read`, call `readCommands`), `internal/domain/command/app.go` (`GetAppResponse.Commands []xwinterflow`-shaped DTO, see below)

**Interfaces — Produces:**

```go
type CommandParam struct{ Name, Description, Default, Pattern string; Required bool }
type DeclaredCommand struct {
    Name, Label, Description, Service, User, Workdir string
    Argv           []string
    TimeoutSeconds int  // 0 = server's
    Confirm        bool
    Params         []CommandParam // declaration order
}
// Spec gains: Commands []DeclaredCommand (sorted by name)
func (s Spec) Command(name string) (DeclaredCommand, bool)
// ResolveArgv checks values against the parameters and returns the argv to run.
func (c DeclaredCommand) ResolveArgv(values map[string]string) ([]string, error)
```

Rules (errors via the package's `invalid(field, ...)`): name `^[a-z][a-z0-9-]{0,63}$`; at most 50 commands; allowed keys `label, description, service, user, workdir, argv, timeout, confirm, parameters`; parameter keys `required, pattern, description, default`; parameter names `^[a-z][a-z0-9_]{0,63}$`; `service` must be a key of the compose files' `services`; `argv` non-empty list of strings; `timeout` a Go duration ≥ 1s; `pattern` through the existing `compilePattern`; every `{name}` in argv is a declared parameter and every parameter appears in argv; `label` ≤ 100 B, `description` ≤ 1000 B. `ResolveArgv`: unknown value name → error; missing required (no value, no default) → error; value fails pattern (matched whole) → error; value with a NUL → error; a value starting with `-` where the argument is exactly `{name}` → error; replacement is textual inside the one argument; an optional parameter with no value and no default substitutes `""`.

`command.GetAppResponse` gains `Commands []command.DeclaredCommand` (a JSON mirror struct in `command/app.go` with the same fields, filled by the orchestrator in Task 7; `command` must not import `xwinterflow`).

- [ ] **Step 1: Write failing tests:** `TestParseCommands` (the spec's `add-user` example parses to the struct above with `TimeoutSeconds: 120`), `TestParseCommandsErrors` (table, one per rule above, asserting the error names the field), `TestResolveArgvValues`:

```go
c := DeclaredCommand{Argv: []string{"occ", "user:add", "--display-name={display}", "{username}"},
    Params: []CommandParam{{Name: "username", Required: true, Pattern: "^[a-z0-9_-]{1,32}$"}, {Name: "display"}}}
got, err := c.ResolveArgv(map[string]string{"username": "ann", "display": "Ann B"})
// got == []string{"occ","user:add","--display-name=Ann B","ann"}, err == nil
_, err = c.ResolveArgv(map[string]string{"username": "--admin"})   // error
_, err = c.ResolveArgv(map[string]string{})                        // error: username required
_, err = c.ResolveArgv(map[string]string{"username":"ann","x":"1"}) // error: unknown
```

Also `TestParseBothModes` (ModeApp and ModeTemplate accept the block) and `TestParseWithoutCommands` (existing fixtures unchanged, `Commands` nil).
- [ ] **Step 2:** `go test ./internal/domain/compose/xwinterflow/ -run 'Command|ResolveArgv|ParseBoth|ParseWithout'` → FAIL.
- [ ] **Step 3: Implement** `readCommands(m *yaml.Node, services map[string]bool) error` and the methods.
- [ ] **Step 4:** `go test ./internal/domain/compose/xwinterflow/ ./internal/domain/...` → PASS (template detection and golden tests may need `commands` added where they list detected blocks; `template.Parse`'s `detected` gains `commands`).
- [ ] **Step 5: Commit** `feat(xwinterflow): declared commands`.

### Task 3: Agent settings store

**Files:**
- Create: `internal/infra/agentsettings/store.go`, `store_test.go`

**Interfaces — Produces:**

```go
type Store struct{ /* path, mu */ }
func New(dataDir string) *Store                       // {dataDir}/settings.json
func (s *Store) Get() (command.Settings, string)       // settings with defaults filled, warning ("" when fine)
func (s *Store) Exec() command.ExecSettings            // Get().Exec
func (s *Store) Save(in command.SettingsSaveRequest) (command.Settings, error)
```

Behaviour: missing file → defaults, no warning. Unparseable file → defaults + warning naming the file; `Save` then fails with an error naming the file and leaves it. `Get` clamps out-of-range values into [1, ceiling] with a warning. `Save` holds one mutex over read → merge → `Validate` → write temp + rename (0600); only the sections present in the request are replaced; top-level sections and keys the struct does not know are preserved (keep the file as `map[string]json.RawMessage`).

- [ ] **Step 1: Write failing tests:** `TestSettingsDefaults`, `TestSettingsSaveRoundTrip` (save `{Exec: &{600, 2<<20, 3, 10}}`, new `Store` on the same dir reads it, file mode 0600), `TestSettingsKeepsUnknownSections` (file `{"ingress":{"x":1},"exec":{"per_app":2}}`; after saving exec, `ingress` is byte-for-byte present and `Get().Exec.TimeoutSeconds == 300`), `TestSettingsBadFile` (file `{oops` → Get defaults + non-empty warning; Save error; file unchanged; file `{"exec":{"per_app":0,"per_server":9999}}` → Get gives 1 and 50 with a warning; `Save` with `PerApp: 0` errors and changes nothing), `TestSettingsConcurrentSaves` (20 goroutines; final file parses and equals one of the inputs).
- [ ] **Step 2:** `go test ./internal/infra/agentsettings/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** → PASS.
- [ ] **Step 5: Commit** `feat(agent): settings.json store`.

### Task 4: Docker socket client

**Files:**
- Create: `internal/infra/dockerapi/client.go`, `endpoint.go`, `stream.go`, `client_test.go`

**Interfaces — Produces:**

```go
var ErrNotUnixSocket = errors.New("docker endpoint is not a unix socket")
// ResolveEndpoint returns the socket path the docker CLI would use:
// DOCKER_HOST if set, else the current context's host (run reports
// `docker context inspect --format '{{.Endpoints.docker.Host}}'`, one fork).
func ResolveEndpoint(getenv func(string) string, run func(ctx context.Context, args ...string) (string, error)) (string, error)

type Client struct{ /* http.Client over the socket, version */ }
func New(socketPath string) *Client
func (c *Client) Ping(ctx context.Context) error // stores the daemon's API-Version header and uses it as is; below 1.40 is an error ("Docker is too old")
type ExecSpec struct{ Cmd, Env []string; User, WorkingDir string }
func (c *Client) FindServiceContainer(ctx context.Context, project, service string) (id string, err error) // running, label com.docker.compose.oneoff=False, lowest container-number; ErrNoContainer when none
func (c *Client) ExecCreate(ctx context.Context, containerID string, spec ExecSpec) (execID string, err error)
// ExecStart copies demultiplexed stdout+stderr to w in arrival order until the stream ends.
func (c *Client) ExecStart(ctx context.Context, execID string, w io.Writer) error
type ExecState struct{ Running bool; ExitCode int; Found bool }
func (c *Client) ExecInspect(ctx context.Context, execID string) (ExecState, error) // 404 → Found false, nil error
func (c *Client) ContainerRunning(ctx context.Context, id string) (bool, error)     // 404 → false
var ErrNoContainer = errors.New("no running container")
```

Notes that the signatures do not settle: `ExecStart` posts `{"Detach":false,"Tty":false}` with `Connection: Upgrade` / `Upgrade: tcp` and must handle both a `101` hijacked connection and a `200` streamed body; frames are an 8-byte header (byte 0 stream type, bytes 4-7 big-endian length), payload copied with `io.CopyN`, a frame length over 16 MiB is an error; non-2xx/101 responses return an error carrying the daemon's `message`. `Ping`, find, create, inspect each run under a 30 s deadline added inside the client when the caller's ctx has none sooner.

- [ ] **Step 1: Write failing tests** against a fake daemon (`net.Listen("unix", t.TempDir()+"/d.sock")` + `http.Server`): `TestResolveEndpoint` (table: `DOCKER_HOST=unix:///run/user/1000/docker.sock` → that path; unset + context `unix:///var/run/docker.sock`; `tcp://1.2.3.4:2375` → `ErrNotUnixSocket`; `ssh://` → `ErrNotUnixSocket`), `TestPingVersion` (daemon `API-Version: 1.41` → requests use `/v1.41/`; `1.57` → `/v1.57/`; `1.39` → error), `TestFindServiceContainer` (filters JSON carries both labels; picks number 1 of two; none → `ErrNoContainer`), `TestExecCreateSendsSpec` (body has `AttachStdout`, `AttachStderr` true, `AttachStdin`, `Tty` false, `Env`, `User`, `WorkingDir`, `Cmd`), `TestExecStartDemux` (fake writes frames stdout "a", stderr "b", stdout "c" then closes → writer got "abc"; a truncated frame → `io.ErrUnexpectedEOF`; both the 101 and the 200 path), `TestExecInspect` (running, exited 3, 404).
- [ ] **Step 2:** `go test ./internal/infra/dockerapi/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** → PASS.
- [ ] **Step 5: Commit** `feat(agent): Docker Engine API client over the unix socket`.

### Task 5: Run records and output log

**Files:**
- Create: `internal/infra/execrun/store.go`, `output.go`, `store_test.go`, `output_test.go`

**Interfaces — Produces:**

```go
// output.go — capped log with absolute offsets, two rotating segment files.
type Output struct{ /* dir, runID, cap */ }
func OpenOutput(dir, runID string, capBytes int64) (*Output, error)
func (o *Output) Write(p []byte) (int, error)   // never fails the caller for being over cap
func (o *Output) Total() int64                  // bytes ever written
func (o *Output) Truncated() bool
func (o *Output) Close() error
// ReadOutput works on a closed or live log. It returns up to max raw bytes from
// offset (or from the first byte still held), cut back to a UTF-8 boundary when
// the data is valid UTF-8, invalid bytes replaced with U+FFFD in the string.
func ReadOutput(dir, runID string, offset int64, max int) (out string, next, dropped int64, err error)

// store.go — records on disk: {dataDir}/exec/<app>/<run>.json
type Store struct{ /* dir */ }
func NewStore(dataDir string) *Store
func (s *Store) Put(r command.Run) error                 // temp + rename, 0600
func (s *Store) Get(appID, runID string) (command.Run, bool, error)
func (s *Store) List(appID string) ([]command.Run, error) // newest first
func (s *Store) All() ([]command.Run, error)              // every app, for the start sweep
func (s *Store) Prune(appID string, keepEnded int) error  // removes records + logs beyond the newest keepEnded ended runs
func (s *Store) RemoveApp(appID string) error
func (s *Store) Dir(appID string) string
```

Segment scheme: segment size = cap/2 (min 4 KiB); when the active segment is full it becomes the old one and the previous old one is deleted; held bytes are therefore between cap/2 and cap. `dropped` = max(0, firstHeld − offset). `appID` and `runID` pass through `filepath.Base`; a `runID` not matching `^[A-Za-z0-9-]{8,64}$` is an error.

- [ ] **Step 1: Write failing tests:** `TestOutputDropsOldestKeepsOffsets` (cap 8 KiB; write 20 KiB of numbered lines; `Total()==20480`, `Truncated()`; `ReadOutput(offset 0)` → `dropped > 0`, `next-len(out) == dropped`, text starts exactly at a segment boundary's byte; reading in a loop from `next` until `next == Total()` concatenates to the last held bytes with no gap or repeat), `TestReadOutputChunkAndUTF8` (write "héllo" ×N; `max` cutting inside `é` returns a chunk ending before it; invalid byte 0xff comes out as U+FFFD while offsets advance by raw bytes), `TestReadOutputPastEnd` (offset > total → empty, `next == total`, no error), `TestStoreRoundTripAndPrune` (25 ended + 2 running runs; `Prune(app, 20)` leaves 22 records, the running ones kept, logs of pruned runs gone), `TestStoreRejectsBadIDs` (`"../x"`), file modes 0600.
- [ ] **Step 2:** `go test ./internal/infra/execrun/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** → PASS.
- [ ] **Step 5: Commit** `feat(agent): exec run records and capped output log`.

### Task 6: Run registry (start, watch, timeout, stop, sweep)

**Files:**
- Create: `internal/infra/execrun/registry.go`, `kill.go`, `registry_test.go`

**Interfaces:**
- Consumes: `dockerapi.Client` methods (through the `Engine` interface below), `execrun.Store`, `execrun.Output`, `command.Run`, `command.ExecSettings`.
- Produces:

```go
type Engine interface {
    FindServiceContainer(ctx context.Context, project, service string) (string, error)
    ExecCreate(ctx context.Context, containerID string, spec dockerapi.ExecSpec) (string, error)
    ExecStart(ctx context.Context, execID string, w io.Writer) error
    ExecInspect(ctx context.Context, execID string) (dockerapi.ExecState, error)
    ContainerRunning(ctx context.Context, id string) (bool, error)
}
// Killer ends every process in containerID whose environment has WF_RUN_ID=runID.
// gone is true when none is left (or the container is not running).
type Killer func(ctx context.Context, containerID, runID string) (gone bool, err error)

var (
    ErrLimitApp    = errors.New("this app already runs its limit of commands")
    ErrLimitServer = errors.New("the server already runs its limit of commands")
    ErrNoRun       = errors.New("no such run")
    ErrStillAlive  = errors.New("the command could not be stopped; it is still running")
)

type StartInput struct {
    Run     command.Run       // RunID, AppID, Service, Command, Argv, User, Workdir, StartedBy, TimeoutSeconds (requested, 0 = default)
    Project string            // compose project name
    Limits  command.ExecSettings
    Hold    func() (release func(), err error) // beginOp for the run's life; nil in tests
}
type Registry struct{ /* ... */ }
func NewRegistry(life context.Context, store *Store, eng Engine, kill Killer, log *logger.Logger) *Registry
func (g *Registry) Start(ctx context.Context, in StartInput) (command.Run, error)
func (g *Registry) Get(appID, runID string, offset int64, max int) (command.ExecGetResponse, error)
func (g *Registry) Stop(ctx context.Context, appID, runID string) (command.Run, error)
func (g *Registry) List(appID string) (runs []command.Run, runningApp, runningServer int, err error)
func (g *Registry) Forget(ctx context.Context, appID string) // close to the app, stop its runs, remove its folder
func (g *Registry) Sweep(ctx context.Context)                 // call once at agent start
func (g *Registry) Live() []command.Run                       // for agent.update's refusal message

// DockerKiller builds the helper: docker run --rm --pid=container:<id> --network none
// --cap-drop ALL --cap-add KILL --cap-add SYS_PTRACE --cap-add DAC_READ_SEARCH alpine:3.20 sh -c <script> wf-kill <runID>
// ("wf-kill" fills $0, so the run id is $1 in the script)
func DockerKiller(run func(ctx context.Context, args []string) ([]byte, error)) Killer
```

Behaviour the tests pin (constants are package vars so tests shorten them: `termGrace = 10s`, `retryEvery = 60s` (first retry; doubles to `retryMax = 30m`), `inspectEvery = 3s`, `startBound = 30s`, `keepEnded = 20`, `chunkMax = 262144`):

- `Start`: under the registry mutex — a known `RunID` returns its record (no second process); app closed by `Forget` → error; count live runs → `ErrLimitApp` / `ErrLimitServer`; reserve the slot. Then `Hold()`, `FindServiceContainer`, effective timeout = `Limits.TimeoutSeconds`, lowered to `Run.TimeoutSeconds` when that is > 0 and smaller; `Put` record `starting` with `ContainerID`; `ExecCreate` with `Env: ["WF_RUN_ID="+id]`; `Put` with `ExecID`; status `running`; spawn the watcher on `life` ctx; return. Any failure before the watcher starts frees the slot, releases the hold and returns the error; a record already written by then is rewritten as `lost` with `Error` set.
- Watcher: `ExecStart` into the `Output`. When it returns (nil or error) loop `ExecInspect` every `inspectEvery` until `!Running`: `Found` → `exited` with the code; not found or container not running → `lost`. A stream error while the exec is still running sets `OutputLost` and keeps following. Timeout timer: on expiry call the killer; `gone` → `timed_out`; not gone → stay `running`, retry every `retryEvery`. On end: close output, record `OutputBytes`/`Truncated`, `Put`, release hold, free slot, `Prune(app, keepEnded)`.
- `Stop`: unknown → `ErrNoRun`; already ended → the record; else killer (TERM, wait up to `termGrace`, KILL inside the helper script); `gone` → mark `stopped` (the watcher sees a `stopping` flag and writes `stopped` instead of `exited`); not gone → `ErrStillAlive`, run unchanged.
- `Get`: record + `ReadOutput(offset, min(max, chunkMax) or chunkMax when max ≤ 0)`; `Run.ContainerID`/`ExecID` cleared in every outward answer (`Get`, `List`, `Start`, `Stop`).
- `Sweep`: for each stored `starting`/`running` run: container not running → `lost`; else killer; `gone` → `lost`; not gone → re-adopt as live (holds a slot, retried every `retryEvery`, no output capture).
- **A killer's "gone" never decides a status by itself** (a helper that cannot read `environ` also finds nothing). After the killer returns, `ExecInspect`: only `Running == false` (or exec/container not found) lets the run become `stopped` / `timed_out` / swept-`lost`; killer gone but the exec still running is treated as not gone (`ErrStillAlive` for a stop, retry for a timeout or sweep).
- Retries of a failed kill back off: 1, 2, 4 ... minutes, capped at 30 (one `docker run` each), for as long as the run is live.
- `Forget` and `Sweep` ask `ContainerRunning` over the socket first and skip the helper when the container is gone; `Forget`'s whole work is bounded at 30 s.
- Killer script (exact, passed as one `sh -c` argument, run id as `$1`): for each `/proc/[0-9]*` whose `environ` (NUL→newline) has the exact line `WF_RUN_ID=$1` and is not the helper itself, `kill -TERM`; poll once a second up to 10 times; `kill -KILL` what remains; exit 0 when none remain, 3 when some do. `DockerKiller` maps exit 0 → gone, 3 → not gone, a "No such container"/"is not running" stderr → gone, anything else → error.

- [ ] **Step 1: Write failing tests** with a fake `Engine` and `Killer` (channels control when the fake stream ends): `TestRunLifecycle` (start → `running`; fake writes "hi", ends, inspect exit 0 → `exited`, code 0, `Get` output "hi", `next == 2`), `TestRunMissingBinary` (stream carries `exec: "nope": executable file not found`, inspect exit 127 → `exited` 127, text in output), `TestRunSurvivesBrokenStream` (stream returns `io.ErrUnexpectedEOF`, inspect says running twice then exit 5 → `OutputLost`, `exited` 5), `TestRunLost` (inspect `Found:false` → `lost`), `TestDuplicateRunID` (second `Start` returns the first record; `ExecCreate` called once), `TestLimits` (per app 1 → second start `ErrLimitApp`; per server 1 with two apps → `ErrLimitServer`; slot freed after end), `TestTimeoutKills` (timeout 1 with shortened clock → killer called with the container and run id → `timed_out`; killer reporting not-gone → still `running`, killer called again after `retryEvery`, slot still held), `TestRequestTimeoutOnlyShortens` (limits 300, request 600 → record 300; request 60 → 60), `TestStop` (gone → `stopped`; not gone → `ErrStillAlive` and `running`; ended run → record, killer not called; unknown → `ErrNoRun`), `TestStopKillerGoneButExecRunning` (killer returns gone, inspect still `Running` → `ErrStillAlive`, status `running`), `TestKillRetryBacksOff` (intervals 1×, 2×, 4× of the shortened `retryEvery`, never above `retryMax`), `TestForgetSkipsHelperWhenContainerGone` (killer not called), `TestHoldHeldForLife` (release called exactly once, after end; `Hold` error fails the start and frees the slot), `TestForget` (live run stopped, folder removed, later `Start` for the app errors until a new registry), `TestSweep` (stored `running` with container gone → `lost`; killer gone → `lost`; killer not gone → counted in `List`'s `runningServer`), `TestPruneKeeps20`, `TestOutwardRecordsHideIDs`, `TestDockerKillerArgs` (the `[]string` passed to `run` ends `"alpine:3.20", "sh", "-c", <script>, "wf-kill", <runID>`, with the flags above before the image; exit codes mapped as above).
- [ ] **Step 2:** `go test ./internal/infra/execrun/` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test -race ./internal/infra/execrun/` → PASS.
- [ ] **Step 5: Commit** `feat(agent): exec run registry with timeout, stop and restart sweep`.

### Task 7: Agent wiring

**Files:**
- Create: `internal/infra/orchestrator/docker_compose/exec.go`, `exec_test.go`, `exec_docker_test.go`
- Modify: `internal/infra/orchestrator/docker_compose/repository.go` (fields `exec *execrun.Registry`, `settings *agentsettings.Store`; `forgetApp`), `restore.go` (`beginOp`, `beginUpdate`), `lifecycle.go` (`GetApp` fills `Commands`), `internal/app/agent/dispatcher.go` (six `handle` lines), `cmd/agent/main.go` and `internal/infra/bootstrap/standalone.go` (features `exec`, `settings`; build the client, registry, store; call `Sweep`)

**Interfaces:**
- Consumes: Tasks 1-6.
- Produces (on `*Repository`):

```go
func (r *Repository) ExecApp(ctx context.Context, in command.ExecRequest) (command.Run, error)
func (r *Repository) ExecGet(ctx context.Context, in command.ExecGetRequest) (command.ExecGetResponse, error)
func (r *Repository) ExecStop(ctx context.Context, in command.ExecStopRequest) (command.Run, error)
func (r *Repository) ExecList(ctx context.Context, in command.ExecListRequest) (command.ExecListResponse, error)
func (r *Repository) GetSettings() command.SettingsResponse
func (r *Repository) SaveSettings(in command.SettingsSaveRequest) (command.SettingsResponse, error)
var ErrRunsLive = errors.New("commands are running") // agent.update / restore refusal; message lists run ids
var ErrExecUnavailable                                 // docker endpoint is not a unix socket
```

`ExecApp`: `Validate`; app must exist; for a declared command read the app's compose files (`appComposeFiles` + `recipe.DecodeFiles`/`xwinterflow.Parse(ModeApp, ...)`, the same files compose runs with), `Command(name)` → `ResolveArgv(Params)`, taking `Service`, `User`, `Workdir`, `TimeoutSeconds` from the declaration; for a raw request the service must be a key of the compose files' `services`. Project name = `projectName(appID)` (`operations.go`), the value `composeArgsWith` passes as `--project-name`. `Hold` = `r.beginOp(appID)`. Limits = `r.settings.Exec()`.

Guards in `restore.go`: `beginOp` is left as it is (saves, starts and reloads must not change). Add `beginExec(appID string) (end func(), err error)`: under `restoreMu`, `ErrAgentUpdating` when `r.updating`, `ErrRestoring` when the app is being restored, else `r.ops[appID]++` and `r.execLive++`, undone by `end`. `Hold` = `r.beginExec`. `beginUpdate` additionally refuses with `ErrRunsLive` (message lists `r.exec.Live()` run ids) when `r.execLive > 0`. `beginRestore` already refuses while `r.ops[appID] > 0` (`ErrAppBusy`), which now covers a live run: only a test is added.

`forgetApp` calls `r.exec.Forget(ctx, appID)` (bounded 30 s) before the other prunes. `GetApp` copies `Spec.Commands` into `GetAppResponse.Commands` (nil-safe for git-sourced apps: parse the repo's compose file as the existing variables path does).

- [ ] **Step 1: Write failing tests** (`exec_test.go`, fake `Engine` injected into the registry): `TestExecAppDeclared` (an app whose compose has the `add-user` command; request `{Command:"add-user", Params:{username:"ann"}}` → the fake's `ExecCreate` got `Cmd` resolved, `User: "www-data"`, project = the app's compose project), `TestExecAppRaw` (unknown service → error naming it), `TestExecRefusedDuringRestore`, `TestExecRefusedDuringUpdate`, `TestUpdateRefusedWhileRunLive` (error text contains the run id), `TestRestoreRefusedWhileRunLive`, `TestForgetAppStopsRuns`, `TestGetAppListsCommands`; dispatcher test: each of the six types is registered. `exec_docker_test.go` (gated exactly like `backup_docker_test.go` in the same package, so it runs wherever that one runs, CI included): `TestExecDockerRunStopTimeout` — compose project with `alpine:3.20` `sleep 600` as uid 1000; run `["sh","-c","echo out; echo err 1>&2; exit 3"]` → `exited` 3, output contains both lines; run `["sleep","300"]` then `ExecStop` → `stopped` and `docker top` shows no `sleep 300`; run `["sleep","300"]` with timeout 2 → `timed_out`.
- [ ] **Step 2:** `go test ./internal/infra/orchestrator/docker_compose/ -run 'Exec|Forget|GetAppLists|Refused' ./internal/app/agent/` → FAIL.
- [ ] **Step 3: Implement.** In both binaries: resolve the endpoint once (`dockerapi.ResolveEndpoint`), on `ErrNotUnixSocket` leave `r.exec` nil (every exec method returns `ErrExecUnavailable`, feature `exec` not reported); otherwise `Ping` (failure logged, retried lazily on first use), `NewRegistry(lifeCtx, ...)`, `go registry.Sweep(lifeCtx)`.
- [ ] **Step 4:** the same `go test` → PASS; then `go test ./internal/infra/orchestrator/docker_compose/ -run TestExecDocker -v` on a machine with docker → PASS (not skipped).
- [ ] **Step 5: Commit** `feat(agent): app.exec, exec.* and settings.* commands`.

### Task 8: API — settings cache, usecases, routes

**Files:**
- Create: `internal/infra/db/migrations/{sqlite,pgsql}/0025_server_settings.sql`, `internal/infra/db/sqlc/query/{sqlite,pgsql}/server_settings.sql`, `internal/infra/db/repository/serversettings/{repo,sqlite,pgsql}.go` + `repo_test.go`, `internal/domain/usecase/app/exec.go`, `settings.go` + tests, `internal/app/web/handler/app/exec.go` + test, `internal/app/web/handler/server/settings.go` + test
- Modify: `internal/domain/port/` (new `ServerSettingsRepository`), `internal/infra/db/sqlc/shapes_test.go`, `internal/infra/bootstrap/` (`Deps.ServerSettingsRepository`, `indexsync.go`: `newSettingsSync`), `internal/app/web/handler/app/routes.go`, `handler/server/routes.go`, `handler/notification/routes.go` (`api.EventPayload` entries), `internal/domain/usecase/app/usecase.go` (`CheckSave` feature gate), `internal/domain/usecase/rollouts/upgrade.go` (skip), `internal/infra/db/repository/server/repo.go` + its queries (`SaveCapabilities`), `internal/app/web/contract/` (tests + probes), `api/openapi.yaml` (generated)

**Interfaces — Produces:**

```sql
CREATE TABLE server_settings (
  server_id  VARCHAR(36) NOT NULL PRIMARY KEY REFERENCES servers(id) ON DELETE CASCADE,
  settings   TEXT NOT NULL,          -- JSON as the agent answered
  updated_at TIMESTAMP NOT NULL
);
-- queries: UpsertServerSettings, GetServerSettings
-- column types and the foreign key follow 0011_server_storages.sql for each engine
```

```go
// port
type ServerSettingsRepository interface {
    Put(ctx context.Context, serverID string, settings command.Settings) error
    Get(ctx context.Context, serverID string) (settings command.Settings, updatedAt time.Time, ok bool, err error)
}
// usecase (appuc.UseCase; Deps gains ServerSettings port.ServerSettingsRepository)
var ErrAgentTooOld = model.Rejected("update the server's agent to use this") // 400 class
func (uc *UseCase) RunCommand(ctx context.Context, userID, serverID string, req command.ExecRequest, observe Observer) (requestID, runID string, err error) // fills RunID (uuid) and nothing else
func (uc *UseCase) GetRun(ctx context.Context, userID, serverID string, req command.ExecGetRequest, quiet bool) (string, error) // quiet: result not published to SSE
func (uc *UseCase) StopRun(ctx context.Context, userID, serverID string, req command.ExecStopRequest, observe Observer) (string, error)
func (uc *UseCase) ListRuns(ctx context.Context, userID, serverID, appID string, observe Observer) (string, error)
func (uc *UseCase) CachedSettings(ctx context.Context, serverID string) (command.Settings, *time.Time, error) // defaults + nil when never reported
func (uc *UseCase) SaveSettings(ctx context.Context, userID, serverID string, req command.SettingsSaveRequest) (string, error)
func (uc *UseCase) SyncSettings(ctx context.Context, userID, serverID string) (string, error) // settings.get; result mirrored
```

Routes (all `Auth: api.User`, ownership via the existing `authorize`/`RequireServerAccess`):

| Method, path | Body / query | Answer |
|---|---|---|
| `POST /api/v1/app/exec/run` | `server_id, app_id, command?, params?, service?, argv?, user?, workdir?, timeout_seconds?` | 202 `{request_id, run_id}` |
| `POST /api/v1/app/exec/get-run` | `server_id, app_id, run_id, offset` | 202 `{request_id}`; SSE result `ExecGetResponse` |
| `POST /api/v1/app/exec/stop-run` | `server_id, app_id, run_id` | 202 `{request_id}` |
| `GET /api/v1/app/exec/get-runs` | `server_id, app_id` | 202 `{request_id}`; SSE result `ExecListResponse` |
| `GET /api/v1/server/get-settings` | `server_id` | 200 `{settings, updated_at}` from the cache |
| `POST /api/v1/server/update-settings` | `server_id, exec` | 202 `{request_id}` |

Rules: the API does not check a declared command's parameter values (it holds no copy of the app's files); the UI checks them from `app.get`'s `commands` and the agent's check decides. Every exec usecase and `SaveSettings` checks the server's feature (`exec` / `settings`) through `Servers` and answers `ErrAgentTooOld` without it. `started_by` is set by the handler: `"ui:"+<user email>`; MCP sets its own (Task 9) — the request body cannot set it. `SaveSettings` validates with `ExecSettings.Validate` first (400). Results of `settings.get` / `settings.save` (`OnResult`, success only) `Put` the mirror from the agent's `SettingsResponse.Settings`. `newSettingsSync` in `indexsync.go` follows `newStorageSync` with `(*appuc.UseCase).SyncSettings`, added to the `indexSyncs` list in both bootstraps; an agent without the command answers an error and the sync settles, as the type's comment describes. `CheckSave`: when the compose files' parsed spec has `len(Commands) > 0` and the server lacks `exec` → `ErrAgentTooOld` (applies to template instance renders too, which go through `CheckSave`). `rollouts/upgrade.go`: an instance whose upgrade fails with `ErrAgentTooOld` is skipped like `ErrNeedsValues`. `SaveCapabilities` (one caller, `bootstrap/events.go`, always passing the agent's whole reported map): inside its transaction, features of the server absent from the map are set disabled (a new query in both `sqlc/query` dirs); a nil map therefore disables all, which is what an agent reporting none means. `cmdresult` is used only by MCP tools (REST dispatches never pass through it), so nothing changes there: Task 9 simply does not track `exec.get`.

- [ ] **Step 1: Write failing tests:** repo `TestServerSettingsPutGet` (upsert twice, second wins; unknown server → ok false; deleted server → row gone) via `dbtest.Open`; usecase `TestRunCommandNeedsFeature`, `TestRunCommandAssignsRunID` (dispatched payload has a uuid `RunID`, returned equal), `TestSaveSettingsValidates` (per_app 0 → rejected, nothing dispatched), `TestSettingsResultMirrors` (fake dispatcher delivers a `SettingsResponse` → repo has it), `TestCheckSaveRefusesCommandsOnOldAgent`, `TestGetRunQuietNotPublished`; rollouts `TestUpgradeSkipsAgentTooOld`; server repo `TestSaveCapabilitiesClearsMissingFeatures` (save `{exec:true}`, then `{}` → `exec` reads false; a feature still reported stays true); handler tests: 403 for another org's server on all six routes, 202 body shape of `exec/run` includes `run_id`, `get-settings` answers defaults with `updated_at: null` before any report, `started_by` from the body is ignored; contract tests: happy path for each route plus `probes` entries for the POST bodies; `TestOpenAPIUpToDate`.
- [ ] **Step 2:** `go test ./internal/infra/db/repository/serversettings/ ./internal/domain/usecase/app/ ./internal/domain/usecase/rollouts/ ./internal/infra/db/repository/server/ ./internal/app/web/handler/app/ ./internal/app/web/handler/server/` → FAIL.
- [ ] **Step 3: Implement**; `make sqlc`; `make openapi`.
- [ ] **Step 4:** the same packages plus `go test ./internal/app/web/contract/ ./internal/infra/db/sqlc/ ./internal/app/web/api/...` → PASS; `make sqlc-check` clean.
- [ ] **Step 5: Commit** `feat(api): app command routes and server settings cache`.

### Task 9: MCP tools

**Files:**
- Create: `internal/app/web/mcp/tools/exec.go`, `exec_test.go`
- Modify: `internal/app/web/mcp/tools/tools.go` (register `t.exec(s)`), `results.go` (description mentions runs), `docs/mcp-setup.md` (tool list)

**Interfaces:**
- Consumes: Task 8's usecase methods; `t.dispatch`, `t.appTarget`, `readOnly`, `add` from the package.
- Produces tools:

| Tool | Input | Answer |
|---|---|---|
| `list_app_commands` (read-only) | `server_id, app_id` | `{commands: [...], limits, running}` from `get_app`'s `commands` + `exec.list` |
| `run_app_command` | `server_id, app_id`, and `command` + `params` or `service` + `argv`, optional `user, workdir, timeout_seconds` | starts, then follows the run for the rest of the 50 s: `{run: {...}, output, next_offset, dropped_bytes}`; a run still going answers `status: "running"` with the `run_id` |
| `get_app_command_run` (read-only) | `server_id, app_id, run_id, offset?` | same shape; waits up to 50 s for new output or the end |
| `stop_app_command_run` | `server_id, app_id, run_id` | the run |
| `list_app_command_runs` (read-only) | `server_id, app_id` | runs, limits, counts |

`get_app_command_run`'s wait is a loop in the tool: `GetRun(..., quiet=true)` every 2 s (a package var) awaiting each result through the reply path directly (not `t.Results`), returning as soon as `output != ""` or the run's status is not `running`/`starting`, or at 50 s with what it has. `started_by` = `"mcp:"+<OAuth client name, else token name, else "session">`. Tool descriptions state: output is raw and may contain secrets the app prints; read until the run has ended and `next_offset == run.output_bytes`; a retry of `run_app_command` after an unknown outcome should first call `list_app_command_runs`.

- [ ] **Step 1: Write failing tests** on the package's harness (`harness_test.go`): `TestRunAppCommandDeclared` (payload dispatched as `app.exec` with `Command`, `Params`, `StartedBy` prefixed `mcp:`), `TestRunAppCommandRawArgv`, `TestRunAppCommandBothFormsRejected`, `TestGetRunWaitsForOutput` (fake agent answers empty twice then "hi" → one tool call returns "hi"; no `command_results` row for `exec.get`), `TestGetRunReturnsAtEnd` (status `exited`, empty output → returns at once), `TestExecToolsCheckOwnership` (another org's server → the package's not-found/forbidden answer for all five), `TestExecToolsOldAgent` ("update the server's agent").
- [ ] **Step 2:** `go test ./internal/app/web/mcp/... -run 'Command|GetRun|ExecTools'` → FAIL.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test ./internal/app/web/mcp/...` → PASS.
- [ ] **Step 5: Commit** `feat(mcp): app command tools`.

### Task 10: Web UI

**Files:**
- Create: `web/src/lib/argv.ts` + `argv.test.ts`, `web/src/components/app-page/app-commands-tab.tsx` + `.test.tsx`, `web/src/components/app-page/run-output-panel.tsx`, `web/src/components/server-settings/commands-settings.tsx` + `.test.tsx`
- Modify: `web/src/pages/app-details.tsx` (the tab), `web/src/pages/server-settings.tsx` (the `Section`), the API client module the other app tabs use (follow `app-logs-tab.tsx`'s imports) for the six calls and their SSE result types

**Interfaces — Produces:**

```ts
// argv.ts — shell-like quoting only: whitespace splits, '...' literal, "..." with \" and \\ escapes, backslash escapes the next char outside quotes.
export function splitArgv(line: string): { argv: string[] } | { error: string } // error: "unclosed quote"
```

Behaviour: the tab follows the spec's sketch (Declared list, "Run a command" box with a service select and a command line, Runs list). "Run…" opens a form built from the command's `params` (required marked, `description` as help text, `default` prefilled, `pattern` shown as a hint and checked on submit) and a confirm step when `confirm`. Below the command line the parsed argv is shown as separate chips before Run is enabled. A started run opens `run-output-panel`: it calls `get-run` with its `next_offset`, appends `output`, shows a "… N bytes dropped" marker when `dropped_bytes > 0`, and repeats every 2 s while the panel is open, the document is visible, and (the run is `starting`/`running` or `next_offset < run.output_bytes`). Stop calls `stop-run` and surfaces the agent's error text on failure. ANSI escape sequences are stripped. The header line reads "Timeout {n} · {running} of {per_app} running" from `get-runs`. The tab is disabled with a hint when the app has no running container ("Start the app to run commands") or the server lacks the `exec` feature ("Update the server's agent to run commands"). `commands-settings` loads `get-settings`, edits the four values (timeout in minutes, output in MiB) with the ceilings as input max, saves through `update-settings`, is read-only with "Server is offline" while the server is offline, and shows "as of {updated_at}".

- [ ] **Step 1: Write failing tests:** `argv.test.ts` — `splitArgv('php occ user:add "Ann B" it\\'s')` → `["php","occ","user:add","Ann B","it's"]`; `'a  b'` → two args; `'say "x'` → error; `''` → `{argv: []}`; `'$HOME | ls *'` → `["$HOME","|","ls","*"]` (nothing expanded). `app-commands-tab.test.tsx` — declared command with a required param: Run disabled until filled; submitting posts `{command, params}`; free-form posts `{service, argv}`; old agent → hint and no Run button; a run row with status `running` shows Stop. `run-output-panel` — polls again after a `running` result, stops after `exited` with `next_offset == output_bytes`, keeps reading when `exited` but `next_offset < output_bytes`, does not poll while `document.hidden`. `commands-settings.test.tsx` — values over the ceiling are not submittable; offline → inputs disabled.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/lib/argv.test.ts src/components/app-page/app-commands-tab.test.tsx src/components/server-settings/commands-settings.test.tsx` → FAIL.
- [ ] **Step 3: Implement**, using existing `components/ui` parts and the `Section` component; no new dependency.
- [ ] **Step 4:** the same vitest command → PASS; `pnpm --dir web exec tsc -b` and `pnpm --dir web run lint` clean.
- [ ] **Step 5: Commit** `feat(web): Commands tab and command settings`.

### Task 11: Docs and end-to-end check

**Files:**
- Modify: `CLAUDE.md` (command surface paragraph; a new **App commands** paragraph: socket client, registry files, stop helper, limits, `settings.json` + `server_settings`, the known env-scrub limit; `OffBridge` list; features), `AGENTS.md` if it lists commands, `docs/mcp-setup.md`, `.env.example` (comment under `DOCKER_HOST`/docker settings: runs need a unix-socket endpoint; no new variable)

- [ ] **Step 1:** Write the doc changes.
- [ ] **Step 2: Manual check** on a standalone build (`make build`, a throwaway data dir and port): create an app from `alpine:3.20` `sleep infinity` with a declared command `hello: {service: app, argv: [echo, "hi {who}"], parameters: {who: {required: true}}}`; in the UI run it with `who=there` → output `hi there`, exit 0; run `sleep 300` free-form and Stop → `stopped`; set timeout to 1 minute in settings and run `sleep 300` → `timed_out` after a minute; restart the binary mid-run → the run reads `lost` and `docker top` shows no stray `sleep`. Note the outcome of each in the PR description.
- [ ] **Step 3:** `make lint` → clean.
- [ ] **Step 4: Commit** `docs: app commands`; push the branch and open a draft PR so CI runs the full suites (`go test ./...`, `make test-pg`, web tests, diffcov); fix until green.
