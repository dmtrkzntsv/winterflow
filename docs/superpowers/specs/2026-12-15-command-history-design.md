# Command history, the Runs page, and variables for a run

Date: 2026-12-15. Status: draft for approval. Builds on
`2026-12-14-app-commands-design.md` (merged as #47).

## Intent

App commands work, but three things are missing for the owner of a server:

- A run's record lives only on the agent, so it cannot be read while the
  server is offline.
- Nothing shows runs across apps: to find and stop a running command, every
  app has to be opened.
- A password typed as an argument ends up in the run's record.

## Decided by the owner

- A history of runs: command, time, user, exit code, running time.
- Each app shows its last 20 runs.
- The history lives as long as the app; deleting the app deletes it.
- One page lists all runs and can stop the running ones.
- A run can be given variables and secrets. They are set as environment
  variables of the command, and `{NAME}` in the command line is replaced by
  the value.

## Non-goals

- Storing output in the API's database. It stays on the agent, for an app's
  newest 20 ended runs, as today.
- Killing arbitrary processes of the server (Monitoring's Processes tab stays
  read-only). "Stop" acts on runs.
- Saved sets of variables, and run again with the same values.
- Hiding a secret that the command itself prints.
- Changes to the agent's env options; that settings design comes next.

## Anti-goals

- A secret's value in a run record, a log, the API's database or an answer.
- A run shown as running forever because an event was lost.
- Polling agents to keep the history or the Runs page up to date.

## Approaches considered

**Where the history lives.**

1. The API's database, fed by agent events (chosen). Readable while a server
   is offline, one query for the Runs page, covers UI and MCP runs alike.
2. Longer retention on the agent. No new table, but the Runs page would have
   to ask every agent, and offline servers would be missing.

**How a command receives values.**

1. Environment variables only. The value shows up neither in Docker's record
   of the exec nor in the process list, but tools that only take
   `--password <value>` need a shell.
2. Environment variables plus `{NAME}` in the arguments (picked by the
   owner). Covers those tools; the price is that a secret used in an argument
   is visible in the server's process list while the command runs.

## 1. History

### Agent

- The run registry reports a run when the daemon accepted it and when it
  ended, as a new agent event `exec.run`: the run's record in the shape
  `exec.list` answers (container and exec ids blanked, argv cut to 512 bytes,
  variable values cut to 256 bytes each and 2 KiB in all). A start the
  daemon refused is not reported; its record carries `start_failed`. One the
  daemon accepted and then never launched was reported, and ends `lost`.
- The registry counts these changes: a revision is an epoch (new at every
  agent start) and a sequence number. Every event and every `apps.status`
  report carries it, so the API notices any lost event within one report, at
  no extra traffic, even when a run's start and end were both lost.
- Events go through a bounded queue and are dropped when it is full. They
  never hold up a run or the registry's lock.
- A new command `exec.history` answers the kept runs of every app, without
  failed starts, in pages of at most 1 MiB. The first page also carries the
  revision and the registry's live runs, read together. It runs off the
  standalone bridge's goroutine.

### API

- New table `command_runs` (migration `0026`), key `(server_id, app_id,
  run_id)`: command, argv, service, user, workdir, variables (below), status,
  exit code, started and ended time, timeout, output size and its truncated
  and lost flags, error, and who started it. It is removed with the app, in
  the transaction that deletes the app row, and with the server.
- Deleting an app's row is scoped to the server the delete went to. Today it
  goes by app id alone, so an organization that knew another's app id could
  have removed that row, and now its history.
- The event sink writes the table; the server id comes from the event's
  envelope. Every API replica may handle the same event, so a write is an
  idempotent upsert: an ended record overwrites, a live one never overwrites
  an ended one of the same start, and a later start under the same run id
  (possible once the agent no longer keeps the first) replaces the row.
- A record of an app the API does not have on that server is dropped, so a
  late event cannot bring back a deleted app's history.
- **Catching up:** when the revision in a status report is not the one the API
  last saw, it asks for `exec.history`, one question at a time per server and
  process. It notes the rows it has as live before asking; those missing from
  the agent's live runs become `lost`, only after every page was read. An
  ended record from the agent still corrects that. A revision counts as seen
  only once its records are stored. A failed catch-up is tried again with the
  next reports, with a growing pause; one that met records of unknown apps
  (the app list may not have arrived yet) is tried 1 + 5 times per revision,
  then its revision counts as seen. A late start event the last catch-up
  already covers is ignored. A live event from another agent start than the
  one last caught up with is not stored either, but starts a catch-up: it may
  be a late start whose end is already stored.
- At most 1,000 ended runs are kept per app, pruned when a run ends.
- **Who:** the record names the person in every case. A run from MCP names
  the signed-in user and the client ("ana@... via Claude Code"); today it
  names only the client. Runs from before this change keep what they have.
- **Route:** `GET /api/v1/app/exec/get-history` answers from the database,
  scoped to the servers the caller may use, with optional `server_id`,
  `app_id` and `live` filters, newest first, 50 per page with a cursor. Live
  and ended runs are asked for separately.
- **SSE:** a `command_run` notification to the organization with only the
  server and app ids: "read again". Each replica sends it to its own browsers
  for every event it handles. A catch-up answer reaches only the replica that
  asked, so a visible page also re-reads the route (the database, not the
  agent) every 30 s and when it becomes visible again.

## 2. Pages

### An app's Commands tab

- It always opens. While no container of the app runs, the forms are
  replaced by the hint "Start the app to run commands" and the history is
  still readable. (Today the whole tab is disabled.)
- The list shows the app's last 20 runs from the database: command, status
  with exit code, running time, start time, who. A link opens the Runs page
  filtered to the app.
- Opening a run shows its output as today. For a run whose output the agent
  no longer keeps, or whose server is offline, the details are shown with one
  line saying why there is no output.

### Runs page

- A new page `/runs` in the sidebar for all servers, filtered by `server` and
  `app` in the URL.
- Running commands come first, each with Stop. Below them the ended runs,
  newest first, with "Load more".
- A row links to its app and shows the server when the organization has more
  than one. Opening a row shows the same details and output as the tab.
- Stop uses the existing stop route and asks for no confirmation, as on the
  tab.
- A live run on an offline server reads "Running when the server went
  offline", without a Stop button.

Sketch:

```
Runs                                        [All servers v] [All apps v]

Running
  mytool import --all      Nextcloud    2 min    ana@...          [Stop]

Earlier
  Run migrations           Shop         Exit 0   4 s    09:12  ana@...
  psql -U app              Shop         Exit 2   1 s    09:10  ana@... via Claude Code
                           [Load more]
```

## 3. Variables and secrets for a run

### Raw commands

- `app.exec` takes `env`: a list of `{name, value, secret}`. Names follow the
  app variables' rule (`^[A-Z][A-Z0-9_]*$`, `WF_*` and `COMPOSE_PROJECT_NAME`
  refused, no duplicates), at most 50 entries and 64 KiB of decrypted names
  and values in total, no NUL.
- A secret's value is the browser's ECIES ciphertext for that server; only
  the agent decrypts it. The API refuses a secret that is not in the
  ciphertext format.
- Every entry is set in the command's environment, over the container's own
  variable of the same name.
- `{NAME}` inside an argument is replaced by the value of the entry with that
  name, once, after the line was split into arguments: a value is never split
  or expanded again. A `{NAME}` with no entry stays as typed.
- The argv limits hold after the replacement too, and are enforced while
  replacing, before an oversized string is built.
- The record keeps the argv as typed (`{PASS}`), variables with their values
  and secrets by name only. The record and what is executed are separate from
  the start: a secret's value exists only in the agent's memory, for as long
  as the run lives.
- Docker can quote an argument in an error, escaped or cut, so for a run with
  secrets its error text is never kept, logged or answered: a fixed text says
  that Docker's message is hidden because the run uses secrets. (The container
  runtime's own line, such as "executable not found", is part of the output.)
- While a run that was given a secret lives, and for a minute after,
  Monitoring's process list hides every command line of that container (a
  shell can put a secret from its environment into a child's arguments). A
  process that outlives the run is shown again after that minute. The
  record keeps a flag for this (not the value), so it holds after an agent
  restart too.

The form gets "Add variable" rows (name, value, a Secret switch). Secret
fields are masked and cleared after a start was accepted; they are never kept
in browser storage. If the command line uses a secret as `{NAME}`, the form
says it is visible in the server's process list while the command runs, and
that an environment variable is safer where the tool reads one. Run asks in
one popup for every value still missing: a `{NAME}` no row defines (a Secret
checkbox, ticked until the user unticks it, or "Run as typed" to leave the
text as it is) and a secret row without its value. The values become rows; a
row the popup made goes once the command no longer uses its name. When a
start's outcome is unknown, the same input again reuses its run id as today;
the form compares the input without keeping a secret's value, and editing a
secret counts as new input.

### Declared commands

`x-winterflow.commands` gains two keys, so a declared command can do the same:

```yaml
commands:
  reset-password:
    service: web
    argv: ["./cli", "reset", "{user}"]
    env:
      NEW_PASSWORD: "{password}"
    parameters:
      user: { required: true }
      password: { required: true, secret: true }
```

- `env`: names as above, values with `{param}` placeholders. A parameter used
  only in `env` counts as used.
- The record keeps the argv with plain parameters filled in, as today, and
  secret ones as `{param}`. The resolved `env` entries are recorded like a raw
  run's variables; an entry whose value uses a secret parameter is a secret.
- `secret: true` on a parameter: a masked field, sent as ciphertext, kept out
  of the record. It may not have a `default`. Its `pattern` is checked by the
  agent after decryption, and a refusal never quotes the value.
- Secret parameters travel apart from the plain ones (`secrets` beside
  `params`). The agent refuses a value sent in the wrong one, so a command
  edited while its form was open never records a secret or takes one in the
  clear. The confirm step shows secrets masked.
- A declared command takes values only through its parameters; `env` in the
  request is refused, like `user` and `workdir`.

### MCP

- `run_app_command` takes `variables` (plain name and value pairs) and
  `secrets_from`, the id of a submitted secret request. Plain text for a
  secret parameter is refused with a pointer to `request_secrets`.
- A secret request has a purpose, `save` (the default, and every request from
  before) or `run`. A request for a run needs an `app_id` and accepts
  variable names or parameter names, not both in one request. `save_app` refuses a run's request and the other way round,
  so a one-off password is never saved into an app. The page the user fills in
  says what the values are for.
- A secret request is still used once, with the claim steps `save_app` uses:
  released when the run is refused before it was sent, used from just before
  sending. A start the agent refused has used it, and the user has to fill in
  a new link; the answer says so. A repeated `run_id` is looked up before the
  request is claimed, so checking on an unsure start needs no new secrets.

### Older agents

The agent reports one new feature, `exec_env`, for everything here. Without
it:

- a run with variables or secrets, and a save whose compose files use the new
  keys, get "update the server's agent to use this": an older agent ignores a
  raw run's new keys and would run `{PASS}` literally, and refuses a declared
  command's new keys less clearly;
- the API does not ask for `exec.history`, and the Commands tab and the
  Runs page say "Update the server's agent to see its command history" for
  that server. Only edge builds made since #47 have app commands without this
  feature, so the old per-app list is not kept as a fallback in the UI.

## Checks that prove it

- Run, then take the server offline: the run is listed with its exit code and
  running time.
- Restart the agent during a run: the run ends `lost` on the Runs page
  without a reload.
- Break the connection while a run ends: after the reconnect it reads ended.
- Drop both events of a short run while the agent stays connected: it is
  listed after the next status report.
- Delete the app: its rows are gone, also when an event arrives late.
- Run with a secret as an environment variable and as `{NAME}`; search the
  agent's data folder, both logs, the database and the Processes answer for
  the value: no match.
- Delete an app id that belongs to another organization's server: its row and
  history stay.
- A user of another organization sees none of the runs.

## The author's calls, for the owner to check

- History appears in the Commands tab and on the Runs page, not on the app's
  Overview.
- The newest 1,000 ended runs per app are kept.
- Plain variables are stored with their values in the history.
- The MCP tool that lists an app's runs stays as it is; there is no MCP tool
  for the runs of all apps yet.
- Variable names are upper case only, as for app variables.

## Left to the builder

Index choice, component split,
and the exact texts where this document gives none.
