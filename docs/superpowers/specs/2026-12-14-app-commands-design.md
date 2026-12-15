# App commands: run a command inside an app's container

Date: 2026-12-14. Status: draft for approval.

## Intent

Many apps ship a CLI for maintenance (`php artisan migrate`, `occ user:add`,
`rails db:seed`). Today the owner has to SSH into the server and type
`docker compose exec` by hand. They want to run such commands from the web UI
and let an AI agent run them through MCP, on a server that is theirs: limits
exist to protect a small box from runaway processes, not to restrict the owner.

## Goals

- Run a command in a running service container of an existing app, from the
  UI and from MCP, without a shell on the server.
- The run is asynchronous: starting it answers a `run_id`; output and status
  are read with a separate call; a run can be stopped.
- Apps and templates can declare named commands in `x-winterflow.commands`;
  the UI shows them as buttons and forms, MCP lists them.
- A command that never exits (a daemon) cannot run forever or pile up: a
  timeout, an output cap and parallel-run limits, all set per server in the UI.

## Non-goals

- An interactive terminal (PTY, stdin, resize). Decided against for now; a
  command that prompts for input gets a closed stdin and fails or exits.
- Secret parameters (a password typed into a command form).
- Running a command in a fresh one-off container (`compose run`).
- Moving large data (database dumps) through command output; that is the
  backup pipeline's job.
- Run records or output in the API's database; they live on the agent
  only. (Settings are mirrored there as a cache.)
- Moving the agent's existing env options (backup retention, port range,
  metrics, ingress) into `settings.json`: wanted, but a separate design
  after this one. This work builds the store, commands, mirror and page
  that it will extend.

## Anti-goals

- A stop button that leaves the process running inside the container.
- Command output stored in the API's database (it can hold secrets).
- A run that blocks other app management, in standalone especially.
- Per-app forks in polled paths, or any cost while no run is open.

## Approaches considered

1. **One-shot exec** (`app.exec`, raw service + argv). Small; the primitive
   everything else needs.
2. **Declared commands** in `x-winterflow.commands` on top of 1. Makes
   commands discoverable and lets catalog templates ship them.
3. **Interactive terminal** over a websocket and a new gRPC stream. Weeks of
   new transport, most of it in the distributed path.

Picked by the owner: 1 and 2 together, with the run / read-output / stop
split. 3 is left out.

Inside 1, two smaller forks, both the author's calls:

- **Exec into the running container** rather than a one-off container: it
  sees the app's live state and is what a user means by "run it in the app".
  Cost: the app must be running.
- **Polling for output** rather than pushing output events: the owner asked
  for a separate read call, and polling costs nothing while nobody watches.

## Design

### Commands (agent-bound)

| Type | Payload | Answer |
|---|---|---|
| `app.exec` | `app_id`, `run_id` (made by the caller), either `command` + `params` or `service` + `argv`, optional `user`, `workdir`, `timeout_seconds`; `started_by` (a label) | the run record, status `running`; returns as soon as the process is started |
| `exec.get` | `app_id`, `run_id`, `offset`, `max_bytes` | run record + `output` chunk, `next_offset`, `dropped_bytes` |
| `exec.stop` | `app_id`, `run_id` | run record after the stop |
| `exec.list` | `app_id` | the app's kept run records, newest first, no output; the `exec` limits and live-run counts |
| `settings.get` / `settings.save` | sections | the agent's settings (see Settings) |

A run record: `run_id`, `app_id`, `service`, `command` (declared name, or
empty), `argv`, `status`, `exit_code`, `started_at`, `ended_at`,
`timeout_seconds`, `output_bytes`, `truncated`, `started_by`.

Status: `running`, `exited` (with `exit_code`), `timed_out`, `stopped`,
`lost` (the agent or the container went away under it).

`run_id` is a UUID made by the caller (the browser, or the MCP tool), so a
resent request cannot start a second process: the agent answers the
existing record for a known id (for as long as the record is kept), and a
client that misses the SSE result still knows its run.

### Running

Runs go through the Docker Engine API on its unix socket, not the CLI
(owner's decision). Measured on 2026-12-14, a live `docker compose exec`
costs the agent 18 threads and 63 MB, a plain `docker exec` 8 and 34 MB; the
units cap the agent at `TasksMax=512` and a memory limit, so 50 parallel
runs do not fit through the CLI. Over the socket a run is one connection
and one goroutine.

A small client in the agent (`net/http` over the unix socket, no Docker SDK
dependency). It must talk to the daemon the CLI talks to: the endpoint is
`DOCKER_HOST` when set, else the CLI's current context (`DOCKER_CONTEXT` or
the default one; resolved once at agent start with one `docker context
inspect`), so a rootless or non-default daemon is found too. An endpoint
that is not a unix socket refuses runs with a clear error. The API version
is the one the daemon reports on `/_ping`, used as it is (the few calls
used are stable since 1.25; below 1.40 is refused as too old):

- find the container: `GET /containers/json` filtered by the compose
  project and service labels (the first running one, lowest container
  number);
- `POST /containers/{id}/exec` with `Cmd` (the argv), `Env`
  `WF_RUN_ID=<run_id>`, `User`, `WorkingDir`, stdout and stderr attached,
  no stdin, no TTY;
- write the exec id into the run record, then `POST /exec/{id}/start`
  (the daemon may answer an upgraded or a plain streaming response; frames
  have the 8-byte header, big-endian length, read with a bound) and read
  the stream until it ends;
- `GET /exec/{id}/json` until `Running` is false, for the exit code.

The start call succeeding does not mean the command started: a start
failure (no such binary) can arrive as stream text. The exit code comes
only from the inspect, never from the stream ending. The daemon keeps an
exec running when the connection drops, so a broken stream is not an end:
the run goes on, watched by the inspect every few seconds (output from then
on is lost and the record says so), until `Running` is false or the stop
path ends it. A run whose end cannot be read (the exec is gone, the
container is gone) is `lost`. Compose one-off containers (`run`) are not
picked as the target.

Every call but the stream read has a deadline (30 s); the stream is bounded
by the run's timeout. stdout and stderr are merged into one stream in
arrival order. This is the agent's first use of the socket; everything else
stays on the CLI. The service user already needs the socket for the CLI. A
`DOCKER_HOST` that is not a unix socket refuses runs with a clear error.

The agent keeps runs in a registry (new package beside the backup scheduler):
one goroutine per live run, writing output to
`{AGENT_DATA_DIR}/exec/<app-id>/<run_id>.log` and the record to
`<run_id>.json`, both 0600. The record is written (status `starting`, with
the target container's id) before the process is started and replaced by
rename on every change, so a crash never leaves a process without a record.
A live run's context is the agent's lifetime, never a request's or a gRPC
stream's: a reconnect does not end it. The newest 20 ended runs per app are kept; older
ones are removed when a run ends. `forgetApp` stops an app's live runs and
removes its folder.

Refused, with a clear error: an unknown app or service, a service with no
running container, a limit reached. Nothing is queued and nothing is
retried. A slot is taken and the duplicate `run_id` check made in one step
under the registry's lock.

A run does not take the app's operation lock: a redeploy, stop or delete is
never held up by a run. When the container goes away the process ends with
it and the run ends `lost` (or `exited` with the code docker reports, when
it does). Deleting an app closes the registry to that app first, then stops
its runs, then removes the folder, so no late writer recreates it.

A live run registers with `beginOp`, held until it ends. Today `beginOp`
excludes restores only, so the update side is added both ways under the
same mutex: a restore of that app and `agent.update` are refused while a
run is live, and a run is refused while an update is in progress, with an error naming
the run ("stop it first"), the way an update is refused during a restore.
A start during a restore is refused by the same exclusion.

A declared command is resolved from the app's files as they are on disk,
the same files compose itself is run with. After a draft save or a failed
deploy those can be ahead of the running containers; the run then uses the
saved definition against the running container. Accepted: it is the owner's
edit, and the argv that ran is in the run record.

### Output

The log file is capped at the server's output limit. Past it, the oldest
bytes are dropped (the end of a run is what matters) and the record says
`truncated`. Offsets are absolute positions in the whole stream, so a reader
that polls keeps its place: `exec.get` answers from `offset`, or from the
first byte still held, with `dropped_bytes` saying how many were skipped.

`exec.get` returns at most 128 KiB of raw output per call (the encoded
answer stays under 1 MiB even when every byte is escaped) whatever the
stored cap is (the
gRPC stream has the default 4 MiB message limit and MCP results cap at
1 MiB). Offsets count the raw bytes; a chunk ends on a UTF-8 boundary when
the text is UTF-8, and invalid bytes are replaced on the way out. An offset
past the end answers an empty chunk. A reader is done only when the run has
ended and `next_offset` equals `output_bytes`: the UI and the MCP tool keep
reading after the run ends until then. The cap is kept without rewriting
the whole file on every write (for example two rotating segments).

### Stopping, and timeouts

Killing the docker CLI does not end the process in the container (checked).
So a stop, a timeout and the cleanup after an agent restart all do the same
thing: start a helper container in the target container's pid namespace
(through the CLI as backups do, or the same socket client, the builder's
choice: `docker run --rm --pid=container:<id> --network none --cap-drop ALL
--cap-add KILL --cap-add SYS_PTRACE --cap-add DAC_READ_SEARCH`, the
`alpine:3.20` image backups already use), find every process whose
environment holds `WF_RUN_ID=<run_id>`, send SIGTERM, and SIGKILL what is
left after 10 seconds. The marker is inherited, so children go too.

Spiked on 2026-12-14: an exec'd process of a non-root user survived the CLI's
death and was found and killed this way. Not yet tried: a target with extra
capabilities, a user-namespace-remapped daemon, rootless docker. If the
helper cannot kill, the run stays `running` and the stop answers an error
that says so; it never reports `stopped` for a live process. The builder may
tighten the capability list.

On agent start, before any command is served, runs recorded as `starting`
or `running` are swept the same way and marked `lost`. When the sweep cannot confirm the kill (the helper
failed and the container is still there) the run stays `running`, keeps its
slot and is retried every minute like a failed timeout, so the server's
ceiling holds across restarts. Lost runs hold no slot.

A timeout whose kill fails is retried every minute while the run is live;
the run keeps its slot until the process is gone or the container is.

Known limit, accepted: the marker is an environment variable. A process that
starts a child with a cleaned environment (`env -i`, `su -`) or daemonizes
leaves something a stop cannot see; when the command itself exits, the run
is `exited` and frees its slot although the stray child lives on until the
container restarts. A stop or timeout is final only once Docker's inspect
says the exec is no longer running; the helper finding nothing is not
enough. Failed kills are retried with a backoff (1 minute doubling to 30).

### Settings (per server, owned by the agent)

Owner's decision: the agent owns its settings, in one general file that
later options can join: `{AGENT_DATA_DIR}/settings.json` (0600, replaced by
rename), one object per section; this feature adds the section `exec`. A
missing file or section means defaults; sections and keys the agent does
not know are kept as they are on a save.

The API mirrors them as a cache (owner's decision: the UI reads them): a
`server_settings` table (migration 0025: `server_id` primary key, `settings`
JSON as the agent answered it, `updated_at`; the row goes with the server).
The file is the truth and the row a copy, kept the way `server_storages`
is: every `settings.get` and `settings.save` result that passes through
the API rewrites the row, and the index sync in
`internal/infra/bootstrap/indexsync.go` sends a `settings.get` when the
agent comes online (so a hand-edited file is picked up at the next
connect). The API never fills in or enforces values from the row.

```json
{ "exec": { "timeout_seconds": 300, "output_bytes": 1048576,
            "per_app": 5, "per_server": 50 } }
```

| Setting | Default | Ceiling |
|---|---|---|
| Timeout | 5 minutes | 24 hours |
| Output kept per run (minimum 64 KiB) | 1 MiB | 64 MiB |
| Parallel runs per app | 5 | 50 |
| Parallel runs on the server | 50 | 50 |

Two general commands: `settings.get` (every section, defaults filled in)
and `settings.save` (the sections given replace those sections; a value
outside its ceiling or below its minimum (1; 64 KiB for the output limit), fails
the save and changes nothing). Saves are serialized by one mutex over
read, merge, check and rename; the last save wins. A file that does not
parse is never overwritten: get answers defaults with a warning, save
fails naming the file. Both commands are behind the feature `settings`.

Existing options stay where they are, in the agent's env file
(`BACKUP_RETENTION_DAYS`, `EXPOSE_PORT_RANGE`, `METRICS_*`, `INGRESS_*`,
paths and hub connection). Moving any of them into `settings.json`, or
showing them on the settings page, is not part of this work. The agent reads
the settings when a run starts, so a change applies to the next run; live
runs keep the limits they started with.

The timeout and output limit are caps the owner sets: a request or a
declared command may ask for a shorter timeout, never a longer one (a
longer one is clamped, and the record shows the timeout that applied).
`exec.list` answers the current `exec` limits and the live-run counts beside
the runs, so the Commands tab shows them without another call.

Routes: `GET /api/v1/server/get-settings` answers the cached row at once
(200, with `updated_at`; defaults when the agent never reported), so the
settings page and the Commands tab render without waiting for the agent
and while it is offline. `POST /api/v1/server/update-settings` goes to the
agent: 202 + `request_id`, the result over SSE, the row rewritten from the
agent's answer. Saving needs the server online. MCP has no tool for them.

### Declared commands

```yaml
x-winterflow:
  commands:
    add-user:
      label: Add user
      description: Creates a Nextcloud account.
      service: app
      user: www-data
      argv: [php, occ, user:add, "--display-name={display}", "{username}"]
      timeout: 2m
      confirm: false
      parameters:
        username: { required: true, pattern: '^[a-z0-9_-]{1,32}$' }
        display: { description: Full name, default: "" }
```

Parsed by `xwinterflow.Parse` in both modes. Names `^[a-z][a-z0-9-]{0,63}$`;
`service` must be a service of the compose files; `argv` non-empty; every
`{name}` in `argv` must be a declared parameter and every parameter used. A
value replaces its placeholder inside that one argument; an argument is never
split and no shell is involved. A value starting with `-` is refused when the
placeholder is the whole argument. Patterns are RE2, matched whole, like
variables'. At most 50 commands per app.

The agent resolves a declared command from the saved files (see Running)
and its check of the values is the one that counts (the API holds no copy
of the app's files); the UI checks them first from `app.get`'s `commands`.
`app.get` returns `commands` beside `declared_variables`.

### API and MCP

REST, all behind the usual server-ownership check, 202 + `request_id` with
the result over SSE like other agent-bound routes:
`/api/v1/app/exec/run`, `get-run`, `stop-run`, `get-runs`.

MCP tools: `list_app_commands`, `run_app_command` (a declared name with
params, or `service` + `argv`), `get_app_command_run` (output from an
offset; waits up to 50 s for new output or the end), `stop_app_command_run`,
`list_app_command_runs`.

**MCP may run any argv, like the UI.** Author's call: an MCP client can
already save an app's compose file, so "declared only" would restrict
nothing, and the owner said not to worry too much on their own server.
Output goes to MCP as it is, the same standing as `get_app_logs`.

**Output is never stored by the API.** `exec.get` is not tracked by
`cmdresult` at all (neither through `Tracker.Begin` nor the dispatch
observer): its answer goes to the caller and nowhere else, and it never
answers "running" with a command id. `get_app_command_run`'s wait is a loop
in the API: one `exec.get` every 2 s until there is new output, the run
ended, or 50 s passed; these polls are not published to the user's SSE
streams. `app.exec`, `exec.stop` and `exec.list` results (no
output in them) are tracked as usual; they hold the argv, which is as
sensitive as what the caller typed.

`started_by` is `ui:<user email>` or `mcp:<client name or token name>`, kept
in the run record so the run list says who started what.

### Standalone bridge

`exec.get` and `exec.list` are file reads and stay on the bridge.
`app.exec` (it resolves the container and starts the process, bounded at
30 s) and `exec.stop` (a helper container, ~15 s) join `OffBridge`.

### Older agents

An agent that supports this reports the feature `exec` (the standalone
binary too). Without it the API answers the exec routes and tools with
"update the agent", and refuses a save or a template install whose compose
files declare `commands` with the same message (an old agent would reject
the unknown key anyway, less clearly). A git-sourced app's files are seen
only by the agent, whose own error stands. `SaveCapabilities` must clear a
feature an agent no longer reports, so a downgraded agent stops reading as
capable. In an "Upgrade all" rollout, an instance on an agent without `exec`
is skipped, not a failure of the rollout.

Catalog apps do not get `commands` in this work: an API older than this
release reads the key as an invalid entry and stops updating that app.
Adding commands to winterflow-apps is a later step, once the release is out.

### Web UI

A **Commands** tab on the app page:

```
Commands                                   Timeout 5 min · 1 of 5 running
┌ Declared ───────────────────────────────────────────────────────────┐
│ Add user        Creates a Nextcloud account.               [ Run… ] │
│ Run migrations                                             [ Run  ] │
└─────────────────────────────────────────────────────────────────────┘
┌ Run a command ──────────────────────────────────────────────────────┐
│ Service [ app ▾ ]   Command [ php occ status                      ] │
│                                                            [ Run  ] │
└─────────────────────────────────────────────────────────────────────┘
Runs
● php occ files:scan --all     running 0:42   mcp:claude     [ Stop ]
✓ add-user                     exit 0  12 s   ui:you         [ View ]
✗ php occ status               exit 1   1 s   ui:you         [ View ]
```

"Run…" opens the parameter form (and the confirm step when `confirm`).
A run opens an output panel that polls `get-run` about every 2 s while it is
open, the run is live and the page is visible; nothing polls otherwise. The
free-form command line is split into argv in the browser with shell-like
quoting only (quotes and backslashes; no variables, pipes or globs), and the
panel shows the argv that will run. The tab is disabled with a hint while
none of the app's containers is running or the agent lacks `exec`.

The server settings page gets a "Commands" section with the four settings.

## Left to the builder

- Package layout of the run registry and how it hooks into `forgetApp`,
  restore exclusion and agent start.
- The exact capability set and signalling details of the stop helper.
- Whether the output panel renders ANSI colours or strips them.
- Tests: contract tests and probes for the new routes, `make openapi`,
  `EventPayload` entries, a docker-gated integration test of run / stop /
  timeout, CLAUDE.md's command-surface paragraph.
