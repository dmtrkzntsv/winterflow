# Publishing apps through Cloudflare Tunnel

Date: 2026-12-23. Status: approved in outline, reviewed before planning.

## Intent

A user connects their Cloudflare account once. From then on, any app can be
published on one of their domains from the app's own settings: pick a domain,
type a name, save. Winterflow creates the tunnel and the DNS record, runs
`cloudflared` on the server and removes all of it when it is no longer used.
The server needs no open port, no public IP and no ingress.

Today this takes the manual recipe in `docs/recipes/cloudflare-tunnel.md`:
a tunnel made by hand, a `cloudflared` app, a DNS record per hostname, a
domain registration and a trusted-proxies range.

It is the first of three projects: Cloudflare publishing, then joining
servers to a Tailscale network, then closing a server's inbound ports.

### Goals

- Connect with an API token, list the account's domains.
- Publish from the app: compose apps, git apps and apps made from templates.
- One `cloudflared` container per server, started with the first published
  hostname and removed with the last.
- DNS records are created and removed automatically; a record Winterflow did
  not create is never changed or deleted without the user's explicit yes.
- Works in standalone and distributed; the server's ingress may be off.

### Non-goals (first version)

- Cloudflare Access, WAF or cache settings; a general DNS editor.
- Wildcard hostnames; tcp or udp apps; redirects on tunnel hostnames.
- DNS records that point straight at a server's IP.
- Several Cloudflare accounts per organization.
- Importing tunnels made by hand. They keep working, untouched.
- 32-bit ARM servers: Cloudflare publishes the image for amd64 and arm64 only.

### Anti-goals

- Deleting a user's DNS because a disk, an agent or a token was unavailable.
- A second process per app, or any new polling by fork on the server.
- The account's API token on a server.

## Approaches

1. **One tunnel per server, configured per app (chosen).** One small process
   whatever the number of apps; publishing changes only Cloudflare's side, so
   the app is not redeployed; works with any compose network setup, since
   the app's host port on 127.0.0.1 is the target.
2. **One tunnel per app, as a sidecar in its compose project.** Better
   isolation, but one always-on container per app on small boxes, and a
   redeploy to publish.
3. **`cloudflared` linked into the agent as a Go library.** Its module needs
   a fork of quic-go that Caddy would then have to use too, and it is not
   offered as a library.

## How it fits together

```
app settings: blog.example.com, via cloudflare, web:8080
      | app.save (committed in the app's config.json)
      v
agent: resolves web:8080 to 127.0.0.1:20013, sends tunnel.state
      v
API reconciler (one server at a time)
      |-- Cloudflare: tunnel, its routes, DNS records
      '-- agent: tunnel.set (tunnel id + encrypted tunnel token)
                   '-- docker run cloudflared --network host
```

The agent's disk stays the truth for what an app publishes. The API holds the
Cloudflare token and is the only side that talks to Cloudflare. Cloudflare's
state is made to match what the agent last reported, so a rollback, a source
update, a delete, a rename or a changed host port all take the same path as a
save.

## 1. App configuration

`model.IngressDomain` gains `via`: `""` (the server's ingress, as today) or
`"cloudflare"`. `model.InstanceHost` gains the same field and renders into it.
Both are `omitempty`, so stored configs and the instance request hash do not
change for existing apps.

Rules for a hostname with `via: cloudflare` (a tunnel hostname):

- `Ingress.Validate`: `via` is one of the two values. A redirect (domain
  level or path rule) may not name a tunnel hostname: "redirects are not
  available on a Cloudflare tunnel hostname".
- `Ingress.DomainNames()` keeps naming every hostname (uniqueness on the
  server). A new `ProxyDomainNames()` leaves tunnel hostnames out; everything
  that assumes "this hostname belongs to Caddy" uses it: `requireCovered`,
  Caddy's `build`, `seedRegistrations`, `domainUsers`, `orphanedBy`. The
  build also leaves out the tunnel hostnames' routes.
- The target is `expose` or `upstream_port` as today, always
  `http://127.0.0.1:<host port>`.

`CheckSave` checks each tunnel hostname the app does not already hold as a
tunnel hostname on that server (held ones pass, so an app stays editable while
Cloudflare is disconnected):

- the server's agent has the feature `tunnel`, else `ErrAgentTooOld`;
- the organization has a usable connection;
- the hostname is a zone's apex or exactly one label under it (longest zone
  wins). Cloudflare's free certificate covers no deeper name, so a deeper one
  would be published with a broken certificate;
- no other server or app of the organization publishes it.

These run from the database only; a save never waits for Cloudflare.

`app_domains` gains a `via` column, so app cards link tunnel hostnames with
`https://` whatever the old `ssl` flag says.

MCP: `save_app`'s ingress domains take `via`; `list_cloudflare_domains`
answers the connection and its domains. No MCP tool connects or disconnects
an account.

## 2. Agent

### Reporting: the `tunnel.state` event

`appagent.TunnelService` reads the apps the way the ingress does and builds
`routes`: `{hostname, app_id, port}`, sorted by hostname, first app wins as in
Caddy's build. The event is

```
{ routes, complete, rev, tunnel_id, container, error }
```

- `rev`: 16 hex digits of the SHA-256 of `routes` and `complete`.
- `complete` is false when apps-data is missing or an app's config cannot be
  read. The API then adds and updates routes but removes nothing.
- `tunnel_id` and `container` (`none`, `running`, `starting`, `failed`): what
  runs here.

It is sent at start, once a minute, and at once after anything that reloads
the ingress today (save, delete, rollback, rename, source update) or changes
the container. Reading is file work only, cached until such a change, so the
minute tick costs nothing. An unreadable apps-data that is an empty mount
point looks like "no apps" (the known limit ingress has too), so a report
whose routes go from some to none with no app command since is sent with
`complete: false`.

### Running: the `tunnel.set` command

`{tunnel_id, token}`; an empty `tunnel_id` removes the container. `token` is
the tunnel token as ECIES ciphertext for the server's public key, so it is
never plain on Redis or in `command_results`. The command is in `OffBridge`
and `OutlivesStream` and bounded at 5 minutes (it pulls an image).

The agent stores `{AGENT_DATA_DIR}/tunnel/tunnel.json` (the id and the
ciphertext) and `token` (plain, 0600, folder 0700), then runs, all arguments
as a `[]string`:

```
docker run -d --name winterflow-cloudflared --restart unless-stopped
  --network host --user <agent uid>:<gid> --read-only --cap-drop ALL
  --security-opt no-new-privileges --memory 256m --pids-limit 256
  --log-opt max-size=5m --log-opt max-file=2
  --label dev.winterflow.tunnel=<tunnel_id>
  -v <data dir>/tunnel/token:/token:ro -e TUNNEL_TOKEN_FILE=/token
  cloudflare/cloudflared:<version>@<digest>
  tunnel --no-autoupdate --metrics 127.0.0.1:0 run
```

- `--network host`: apps listen on 127.0.0.1. Metrics are bound to loopback,
  since the container default is every interface.
- The token is a file: neither argv (the Processes tab shows it) nor env.
- The image is pinned by version and multi-arch digest in one constant and
  changes with Winterflow releases. An agent that starts with another pin, or
  whose container has another tunnel id, replaces the container.

The container's state comes from the status reporter's existing `docker ps
--all`; there is no new poll. A missing container is started again, a failed
start retried after 30 s, doubling up to 10 minutes.

Problems on the settings board (section `tunnel`, so they reach the Inbox):
`tunnel.start` (error: the image could not be pulled or the container not
started) and `tunnel.running` (error: the container keeps restarting or was
stopped). Docker's text goes through `command.ExternalText`.

`tunnel` is a feature an agent reports on amd64 and arm64 only. Rootless
Docker is not supported (its "host" network is not the host's): the service
detects it from `docker info` once, before the first start, and reports
`tunnel.start`.

## 3. API

### Data (migration 0030)

External resources must outlive the rows that asked for them, so the tunnel
and record tables have **no** foreign key to servers or apps.

- `cloudflare_connections`: `org_id` (key, cascades), `account_id`,
  `account_name`, `token_encrypted`, `state` (`active`, `unauthorized`,
  `disconnecting`), `zones` (JSON: id, name, status), `zones_at`, `error`,
  `created_at`, `updated_at`.
- `cloudflare_tunnels`: `server_id` (key), `org_id`, `account_id`,
  `tunnel_id`, `routes` (JSON, the last report), `routes_rev`, `complete`,
  `agent_tunnel_id`, `agent_container`, `config_hash`, `removed` (the server
  was deleted), `want_rev`/`done_rev` (integers), `attempts`, `next_at`,
  `error`, `lease_owner`, `lease_until`, `checked_at`.
- `cloudflare_records`: `(org_id, hostname)` (key), `server_id`, `app_id`,
  `zone_id`, `record_id`, `state` (`pending`, `active`, `conflict`, `error`),
  `conflict` (JSON: the existing records' id, type, content), `replace_ids`
  (JSON: what the user agreed to replace), `error`, `updated_at`.

The API token is sealed with `pkg/secretbox` under a purpose of its own
(`secretbox.NewFor(secret, purpose)`; channels keep today's key and text).
Without `ENCRYPTION_KEY` connecting answers 400, as channels do.

### Cloudflare client

`internal/infra/cloudflare`: `net/http`, no SDK. 15 s per request, responses
capped at 8 MiB, no redirects, errors as typed values (`unauthorized`,
`rate limited` with its retry time, `not found`, `conflict`, other with
Cloudflare's message through `ExternalText`). The base URL is
`CLOUDFLARE_API_URL` (default `https://api.cloudflare.com/client/v4`, https
only, http only to loopback), which tests point at a fake.

### Reconciler

`internal/domain/usecase/cloudflare`, one worker per API process, started
like the rollout worker once commands can flow. An event, a user action or a
connect raises `want_rev` and wakes it; it also looks once a minute (one
indexed query when idle). It takes one server at a time with a 2-minute lease
renewed every 30 s; every write names the lease owner, so replicas never work
on one server together. `done_rev` is set to the `want_rev` it started from;
a change made meanwhile makes it run again, and several merge into one.

A pass for a server:

1. **Plan.** Take the reported routes whose zone the connection has and whose
   hostname no other server holds; the rest get a record row in `error` that
   says why. Nothing published, a removed server or a disconnecting account
   means "remove everything".
2. **Tunnel.** No stored id: look for a tunnel named
   `winterflow-<server_id>` (a create whose answer was lost), else create it.
   Its name holds the server's id, so an exact match is ours.
3. **Routes.** PUT the whole configuration when its hash changed: one rule per
   hostname to `http://127.0.0.1:<port>`, then `http_status:404`.
4. **Connector.** When the agent does not report this tunnel id: get the
   tunnel token, encrypt it for the server, send `tunnel.set`, await it.
5. **DNS.** For each hostname without an active record, list its A, AAAA and
   CNAME records. None: create a proxied CNAME to `<tunnel id>.cfargotunnel.com`
   with the comment "Managed by Winterflow". One that already points at our
   tunnel: adopt it. Anything else: `conflict`, nothing changed.
6. **Removals**, only from a `complete` report: delete the DNS record first,
   then drop the route.

A record is deleted only when Cloudflare still shows the stored record id
pointing at our tunnel; a record the user changed is left alone and forgotten.

Removing everything: DNS records, then `tunnel.set` with no id (waited for at
most 30 s, skipped when the server is gone or offline), then the tunnel with
`cascade=true`, then the rows. A row stays until Cloudflare confirmed.

Failures: `rate limited` waits what Cloudflare asks. `unauthorized` sets the
connection to `unauthorized` and stops all work for it until the user
connects again; nothing is removed. Anything else retries after 30 s,
doubling up to 30 minutes. One bad hostname never holds up the others.

Drift: once a day a pass runs in full (configuration written again, each
record compared). A record deleted by hand is created again; one changed by
hand becomes a `conflict`.

### Conflicts

The app page shows what exists: "blog.example.com already has a DNS record:
A 203.0.113.7". **Replace** sends the ids the user saw. The reconciler lists
the records again and replaces them only when they are exactly those ids, with
Cloudflare's batch call (deletes and the create in one request). The old
record is not restored when the app is unpublished; the confirmation says so.

### Connect, disconnect, server removal

- **Connect** probes the token: it lists zones (Zone Read), tunnels of the
  account (Cloudflare Tunnel Edit) and one zone's DNS records (DNS Edit), and
  names each permission that is missing. Read access is all a probe can prove
  without changing something; a missing write shows at the first publish. A
  token that sees several accounts answers the list and the user picks one.
  Connecting again replaces the token; another account is refused while
  tunnels or records exist.
- **Disconnect** removes everything Winterflow created, then the token. The
  confirmation lists the hostnames that go offline. With a token that no
  longer works, "Disconnect anyway" forgets the rows and shows what is left at
  Cloudflare. The apps keep their setting and are published again after a new
  connect.
- **Removing a server** marks its row `removed` in the same transaction.
- **An app missing from a report** is an ordinary removal; an offline server
  reports nothing, so nothing is removed.

### Routes

All need a signed-in user and act on the caller's organization; those with a
`server_id` pass `RequireServerAccess`.

| Route | Does |
|---|---|
| `GET /api/v1/cloudflare/get-connection` | state, account, domains, published hostnames; never the token |
| `POST /api/v1/cloudflare/connect` | `token`, optional `account_id` (behind `AuthLimit`) |
| `POST /api/v1/cloudflare/refresh-domains` | reads the zones again |
| `POST /api/v1/cloudflare/disconnect` | optional `force` |
| `GET /api/v1/cloudflare/check-hostname` | `server_id`, `hostname`, `app_id`: usable, or why not (database only) |
| `GET /api/v1/cloudflare/get-publications` | `server_id`, optional `app_id`: each hostname's state, error, conflict, and the connector's |
| `POST /api/v1/cloudflare/replace-records` | `server_id`, `hostname`, `record_ids` |
| `POST /api/v1/cloudflare/retry` | `server_id`: run now |

An SSE notification `cloudflare` (`{server_id}`) tells the organization to
read again. Pages also re-read when they become visible or their stream
reconnects, and every 5 s while a shown hostname is `pending`, since a
notification reaches only the replica that did the work.

## 4. Web

**Settings → Organization → Cloudflare.** Not connected: what it does, a link
to Cloudflare's token page, the three permissions to give (Account: Cloudflare
Tunnel, Edit; Zone: DNS, Edit; Zone: Zone, Read) and the token field.
Connected: the account, its domains, the published hostnames with their app
and server, Refresh, Replace token, Disconnect.

```
Cloudflare                                         [Refresh] [Disconnect]
Connected to "Example account"
Domains      example.com · example.org
Published    blog.example.com    Blog on home-server     Live
             shop.example.org    Shop on vps             Needs your OK
```

**App → Configuration → Domains** (the editor, the new-app compose form and
the template form share the row). Each address starts with how it is reached:

```
[Cloudflare Tunnel v] [ blog        ] . [ example.com v ]   [ web:8080 v ] [x]
                      Live · https://blog.example.com
```

- "This server's ingress" keeps today's row. An empty name means the domain
  itself.
- With no connection the Cloudflare choice links to the settings page.
- The section works while the server's ingress is off; only ingress rows then
  say that ingress is off.
- After a save the row shows Publishing, Live, Needs your OK (with Replace) or
  the error with Retry.

**App overview** lists tunnel addresses as `https://` links with the badge
"Cloudflare" and the same states. Inbox problems of section `tunnel` open the
Cloudflare settings page.

## 5. Security

- The API token can change DNS for every zone it covers. It is sealed at rest,
  never returned, logged or sent to a server. The page advises limiting it to
  the zones to publish on.
- A tunnel token lets its holder serve that server's hostnames. It exists on
  that server only.
- **Cloudflare can reach local ports.** The tunnel's routes live at
  Cloudflare and the connector is on the host's network, so whoever controls
  the Cloudflare account could route a hostname to any port on the server's
  loopback. The settings page and the docs say so.
- **Tunnel traffic does not pass the ingress throttle.** This is an explicit
  exception to the rule in `CLAUDE.md`, which is changed with this feature:
  Caddy may be off, and Cloudflare is what faces the internet. Apps see the
  visitor's address in `CF-Connecting-IP`.
- Everything is scoped by organization in SQL; a hostname of another
  organization is never named.

## 6. Old peers

An agent without `tunnel` would treat `via` as an ordinary hostname, so the
API refuses such a save. After a downgrade the container keeps running and the
stored routes stay; Caddy leaves the uncovered hostname out with a warning. An
older API ignores `tunnel.state`.

## 7. Testing

- Unit: validation, the Caddy build with tunnel hostnames, routes and `rev`,
  the docker arguments, each reconciler step, and the removal guards.
- A fake Cloudflare (`internal/infra/cloudflare/cftest`) that behaves like the
  API for the calls used, with injectable failures. The contract suite runs
  against it on SQLite and Postgres: connect, publish, conflict and replace,
  unpublish, disconnect, server removal, revoked token, two workers.
- Failure cases that must have a test: apps-data unreadable, a lost create
  answer, a crash between each two steps, a changed record at removal, a rate
  limit, an offline agent, two servers claiming one hostname.
- Web: unit tests of the row, the settings page and the states; one Playwright
  flow against the fake.

### Not verified against the real service

No Cloudflare account is available to the build, so these stay assumptions
until someone runs the checklist in `docs/recipes/cloudflare-tunnel.md`:
`name` filters matching exactly (the client compares again), `cascade=true` on
delete (taken from `cloudflared`'s own client), the batch call being atomic,
the errors for an existing record, and the permission names on the token page.

## 8. Documentation

The recipe starts with the built-in way and keeps the manual one after it.
`.env.example` gets `CLOUDFLARE_API_URL`. `CLAUDE.md` gets a Cloudflare
paragraph and the throttle exception.
