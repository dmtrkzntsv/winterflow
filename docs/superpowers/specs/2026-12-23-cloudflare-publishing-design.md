# Publishing apps through Cloudflare Tunnel

Date: 2026-12-23. Status: reviewed, ready for planning.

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
      | save-app: the API claims the hostname for this app and server,
      |           then app.save (committed in the app's config.json)
      v
agent: resolves web:8080 to 127.0.0.1:20013, sends tunnel.state
      v
API reconciler (one server at a time)
      |-- Cloudflare: tunnel, its routes, DNS records
      '-- agent: tunnel.set (tunnel id + encrypted tunnel token)
                   '-- docker run cloudflared --network host
```

Three facts, each with one owner:

- **The claim** (the API's database) says that a signed-in user published this
  hostname from this app on this server. Without one nothing is published,
  whatever an agent reports.
- **The report** (the agent) says which port the hostname leads to now, and
  whether the app still has it. A rollback, a source update, a rename or a
  changed port reaches the API this way, the same as a save.
- **Cloudflare** is made to match the claims that have a port.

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

`CheckSave`, for every save that contains a tunnel hostname:

- the server's agent has the feature `tunnel`, else `ErrAgentTooOld`. Held
  hostnames are not exempt: an agent that does not know `via` would serve
  them through the ordinary ingress.

And for each tunnel hostname this app has no claim on (claimed ones pass, so an
app stays editable while Cloudflare is disconnected):

- the organization has a usable connection;
- the hostname is a zone's apex or exactly one label under it (longest zone
  wins). Cloudflare's free certificate covers no deeper name, so a deeper one
  would be published with a broken certificate;
- no other app of the organization has a claim on it. The refusal names that
  app, or says that the name is still being removed. So a hostname moves in
  two steps, and no two servers ever compete for it.

`DispatchSave` stores the claims just before it sends the command (the primary
key decides a race). These checks use the database only; a save never waits for
Cloudflare. A template instance goes through the same two calls.

`app_domains` gains a `via` column, so app cards link tunnel hostnames with
`https://` whatever the old `ssl` flag says.

MCP: `save_app`'s ingress domains take `via`; `list_cloudflare_domains`
answers the connection and its domains. No MCP tool connects or disconnects
an account.

## 2. Agent

### Reporting: the `tunnel.state` event

`appagent.TunnelService` reads the apps the way the ingress does. The event is

```
{ epoch, seq,
  apps: [{app_id, routes: [{hostname, port}]}],
  held, tunnel_id, container, connections, serving, error }
```

- `apps` names **every app whose configuration was read**, with all of its own
  tunnel hostnames (two apps may name the same one; the claim decides) and an
  empty list for one that publishes nothing. An app that could not be read is left out.
  Absence is never evidence of a removal: an unmounted disk, an empty
  apps-data or a broken file reports fewer apps and changes nothing.
- `epoch` and `seq` order the reports. `epoch` is kept in `tunnel.json` and
  grows at every agent start: the larger of the stored one plus 1 and the clock
  in milliseconds. `seq` counts within it. The API drops a report that is not
  newer than the stored one; a lower epoch is taken only when the higher one
  has been silent for 10 minutes (the file was lost and the clock went back).
- `held` are ports the agent still holds although no app publishes on them.
- `tunnel_id`, `container` (`none`, `running`, `starting`, `failed`,
  `unmanaged`: our container runs, but this agent lost its stored token),
  `connections` and `serving` (the hostnames in the configuration the connector
  has applied) say what runs here.

It is sent at start, once a minute, and at once after anything that reloads
the ingress today (save, delete, rollback, rename, source update) or changes
the container. (Changed during the build: also right after an app's files are
committed, before the deploy, which can take long.) The app list is cached until such a change, so the minute tick
costs no disk work.

### Running: the `tunnel.set` command

`{tunnel_id, token, ack, remove}`:

- `tunnel_id` and `token`: run this tunnel. `token` is the tunnel token as
  ECIES ciphertext for the server's public key, so it is never plain on Redis
  or in `command_results`. Left out, the running tunnel stays as it is.
- `ack` (`epoch`, `seq`): the newest report that what Cloudflare now has was
  made from (see **Held ports**). The agent keeps the highest one it got, so a
  command that arrives late changes nothing.
- `remove`: a tunnel id. The container and both files are deleted only when
  they belong to it, so a late removal never stops a newer tunnel.

It is in `OffBridge` and `OutlivesStream` and bounded at 5 minutes (it pulls an
image).

The agent stores `{AGENT_DATA_DIR}/tunnel/tunnel.json` (id, ciphertext,
metrics port, held ports) and `token` (plain, 0600, folder 0700), then runs,
all arguments as a `[]string`:

```
docker run -d --name winterflow-cloudflared --restart unless-stopped
  --network host --userns host --user <uid>:<gid> --read-only --cap-drop ALL
  --security-opt no-new-privileges --memory 256m --pids-limit 256
  --log-opt max-size=5m --log-opt max-file=2
  --label dev.winterflow.tunnel=<tunnel_id>
  -v <data dir>/tunnel/token:/token:ro -e TUNNEL_TOKEN_FILE=/token
  cloudflare/cloudflared:<version>@<index digest>
  tunnel --no-autoupdate --metrics 127.0.0.1:<metrics port> run
```

- `--network host`: apps listen on 127.0.0.1. `--userns host` lets it work,
  and lets the token be read, on a daemon with `userns-remap`.
- The user is the agent's own; when the agent runs as root it is 65532 (the
  image's user), which then owns the token file.
- Metrics are bound to loopback, since the container default is every
  interface. The port is a free one picked at each new container.
- The token is a file: neither argv (the Processes tab shows it) nor env.
- A container of that name without the label is not ours: it is never touched,
  and `tunnel.start` says so.
- The image is pinned by version and multi-arch digest in one constant and
  changes with Winterflow releases. An agent that starts with another pin, or
  whose container has another tunnel id, replaces the container.

The container's state comes from the status reporter's existing `docker ps
--all`; there is no new poll by fork. While it runs, two GETs a minute on its
loopback metrics port (3 s, 1 MiB) give `connections` (`/ready`) and the rules
the connector has applied (`/config`); every 5 s for two minutes after a
`tunnel.set` or a changed report, so the page turns Live quickly.

A missing container is created, a stopped one started and one that cannot
start is recreated with a new metrics port, after 30 s, doubling up to 10
minutes. A `tunnel.set` resets that wait, which is what Retry does.

Problems on the settings board (section `tunnel`, so they reach the Inbox):

- `tunnel.start` (error): the image could not be pulled or the container not
  started or kept running. Docker's text goes through `command.ExternalText`.
- `tunnel.connection` (error): it runs, but has had no connection to
  Cloudflare for two minutes: "allow outgoing connections to port 7844 (TCP
  and UDP)".

`tunnel` is a feature an agent reports on amd64 and arm64 only. Rootless
Docker is not supported (its "host" network is not the host's): `docker info`
is read once, before a container is first created, and `tunnel.start` says so.

### Held ports

A host port freed by one app may be given to another. If Cloudflare still
routed the old hostname to it, a private app would be public. So the agent
holds every port it ever reported for a tunnel hostname, on disk, and
`ports.go` treats a held port as taken by another app, for allocation and for
pins. A port is released only when all three are true:

1. no app publishes on it now;
2. the API acknowledged a report at least as new as the first one without it,
   so nothing the API still does can route to it;
3. the configuration the connector has applied does not name it, or no
   connector container exists. When `/config` cannot be read, it stays held.

The API acknowledges whenever a report has `held` ports, with or without a
tunnel. An agent that lost `tunnel.json` holds every port (`held: [0]`) until it
has a tunnel again and has read the applied configuration, then only the ports
that configuration names. An app's deletion is noted in `tunnel.json` before its
folder goes, so a stop in between never holds its port for good. A port typed by hand (`upstream_port`) is outside this: nobody
allocates it.

## 3. API

### Data (migration 0030)

What exists at Cloudflare must outlive the rows that asked for it, so the
tunnel and hostname tables have **no** foreign key to servers or apps.

- `cloudflare_connections`: `org_id` (key), `account_id`, `account_name`,
  `token_encrypted`, `state` (`active`, `unauthorized`, `disconnecting`),
  `zones` (JSON: id, name, status), `zones_at`, `error`, `created_at`,
  `updated_at`. Organizations cannot be deleted today; the reference to them
  does not cascade, so whoever adds that must disconnect first.
- `cloudflare_tunnels`, one per server: `server_id` (key), `org_id`,
  `create_id`, `tunnel_id`, the agent's last report (`report`, `epoch`, `seq`,
  `reported_at`), `config_hash`, `want_rev`, `done_rev`,
  `attempts`, `next_at`, `error`, `lease_owner`, `lease_gen`, `lease_until`,
  `verified_at`.
- `cloudflare_hostnames`, the claims and what was made for them:
  `(org_id, hostname)` (key), `server_id`, `app_id`, `claimed_at`, `port` (the
  last reported one; NULL until the first report, and again when the tunnel is
  removed, so a later connect waits for a fresh report), `removing`, `zone_id`,
  `create_id`, `record_id`, `state` (`pending`, `active`, `conflict`,
  `error`), `conflict` (JSON: the records found), `replace` (JSON: the records
  the user agreed to replace), `error`, `updated_at`.

`create_id` is 16 random hex digits stored **before** the create is sent. The
tunnel is named `winterflow-<create_id>` and the DNS record's comment is
`Managed by Winterflow (<create_id>)`. Something is ours only when its id is
stored or it carries our `create_id`, never because it has an expected name or
points at our tunnel.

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

### Claims and reports

A stored report updates the claims of that server, in one transaction:

- an app in the report has a claimed hostname: its `port` is set;
- an app in the report no longer has it: `removing`, unless the claim is in its
  grace, the 15 minutes after its save (`claimed_at`), whether or not it had a
  port: the save may still be under way, or the report be older than it (a
  hostname taken out and put back). A save that went through ends the grace
  of the app's claims it leaves out, but not of one made since it was sent (a
  later save's), and a rollback that of all of them, before the command is
  sent (`EndGrace`), so an unpublish needs only the first report without the
  name. A create that its agent refused, or that could not be sent, ends the
  grace of its claims only when the API chose the app's id, since the next try
  may then be another app, which the claims would keep off its own address. A
  form chooses the id itself and sends the same one again, so its claims keep
  their grace: an earlier try whose answer was lost may still need them. That
  costs at most the 15 minutes during which another app can't take the name.
  Known limits: when a create under an id the API chose fails late (a git
  source), it can end the grace of a second save of that app, whose address
  then needs **Publish**; a claim made in the same second as the save that
  leaves it out keeps its grace;
- an app that is not in the report: nothing changes, however long it lasts.
  Deleting the app through Winterflow marks its claims `removing` in the
  transaction that deletes its row; an app dropped after being missing for 30
  days (`SyncApps`) does not. A claim past its grace that never had a port belongs to
  a save that failed, and is deleted when nothing was made for it (no create id
  or record id); one something was made for follows the rules above;
- a reported tunnel hostname without a claim (a rollback brought it back, or
  another app holds it) is not published. The app page says so, with a
  **Publish** button that makes the claim after the same checks as a save.

Saving the hostname again clears `removing`. The connection's state is changed
only while it still has the token the caller worked with, so an answer to an old
token never marks a renewed connection. A claim whose app is gone from the
disk without a trace can be released by hand on the settings page.

### Reconciler

`internal/domain/usecase/cloudflare`, one worker per API process, started
like the rollout worker once commands can flow. A changed report, a user action
or a connect raises `want_rev` and wakes it; it also looks once a minute (one
indexed query when idle).

**One writer.** It takes one server at a time with a 2-minute lease, renewed
every 30 s. Each acquisition adds one to `lease_gen`, and every database write
of the pass names it. A failed renewal cancels the pass. Each write to
Cloudflare first confirms that the lease has at least 60 s left, more than the
15 s a request may take. A pass that took over an expired lease, or follows a
write whose answer was lost, trusts neither `config_hash` nor a missing id and
reads Cloudflare first.

`done_rev` is set to the `want_rev` the pass started from, so a change made
meanwhile makes it run again, and several merge into one.

A pass for a server, on the claims that have a port and are not `removing`:

1. **Check.** A claim whose zone the connection no longer has gets `error`. A
   server whose agent lost the feature `tunnel` (a downgrade) counts as having
   no routes: held ports no longer protect anyone there. Its DNS records and
   claims stay, with "update the server's agent".
2. **Tunnel.** No `tunnel_id`: store a `create_id`, look for a tunnel of that
   name, else create it.
3. **Routes.** PUT the whole configuration when its hash changed: one rule per
   hostname to `http://127.0.0.1:<port>`, then `http_status:404`.
4. **Agent.** Send `tunnel.set` when the agent reports another tunnel id or an
   `unmanaged` container (with the token, encrypted for the server) or `held` ports. Its `ack` is the
   report this pass started from.
5. **DNS.** For each hostname without an active record, list its A, AAAA and
   CNAME records. None: store a `create_id`, then create a proxied CNAME to
   `<tunnel id>.cfargotunnel.com`. One with our `create_id`: take its id.
   Anything else, even one that points at our tunnel: `conflict`, nothing
   changed.
6. **Removals.** For a `removing` claim: delete the DNS record, then PUT the
   configuration without it, then acknowledge, then delete the claim.

A record is deleted only when Cloudflare still shows the stored id pointing at
our tunnel; one the user changed is left alone and forgotten. A create whose
answer was lost is looked up by its `create_id` before the claim goes, twice,
30 s apart, so a record that appears late is still found.

With no claims left on the server, or the server deleted: `tunnel.set` with
`remove`, then the tunnel is deleted with `cascade=true`, then its row. Every
row is deleted with its `want_rev`, `lease_gen` and (a claim) `removing` as
conditions, so a hostname published during the removal is kept and handled by
the next pass. What was deleted at Cloudflare is written down before that, in a
write of its own that depends only on the lease and the id: a deleted record
clears `record_id`, `create_id` and `active`, a deleted tunnel its ids, the
`config_hash` and the ports of the server's claims. So a kept claim never
points at something that is gone.

**A connector nobody wants.** When an agent reports a tunnel id that is not its
server's current one, whoever handles the report sends `tunnel.set` with
`remove` for that id. An agent that was offline during a disconnect is cleaned
up this way at its next report, with nothing to remember. A deleted server's
agent can no longer be told; its tunnel is gone at Cloudflare, so the token
left there is worthless, and the installer removes the container on
`--reenroll` and `--uninstall`.

Failures: `rate limited` waits what Cloudflare asks. `unauthorized` sets the
connection to `unauthorized` and stops all work for it until the user connects
again; nothing is removed. Anything else retries after 30 s, doubling up to 30
minutes. One bad hostname never holds up the others.

Drift: once a day a pass reads everything again. A record deleted by hand is
created again; one changed by hand becomes a `conflict`.

### Live

A hostname is **Live** only when its record is active and the agent reports
this tunnel with at least one connection and the hostname in `serving`. Until then it is **Connecting**; after two minutes the page shows
the `tunnel.connection` text.

A server whose last `tunnel.state` is older than 3 minutes makes its hostnames
**Server is offline** instead of Live, Connecting or Publishing. What the user
can settle without the server keeps its own status: removing, an error, a
conflict, no connection. A server that never reported is waited for. One
whose agent does not have the `tunnel` feature (a downgrade) sends no reports at
all, so there the page says to update the agent instead. With a
refused token (`unauthorized`) a live hostname stays Live; any other says to
connect the account again.

A conflict reads **Publishing** from the moment the user agrees to **Replace**,
while the connection is active, also with the server offline: the change is made
at Cloudflare. The pass uses the consent up, or drops it when it finds other
records than those agreed to; the row then reads **Needs your OK** again.

### Conflicts

The app page shows what exists: "blog.example.com already has a DNS record:
A 203.0.113.7". **Replace** sends back the records the user saw (id, type,
content, proxied, modified time). The reconciler lists the records again and
replaces them only when they are exactly those, with Cloudflare's batch call
(deletes and the create in one request); otherwise the consent is dropped and
the page shows the new state. Consent ends with the claim. Cloudflare has no
conditional write, so an edit in the moment between that check and the batch is
not seen. The old record is not restored when the app is unpublished; the
confirmation says so.

### Connect, disconnect, server removal

- **Connect** probes the token: it lists zones (Zone Read), tunnels of the
  account (Cloudflare Tunnel Edit) and one zone's DNS records (DNS Edit), and
  names each permission that is missing. Read access is all a probe can prove
  without changing something; a missing write shows at the first publish. A
  token that sees several accounts answers the list and the user picks one.
  Connecting again replaces the token, but not with one that could no longer
  clean up: another account, or a token that does not see every domain
  Winterflow has records in, is refused, naming them. The old token stays.
- **Disconnect** removes everything Winterflow created, then the token. The
  confirmation lists the hostnames that go offline. Where Winterflow can't
  clean up (Cloudflare refused the token, a disconnect fails, or a plain
  disconnect is refused because the stored token can't be used),
  "Disconnect anyway" forgets the ids and shows what is left at Cloudflare. It
  is refused on a connection that works, which was repaired meanwhile.
  The claims stay, without resources, so the apps are published
  again after a new connect; an offline server's connector is stopped at its
  next report.
- **Removing a server** marks its claims `removing` in the same transaction.
- **An offline server** reports nothing, so nothing of it is removed.

### Routes

All need a signed-in user and act on the caller's organization; those with a
`server_id` pass `RequireServerAccess`.

| Route | Does |
|---|---|
| `GET /api/v1/cloudflare/get-connection` | state, account, domains, published hostnames; never the token |
| `POST /api/v1/cloudflare/connect` | `token`, optional `account_id` (behind `AuthLimit`) |
| `POST /api/v1/cloudflare/refresh-domains` | reads the zones again |
| `POST /api/v1/cloudflare/disconnect` | optional `force` |
| `GET /api/v1/cloudflare/check-hostname` | `server_id`, `hostname`, `app_id`: usable, or why not, also when another app of the server has it through ingress (database only) |
| `GET /api/v1/cloudflare/get-publications` | `server_id`, optional `app_id`: each hostname's state, error, conflict, and the connector's |
| `POST /api/v1/cloudflare/replace-records` | `server_id`, `hostname`, `records` as shown |
| `POST /api/v1/cloudflare/publish-hostname` | `server_id`, `app_id`, `hostname`: claim a reported one |
| `POST /api/v1/cloudflare/release-hostname` | `hostname`: only one whose app the server does not report |
| `POST /api/v1/cloudflare/retry` | `server_id`: run now |

An SSE notification `cloudflare` (`{server_id}`) tells the organization to
read again. Pages also re-read when they become visible or their stream
reconnects, and every 5 s while something shown is changing (every 30 s
otherwise; changed during the build), since a notification reaches only the
replica that did the work.

## 4. Web

**Settings → Organization → Cloudflare.** Not connected: what it does, a link
to Cloudflare's token page, the three permissions to give (Account: Cloudflare
Tunnel, Edit; Zone: DNS, Edit; Zone: Zone, Read) and the token field.
Connected: the account, its domains, the published hostnames with their app
and server (Release on one whose app is gone), Refresh, Replace token,
Disconnect.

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
- With ingress off and no connection there are no address rows. On a server
  with the feature `tunnel` the line that says so ("People reach the app on the
  port its compose file publishes.") goes on with "To publish the app on your
  own domain, connect Cloudflare in Settings.", a link to the settings page;
  the template form has that sentence alone (wording changed during the build).
  It is the one place
  the pages change for an organization without a connection. An account that
  can't be read is said there, with "Try again".
- What the text says of an address taken away holds for a draft too: the agent
  reports what is saved, deployed or not.
- The section works while the server's ingress is off; only ingress rows then
  say that ingress is off.
- After a save the row shows Publishing, Connecting, Live, Needs your OK (with
  Replace), Not published (with Publish, after a rollback), Server is offline,
  or the error with Retry.

**App overview** lists tunnel addresses as `https://` links with the badge
"Cloudflare" and the same states. Inbox problems of section `tunnel` open the
Cloudflare settings page.

## 5. Security

- The API token can change DNS for every zone it covers. It is sealed at rest,
  never returned, logged or sent to a server. The page advises limiting it to
  the zones to publish on.
- A tunnel token lets its holder serve that server's hostnames. It exists on
  that server only.
- **Cloudflare can reach what the server can.** The tunnel's routes live at
  Cloudflare and the connector is on the host's network, so whoever controls
  the Cloudflare account could route a hostname to any port on the server and
  to any machine it can reach, such as a router's admin page or another machine
  on the LAN. The settings page and the docs say so.
- **Tunnel traffic does not pass the ingress throttle.** This is an explicit
  exception to the rule in `CLAUDE.md`, which is changed with this feature:
  Caddy may be off, and Cloudflare is what faces the internet. Apps see the
  visitor's address in `CF-Connecting-IP`.
- **A server cannot publish on its own.** An agent's report only gives the port
  of a hostname a signed-in user claimed for that app on that server, so a
  taken-over server cannot create names under the organization's domains.
- A port is not given to another app while Cloudflare may still route to it.
- Everything is scoped by organization in SQL; a hostname of another
  organization is never named.

## 6. Old peers

An agent without `tunnel` would treat `via` as an ordinary hostname, so the
API refuses every save that has one, claimed or not. After a downgrade the
connector container keeps running, but the reconciler takes the routes out of
the tunnel's configuration, since that agent holds no ports; an update of the
agent brings them back. A rollback on such an agent can still bring back a
`via` hostname that a wildcard registration covers, and its ingress would serve
it: a known limit, stated in the docs. An older API ignores `tunnel.state`.

## 7. Testing

- Unit: validation, the Caddy build with tunnel hostnames, routes and `rev`,
  the docker arguments, each reconciler step, and the removal guards.
- A fake Cloudflare (`internal/infra/cloudflare/cftest`) that behaves like the
  API for the calls used, with injectable failures. The contract suite runs
  against it on SQLite and Postgres: connect, publish, conflict and replace,
  unpublish, disconnect, server removal, revoked token, two workers.
- Failure cases that must have a test: apps-data unmounted or empty after a
  restart, one unreadable app, a lost create answer (then unpublish), a crash
  between each two steps, a record changed before removal or replace, a user's
  own record pointing at our tunnel, a publish during the removal, a stale
  lease holder, a rate limit, an agent offline during disconnect, a report
  with an unclaimed hostname, a held port, a downgraded agent, a stopped
  container, a blocked port 7844, a
  `tunnel.set` that arrives late, a report from before an agent restart, a
  reconnect before the first report.
- Web: unit tests of the row, the settings page and the states; a scripted browser
  run against the fake for the UI review (the repo has no e2e suite to extend).

### Not verified against the real service

No Cloudflare account is available to the build, so these stay assumptions
until someone runs the checklist in `docs/recipes/cloudflare-tunnel.md`:
`name` filters matching exactly (the client compares again), `cascade=true` on
delete (taken from `cloudflared`'s own client), the batch call being atomic,
`comment.exact` as a filter, the errors for an existing record, and the permission names on the token page.

## 8. Documentation

The recipe starts with the built-in way and keeps the manual one after it.
`.env.example` gets `CLOUDFLARE_API_URL`. `CLAUDE.md` gets a Cloudflare
paragraph and the throttle exception.
