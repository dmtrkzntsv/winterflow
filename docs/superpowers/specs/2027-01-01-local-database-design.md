# One local database, and leaving the cloud

## Why

A server connected to Winterflow cloud has a local UI, but its database is a throw-away index: deleted when the server is connected again, replaced when damaged, missing with `WEB_PORT=0`. The cloud's charts have a hole for every connection loss although the server measured all along. And there is no way back from connected to standalone.

Goals:
- No gaps in the cloud's charts after a connection loss (at the resolution still kept).
- Full history in the local UI: charts, command runs, alerts.
- `winterflow disconnect` makes a connected server a standalone, also when the cloud is down or gone for good.

Decided by the owner: one single database, the same file connected or not; disconnect is a command only; apps, domains, storages, settings and recovery keys stay in files; the order is charts, command runs and alerts, disconnect.

Non-goals: sending alert notifications from a server while the cloud is down; importing a server's local alerts into the cloud; connecting a standalone that is in use (refused as today, its own plan); moving Cloudflare addresses over at disconnect; converting a Postgres standalone.

Anti-goals: a server anybody can claim, at any moment of any change; losing `agent.key`; an empty database that erases the last variables; apps that stop because of the database.

## Approaches considered

1. **One file, run by the agent's process in both modes (chosen).** Nothing moves at connect or disconnect; who signs in changes. The file is no longer disposable, so it gets copies.
2. A disposable file for sign-ins and lists beside a history file. Damage costs less, but disconnect has to merge the two. Refused by the owner.
3. History in files next to the apps. Needs a second query engine for charts.

For the gaps: the agent pushing what was missed (needs acknowledgements and a queue on disk), or **the API asking for what it lacks (chosen)**, as it does for command runs.

## 1. The file

- A server's database is the SQLite file `DATABASE_URL` names. Without one it is `{AGENT_DATA_DIR}/winterflow.sqlite` on a connected or a disconnected server, and `winterflow.sqlite` in the working directory on any other standalone, as today. So a standalone's file stays where it is and is used on after connecting: where there is no `DATABASE_URL`, `connect` writes the full path of the file it found.
- A standalone may still use Postgres. A connected server whose `DATABASE_URL` is Postgres uses `{AGENT_DATA_DIR}/winterflow.sqlite`.
- **`console.sqlite` is adopted once**, before the database is opened. Never by moving a file beside its `-wal`: it is opened exclusively, written with `VACUUM INTO` to a temporary file in the new folder, checked, synced and renamed into place; then `console.sqlite*` is renamed to `console.sqlite.adopted*`, which goes with the first daily copy. Nothing is adopted when both names are the same file. What is in the new place first: nothing, or a database without accounts and samples, which is checkpointed, closed and set aside whole (with `-wal` and `-shm`) as `<name>.before-connect`; the recovery-key account of the same server id: it was adopted, and the left-over is only renamed; anything else: nothing is changed and the local UI reports the two files as the problem `console.running`.
- Mode 0600, unmapped, exclusive, one connection (`sqlite.Hardy`) in both modes.
- **`WEB_PORT=0`** turns off the port only, in both modes: the database is open and history is recorded.
- **Another server id.** A connected server gets a new id from the cloud. Instead of removing the database, its rows move to the new id in one transaction (`rekey`): insert the new server row, repoint every column that holds a server id, also those without a foreign key (`app_domains`, `command_results`, `rollouts.current_server_id`, ...) and the recovery-key account's `external_id`, delete the old row, its registrations and certificates and every access token. A test lists the schema's columns and fails for one the function does not know. The same function moves an organization id (section 5). The rows are taken over only from a file that `DATABASE_URL` names or that has the recovery-key account, since nothing records the earlier id after connecting again, and the log names the old and the new id.
- **Connecting again** (`--reenroll`) removes the recovery keys, and with them every session, and keeps the history. The cloud asks for nothing older than the enrollment (section 3); the newest 20 runs per app in files reach it as today. Revisions of variables are compared only within one server id, so the new id's first snapshot replaces the old one. `--new-owner` also removes the database, its copies, set-aside files, `console.sqlite*` and the runs in `exec/`, for a server that goes to somebody else, and needs the service stopped (`serve.lock` free); the docs say that the apps' files and secrets are still on the server. Nothing else deletes the database; the installer no longer does when a certificate is merely missing. `connect` and `enroll` hold `{AGENT_DATA_DIR}/disconnect.lock` for their whole run, and a standalone that becomes connected must be stopped (`serve.lock` free, and held by the command until the settings are written), so nobody can register meanwhile. The command says how to stop it.
- **Mark of an owner.** Once a standalone's database has an account, `{HUB_CERT_DIR}/database.mark` names the server id. It is written as `claiming` before the transaction that makes the first account, however it is made, and as `owned` after it. While it says `claiming`, a database that is there, sound and without an account may still be registered; a missing one is an error. With `owned`, a database that is missing or has no account is an error that names the file and the copies, and never an open registration. (When the whole data disk is missing the mark is too, as today; a disconnected server then counts as connected, section 5.)
- `serve` holds `{AGENT_DATA_DIR}/serve.lock` (flock, with its pid) for its lifetime. It takes it before it decides what the server is, and then reads the settings file again, so a start that overlaps with `connect` never goes on with what was true before. (Settings systemd handed over can't be read again by the service; `connect` therefore leaves `hub.json` before it lets go of the lock, and that is asked under the lock.)
- The database is opened and records before the local UI's certificate is loaded and its port opened; a busy port or a broken certificate is tried again by itself and costs no history.
- **An agent beside a standalone** (early installers allowed both on one machine): without a `sqlite://` value in `DATABASE_URL`, a file with accounts and none of a recovery key is the standalone's. The agent only reads it, changes nothing and reports `console.running`. `connect --new-owner` doesn't remove it either.
- Known limit: a standalone beside an agent on which nobody has registered has no account, so an agent that starts first takes its file, and the standalone waits with "database is locked"; nothing is lost and nobody can register meanwhile.
- Known limit: after a standalone beside an agent was uninstalled and its settings removed, the agent installer's next run names the database it left, so its history moves to the agent's server and its sign-ins end.
- Known limit: a standalone's file beside an agent whose accounts can't be read, without a readable copy and while the standalone is stopped, is set aside by the agent as `.broken-<time>`.
- Known limit: after going back to an older release and up again, what the older one recorded in its own `console.sqlite` is not taken over.

## 2. Damage

- **Copies.** `VACUUM INTO` a temporary file beside the database, checked with `quick_check`, synced, renamed: `<name>.copy-1` (newest) and `.copy-2`. Once a day, and before migrations when some are pending (opening, checking, copying and migrating are separate steps). Skipped with a logged reason when less than twice the file's size is free. Copies are for logical damage; they can't help when the disk dies, and the docs say so.
- **A connected server restores by itself.** The newest sound copy is written beside the database, its access tokens are deleted, it is synced; then the damaged file is set aside whole (`-wal`, `-shm`, then the file) as `<name>.broken-<time>` (the newest two are kept) and the prepared one renamed to its name. A start that finds a prepared file and no database finishes that. At most once per process. Nobody gets in by it: the recovery keys decide, and they are in their own file. Without a good copy it starts an empty one, as today.
- **A standalone never restores by itself**, since an older copy can have a password that was changed or a member who was removed. It refuses to start the UI and, when there is a sound copy, names the command: `sudo winterflow restore-database`; without one it says so. With the service stopped (`serve.lock`), it shows the copy's time and accounts, asks, and does the same, but keeps every file it sets aside (as `<name>.replaced-<time>`, listed with their size in the question), also stopping active rollouts and deleting OAuth grants and codes and pending sign-ins. The agent goes on without UI and database, whatever keeps the database closed: ingress, backups and source updates must not stop because of it, the reason is logged at once and every hour, and it is tried again in the same process. It refuses a copy without an account, and on a disconnected server one without the disconnect's id (section 5). The one exception to the first sentence is a conversion that isn't finished: nobody can sign in yet and the password is still in `disconnected.json`, so `serve` restores the newest sound copy, converted or not, and does the conversion again.
- **Damage nobody noticed.** Older releases opened a standalone's file without a check, and locking its owner out of a UI that worked yesterday is worse than going on. So when `quick_check` finds damage, but the file opens, its schema and accounts can be read and there is no sound copy, it is used as before, with the error `database.damaged` that says what to do, and no copies are made of it. Pending migrations run as always; when they fail, or there is a sound copy, the rule above holds.
- Known limit: when the disk fails to read a part of the file (an I/O error), that is not damage, so a standalone has no UI until the file can be read, also where an older release went on.
- **Restored variables may be older than the agent's.** Before anything is wired, a standalone whose agent has a snapshot file with a higher revision than its database, or the same with other contents, and for its own server id, takes the snapshot (the import of section 5). No file is never an empty snapshot: nothing is taken.
- A file of no length, or one without the migrations table where a copy or an `owned` mark exists, is damaged, not new. Disk full, permissions and locks are not damage: nothing is replaced, and it is tried again as today.
- Writes stay as they are: one transaction a minute for all samples, `synchronous=NORMAL`.

## 3. Filling the cloud's gaps

Command `history.list` `{kind: "metrics"|"runs", since, not_before, through, cursor}`, feature `history`, off the bridge, answered from the local database; an error while it is not open.

- **What is promised.** The server's database gets every sample the cloud gets, unless its own queue was full, it could not be opened, or the app was so new that its list did not have it yet (its first minute or two). So a bucket of the server with more samples is the more complete one. A minute that only the cloud got can be missing from such a bucket; no more is promised.
- **Metrics.** Rows of every resolution whose bucket ends after `since`, starts before `through` (two minutes before the first page, when the agent also runs its rollup; so nothing is still on its way into the database) and doesn't start before `not_before`, the enrollment (stored in whole seconds, so the next full second): a bucket that holds minutes from before it is left out, and the API builds it from the finer rows it gets. When those are no longer kept, that one bucket per resolution stays as it is: the time around the enrollment is not promised. Ordered by `(tier, bucket_start, app_id)`, which is also the cursor; pages of at most 1 MiB, with the agent's clock (`now`).
- **The cloud stores** minutes as now (existing ones win) and a coarser row when it is missing or has fewer samples than the one offered. Nothing of it reaches the live values, the heartbeat or the alert rules.
- **Buckets built meanwhile.** The cloud may have built a coarser row from half of its minutes before the missing ones arrived. So after storing an answer the API builds the buckets since `since` again from the finer rows it has, lowest resolution first, and replaces a row that has fewer samples. 15 minutes later the whole question is asked once more from the same `since`, for the buckets that closed during the first and for minutes that were stored late. Every bucket that is still open then has all its source rows, which are kept far longer than it takes. The hourly rollup itself stays as it is.
- **When.** Per server the API keeps `metrics_synced_at` and `runs_synced_at` (`server_history_sync`), which start at the server's enrollment. It asks from that time on, less 10 minutes (never before the enrollment), when the agent comes online, when live samples were more than 100 s apart or one could not be stored, after an API start at the first report, and once a day for the last day; with a random delay up to 30 s, one at a time per server and process. The metrics time moves only once the second question is stored too, to the `through` of the first: until then whoever asks starts from the old time. A process that stored a catch-up and since then every live sample, without a hole and with no question open, moves the metrics time along, at most every 10 minutes: the rows are in the shared database, whatever another process missed. The time never goes back. Failures are tried again after 30 s, doubling to 10 minutes.
- Several API processes may do the same; every write can be repeated.
- An agent's clock more than 5 minutes off: nothing is imported, and it is logged.
- The server offers only rows of apps it has. So one the API does not know waits for its app list: the time does not move, and it is tried again with the next list and hourly.
- Known limit: an app that drops out of the server's list during an outage and comes back only later keeps that gap in the cloud, since it is left out of the answers meanwhile.
- An API that stores no metrics asks for none. An older agent has no `history` and goes on as today. An older API goes on with `exec.history`, which stays.
- **Runs.** The catch-up by revision over the 20 runs per app in files stays as it is, with live runs. With `history` the API also asks for the runs that ended since `runs_synced_at` (by `ended_at`, then app and run id; none that started before the enrollment) and stores them through the same `UpsertRuns`. An end that was seen is never replaced by `lost`, which is only a conclusion; the reverse replaces. That time only moves with a completed answer.

## 4. Alerts on a connected server

- Command `alerts.sync`: the organization's rules without their channels and this server's overrides, as a whole with a revision that grows with every change (`organizations.alerts_revision`, as `servers.vars_revision`); kept as `{AGENT_DATA_DIR}/alerts/snapshot.json`, an older one of the same server id is ignored. Every time the local database is opened it takes the file again: rules of an absent file or one for another server id are removed, the history stays. Sent after a change, when the agent comes online, and when `alerts_revision` in `apps.status` differs. Feature `alerts_sync`. An API that never sends one: no rules, no local alerts but server problems. Channels and their addresses are never sent.
- The local database takes the snapshot in one transaction (rules and overrides updated in place so that alert states stay, missing ones deleted, ids kept, its own organization id, no default rules, and marked as seeded so that a standalone later adds none; seeding in the cloud raises the revision too) and evaluates them as a standalone does, all but "server down". The evaluator is wired without a notifier. Alerts and server problems appear in the local Inbox, which can be archived; rules are read-only: "Managed in Winterflow cloud."
- **The cloud alone notifies.** While it can't be reached nobody is notified; the docs and the local page say so.
- The two histories are separate: archiving here does not archive there.
- After a disconnect the rules are the standalone's own.

## 5. `winterflow disconnect`

`sudo winterflow disconnect [--env-file F] [--yes]`, also for `winterflow-agent`. **The command decides, `serve` converts.** The command writes one file, `{AGENT_DATA_DIR}/disconnected.json` (0600, owned like `agent.key`, put there only when there is none, synced): an id, server id, email, password hash, time, `finished: false`. That is the commit. The settings file is never changed.

**Mode.** `disconnected.json` is asked before everything else: with it a server is a standalone, whatever the program, `CLOUD_CONNECTED` or `hub.json` say; one that can't be read is an error, and `serve` refuses to start. Without it, as when the data disk is missing, the unchanged settings still say connected, and a connected server can't be claimed. Such a standalone keeps the connected defaults: `{AGENT_DATA_DIR}/winterflow.sqlite` without a SQLite `DATABASE_URL`, port 7443, HTTPS with the local UI's own certificate (a standalone learns to serve it), so the address stays the same. `AGENT_ID` and `HUB_*` are ignored. Without `ENCRYPTION_KEY` it uses `{AGENT_DATA_DIR}/encryption.key` (0600), made by the conversion. It runs like a connected server: one agent runtime for the life of the process, the UI beside it, tried again when it fails without ever making a second runtime.

**The command**, under `{AGENT_DATA_DIR}/disconnect.lock`, which `connect` and `enroll` also take:
1. **Look and rehearse, change nothing.** Connected, and by something outside the data folder: the program is `winterflow-agent` or the settings file has `CLOUD_CONNECTED=true`. With `hub.json` alone it says to add that line first, for otherwise a lost data disk would leave a server anybody can claim; the same settings, folders and working directory as the service (found as the recovery key command finds them, ship's layout included, from any folder); one server id from certificate, `AGENT_ID` and `hub.json`; `agent.key` parses and belongs to the certificate; the apps folder is mounted; no restore is recorded; room for three times the database. The running service has the database for itself, so the command asks it for a copy: it writes `{AGENT_DATA_DIR}/database-copy.request`, `serve` sees it within 5 s, also while the database can't be opened, writes `<name>.rehearsal` or the reason it can't into `database-copy.answer`, and removes the request (2 minutes at most). The command removes both again. With the service stopped the command copies by itself. Then the whole conversion runs on a private copy of the database and the snapshot, the adoption rules and a certificate made in memory included, and the account signs in there. Any failure is said and ends it. No snapshot file, or one of another server id (the server was connected again and the cloud has sent nothing yet), is fine when no app uses a shared variable or a built-in one; otherwise it ends with "Winterflow cloud has not sent this server's variables yet. Try again once it has."
2. **Say and ask.** What stays: apps, charts, run and alert history, variables, backups. What ends: management from the cloud; recovery keys; each `via: cloudflare` address by name, until Cloudflare is connected here; notification channels; the team. That the ingress is away for some seconds. That a server with apps can't be connected again yet, and that older releases don't know a disconnected server. Then email and password (twice, not echoed; registration's rules), hashed at once; the rehearsal uses them. `--yes` skips the question only.
3. **Write `disconnected.json`.**
4. **Wait.** A running `serve` looks for the file every 5 s and ends with an error code, so that its unit starts it again as what it now is. The command waits up to 2 minutes for `finished: true` and then for the sign-in page (not with `WEB_PORT=0`), and prints the address, or what to look at. When `serve.lock` is free it says to start the service. Run again on an unfinished disconnect it only waits; on a finished one it says so.

**`serve` with `finished: false`**, as the service's user, before any cloud connection, UI or API; each step may be repeated:
1. Adopt or open the database; where there is none make it with the account, its organization and the server.
2. One synced transaction, unless the database already has this disconnect's id (`installation` table): the variables and ciphertexts of the snapshot (only one of this server id) with its revision, this server's public key, its name and organization id (so `WF_SERVER_NAME` and `WF_ORG_ID` stay; the local organization moves to that id as in `rekey`; without a snapshot they stay as they are); the recovery-key account becomes the organization's owner with the email and hash (`ConvertToLocalOwner`, a new repository operation that keeps its id and drops the recovery-key identity), and every other account is deleted; tokens, grants and codes go; the id is stored. So an old file can never set a password again.
3. A new copy of the database, then the older copies go. Without room for it the older copies go as well, and it is logged. Write `database.mark`.
4. Tell the cloud (below), at most 10 s. A start that repeats the step tells it again, which changes nothing.
5. A self-signed `agent.crt` for the same id and the existing `agent.key` (a new operation that never makes a key), and `encryption.key`.
6. Remove the recovery keys, then `hub.json`.
7. Write `disconnected.json` with `finished: true` and without the hash.

**Back to connected.** The cloud is told only after the database is converted. So when step 1 or 2 has failed five times in a row, for example because something changed after the rehearsal, `serve` renames `disconnected.json` to `disconnected.failed` (without the hash) and ends with an error code: the next start is the connected server it was. Only when the database can be read and doesn't have this disconnect's id: then nothing was converted and nobody was told. While it can't be read, `serve` goes on trying as for a later step. The command says so and why.

While a later step fails the agent runs without UI, API and cloud, its log says why, and it is tried again after 5 s, doubling to 10 minutes. Apps, ingress and backups go on. Nothing that could be claimed is ever served: there is no UI before step 7, and the account is there since step 2.

**Telling the cloud.** `POST /api/v1/agent/disconnect`, signed with the agent's key under its own prefix (`winterflow-agent-disconnect-v1`), best effort; an older API answers 404. The API sets `servers.disconnected_at`, revokes the certificate and publishes `server.revoked`. Commands to such a server are refused; the Cloudflare reconciler treats it as a deleted one and removes its tunnel and records; rollouts skip it; "server down" does not fire. The cloud UI shows "Disconnected" with its history and offers Remove. Without an answer the cloud shows the server as offline until it is removed there.

**Cloudflare afterwards.** The addresses stay in the apps' settings. The standalone removes the old connector by itself (it has no tunnel of its own). Connecting Cloudflare in its settings and pressing Publish brings an address back; a record the cloud left behind asks to be replaced.

**Templates.** An app installed from a template is an ordinary app on a standalone.

**Connecting again.** `connect`, `enroll` and the installers refuse a disconnected server as they refuse a standalone in use. The installers update its program, leave everything else, and don't take its self-signed certificate for an enrollment.

## 6. What people see

- Local UI of a connected server: Inbox and alert marks; "Managed in Winterflow cloud" on rules. Nothing about disconnecting; `docs/local-control.md` has it.
- Cloud: a disconnected server's label. Charts fill by themselves.
- CLI: `disconnect`, `restore-database`, `--new-owner`.

## 7. Testing

- Adoption, rekey and the conversion with the process ended after every step, each followed by a start: never claimable, secrets readable, history there; a start with the data folder's database gone.
- Copies and restore with a truncated file, a flipped page, a full disk, no copy.
- Versions: new agent with old API and the reverse, a downgrade after each pull request.
- Gaps through the real bus: an outage of 30 minutes, 5 hours and 3 days against an uninterrupted twin: the same charts.
- Several API processes at once; an old agent; an old API; a wrong clock.
- On a VM: installed agent and ship layouts, disconnect with the cloud there and not.

## 8. Delivery

Four pull requests in this order: the file (1, 2); history (3); alerts (4); disconnect (5). Each leaves `main` working. They are merged by the owner, since servers on `edge` install them by themselves.
