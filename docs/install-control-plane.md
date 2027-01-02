# Installing a control plane

A control plane is the API (web UI, database, certificate signing) plus a hub
(the gRPC endpoint agents dial over mTLS), joined by a Redis bus, on one host.
`scripts/install-control-plane.sh` sets all of it up. Agents are added later
from the web UI.

Status: the script is covered by `scripts/install_control_plane_test.sh`
(dry-run, scratch root) but has not been run on a real host yet. Expect to
read its output.

## Prerequisites

- Debian or Ubuntu with systemd (other distros are refused), root access.
- Caddy (or any proxy) in front of the API, terminating TLS with your
  Cloudflare certificates and proxying to `127.0.0.1:<API port>`. The
  installer does not install or configure Caddy; it binds the API to
  loopback only and prints the address to proxy to, with the snippet
  `reverse_proxy 127.0.0.1:<port> { header_up X-Forwarded-For {client_ip} }`.
  The API's per-IP limits read the client address from the last
  `X-Forwarded-For` entry, only on connections from loopback (`X-Real-IP` is
  ignored: a plain proxy passes a client-supplied one through), so the proxy
  must overwrite it with the real client, as the snippet does. Behind
  Cloudflare, configure Caddy's global options so `{client_ip}` resolves to
  the visitor: `servers { trusted_proxies static <Cloudflare ranges>
  client_ip_headers CF-Connecting-IP }` (or the `trusted_proxies cloudflare`
  module). Otherwise every client shares Cloudflare's edge address for the
  limits.
- The hub port (default 50051) reachable from the internet, with no proxy in
  front: agents verify the hub's certificate against the Winterflow CA. The
  installer does not touch the firewall.
- Access to the release mirror (Cloudflare R2, private): export
  `WINTERFLOW_R2_ENDPOINT` (`https://<account_id>.r2.cloudflarestorage.com`),
  `WINTERFLOW_R2_ACCESS_KEY_ID` and `WINTERFLOW_R2_SECRET_ACCESS_KEY`. The
  script downloads `winterflow-api` and `winterflow-hub` with
  `curl --aws-sigv4` (curl 7.75+) and verifies `SHA256SUMS`.
- PostgreSQL and Redis are installed from distro packages after asking, if
  missing (`--yes` assumes yes).
- No standalone Winterflow on the same machine. A server that is connected to
  Winterflow (`install-agent.sh`) may be there.

## Running it

```sh
export WINTERFLOW_R2_ENDPOINT=https://<account_id>.r2.cloudflarestorage.com
export WINTERFLOW_R2_ACCESS_KEY_ID=...
export WINTERFLOW_R2_SECRET_ACCESS_KEY=...
sudo -E bash scripts/install-control-plane.sh --web-url https://app.example.com \
  --hub-addr hub-01.example.com:50051
```

Flags (see `--help` for the full text): `--web-url`, `--port` (API port,
default 8080), `--hub-addr host:port` (its host goes into the hub certificate
and is the hub's id), `--capacity` (default 1000), `--redis-bind` and
`--redis-host` (extra address and certificate name for hubs on other machines,
e.g. a Tailscale IP and name; repeatable), `--version`, `--r2-bucket`
(default `ship`; releases published before the move to ship are only in
the old `econumo` bucket: pin one of those with `--r2-bucket econumo` and a
token for that bucket), `--yes`, `--dry-run` (prints every file and command, no
root needed), `--uninstall`.

## What it creates

- System users `winterflow-api` and `winterflow-hub`; only the API user can
  read the CA key. Units `winterflow-api` and `winterflow-hub`, hardened, with
  CPU and memory limits; logs in the journald namespace `winterflow`
  (`journalctl --namespace winterflow -u winterflow-api -u winterflow-hub -f`).
- Binaries `/usr/local/bin/winterflow-api` and `winterflow-hub`.
- `/var/lib/winterflow-control`: the Winterflow CA, the hub certificate and
  the services' homes. It is separate from the agent's `/var/lib/winterflow`.
- `/etc/winterflow/control-plane.env` (generated Postgres and Redis
  passwords and the JWT secret; root only, back it up),
  `control-plane-api.env` and `control-plane-hub.env`. Every run
  writes the API's and the hub's file anew, so keep settings of your own, such
  as the `CLOUDFLARE_OAUTH_*` ones, in a file of theirs
  ([how](recipes/cloudflare-tunnel.md#connect-with-cloudflare-instead-of-a-token)).
  The API's port and address are `WEB_PORT` and `WEB_LISTEN_ADDR` there; they
  were `API_PORT` and `API_LISTEN_ADDR`, which a rerun renames with the same
  values. When the installed release is too old to know the new names, the
  installer writes both.
- Postgres role and database `winterflow`, created only if absent; the global
  Postgres configuration is not changed.
- A dedicated Redis instance, `redis-server@winterflow`, config
  `/etc/redis/redis-winterflow.conf`: TLS only on port 6380 with a password,
  certificate issued by the Winterflow CA; bound to localhost plus any
  `--redis-bind` addresses; Redis 7 or newer. The distro's default Redis is
  never touched. Its users live in the aclfile
  `/var/lib/redis/winterflow/users.acl` (see [Redis users](#redis-users)).

## Redis users

Every hub connects to Redis as its own user, `hub:<hub id>`, with a random
password; there is no shared hub password. A hub's user may write only its
own keys (`hub:status:<id>`, `hub:draining:<id>`), read every hub's status,
publish only on `hub:requests`, `bus:responses` and `bus:events`, and
subscribe only to `bus:requests:<id>`, `hub:responses:<id>` and
`hub:broadcast`. Because a hub can list key names, keep nothing but
Winterflow's `hub:*` keys in this instance.

- The admin user (`default`, the password in
  `/etc/winterflow/control-plane.env`) stays on the control-plane host: only
  the API (`control-plane-api.env`) has it. The API creates, resets and
  deletes the hubs' users and saves them to the aclfile (`ACL SAVE`), so they
  survive restarts. The installer writes the aclfile's `default` line (the
  admin password's hash) and keeps every hub user on reruns.
- Joining a hub (`install-hub.sh`) creates its user, or resets its password
  on a rejoin and disconnects the old sessions; the credentials come back
  with the hub's certificate and go to the hub's `/etc/winterflow/hub.env`.
  No Redis password is ever typed on a hub machine.
- The control plane's own hub gets its user from `winterflow-api hub-trust`,
  run by the installer on every run (it resets the password, writes it to
  `control-plane-hub.env` and restarts the hub). That env file never holds
  the admin password. A rerun whose `hub-trust` fails after the reset leaves
  the local hub unable to log in to Redis; rerun the installer to recover.
- `winterflow-api hub-retire` removes access: retiring a hub (or its last
  active certificate) deletes its Redis user and disconnects it. The
  installer's changed-`--hub-addr` path does the same for the old hub id.

## Rerun and upgrade

Rerunning keeps the CA, passwords, JWT secret and data, updates the binaries
and units, and restarts the services. A changed `--hub-addr` reissues the hub
certificate (the CA is kept) and, once the new one is trusted, retires the
old hub id's certificates (`winterflow-api hub-retire`); a retire that fails
only warns and is retried on the next run. Pass `--version vX.Y.Z` to pin a release.

Upgrade the control plane before the agents. An API that is older than an agent
ignores the events it does not know and logs a warning for each; the agent's
Cloudflare Tunnel report comes every minute.

### Upgrading to this version

The API's `API_PORT` and `API_LISTEN_ADDR` are now `WEB_PORT` and
`WEB_LISTEN_ADDR`, and the new names win wherever they are set. The installer
renames them in its own files. If a drop-in of `winterflow-api` (`systemctl edit
winterflow-api`) sets the port or address, in an `Environment=` line or a file it
loads with `EnvironmentFile=`, the rerun may stop before changing Winterflow and
name the file and the line:

- An old name: rename it to the new one.
- An `Environment=` line: systemd ranks the installer's file above it, so move
  the setting to a file of your own loaded by `EnvironmentFile=`.
- Going back to a release from before the rename: any such setting stops the
  rerun. Comment it out for the install and put it back afterwards under the
  names that release reads (`API_PORT`, `API_LISTEN_ADDR`).

Rerun `install-control-plane.sh` and every `install-hub.sh` before agents
update. Hub certificates now carry a `winterflow-hub:<id>` URI name, which
`pki` and `join` add when they reissue the certificate; upgraded agents refuse
a hub certificate without it. The control-plane installer reissues its own
hub's certificate by itself and records it as trusted (`winterflow-api
hub-trust`). A hub joined before this version has a certificate without the
URI and no record on the control plane: rerun its `install-hub.sh` with a new
join token (`--token` or `WINTERFLOW_HUB_TOKEN`, made with `hub-token`
below); without one the rerun stops and asks for it. An agent's `hub.json`
overrides later `HUB_HOST` edits in its settings file.

The Redis certificate no longer lists the host's own name (FQDN). Joined hubs
that reach Redis by that name need it back: rerun `install-control-plane.sh`
with `--redis-host <fqdn>` (kept for later reruns). Hubs that use an address
given with `--redis-bind`/`--redis-host` are not affected. An existing CA
keeps its old path-length setting; nothing to do about it.

Hubs now log in to Redis as their own users (see [Redis users](#redis-users))
and need Redis 7 or newer on the control plane. Rerun
`install-control-plane.sh` first (it adds the aclfile and gives the local hub
its user), then rerun every other hub's `install-hub.sh` with a new join token
and `--redis-addr <cp-host>:6380` in place of the removed `--redis-url`.

## Back up the CA

Back up `/var/lib/winterflow-control/pki/ca.key` and `ca.crt` (with the
database and `/etc/winterflow`). Losing them means re-joining every hub and
re-enrolling every agent: nothing else can sign certificates the agents
accept. The installer repeats this when it finishes.

## A hub key leaked or a hub removed

On the control-plane host, with the API's environment:

```sh
sudo bash -c 'set -a; . /etc/winterflow/control-plane-api.env; exec winterflow-api hub-retire --hub <hub id>'
```

(`--fingerprint <sha256>` retires one certificate instead.) When the hub has
no active certificate left, its Redis user is deleted too, cutting it off
from the bus at once; the command needs Redis for that (the API's env has
its settings), and if Redis was down a rerun finishes the deletion. It
exits with status 3 when there was nothing to retire and nothing left to
delete, 1 on any failure. Agents stop
accepting the retired certificate when they next ask the API for the set of
certificates they pin: at their next start, and every 6 hours while
connected. Rejoining the hub (rerun `install-hub.sh` on it with a new token)
stops the hub briefly (it drains first), gives it a new key and certificate,
retires its older ones and restarts it; if the join fails the hub is started
again with its old certificate. Once an agent
has pinned a set, retiring every certificate makes it refuse every hub until
the API trusts one again; it does not fall back to checking the CA only.

## Uninstall

`sudo bash scripts/install-control-plane.sh --uninstall` stops and removes the
API and hub units and binaries and disables `redis-server@winterflow`. It
keeps `/var/lib/winterflow-control` (the CA), the `/etc/winterflow` env files,
the Redis config and data, and the Postgres database. There is no `--purge`.

## Adding a hub

A second hub runs on another machine with `scripts/install-hub.sh`; it holds
no data and joins the existing control plane.

1. Let remote hubs reach Redis: install the control plane with `--redis-bind`
   (an address of this host, e.g. its Tailscale IP) and `--redis-host` (the
   name to put in the Redis certificate, e.g. its Tailscale name); rerun it
   if it was installed without them. Hubs connect over TLS only, to
   `<cp-host>:6380` (a name or address in the Redis certificate), each as its
   own Redis user that the join creates; the admin password stays here.
2. On the API host, create a one-time join token (valid 1 hour, single use;
   the command needs the API's environment, `DATABASE_URL` above all):

   ```sh
   sudo bash -c 'set -a; . /etc/winterflow/control-plane-api.env; exec winterflow-api hub-token'   # --ttl 30m for another lifetime
   ```

   Whoever holds the token chooses the new hub's host name (any but one a
   running hub already uses), so hand it over only to the person who runs
   the hub.
3. On the new machine, open the hub's port (the one in `--public-addr`, or
   `--listen-port` if given; the installer does not touch the firewall) and run:

   ```sh
   export WINTERFLOW_R2_ENDPOINT=... WINTERFLOW_R2_ACCESS_KEY_ID=... WINTERFLOW_R2_SECRET_ACCESS_KEY=...
   export WINTERFLOW_HUB_REDIS_ADDR=<cp-host>:6380   # or --redis-addr
   export WINTERFLOW_HUB_TOKEN=wfh_...        # or --token (visible in the process list)
   sudo -E bash install-hub.sh --public-addr hub-02.winterflow.dev:50051 \
     --api-url https://<your API URL>
   ```

   `--api-url` is the control plane the hub joins; without it the hub joins
   the hosted control plane, `https://api.winterflow.dev`, so on your own
   control plane always pass it. Other flags: `--capacity`, `--listen-port`,
   `--version`, `--r2-bucket`, `--yes`, `--dry-run`. The public address's host goes into
   the hub's certificate and is the hub's id; it cannot change later. The
   hub registers within about 30 s and new servers can then be placed on it.
   The host must be a DNS name or an IPv4 address (it also names the hub's
   Redis user, so an IPv6 address is refused, and the token is kept).

   The join also creates the hub's own Redis user (`hub:<hub id>`; rejoining
   resets its password) and the installer writes its credentials to
   `/etc/winterflow/hub.env` (`REDIS_USERNAME`, `REDIS_PASSWORD`). If that
   step fails on the control plane (Redis down, or its `aclfile` missing),
   the join fails with HTTP 500 after the token was spent: fix the cause,
   create a new token and run the installer again with it; the new join
   replaces the certificate and creates the user.

New agents are spread over accepting hubs; existing agents stay where they
are until a hub drains.

## Draining and moving agents

The subcommand needs the hub's own settings (`HUB_PUBLIC_ADDR`, `REDIS_*`), so
load its env file. On a hub-only machine that is `/etc/winterflow/hub.env`; on
the control plane's own hub it is `/etc/winterflow/control-plane-hub.env`:

```sh
sudo bash -c 'set -a; . /etc/winterflow/hub.env; exec winterflow-hub drain'     # stop taking agents, send the connected ones to other hubs
sudo bash -c 'set -a; . /etc/winterflow/hub.env; exec winterflow-hub undrain'   # accept agents again
```

A draining hub announces it, tells each connected agent to move (about 20 per
second, resent after a minute), and refuses new registrations; agents ask the
API where to go and reconnect there. The flag has no expiry and survives
hub restarts (it is stored in Redis, so it is lost if Redis loses its data).
Stopping the hub service (or `--uninstall`) drains it first and waits up to
2 minutes, so a plain `systemctl stop winterflow-hub` is safe; agents left
behind find another hub on their own after a few minutes. When no other hub
accepts agents (a single hub, or every other one draining) a stopping hub
moves nobody and stops at once; its agents reconnect when it is back.

## Updating, removing a hub

Rerun `install-hub.sh` (no token needed): it replaces the binary and
restarts the service, keeping the certificate, the Redis credentials and
`/etc/winterflow/hub.env` (`--redis-addr` changes only the address).
A rerun with a join token joins again instead: a new key and certificate
replace the old pair (only once the join succeeds), the control plane
retires the hub's older certificates and resets the hub's Redis password
(the new one replaces the kept one); do this after a hub key leaked, for a
certificate from before the hub URI, and for a hub joined before hubs had
their own Redis users (such reruns refuse to go on without a token).
`--uninstall` drains the hub and removes the unit and binary, keeping the
certificate and settings so a rerun brings it back; `--uninstall --purge` also
deletes the certificate, `hub.env`, data and user, after which the hub needs a
new token to join.

## Adding agents

In the web UI, "Add server" shows the command to run on the new machine:

```sh
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --url https://app.example.com
```

The agent installer prints a 6-character code (valid 10 minutes, refreshed
automatically, up to 10 codes in total); type it into the UI. The control plane signs the
agent's certificate, picks a hub for it and the installer starts the service,
`winterflow`, with its settings in `/etc/winterflow/winterflow.env`. The server
also gets a web UI of its own on port 7443, for when the control plane can't be
reached: see [local-control.md](local-control.md). `--port 0` leaves it off and
`--listen <address>` limits it.

Rerunning the installer updates the server. One that an earlier release
installed as `winterflow-agent` becomes `winterflow` by that: see
[upgrading-local-control.md](upgrading-local-control.md).

Rerunning the installer on an enrolled machine keeps its enrollment. After
removing a server in the UI, connect the machine again with `--reenroll`
(the Remove-server dialog shows the command). The machine keeps its key,
`agent.key`, so the secrets stored on it (of its apps and storages) still work;
the old certificate stays until the new one is there, and the old settings are
kept beside the new ones as `winterflow.env.old-<timestamp>`:

```sh
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --url https://app.example.com --reenroll
```

A server that the cloud no longer accepts goes on by itself: its apps, backups
and local UI keep working, and its log says so every hour. What to do depends on
the reason:

- It was refused by mistake, for example because the control plane came back
  from an older backup: restart the service, which tries again.
- It was removed: connect it again with the installer as above, or with
  `winterflow connect --reenroll` ([how](local-control.md#removing-a-server-and-connecting-it-again)),
  and then restart the service. Until the restart the running service keeps its earlier
  connection. Until the code is entered `winterflow connect` changes nothing,
  while the installer has stopped the service by then.

Connecting a server again removes its recovery keys and signs everybody out of
the local UI, since the server may have another owner now.

Back up `/var/lib/winterflow/certs/agent.key`: nothing else opens those secrets.
When it is lost or damaged and the machine has apps, storages or shared secrets,
enrolling stops and says what can't be read. Put the key back, or add
`--new-key` (and `--yes` in a piped run) to go on with a new one; then enter the
secrets again. An old key that is still there is kept as
`agent.key.old-<timestamp>`.

Installers of earlier releases moved the key aside when they re-enrolled, and
made another one before they showed a code. Enrolling finds the right key among
`agent.key` and the ones set aside with their certificate: the one that opens a
stored secret or, when no secret is stored, the last one that was enrolled. It
puts that key back and says so. When it can't tell, because no key opens the
secrets or not everything can be read (a disk that is not mounted), it stops and
names the files: keep the right one as `agent.key` and move the others out of
the folder.

Earlier releases also replace the key when they enroll, so the installer refuses
to enroll with them (`--version`) on a machine that has a key or stored data.

## Owner to-dos

- Add the GitHub Actions secrets `R2_ENDPOINT`, `R2_ACCESS_KEY_ID` and
  `R2_SECRET_ACCESS_KEY` (an Object Read & Write token on the `ship` bucket) so
  the release workflow can publish binaries to R2 with ship (without them the
  publish is skipped with a warning). The installers read with their own
  `WINTERFLOW_R2_*` credentials; a read-only token is enough.
- Set up the redirect `https://get.winterflow.dev/agent` to the raw
  `scripts/install-agent.sh` on GitHub
  (`https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install-agent.sh`).
- Run the control-plane installer on a real host and fix what it finds.
