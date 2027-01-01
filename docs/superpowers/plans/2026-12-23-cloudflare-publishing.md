# Cloudflare Publishing Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A user connects a Cloudflare account once and publishes any app on one of its domains from the app's own settings; Winterflow runs the tunnel, its routes and the DNS records.

**Architecture:** An app's config marks a hostname `via: cloudflare`. A checked save stores a claim in the API's database; the agent reports each app's hostname and port (`tunnel.state`) and runs one `cloudflared` container per server (`tunnel.set`); a leased reconciler in the API makes Cloudflare match the claims.

**Tech Stack:** Go 1.27, `net/http` (no Cloudflare SDK), Docker CLI, sqlc (SQLite + Postgres), chi route tables, React 19 + Vite + shadcn/ui + Vitest.

**Spec:** `docs/superpowers/specs/2026-12-23-cloudflare-publishing-design.md`. Read it first; this plan does not repeat its reasoning, rules or wording. `CLAUDE.md`'s "Security, stability, and resource invariants" bind too.

## Global Constraints

- `via` is `""` or `"cloudflare"`, JSON `via,omitempty`. A redirect may not name a tunnel hostname: `redirects are not available on a Cloudflare tunnel hostname`.
- Feature flag `tunnel`, reported on amd64 and arm64 only; checked on every save with a tunnel hostname.
- An absent app in a report is never evidence of a removal.
- Ownership at Cloudflare is a stored id or our `create_id` (16 random hex digits, stored before the create). Tunnel name `winterflow-<create_id>`, record comment `Managed by Winterflow (<create_id>)`. Never adopt by name or target alone.
- Image `cloudflare/cloudflared:2026.12.2@sha256:1984c699f48667554b8249e4f4953bf3d217ec20a9f6974a3770fb79712087e4`, one constant. Container name `winterflow-cloudflared`, label `dev.winterflow.tunnel=<tunnel_id>`.
- The tunnel token is never in argv, env, logs, errors, `command_results` or plain on the bus. The API token is never returned, logged or sent to an agent.
- Docker arguments are `[]string`. No new fork in a polled path: container state comes from the status reporter's `docker ps --all`.
- Cloudflare requests: 15 s each, 8 MiB answers, no redirects, never on an `OnResult` or event goroutine, never inside a transaction.
- Lease 2 min, renewed every 30 s, `lease_gen` in every write of a pass, at least 60 s left before each Cloudflare write.
- Retry 30 s doubling to 30 min (API), 30 s doubling to 10 min (container). Claim grace 15 min. Epoch silence 10 min. Connection problem after 2 min. Full read-back once a day.
- Error text from Cloudflare or Docker goes through `command.ExternalText`.
- Server-addressed routes pass `RequireServerAccess` (403 asserted); all queries are scoped by organization.
- Migration `0030_cloudflare.sql`, same name in `sqlite/` and `pgsql/`, ASCII. `make sqlc` after query changes, `make openapi` after route or response changes, `.env.example` with every env change. Never edit `sqlc/gen`.
- Public text (commits, fixtures, docs) uses `example.com`, `example.org`, `203.0.113.7` and made-up names only.
- Local testing: unit tests of touched packages, web typecheck and touched web tests, split and run in parallel. No local `-race`; CI runs it and the rest.
- Commit after each task, staging by path; messages end with `Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>`.

## Review Focus

1. **The apps disk is not mounted after a reboot.** Expected: every published site's DNS and route stays. Tests: Task 5 `TestReportLeavesOutUnreadableApps`, Task 6 `TestReportWithoutAppsRemovesNothing`.
2. **The user already has a record for that name.** Expected: untouched until Replace, and Replace refuses when it changed since it was shown. Test: Task 7 `TestReplaceOnlyWhatWasShown`.
3. **An app is deleted and another gets its port while Cloudflare is unreachable.** Expected: the second app never gets that port. Tests: Task 5 `TestHeldPortIsNotReallocated`, `TestLateAckReleasesNothing`.
4. **The hostname is typed with capitals, spaces or a trailing dot.** Expected: stored and claimed as one lower-case name, or refused with the reason; never two claims for one name. Test: Task 6 `TestClaimNormalizesHostname`.
5. **The token is revoked at Cloudflare while apps are published.** Expected: sites keep working, the page says the token no longer works, nothing is deleted, a new token resumes. Test: Task 7 `TestUnauthorizedStopsWithoutRemoving`.

---

## File Structure

| Path | Responsibility |
|---|---|
| `internal/domain/model/ingress.go`, `template.go`, `cloudflare.go` (new) | `via`, `ProxyDomainNames`; connection, tunnel, claim, publication types |
| `internal/domain/command/tunnel.go` (new), `command.go` | event and command payloads, feature |
| `internal/infra/ingress/caddy/*`, `internal/domain/template/instance.go` | tunnel hostnames are not Caddy's |
| `internal/infra/cloudflare/client.go`, `cftest/` (new) | API client; fake server |
| `pkg/secretbox/secretbox.go` | `NewFor` |
| migration 0030, `internal/infra/db/repository/cloudflare/` (new) | storage |
| `internal/app/agent/tunnel.go` (new), `internal/infra/orchestrator/docker_compose/tunnel.go` (new), `ports.go` | connector, report, held ports |
| `internal/domain/usecase/cloudflare/` (new): `usecase.go`, `claims.go`, `reports.go`, `worker.go`, `pass.go`, `publications.go` | everything the API decides |
| `internal/infra/bootstrap/cloudflare.go` (new), `events.go`, `internal/app/web/handler/cloudflare/` (new), MCP tools | wiring, routes |
| `web/src/lib/cloudflare.ts`, `pages/settings-cloudflare.tsx`, `components/cloudflare/*` (new), `ingress-editor.tsx` | UI |

Tasks 2, 3 and 4 need only Task 1 and touch no common file. Task 5 needs 2. Task 6 needs 3 and 4. Tasks 9 and 10 need the routes of Task 8.

---

### Task 1: Types

**Files:** Modify `internal/domain/model/ingress.go`, `template.go` (`InstanceHost`), `internal/domain/command/command.go`, `internal/infra/transport/bus/bus.go`. Create `internal/domain/model/cloudflare.go`, `internal/domain/command/tunnel.go`, and tests beside each.

**Produces:**

```go
// model
const ViaCloudflare = "cloudflare"
// IngressDomain, InstanceHost, AppDomainInfo gain: Via string `json:"via,omitempty"`
func (ing *Ingress) ProxyDomainNames() []string  // DomainNames without tunnel hostnames
func (ing *Ingress) TunnelDomainNames() []string // lower-case, in order

type CloudflareZone struct { ID, Name, Status string }
type CloudflareConnState string // "active" | "unauthorized" | "disconnecting"
type CloudflareConnection struct {
    OrgID, AccountID, AccountName, TokenEncrypted string
    State CloudflareConnState; Zones []CloudflareZone; ZonesAt time.Time; Error string
}
type CloudflareTunnel struct {
    ServerID, OrgID, CreateID, TunnelID string
    Report json.RawMessage; Epoch, Seq int64; ReportedAt *time.Time
    ConfigHash string; WantRev, DoneRev, Attempts int64
    NextAt *time.Time; Error, LeaseOwner string; LeaseGen int64; LeaseUntil, VerifiedAt *time.Time
}
type HostnameState string // "pending" | "active" | "conflict" | "error"
type DNSRecord struct { ID, Type, Name, Content, Comment string; Proxied bool; ModifiedOn string } // json snake_case
func (r DNSRecord) Same(o DNSRecord) bool // id, type, content, proxied, modified_on
type CloudflareHostname struct {
    OrgID, Hostname, ServerID, AppID string; ClaimedAt time.Time; Port int // 0: not reported
    Removing bool; ZoneID, CreateID, RecordID string; State HostnameState
    Conflict, Replace []DNSRecord; Error string
}
// ZoneFor is the longest active zone that is hostname or its parent by exactly one label.
// reason is empty when ok: "blog.dev.example.com is two levels below example.com; ..." or "... is not on a connected domain".
func ZoneFor(zones []CloudflareZone, hostname string) (z CloudflareZone, reason string)

// command
const FeatureTunnel = "tunnel"
const TypeTunnelSet Type = "tunnel.set" // OffBridge and OutlivesStream
const TunnelSetWait = 6 * time.Minute    // the API's wait; the agent bounds itself at 5
type TunnelAck struct { Epoch, Seq int64 }
func (a TunnelAck) Before(b TunnelAck) bool
type TunnelSetRequest struct { TunnelID, Token string; Ack TunnelAck; Remove string } // all omitempty but ack
type TunnelSetResponse struct{}
type TunnelRoute struct { Hostname string; Port int }
type TunnelApp struct { AppID string; Routes []TunnelRoute } // routes [] never null
type TunnelState struct {
    Epoch, Seq int64; Apps []TunnelApp; Held []int
    TunnelID, Container string; Connections int; Serving []string; Error string
}
// bus.EventTunnelState EventKind = "tunnel.state"
```

- [ ] **Step 1: Failing tests.** `TestIngressVia` (unknown value refused; a domain redirect and a path rule on a tunnel hostname refused with the exact text; a tunnel hostname with `expose` and with `upstream_port` accepted; old JSON without `via` encodes unchanged). `TestProxyAndTunnelDomainNames`. `TestZoneFor` (apex; one label; two labels; `example.com` beside `dev.example.com` as zones, where `a.dev.example.com` picks the longer; `notexample.com`; a zone whose status is not `active`). `TestDNSRecordSame` (each field changed alone is not the same). `TestTunnelSetRouting` (`OffBridge`, `OutlivesStream` true). `TestTunnelAckBefore` (epoch first, then seq).
- [ ] **Step 2:** `go test ./internal/domain/model/ ./internal/domain/command/` → FAIL (undefined).
- [ ] **Step 3:** Implement.
- [ ] **Step 4:** Same command → PASS; `go build ./...` → ok.
- [ ] **Step 5:** Commit `feat: types for publishing through a Cloudflare tunnel`.

---

### Task 2: Tunnel hostnames are not Caddy's

**Files:** Modify `internal/infra/ingress/caddy/config.go` (`build`), `domains.go` (`seedRegistrations`, `domainUsers`, `orphanedBy`), `internal/domain/usecase/app/usecase.go` (`requireCovered`, `heldHostnames`), `internal/domain/template/instance.go` (`CheckHosts`, `ingressOf`), their tests.

**Consumes:** Task 1. **Produces:** no new names; `requireCovered` looks at `ProxyDomainNames()` only. The uniqueness check on the server (`FindClaims`) keeps all names.

- [ ] **Step 1: Failing tests.** `TestBuildLeavesOutTunnelHostnames` (one app with a proxy and a tunnel hostname, a wildcard registration covering both: only the proxy one has a route, no warning about the other, not in `ACMEHosts`). `TestBuildTunnelHostnameStillDuplicates`: app A has `blog.example.com` via tunnel, app B via ingress → B keeps its route (a tunnel hostname never takes a name from Caddy). `TestSeedRegistrationsSkipsTunnel`, `TestDeleteDomainIgnoresTunnelUsers`. In the app usecase: `TestCheckSaveTunnelNeedsNoRegistration`. In template: `TestInstanceHostVia` (rendered into the ingress; `hash.go` gives the same hash as before for hosts without `via`: pin a literal hash taken from `main`).
- [ ] **Step 2:** `go test ./internal/infra/ingress/caddy/ ./internal/domain/usecase/app/ ./internal/domain/template/` → FAIL.
- [ ] **Step 3:** Implement: `build` iterates `ProxyDomainNames()` for claims and skips tunnel domains before the "no host port yet" warning.
- [ ] **Step 4:** Same → PASS. **Step 5:** Commit `feat: leave tunnel hostnames out of the ingress`.

---

### Task 3: Cloudflare client, fake and sealed token

**Files:** Create `internal/infra/cloudflare/client.go`, `client_test.go`, `internal/infra/cloudflare/cftest/server.go`, `server_test.go`. Modify `pkg/secretbox/secretbox.go`, `pkg/config` (getter `GetCloudflareAPIURL`), `.env.example`.

**Produces:**

```go
func NewFor(secret, purpose string) (*Box, error) // secretbox; New(secret) keeps its key and texts
var secretbox.ErrUnreadable // Open of a NewFor box: "cannot decrypt the stored value (was ENCRYPTION_KEY changed?); enter it again"

package cloudflare
func New(baseURL string) (*Client, error) // https, or http to a loopback host
func (c *Client) Zones(ctx, token string) ([]Zone, error)                  // every page, per_page 50; Zone{ID, Name, Status, AccountID, AccountName}
func (c *Client) FindTunnel(ctx, token, account, name string) (id string, err error) // not deleted, name compared again; ErrNotFound
func (c *Client) TunnelsReadable(ctx, token, account string) error
func (c *Client) CreateTunnel(ctx, token, account, name string) (id string, err error)
func (c *Client) TunnelToken(ctx, token, account, id string) (string, error)
func (c *Client) PutConfig(ctx, token, account, id string, rules []Rule) error // Rule{Hostname, Service}; appends http_status:404
func (c *Client) GetConfig(ctx, token, account, id string) ([]Rule, error)
func (c *Client) DeleteTunnel(ctx, token, account, id string) error           // cascade=true; ErrNotFound is success
func (c *Client) Records(ctx, token, zone, name string) ([]model.DNSRecord, error) // A, AAAA, CNAME of exactly name
func (c *Client) CreateRecord(ctx, token, zone string, r model.DNSRecord) (model.DNSRecord, error)
func (c *Client) ReplaceRecords(ctx, token, zone string, deleteIDs []string, r model.DNSRecord) (model.DNSRecord, error) // batch
func (c *Client) DeleteRecord(ctx, token, zone, id string) error              // ErrNotFound is success
var ErrUnauthorized, ErrForbidden, ErrNotFound, ErrConflict error
type RateLimited struct{ RetryAfter time.Duration } // error; default 60 s, capped at 1 h
type Uncertain struct{ Err error }                  // a write that timed out, lost its connection or got a 5xx
```

401 is `ErrUnauthorized`, 403 `ErrForbidden`, 429 `RateLimited`, code 81053/81057/81058 `ErrConflict`. Other failures carry Cloudflare's first message through `ExternalText`. No error or log contains the token.

`cftest.New(t) *Server` keeps accounts, zones, tunnels, configurations and records in memory; `URL()`, `Token`, `AddZone(name)`, `AddRecord(zone, r)`, `EditRecord`, `Records(zone)`, `Tunnels()`, `Config(tunnelID)`, `Revoke()`, `Permit(perm string, ok bool)`, `Fail(match string, n int, status int)`, `DropAnswer(match string, n int)` (does the work, then closes the connection), `RateLimit(n int, after time.Duration)`, `OnRequest(func(method, path string))`. It refuses what the real API is documented to refuse: a configuration without a final catch-all, a CNAME beside an A record of the same name, an unknown token. It also has a `main`-usable constructor `cftest.Serve(addr string)` for the UI review.

- [ ] **Step 1: Failing tests.** `TestZonesPages` (51 zones, two requests), `TestFindTunnelIgnoresSimilarNames`, `TestPutConfigEndsWithCatchAll`, `TestErrorsAreTyped` (table over the statuses and codes), `TestLostAnswerIsUncertain`, `TestNoRedirects`, `TestAnswerCap`, `TestErrorNeverHasToken` (a server that echoes the header back), `TestNewRefusesPlainHTTP`, `TestNewForSeparatesPurposes` (a value sealed for one purpose does not open for another; a value sealed by today's `New` still opens: pin a literal ciphertext).
- [ ] **Step 2:** `go test ./internal/infra/cloudflare/... ./pkg/secretbox/ ./pkg/config/` → FAIL. **Step 3:** Implement. **Step 4:** → PASS.
- [ ] **Step 5:** Commit `feat: Cloudflare API client with a test double`.

---

### Task 4: Storage

**Files:** Create `migrations/{sqlite,pgsql}/0030_cloudflare.sql`, `sqlc/query/{sqlite,pgsql}/cloudflare.sql`, `internal/infra/db/repository/cloudflare/{repo,sqlite,pgsql,repo_test}.go`, `internal/domain/port/cloudflare.go`. Modify `repository/app/repo.go` (`DeleteApp`, not `SyncApps`' `deleteApp`), `repository/server/repo.go` (`DeleteServer`), `repository/appdomain/repo.go`, `sqlc/shapes_test.go`.

The three tables have the spec's columns; `org_id` references `organizations` without a cascade, `server_id` and `app_id` have no foreign key. Indexes: hostnames by `server_id`; tunnels by `(next_at)`. `app_domains` gains `via TEXT NOT NULL DEFAULT ''`.

**Produces** (`port.CloudflareRepository`; `Lease` is `{ServerID, Owner string; Gen int64}`; every method with a `Lease` returns `ErrLeaseLost` when it no longer holds):

```go
GetConnection(ctx, orgID) (model.CloudflareConnection, error)        // model.ErrNotFound
SaveConnection(ctx, c) error
SetConnectionState(ctx, orgID, state, errText string) error
DeleteConnectionIfClean(ctx, orgID) (bool, error)                    // no tunnel_id, record_id or unresolved create_id left
Claim(ctx, h model.CloudflareHostname, now) (holder *model.CloudflareHostname, err error) // inserts, or for the same server+app clears removing and renews claimed_at; else the holder; bumps want_rev and creates the tunnel row
ListHostnames(ctx, orgID) ; ListServerHostnames(ctx, serverID)       // []model.CloudflareHostname
MarkRemoving(ctx, orgID, hostname) (bool, error)                      // bumps want_rev
ApplyReport(ctx, orgID, serverID string, st command.TunnelState, now) (changed bool, err error) // the spec's "Claims and reports", one transaction
SetReplace(ctx, orgID, hostname string, recs []model.DNSRecord) (bool, error)
ClearReplace(ctx, l Lease, hostname string, consumed []model.DNSRecord) (bool, error) // only while the stored consent equals consumed
ForceDisconnect(ctx, orgID) (left []string, err error)                // one transaction: lease_gen+1 on the org's tunnels, ids, hashes and ports cleared, claims kept, connection deleted; left names the tunnels and records
Bump(ctx, serverID) error ; BumpOrg(ctx, orgID) error                 // want_rev+1, next_at NULL, attempts 0
GetTunnel(ctx, serverID) (model.CloudflareTunnel, error)
ListDue(ctx, now) ([]string, error)                                   // want_rev > done_rev or verified_at a day old, next_at passed, lease free
Acquire(ctx, serverID, owner, now, until) (l Lease, takeover, ok bool, err error)
Renew(ctx, l Lease, until) error
Finish(ctx, l Lease, doneRev int64, next *time.Time, attempts int64, errText string, verified bool) error // and frees the lease
SetTunnelIDs(ctx, l, createID, tunnelID string) error ; SetConfigHash(ctx, l, hash) error
SetHostname(ctx, l, h model.CloudflareHostname) error                 // zone, create_id, record_id, state, conflict, error; never claim columns
ClearRecord(ctx, l, hostname, recordID string) error ; ClearTunnel(ctx, l, tunnelID string) error // ports of its claims too
DeleteHostname(ctx, l, hostname string, wantRev int64) (bool, error)  // only while removing
DeleteTunnel(ctx, l, wantRev int64) (bool, error)                     // only without claims
```

- [ ] **Step 1: Failing tests.** `TestClaimOnce` (two apps race: one holder), `TestClaimAgainClearsRemoving`, `TestReportSetsPorts`, `TestReportWithoutAppsRemovesNothing`, `TestReportDropsHostnameOnlyFromItsApp`, `TestReportOrder` (older seq dropped; lower epoch dropped until 10 min of silence), `TestUnreportedClaimGrace` (14 min kept; 16 min deleted when it never had a port), `TestSameReportChangesNothing`, `TestDeleteAppMarksClaims` and `TestSyncAppsExpiryKeepsClaims`, `TestDeleteServerMarksClaims`, `TestForceDisconnectFencesWorker`, `TestClearReplaceKeepsNewerConsent`, `TestUnresolvedCreateBlocksDisconnect`, `TestLeaseGeneration` (an old lease's write gives `ErrLeaseLost`), `TestDeleteHostnameConditions` (a claim renewed meanwhile stays), `TestOrgScope` (another org's hostname is neither listed nor changed), `TestAppDomainVia`.
- [ ] **Step 2:** `go test ./internal/infra/db/...` → FAIL. **Step 3:** Implement, `make sqlc`. **Step 4:** → PASS, `make sqlc-check` clean.
- [ ] **Step 5:** Commit `feat: store Cloudflare connections, tunnels and hostname claims`.

---

### Task 5: The agent's connector

**Files:** Create `internal/infra/orchestrator/docker_compose/tunnel.go` (reading routes, docker calls, held ports in the index), `internal/app/agent/tunnel.go` (`TunnelService`), tests. Modify `ports.go` (`loadPortIndexLocked`, `syncPorts`), the status code around `dockerPSByProject`, `capabilities.go`, `dispatcher.go`, `cmd/agent/main.go`, `internal/infra/bootstrap/standalone.go`.

**Produces:**

```go
// orchestrator
func (r *Repository) TunnelApps() []command.TunnelApp          // every app whose config was read, sorted, each with all its own routes; claims decide who owns a duplicate
func (r *Repository) SetHeldPorts(ports map[int]string)        // port -> app name to show in ErrPortTaken; consulted by syncPorts
func (r *Repository) ConnectorState() (id, state string, ok bool) // from the last docker ps: the label's tunnel id; ok false when it failed
func (r *Repository) StartConnector(ctx, s ConnectorSpec) error   // removes our own, then run; ErrForeignContainer when the name belongs to one without our label; ConnectorSpec{TunnelID, TokenFile string; UID, GID, MetricsPort int}
func (r *Repository) ResumeConnector(ctx) error                   // docker start
func (r *Repository) RemoveConnector(ctx) error
func connectorArgs(s ConnectorSpec) []string                      // the spec's command line, exactly

// agent
func NewTunnelService(d TunnelDeps) *TunnelService // Dir, Docker (interface of the above), Decrypt func(string) (string, error), Board, Log, Now, HTTP
func (s *TunnelService) Set(ctx, in command.TunnelSetRequest) error
func (s *TunnelService) Changed()                                 // apps changed: recompute and send now
func (s *TunnelService) Run(ctx, sink EventSink)
```

`Changed` is called wherever the dispatcher reloads the ingress today, also with ingress off, and by the source poller's `AfterSourceUpdate`. A held-port release needs the spec's three conditions; the "first report without it" is stored per port as `{port, app, epoch, seq}` in `tunnel.json`. `tunnel.json` and `token` are 0600 through `fsutil.WriteFileAtomic`; the token file is rewritten in place of the old one before the container is recreated.

- [ ] **Step 1: Failing tests.** `TestForeignContainerIsLeftAlone` (start, resume and remove), `TestConnectorArgs` (the whole slice; the token's text is not in it), `TestReportLeavesOutUnreadableApps`, `TestReportNamesAppsWithoutHostnames`, `TestDuplicateHostnameIsReportedByBoth`, `TestEpochGrows` (clock set back; file lost), `TestHeldPortIsNotReallocated` (allocation and pin), `TestLateAckReleasesNothing`, `TestReleaseNeedsAppliedConfig` (`/config` still has the port; unreadable; no container), `TestHeldPortsSurviveRestart`, `TestUnclaimedHostnameHoldIsReleased` (no tunnel, ack only), `TestRemoveOnlyItsTunnel`, `TestRemoveDeletesBothFiles`, `TestStoppedContainerIsStarted`, `TestFailedStartBacksOff` (30 s, 60 s, ... 10 min; `Set` resets), `TestNewImagePinReplacesContainer`, `TestNoConnectionProblemAfterTwoMinutes` (and clears), `TestRootlessRefused`, `TestFeatureByArch`, `TestMetricsAnswerIsNotTrusted` (HTML, 2 MiB, a hang → no connections, no crash).
- [ ] **Step 2:** `go test ./internal/app/agent/ ./internal/infra/orchestrator/docker_compose/` → FAIL. **Step 3:** Implement. **Step 4:** → PASS.
- [ ] **Step 5: Real container.** With Docker on this machine, and only when no container has the name yet (`docker ps -a --filter name=winterflow-cloudflared`; else skip and say so), start the connector with a made-up token through `StartConnector`, check with `docker inspect` the user, read-only root, dropped capabilities and memory, and that `ss -ltn` shows the metrics port on 127.0.0.1 only; remove it. Record the output in the task report.
- [ ] **Step 6:** Commit `feat: run cloudflared on the agent and report tunnel hostnames`.

---

### Task 6: Connecting and claiming

**Files:** Create `internal/domain/usecase/cloudflare/usecase.go`, `claims.go`, `reports.go`, `publications.go`, tests. Modify `internal/domain/usecase/app/usecase.go` (`Deps.Tunnels`, `CheckSave`, `DispatchSave`).

**Produces:**

```go
func New(d Deps) *UseCase // Repo, API (interface over the client), Box, Servers, Apps, Dispatcher, Notifications, Members, Log, Now, Timing
var ErrTokenPermissions, ErrChooseAccount, ErrStrands error // wrap model.Rejected
func (u *UseCase) Connect(ctx, orgID, token, accountID string) (ConnectResult, error) // ConnectResult{Accounts []Account} when a choice is needed
func (u *UseCase) RefreshZones(ctx, orgID string) error
func (u *UseCase) Disconnect(ctx, orgID string, force bool) (left []string, err error)
func (u *UseCase) Connection(ctx, orgID string) (ConnectionView, error)
func (u *UseCase) CheckHostname(ctx, orgID, serverID, appID, hostname string) (ok bool, reason string, err error)
func (u *UseCase) Publications(ctx, orgID, serverID, appID string) (PublicationsView, error)
func (u *UseCase) Publish(ctx, orgID, serverID, appID, hostname string) error // an unclaimed reported hostname
func (u *UseCase) Release(ctx, orgID, hostname string) error                  // refused while the last report names its app
func (u *UseCase) Replace(ctx, orgID, serverID, hostname string, shown []model.DNSRecord) error
func (u *UseCase) Retry(ctx, orgID, serverID string) error
type Timing struct { Lease, Renew, MinLeft, Tick, RetryMin, RetryMax, Verify, LookAgain time.Duration } // zero fields keep the spec's values
func (u *UseCase) OnState(ctx, serverID string, st command.TunnelState)       // event; bounded database work, wakes the worker, on a goroutine starts a stray connector's removal, and acknowledges held ports of a server without a tunnel row (one tunnel.set at a time per server)

// port.TunnelClaims, given to the app usecase (nil: every tunnel hostname is refused)
CheckTunnel(ctx, serverID, appID string, hostnames []string) error
ClaimTunnel(ctx, serverID, appID string, hostnames []string) error

type PublicationStatus string // publishing | connecting | live | conflict | unclaimed | removing | disconnected | error | offline
type Publication struct { Hostname, AppID, ServerID string; Status PublicationStatus; Error string; Conflict []model.DNSRecord }
```

`CheckSave` calls `CheckTunnel` with `TunnelDomainNames()` whenever there is one, drafts included; `DispatchSave` calls `ClaimTunnel` before `Dispatch` and fails the save when it does. A new app's id is already assigned there. `ClaimTunnel` gets all the tunnel hostnames of the save (maybe none) and, in the same transaction, ends the grace of the app's other claims, so a dropped name is unpublished at the first report, a re-added one is safe from a late report, and a refused claim changes nothing. `RollbackApp` calls `EndGraceTunnel` with none.

- [ ] **Step 1: Failing tests** (against `cftest` and a real SQLite repo). `TestConnectNamesMissingPermissions` (each of the three alone), `TestConnectSeveralAccounts`, `TestConnectNeedsEncryptionKey`, `TestConnectRefusesTokenThatStrands` (names the domain; the old token stays), `TestConnectionViewHasNoToken` (marshalled JSON), `TestCheckTunnel` (old agent also for a claimed name; no connection; claimed name passes without one; two labels; held by another app, named; still being removed), `TestClaimNormalizesHostname`, `TestSaveClaimsBeforeDispatch`, `TestFailedClaimSendsNothing`, `TestRollbackHostnameIsUnclaimed` then `Publish`, `TestReleaseRefusedWhileReported`, `TestPublicationStatus` (table over the spec's "Live"), `TestHeldPortsAcknowledgedWithoutClaims` (through `OnState` with a fake agent), `TestStrayConnectorIsRemoved` (and not while it is the current one), `TestOtherOrgIsNotFound`.
- [ ] **Step 2:** `go test ./internal/domain/usecase/cloudflare/ ./internal/domain/usecase/app/` → FAIL. **Step 3:** Implement. **Step 4:** → PASS.
- [ ] **Step 5:** Commit `feat: connect a Cloudflare account and claim hostnames`.

---

### Task 7: The reconciler

**Files:** Create `internal/domain/usecase/cloudflare/worker.go`, `pass.go`, `worker_test.go`, `pass_test.go`.

**Consumes:** Tasks 3, 4, 6. **Produces:** `func (u *UseCase) Run(ctx context.Context)`, `func (u *UseCase) Wake()`. The loop follows `usecase/rollouts/worker.go`. The lease owner is random for each acquisition (`lease_gen` restarts when a tunnel row is recreated). A new create id is refused with `port.ErrNotConnected` once the connection is gone or `disconnecting`: do not make the call, end the pass with `Finish`, then call `DeleteConnectionIfClean`, which answers false while any pass of the organization holds a lease. A pass is the spec's steps 1 to 6 as methods on `type pass struct` holding the lease, the connection, the token and a `write(ctx, func() error) error` that checks the lease first; servers of one organization run one after another. Held ports are acknowledged before `DeleteTunnel` (else each later report recreates the row), and the pass that creates a tunnel finishes as verified. An `ErrForbidden` re-reads the zones: refused too means the connection is `unauthorized` (`SetConnectionState` with the token it used), else the error names the missing permission; a `disconnecting` connection is never turned `unauthorized` by a pass, it only gets the error text; test it with `RevokeAs` 401, 403 with 9109 and 400 with 6003.

- [ ] **Step 1: Failing tests** (fake Cloudflare, real SQLite, a fake dispatcher that acts as the agent). `TestPublishEndToEnd` (tunnel, config with the port and a final 404, `tunnel.set` whose token decrypts to the tunnel's, proxied CNAME with our comment); `TestSecondHostnameReusesTunnel`; `TestPortChangeRewritesConfigOnly`; `TestUnpublishOrder` (record, config, ack, claim); `TestLastHostnameRemovesTunnel`; `TestConflictTouchesNothing` (also for a user's CNAME that points at our tunnel); `TestReplaceOnlyWhatWasShown` (then an edit in between: consent dropped, conflict shows the new record); `TestLostCreateAnswerThenUnpublish` (tunnel and record; nothing left at Cloudflare); `TestCrashBetweenSteps` (a counter wraps the Cloudflare client, the repository and the dispatcher; the process context is cancelled before, and separately right after, the n-th call, so also between an external success and the write that records it; for every n of a publish and of an unpublish, a new worker on the same database and fake ends in the same state with no duplicate and nothing left over); `TestPublishDuringRemoval` (a claim renewed at each request of the removal ends live); `TestStaleHolderWritesNothing`; `TestTakeoverReadsBack`; `TestChangedRecordIsLeftAlone`; `TestUnauthorizedStopsWithoutRemoving`; `TestRateLimitWaits`; `TestOneBadHostnameHoldsNothingUp`; `TestDowngradedAgentLosesRoutes` (DNS and claims stay); `TestOfflineAgentPublishesLater`; `TestUnmanagedConnectorGetsItsTokenAgain`; `TestDisconnect`, `TestForcedDisconnectKeepsClaims`, `TestReconnectWaitsForReport`; `TestRemovedServerIsCleaned`; `TestDailyReadBack`; `TestIdleWorkerCallsNothing`.
- [ ] **Step 2:** `go test ./internal/domain/usecase/cloudflare/` → FAIL. **Step 3:** Implement. **Step 4:** → PASS in under a minute (short `Timing`).
- [ ] **Step 5:** Commit `feat: reconcile tunnels and DNS records with the claims`.

---

### Task 8: Wiring, routes and MCP

**Files:** Create `internal/infra/bootstrap/cloudflare.go` (`StartCloudflare(ctx, d *Deps)`), `internal/app/web/handler/cloudflare/{routes,handler}.go`, `internal/app/web/contract/cloudflare_test.go`. Modify `events.go` (`bus.EventTunnelState`, no liveness signal), `core.go`, `deps.go`, `standalone.go`, `api.go`, both `cmd` mains beside `StartRollouts`, `routes.go`, `handler/notification/routes.go` (SSE `cloudflare`, `model.CloudflarePayload{server_id}`), `mcp/tools/apps.go` (`via`), new `mcp/tools/cloudflare.go` (`list_cloudflare_domains`), `contract/fakeagent_test.go`, `api/openapi.yaml`.

The `hosts` description in `handler/templates/instances.go` says that only ingress hostnames need a registered domain. The ten routes of the spec's table, with these bodies: `connect {token, account_id}` → `{accounts}` when a choice is needed, else `{}`; `disconnect {force}` → `{left}`; `get-publications` → `{connected, publications, connector: {container, connections, error}}`; `get-connection` → `{connected, state, error, account_name, zones, zones_at, publications, can_connect}` (`can_connect` false without `ENCRYPTION_KEY`).

- [ ] **Step 1: Failing contract tests.** `TestCloudflareConnectAndPublish` (connect, save an app with `via`, the fake agent reports, publications turn `live`, the fake Cloudflare has the record), `TestCloudflareConflictAndReplace`, `TestCloudflareUnpublishAndDisconnect`, `TestCloudflareForbidden` (403 for another organization's server on each server route), `TestCloudflareTemplateInstance` (hosts with `via`), `TestCloudflareTwoWorkers`, `TestCloudflareServerRemoved`, `TestCloudflareTokenRevoked`, `TestMCPListCloudflareDomains`, `TestMCPSaveAppVia` (also: `save_app` without `via` for a hostname the app has claimed is refused, saying to send `via: "cloudflare"` or to use another hostname; `get_app` answers `via`), the same refusal in `CheckSave` for a client that drops the field on a REST save is not wanted: there leaving it out is how a user switches back; `probes` entries for every route with input; the parity golden updated.
- [ ] **Step 2:** `go test ./internal/app/web/contract/ -run 'Cloudflare|MCP|Parity'` → FAIL. **Step 3:** Implement, `make openapi`. **Step 4:** the same → PASS; then `make test-pg` for this package and the repository only → PASS.
- [ ] **Step 5:** Commit `feat: Cloudflare routes, events and MCP tool`.

---

### Task 9: Settings page

**Files:** Create `web/src/lib/cloudflare.ts` (types, calls, `useCloudflareConnection`, `usePublications(serverId, appId?)`), `web/src/pages/settings-cloudflare.tsx`, `web/src/components/cloudflare/{connect-form,publication-status,disconnect-dialog}.tsx`, tests. Modify `settings-nav.ts` (`{label: "Cloudflare", to: settingsPath("cloudflare"), keywords: ["tunnel", "dns", "domain", "publish"]}` after Shared variables), `routes.ts`, the router, `problemPath` (section `tunnel`), `web/src/test/fake-api.ts`.

`PublicationStatus({publication, onReplace, onPublish, onRetry})` is the one place that turns a status into words and buttons; Task 10 uses it. Words: Publishing, Connecting, Live, Needs your OK, Not published, Removing, Cloudflare not connected, Server is offline, and the error text. Hooks re-read on the SSE `cloudflare`, on reconnect, on visibility, and every 5 s while visible and any status is `publishing`, `connecting` or `removing`.

- [ ] **Step 1: Failing tests.** connect form lists the three permissions and links to `https://dash.cloudflare.com/profile/api-tokens`; missing permissions are named under the field; the token field is a password input, cleared after success; several accounts ask for one; without `can_connect` the page says to set `ENCRYPTION_KEY`; the security note is shown (whoever controls the Cloudflare account can point a name at anything the server can reach, such as a router's admin page or another machine on the LAN, not only ports on 127.0.0.1); the disconnect dialog lists the hostnames; "Disconnect anyway" only for `unauthorized`, for `disconnecting` with an error, and in the dialog once a plain disconnect was refused because Winterflow can't clean up; polling stops when all are live.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/pages/settings-cloudflare.test.tsx src/lib/cloudflare.test.ts` → FAIL. **Step 3:** Implement. **Step 4:** → PASS; `pnpm --dir web exec tsc -b` and lint → clean.
- [ ] **Step 5:** Commit `feat: Cloudflare settings page`.

---

### Task 10: Publishing from an app

**Files:** Modify `web/src/components/ingress-editor.tsx` (`AddressRows`), `web/src/types/app-config.ts` (`IngressDomain.via`), `web/src/lib/app-editor-io.ts`, `components/app-editor.tsx`, `new-app/compose-flow.tsx`, `new-app/template-flow.tsx`, the app overview's addresses, app cards' links. Create `web/src/components/cloudflare/tunnel-hostname-field.tsx` (name + domain select, `splitHostname(hostname, zones)`, `joinHostname(name, zone)`), tests.

**Rules:** the first control of a row is "Reached through": "This server's ingress" or "Cloudflare Tunnel". The Cloudflare choice is offered only when the server has the feature `tunnel`; without a connection it shows a link to the settings page instead of the fields. A new row defaults to Cloudflare when an account is connected and the server's ingress is off, else to ingress. Switching keeps the target. A stored hostname whose domain is not in the list stays shown and editable as text. Saving with a redirect on a tunnel hostname is an inline error. The ingress-off notice moves from the section to the ingress rows.

- [ ] **Step 1: Failing tests.** `splitHostname` (apex, one label, unknown domain); the row writes `{domain: "blog.example.com", via: "cloudflare", expose: "web:8080"}`; switching back removes `via`; the section is usable with ingress off; two rows with one hostname is an error; each status of `PublicationStatus` in a saved row, `offline` ("Server is offline") included; Replace sends the records shown and asks first, saying the old record is not restored; the template flow sends `hosts[].via`; overview shows an `https://` link and the Cloudflare badge.
- [ ] **Step 2:** `pnpm --dir web exec vitest run src/components/ingress-editor.test.tsx src/components/cloudflare src/components/new-app` → FAIL. **Step 3:** Implement. **Step 4:** → PASS; typecheck and lint → clean.
- [ ] **Step 5:** Commit `feat: publish an app through Cloudflare from its settings`.

---

### Task 11: Installers and documentation

**Files:** Modify `scripts/install.sh`, `install-agent.sh` (on `--uninstall` and `--reenroll` remove the container `winterflow-cloudflared`, only when it carries the label `dev.winterflow.tunnel`; absent is fine), their tests, `docs/recipes/cloudflare-tunnel.md`, `CLAUDE.md` (a Cloudflare paragraph, the command list, the throttle exception), `.env.example` when Task 3 left anything.

The recipe opens with the built-in way and the token's three permissions, says what it does not cover (32-bit ARM, rootless Docker, redirects, deeper names, tcp), that tunnel traffic skips the ingress throttle and that the Cloudflare account can reach anything the server can, and holds the checklist to run once with a real account: every item of the spec's "Not verified against the real service".

- [ ] **Step 1:** Failing dry-run assertions in `install_test.sh` and `install_agent_test.sh` for the removal and for a container without the label, which stays. **Step 2:** run both → FAIL. **Step 3:** Implement and write the docs. **Step 4:** all six script tests, run in parallel → PASS.
- [ ] **Step 5:** Commit `docs: publishing through Cloudflare Tunnel`.

---

### Task 12: Browser run against the fake

**Files:** Create `tools/cloudflare-demo/main.go` (serves `cftest.Serve` with two zones, one foreign record and a second one to conflict with; loopback only). The Playwright script itself is throwaway and stays out of the repo.

- [ ] **Step 1:** Build the standalone binary with the SPA; run it from a new folder under `/tmp` with its own data folder, port and `CLOUDFLARE_API_URL` pointing at the demo server. Use a fake `docker` first in `PATH` only for the `cloudflared` container if its real one cannot connect, and say so in the report.
- [ ] **Step 2:** Script, with screenshots at desktop and phone width: connect with a missing permission, connect, publish a new app, see Publishing and Connecting, a conflict and Replace, unpublish, disconnect. Assert each state's text and that the fake holds the right records after each step; no console errors.
- [ ] **Step 3:** Stop what was started, delete the folder. Fix what the run finds, each with a unit test.
- [ ] **Step 4:** Commit `test: fake Cloudflare server for trying the UI`.
