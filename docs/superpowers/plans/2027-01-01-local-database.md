# One Local Database Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every server keeps one SQLite database with its history, the cloud fills its gaps from it, and `winterflow disconnect` turns a connected server into a standalone.

**Architecture:** The local UI's database stops being disposable: one file for both modes, adopted, copied and restored by a small package of its own, and moved to a new server id instead of removed. The API asks the agent for history it lacks with one idempotent command. Alert rules reach the server as a snapshot, as variables do. Disconnect is one committed file that `serve` acts on at its next start.

**Tech Stack:** Go 1.27, sqlc (SQLite + Postgres), React 19 + Vitest, bash installers.

**Spec:** `docs/superpowers/specs/2027-01-01-local-database-design.md`. Read the sections a task names; the plan does not repeat them.

## Global Constraints

- Branches `local-db-1` ... `local-db-4`, stacked, one pull request each (Tasks 1-4, 5-7, 8-9, 10-14). They are not merged by agents.
- Messages are whole plain sentences; quoted texts here and in the spec are exact.
- On a connected or disconnected server nothing about the database or the UI may end the process (`log.Fatal` forbidden there). An ordinary standalone goes on as today.
- No state of files, at any crash point, may offer a registration on a server that had an owner or was connected.
- `agent.key` is never written, moved or made by anything in this plan.
- Every file that root may create is owned like the folder's existing files (`fsutil.MatchOwner`), 0600.
- Features: `history`, `alerts_sync`. Old peers keep working in both directions.
- Migrations: next free numbers from 0033, identical in both engines, ASCII, then `make sqlc`.
- `make openapi` after route or response changes; `.env.example` with env changes; all `scripts/*_test.sh` after script changes; 403 tests for server-addressed routes.
- Locally only the touched packages' tests and typecheck; no `-race`, no full suites. Never run `connect`, `enroll` or `disconnect` against the real API or this host's folders: temp folders and loopback servers only.
- Commits by path, nothing private in them.

## Review Focus

1. **Power loss while `console.sqlite` is adopted.** The next start has all the history. Task 1 `TestAdoptEveryCrashPoint`.
2. **The data disk is missing at the first start after a disconnect.** Nobody can claim the server. Task 11 `TestDisconnectedWithoutItsDataStaysConnected`.
3. **The cloud was away for three days.** The 30-day chart equals an uninterrupted twin's. Task 7 `TestOutagesMatchTwin`.
4. **The owner mistypes the password of `disconnect`, or the SSH session dies in the middle.** No half state; running it again says what is going on. Task 12 `TestDisconnectInterrupted`.
5. **An app uses `WF_ORG_ID` or a shared secret.** After disconnect its rendered files are byte-equal. Task 10 `TestConversionKeepsRenderedVariables`.

---

## File Structure

| Path | Responsibility |
|---|---|
| `internal/infra/db/localdb/` (new) | the file: open steps, adopt, copies, restore |
| `internal/infra/db/repository/identity/` (new) | `Rekey` of server and organization ids, `installation` values |
| `internal/infra/serverstate/` (new) | `serve.lock`, `database.mark`, `disconnected.json` |
| `internal/domain/command/history.go`, `internal/app/agent/history.go` (new) | `history.list` |
| `internal/infra/bootstrap/historysync.go` (new) | the API's catch-up |
| `internal/domain/command/alertsync.go`, `internal/infra/alertrules/` (new) | the rules' snapshot on the server |
| `internal/infra/bootstrap/alertssync.go` (new) | sending it |
| `internal/infra/bootstrap/conversion.go` (new) | connected database to standalone |
| `internal/app/cli/disconnect.go`, `restoredb.go` (new) | the commands |
| `internal/domain/usecase/agentleave/` (new) | the API's side of a disconnect |

---

# PR 1: the file

### Task 1: the local database file

**Files:** Create `internal/infra/db/localdb/{open,adopt,copies,restore}.go` and tests; Modify `internal/infra/db/db.go` (split), `internal/infra/db/sqlite/sqlite.go` (only what is needed to export).

Spec: section 1 (adopted once), section 2 (Copies; a connected server restores by itself).

**Interfaces — Produces:**
- `localdb.Open(ctx context.Context, path string, o Options) (*db.DB, error)`; `Options{Log *logger.Logger; AdoptFrom string; ServerID string; AutoRestore bool; NeedAccount bool}` (`AutoRestore`: a connected server, or a conversion that isn't finished). Order: finish a prepared restore, adopt, `sqlite` open with `Hardy`, check, copy when migrations are pending, migrate.
- `localdb.CopyTo(ctx, conn *db.DB, dst string) error` (one checked, synced copy), `localdb.Copy(ctx context.Context, conn *db.DB, path string) error` (rotates `.copy-1`, `.copy-2`; `ErrNoRoom`), `localdb.Copies(path string) []CopyInfo{Path string; At time.Time}` newest first.
- `localdb.Restore(ctx context.Context, path string, accept func(*sql.DB) error, clean func(*sql.DB) error) (CopyInfo, error)`; `ErrNoCopy`.
- `localdb.Remove(path string) error`: the database, its copies, prepared, set-aside and `.adopted` files.
- `localdb.ErrTwoDatabases`, `localdb.ErrMissing` (with `NeedAccount`).
- Names: `<path>.copy-1|2`, `<path>.broken-<unix time>`, `<path>.before-connect`, `<path>.restore`; temporary files `.<base>-*.tmp`, removed at open.

- [ ] Step 1: failing tests in `localdb`, with real SQLite files made by `dbtest` templates: `TestAdoptMovesRowsOfTheWAL` (rows only in the `-wal` are in the new file), `TestAdoptEveryCrashPoint` (a hook after each file operation ends the process' work; a second `Open` gives all rows, for each point), `TestAdoptSameFile` (path equal, symlink, hard link: untouched), `TestAdoptOverEmptyDatabase` (set aside whole), `TestAdoptRefusesTwoPopulated` (`ErrTwoDatabases`, both unchanged byte for byte), `TestCopyRotates`, `TestCopyNeedsRoom`, `TestCopyBeforeMigrating`, `TestDamagedIsRestoredFromNewestSoundCopy` (file of no length; truncated file; flipped page; newest copy damaged too), `TestRestoreEveryCrashPoint`, `TestRestoredCopyHasNoTokens`, `TestStaleWALNeverJoinsTheRestoredFile`, `TestBusyOrFullIsNotDamage`, `TestStandaloneIsNotRestored`, `TestAdoptedThenOlderReleaseThenAgain` (a fresh `console.sqlite` beside the adopted file: renamed, the history stays).
- [ ] Step 2: run `go test ./internal/infra/db/localdb/`; they fail to compile.
- [ ] Step 3: implement. Free space through a variable `freeBytes func(dir string) (uint64, error)`; the crash hook is a package variable `step func(name string)`, nil outside tests.
- [ ] Step 4: tests pass, also `go test ./internal/infra/db/...`.
- [ ] Step 5: commit `feat: one local database file, with copies`.

### Task 2: another server id

**Files:** Create `internal/infra/db/repository/identity/{repo,sqlite,pgsql}.go`, queries `sqlc/query/{sqlite,pgsql}/identity.sql`, tests.

Spec: section 1 (Another server id).

**Interfaces — Produces:** `identity.Repo.RekeyServer(ctx, from, to string) error`, `RekeyOrganization(ctx, from, to string) error`, both in one transaction (nested ones use the caller's), a no-op when `from == to`, an error when `to` exists already.

- [ ] Step 1: failing tests `TestRekeyServerMovesEveryRow` (a row in every table that names a server; none with the old id; counts equal but for registrations, certificates and tokens, which are gone), `TestRekeyKnowsEveryColumn` (reads every table's columns from `PRAGMA table_info` / `information_schema`, takes those named `server_id`, `current_server_id`, `org_id`, `organization_id`, and fails for one not in the package's list), `TestRekeyMovesTheRecoveryAccount` (`user_connected_accounts.external_id`), `TestRekeyEndsSessions`, `TestRekeyIsAllOrNothing`.
- [ ] Step 2: they fail. Step 3: implement, SQL per engine, `make sqlc`. Step 4: pass on SQLite; CI runs Postgres. Step 5: commit `feat: a server's rows move to its new id`.

### Task 3: one file in both modes

**Files:** Modify `pkg/config/config.go` (`GetDbURL`), `internal/infra/bootstrap/{console,standalone}.go`, `internal/app/cli/{serve,console,connect}.go`, `internal/app/agent/enroll/enroll.go`, `scripts/install-agent.sh` and tests, `docs/local-control.md`, `.env.example`; Create `internal/infra/serverstate/{lock,mark}.go`.

**Interfaces — Produces:** `serverstate.Lock(dataDir string) (release func(), err error)` with `ErrRunning{PID int}`; `serverstate.Running(dataDir string) (pid int, yes bool, err error)`; `serverstate.ChangeLock(dataDir string) (release func(), err error)` (`disconnect.lock`; `connect` and `enroll` hold it), `serverstate.WriteMark(certDir string, m Mark) error`, `serverstate.ReadMark(certDir string) (*Mark, error)` (nil when there is none), `Mark{ServerID, State string}` with `claiming` and `owned`; `EnrollOptions.NewOwner bool` and the flag `--new-owner` of `connect`, `enroll` and `install-agent.sh` (only with `--reenroll`).

Behaviour: the spec's section 1 as a whole. `openConsoleDB` becomes `localdb.Open` plus `RekeyServer`; `RemoveConsoleDB` only for `--new-owner`, which also removes `exec/`. With `WEB_PORT=0` both modes wire everything but the listener (the console without `ln`; the standalone without `ListenAndServe`); the log lines about it change. `serve` looks every 5 s for `database-copy.request` and answers as section 5 says, also with the reason while no database is open. One daily job `database copy` in the hourly maintenance, which also removes `console.sqlite.adopted*`. A standalone opens with `Hardy` and writes the mark `claiming` before the transaction that makes the first account (password and provider sign-up; a failure to write it refuses the registration) and `owned` after it, and at every start with an account. `serve` takes `serve.lock` before it decides the mode and then reads the settings and `hub.json` again. The console opens its database before the certificate and the port, which are tried again on their own. `connect` on a standalone needs `serve.lock` and holds it until the settings are written; its callers in the installers stop the unit first. `--new-owner` needs the database's path: the installer, as root, reads it from the service's settings, checks it and passes it as `--database PATH` to the command it runs as the service's user; by hand it comes from the settings; it refuses when it can't tell. The agent's variables store compares revisions only within one server id.

- [ ] Step 1: failing tests: `TestConnectedUsesTheStandalonesFile`, `TestConnectedWithPostgresURL`, `TestReenrollKeepsHistory` (new id, samples and runs there, no session works), `TestNewOwnerLeavesNothing`, `TestNewOwnerNeedsTheServiceStopped`, `TestPortZeroStillRecords` (both modes: a sample sent lands in the file, nothing listens), `TestMarkedStandaloneWithoutDatabaseIsNotClaimable`, `TestConnectLooksAgainBeforeTheSettings`, `TestConnectKeepsTheStandalonesFile` (no `DATABASE_URL`, another working directory: the line is written), `TestTwoConnectsAtOnce`, `TestConnectNeedsTheStandaloneStopped`, `TestStartThatOverlapsConnect` (a start held between reading the settings and the lock comes up connected), `TestBusyPortStillRecords`, `TestBrokenCertificateStillRecords`, `TestDyingWhileClaiming` (after the mark, after the account, after the session: registrable only while there is no account), `TestNewOwnerRemovesADatabaseElsewhere`, `TestNewOwnerWithoutSettingsIsRefused`, `TestNewServersFirstSnapshotReplacesTheOld` (revision 50, then 1), `TestCopyOnRequest` (answered when open and when not), installer tests: a missing certificate keeps the database; `--reenroll --new-owner` passes the flag on.
- [ ] Step 2: fail. Step 3: implement. Step 4: pass, plus the existing tests of the touched packages and every `scripts/*_test.sh`. Step 5: commit `feat: one database, connected or not`.

### Task 4: restoring a standalone, and variables newer than the database

**Files:** Create `internal/app/cli/restoredb.go`; Modify `internal/app/cli/cli.go`, `internal/domain/usecase/sharedvars` (import), `internal/infra/bootstrap/standalone.go`, `docs/local-control.md` or a new `docs/database.md`.

**Interfaces — Produces:** `winterflow restore-database [--env-file F] [--yes]`; `sharedvars.Import(ctx, orgID, serverID string, in command.SyncVarsRequest) error`: both scopes become exactly the snapshot's, ciphertexts kept as they are for this server, missing secrets stay missing, `vars_revision` at least the snapshot's; `vars.Store.ReadFile() (snap, present bool, err error)`.

Before `WireCore` a standalone compares the snapshot file with its database (revision higher, or equal with other contents) and imports. No file: nothing.

- [ ] Step 1: failing tests: `TestRestoreDatabaseAsksAndRestores`, `TestRestoreDatabaseNeedsTheServiceStopped`, `TestRestoreDatabaseRefusesACopyWithoutAccount`, `TestRestoredStandaloneTakesTheAgentsVariables` (secrets decrypt with `agent.key`; the following sync sends the same contents), `TestNoSnapshotFileErasesNothing`, `TestImportKeepsScopes`, `TestAnotherServersSnapshotIsNotTaken`, `TestRestoredCopyHasNoGrantsOrPendingSignIns`.
- [ ] Steps 2-5 as above; commit `feat: restore a standalone's database`.

# PR 2: the cloud fills its gaps

### Task 5: `history.list` on the server

**Files:** Create `internal/domain/command/history.go`, `internal/app/agent/history.go`, queries in `metrics.sql` and `command_runs.sql`; Modify `dispatcher.go`, `origin.go` (not local), `command.go` (`OffBridge`), `runtime.go` (feature), `bootstrap/console.go`, `internal/app/web/contract/fakeagent_test.go`.

**Interfaces — Produces:**
```go
const TypeHistoryList = "history.list"; const FeatureHistory = "history"
type HistoryRequest struct { Kind string; Since, NotBefore, Through int64; Cursor string } // unix milliseconds; Through 0 on the first page: the server sets now - 2 min
type HistoryRow struct { AppID string; Tier int; Start int64; Samples int; Data json.RawMessage }
type HistoryResponse struct { Rows []HistoryRow; Runs []Run; Through, Now int64; NextCursor string }
```
JSON names snake_case. `HistorySource` interface in `appagent` (`Metrics(ctx, since, notBefore, through time.Time, after HistoryKey, maxBytes int)`, `Runs(...)` alike; every bound is in the SQL, never applied to a page afterwards), set by the local database once open and unset when it closes (`Dispatcher.SetHistory`); without one: "This server's history can't be read at the moment."

- [ ] Step 1: failing tests: `TestHistoryPagesEverythingOnce` (rows of all tiers over several pages, no duplicate, no gap, at most 1 MiB encoded), `TestHistoryRunsRollupFirst`, `TestHistoryThroughIsFixed` (two minutes before the first page, the same on every later one), `TestHistoryLeavesOutBucketsFromBefore` (`NotBefore` inside an 8-hour bucket), `TestHistoryEndedRunsByEnd` (a run that started before `since` and ended after), `TestHistoryRunsAroundTheEnrollment` (two runs within one second, one on each side), `TestHistoryNotFromTheLocalUI`, `TestHistoryWithoutDatabase`, `TestHistoryRunHasNoSecret`.
- [ ] Steps 2-5; commit `feat: a server answers for its history`.

### Task 6: storing what was missed

**Files:** Migration `server_history_sync (server_id pk fk cascade, metrics_synced_at, runs_synced_at unix milliseconds, `BIGINT` on Postgres)`, also in Task 2's list of columns; Modify `internal/domain/port/metric.go`, `repository/metric/`; Create `repository/historysync/`.

**Interfaces — Produces:** `MetricRepository.ImportSamples(ctx, serverID string, rows []metrics.ImportRow) (unknownApps []string, err error)`; `MetricRepository.Rebuild(ctx, serverID string, since, now time.Time) (int, error)`; `port.HistorySyncRepository{Get(ctx, serverID) (HistorySync, error); Advance(ctx, serverID, kind string, to time.Time) error}` (`Get` starts at the server's `created_at`; `Advance` never goes back). `UpsertRuns`: an ended row that was seen to end is never replaced by `lost`; the reverse replaces.

Rules: spec section 3, "The cloud stores" and "Buckets built meanwhile". Tier 1 existing wins; coarser replaced only by more samples; unknown tiers, misaligned starts, rows after `now`, older than their retention or larger than 64 KiB are refused and logged once.

- [ ] Step 1: failing tests: `TestImportReplacesOnlyWithMoreSamples`, `TestImportReportsUnknownApps`, `TestRebuildAfterLateMinutes` (half a 10-minute bucket rolled up, the rest imported: 10, 20, 120 and 480 equal a twin's once closed), `TestRebuildTouchesOnlyThatServer`, `TestImportRefusesNonsense`, `TestLostNeverReplacesASeenEnd` (both orders, live and historical), `TestSyncTimesHoldToday` (a time of 2027 in milliseconds, both engines), `TestAdvanceNeverGoesBack`.
- [ ] Steps 2-5; `make sqlc`; commit `feat: store samples a server kept`.

### Task 7: asking

**Files:** Create `internal/infra/bootstrap/historysync.go`; Modify `core.go`, `events.go`, `docs/local-control.md`, `CLAUDE.md`.

**Interfaces — Consumes:** Tasks 5, 6, `UpsertRuns`. Follow `runssync.go` for state, awaiting, backoff, shutdown and forgetting idle servers.

Triggers, delays, retries and the moving of both times: spec section 3, "When". Not in the console and not in standalone. A variable clock and delay for tests.

- [ ] Step 1: failing tests: `TestOutagesMatchTwin` (real bus, fake clock; outages of 1 minute, 30 minutes, 5 hours, 3 days at awkward bucket offsets; every tier equals the twin's, and the same when the agent's answer arrives across a bucket's end), `TestOneHoleTriggers`, `TestSecondQuestionAfter15Minutes` (from the same `since`; the time moves only after it; a process that dies between the two leaves the old time), `TestTwoProcessesAgree`, `TestWrongClockImportsNothing`, `TestUnknownAppIsTriedAgain`, `TestRunsBeyondTwenty` (100 ended runs during an outage are all in the cloud), `TestOldAgentIsNotAsked`, `TestOldAPIStillGetsRuns`, `TestNothingOlderThanTheEnrollment` (through a real enrollment: the bound is its next full second), `TestNoAlertAndNoHeartbeatFromHistory`.
- [ ] Steps 2-5; commit `feat: the cloud fills the gaps of an outage`.

# PR 3: alerts on the server

### Task 8: the rules reach the server

**Files:** Migration `organizations.alerts_revision`; Create `internal/domain/command/alertsync.go`, `internal/infra/alertrules/store.go`, `internal/infra/bootstrap/alertssync.go`; Modify the alert usecase and `SeedDefaults` (each change of a rule or override, and seeding, raises the revision in its transaction), `dispatcher.go`, `origin.go`, status report (`alerts_revision`), features, fake agent.

**Interfaces — Produces:** `TypeAlertsSync = "alerts.sync"`, `FeatureAlertsSync`, `AlertsSyncRequest{Revision int64; ServerID string; Rules []AlertRuleCopy; Overrides []AlertOverrideCopy}` (rule fields as `alert.Rule` without channels), `alertrules.Store{Apply(AlertsSyncRequest) (bool, error); Read() (AlertsSyncRequest, bool, error)}` and `OnChange(func())`. Revision drift as `sharedvars.ObserveRevision`.

- [ ] Step 1: failing tests: `TestAlertsSyncHoldsNoChannel` (the encoded payload of an organization with channels has neither their names nor addresses), `TestAlertsSyncAfterChangeOnlineAndDrift`, `TestOnlyThisServersOverrides`, `TestOlderSnapshotIsIgnoredOfTheSameServer`, `TestAlertsSyncNotFromTheLocalUI`, `TestOldAgentGetsNone`.
- [ ] Steps 2-5; commit `feat: alert rules reach connected servers`.

### Task 9: evaluating them there

**Files:** Modify `internal/infra/bootstrap/{core,alerts,console}.go`, alert repository (`ReplaceRules` in place), `internal/app/web/console.go` (routes: read alerts, events, archive, restore; no rule or channel writes), web pages Inbox, Monitoring, alert rules, navigation (`web/src/lib/instance.ts`), docs.

Spec section 4. Problems are reconciled locally too. The snapshot file is taken at every open of the database, a restored one included; rules of an absent file or another server's are removed.

- [ ] Step 1: failing Go tests: `TestConsoleRaisesAlertWithoutTheCloud`, `TestConsoleSendsNoNotification` (a notifier that fails the test is never built), `TestRuleEditKeepsFiringState`, `TestAnotherServersRulesAreRemoved`, `TestRestoredDatabaseTakesTheRulesAgain`, `TestNoDefaultRulesEver` (an intentionally empty set stays empty, also once standalone), `TestConsoleHasNoDownAlert`, `TestConsoleRuleWritesAre404`; web tests: Inbox shown in the local UI with archive, rules say `Managed in Winterflow cloud.` without buttons, the line `Winterflow cloud sends the notifications. While it can't be reached, alerts only show here.`
- [ ] Steps 2-5; typecheck; commit `feat: alerts in the local UI`.

# PR 4: leaving the cloud

### Task 10: converting the database

**Files:** Migration `installation (name pk, value)`; Create `internal/infra/bootstrap/conversion.go`; Modify `repository/user` (`ConvertToLocalOwner`), `repository/identity`.

**Interfaces — Produces:** `user.Repo.ConvertToLocalOwner(ctx, userID, orgID, email, hash string) error`; `bootstrap.ConvertDatabase(ctx context.Context, conn *db.DB, in Conversion) error`, `Conversion{ID, ServerID, Email, PasswordHash string; PublicKey string; Snapshot *command.SyncVarsRequest}`: spec section 5, `serve` step 2, in one transaction, nothing when `installation.disconnect_id == ID`; `bootstrap.PrepareConnected(ctx, conn, serverID string) error` (account, organization, server where missing; taken out of `prepareConsoleDB`).

- [ ] Step 1: failing tests: `TestConversionGivesAnOwner` (password sign-in works, registration is closed, one user, one organization, one server with the same id), `TestConversionTwice`, `TestOldFileSetsNoPassword` (password changed afterwards, the same conversion again: unchanged), `TestConversionEndsEveryToken`, `TestConversionKeepsHistory`, `TestConversionKeepsRenderedVariables`, `TestConversionWithoutSnapshot`, `TestConversionOfAnEmptyDatabase`, `TestConversionDeletesOtherAccounts`, `TestConversionIgnoresAnotherServersSnapshot`.
- [ ] Steps 2-5; commit `feat: a connected server's database gets an owner`.

### Task 11: a disconnected server

**Files:** Create `internal/infra/serverstate/disconnected.go`, `internal/infra/transport/leave/` (`Tell(ctx, cfg) error`, signed with `pkg/agentsig`'s new prefix; a 404 is no error), `pkg/cert` (`RenewAgentIdentity`); Modify `internal/app/cli/{mode,serve,console,recovery,connect}.go`, `pkg/config/config.go`, `internal/app/web` (standalone routes on the console's listener), installers and ship files with tests.

**Interfaces — Produces:** `serverstate.Disconnected{ID, ServerID, Email, PasswordHash string; At time.Time; Finished bool}`, `ReadDisconnected(dataDir) (*Disconnected, error)` (nil when there is none), `Commit(dataDir, d, like string) error` (never replaces), `Finish(dataDir) error`; `cfg.IsDisconnected()`; `cert.RenewAgentIdentity(dir, serverID string) error` (fails without a key that parses); `bootstrap.BootstrapLocal(ctx, rt *runtime.Runtime, b bus.Bus, cfg, log) (*Deps, error)`: the database and API part of `BootstrapStandalone`, answering errors instead of ending the process, used by both; the runtime is made once by the caller and never by it.

Spec section 5, "Mode" and "`serve` with `finished: false`". `serve` looks for the file every 5 s while connected and returns exit code 1 with "This server was disconnected from Winterflow cloud. It starts again as a standalone." A disconnected server runs in `runConnected`'s shape without the grpc agent: runtime first, then the UI with the retry loop, TLS and limits of the console, the routes and sign-in of a standalone.

- [ ] Step 1: failing tests: `TestConversionEveryCrashPoint` (after each of the 7 steps end, start again: finished, one owner, secrets readable, never a registration, no UI before the end), `TestDisconnectedWithoutItsDataStaysConnected`, `TestUnreadableFileStopsTheStart`, `TestAgentProgramBecomesStandalone`, `TestDisconnectedKeepsPortAndCertificate`, `TestRunningServeSeesTheFile`, `TestFailedConversionGoesBackToConnected` (step 2 fails five times: connected again, the cloud was never told, the keys work, no hash left on disk), `TestUnreadableDatabaseNeverGoesBack` (converted, the cloud told, then five starts that can't open it: still disconnected), `TestFailingUIKeepsOneRuntime`, `TestLaterFailureKeepsTheAgent`, `TestDamagedAfterConversionIsConvertedAgain` (the database is cut after step 2, only older copies there), `TestRestoreNeedsTheDisconnectsID` (`restore-database` refuses a copy from before the disconnect), `TestTellingTwiceIsHarmless`, `TestEncryptionKeyFile`, `TestTunnelIsRemovedAfterwards`, `TestConnectRefusesDisconnected`; installer: a rerun on a disconnected server updates the program and changes no settings, certificate or key.
- [ ] Steps 2-5 and every `scripts/*_test.sh`; commit `feat: a server can be a standalone again`.

### Task 12: the command

**Files:** Create `internal/app/cli/disconnect.go`; Modify `cli.go`; tests with a real `serve` in temp folders and a loopback API.

Spec section 5, "The command". Question text:

```
This server will no longer be managed from Winterflow cloud.

Your apps keep running. Their charts, command and alert history, variables and backups stay.
These end:
- managing this server from the cloud, for everybody in your organization
- its recovery keys: you sign in with an email and a password instead
- alert notifications, until you add a channel here
- these Cloudflare addresses, until you connect Cloudflare here: <names>
Web addresses are away for some seconds while Winterflow restarts.
A server with apps can't be connected to the cloud again yet.
Don't install an older release afterwards: it doesn't know a disconnected server.
```

- [ ] Step 1: failing tests: `TestDisconnectWithTheCloudAway` (whole way: key sign-in before, password sign-in after, same address and certificate, app folders byte-equal), `TestDisconnectInterrupted` (ended at each prompt and right after the commit; run again), `TestDisconnectRehearsalFailureChangesNothing` (no room, two databases, damaged key, contradicting ids, connected by `hub.json` alone, missing snapshot or another server's with an app that needs it: every file unchanged, and the rehearsal's own removed), `TestTwoDisconnectsAtOnce`, `TestDisconnectWhileConnecting`, `TestDisconnectCopiesFromTheRunningService` (rows only in the `-wal` are in the rehearsal), `TestDisconnectServiceStopped`, `TestDisconnectOfAStandalone`, `TestDisconnectFindsShipsFolders` (from another working directory, `restore-database` too), `TestPasswordIsNeverPrinted`.
- [ ] Steps 2-5; commit `feat: winterflow disconnect`.

### Task 13: the cloud's side

**Files:** Migration `servers.disconnected_at`; Create `internal/domain/usecase/agentleave/`, its handler and route `POST /api/v1/agent/disconnect` (`g.EnrollLimit`); Modify command dispatch, rollouts, alerts, Cloudflare reconciler, server list answer, web server list and pages.

**Interfaces — Produces:** the route, 200 also when repeated within the clock skew with the then revoked certificate; `disconnected_at` in the server answers (null otherwise).

- [ ] Step 1: failing tests: `TestHubSignatureDoesNotDisconnect`, `TestDisconnectRevokesAndKeepsHistory`, `TestDisconnectTwice`, `TestDisconnectedServerGetsNoCommand`, `TestDisconnectedServerLosesItsTunnel`, `TestDisconnectedServerRaisesNoDownAlert`, `TestRolloutSkipsDisconnected`, contract test, 401 for a foreign key; web: label "Disconnected", charts readable, Remove offered, no actions.
- [ ] Steps 2-5; `make openapi`; commit `feat: the cloud shows a disconnected server`.

### Task 14: docs and a real machine

**Files:** `docs/local-control.md`, `docs/database.md`, `README` where it names the modes, `CLAUDE.md` (Local control, Monitoring, commands), `.env.example`.

- [ ] Step 1: docs for the operator: where the database is, copies and `restore-database`, what the cloud fills, offline alerts, `disconnect` step by step, what it ends, reconnecting.
- [ ] Step 2: in the VM container used for the installers: an agent install and a ship layout, each connected to a loopback control plane, `disconnect` with the cloud there and away, a reboot in the middle; for each pull request the release before it started on the new one's folders and the new one again (nothing claimable, history there); write down what was run and what not.
- [ ] Step 3: commit `docs: one local database and leaving the cloud`.
