# Publishing apps with Cloudflare Tunnel

A Cloudflare Tunnel puts an app on your domain without an open port, a public
IP or Winterflow's ingress. Your server connects out to Cloudflare, and
visitors reach the app through that connection.

```
browser ──TLS──> Cloudflare ──tunnel──> winterflow-cloudflared (on your server)
                                              │ http://127.0.0.1:<the app's port>
                                              ▼
                                           your app
```

Winterflow can do the whole setup for you. The [manual setup](#by-hand) is
further down, for what the built-in way does not cover.

## The built-in way

You connect your Cloudflare account once. After that you publish an app from
its own settings: Winterflow creates one tunnel per server and the DNS records,
runs `cloudflared` as the container `winterflow-cloudflared`, and removes all
of it when nothing uses it any more.

### 1. Create an API token

Skip this step if the Cloudflare settings page shows **Connect with
Cloudflare**: you allow access at Cloudflare instead of making a token. The
button is there where the operator [set it up](#connect-with-cloudflare-instead-of-a-token).

In Cloudflare: **My Profile → API Tokens → Create Token → Create Custom
Token**. Give it these three permissions:

| Scope   | Permission        | Access |
| ------- | ----------------- | ------ |
| Account | Cloudflare Tunnel | Edit   |
| Zone    | DNS               | Edit   |
| Zone    | Zone              | Read   |

Limit the token to the account and to the domains you want to publish on.
Before you take a domain away from the token later, unpublish the addresses on
it: Winterflow can't remove their DNS records without access.

### 2. Connect the account

In Winterflow: **Settings → Organization → Cloudflare**. Press **Connect with
Cloudflare**, choose the account that has your domains and allow access. Or
paste the token and press **Connect**. If the token or the access sees several accounts, pick one. If a
permission is missing, the message names it. A missing Edit permission may only
show when you publish the first address. If Cloudflare later refuses the token,
the page says so: live addresses stay live, and **Replace token** (or
**Connect again**) lets you go on.

Winterflow stores the token, or the access, encrypted and never sends it to
your app servers. It needs `ENCRYPTION_KEY` to be set; the installers set it.

### 3. Publish an app

Open the app: **Configuration → Domains**, press **Add address**, set
**Reached through** to **Cloudflare Tunnel**, type a name, pick the domain and
where it leads (one of the app's web ports, or a **Host port**), and save. Leave
the name empty to use the domain itself. The form for a new app has the same
fields. The form for a template has one row under **Addresses** for each web
port the app exposes: fill in the rows you want.

People open the app at `https://`. Cloudflare also answers plain `http://`
unless you turn on **SSL/TLS → Edge Certificates → Always Use HTTPS** for the
domain at Cloudflare; Winterflow does not change that setting.

Publishing starts when the app is created, or when you save, also as a draft.
The address is set up while the app is still being deployed (but see
[Known limits](#known-limits) for the first one on a standalone server). If it is Live
before the app has started, visitors see an error page from Cloudflare until
then.

If you switch an address that goes through the ingress to Cloudflare Tunnel,
it needs your OK after the save if it has a DNS record of its own, and does not
lead to the app until you give it. A name that only a wildcard record serves
needs no OK.

The address shows how far it got, in the app and on the Cloudflare settings
page:

| State            | Meaning |
| ---------------- | ------- |
| Publishing       | The tunnel or the DNS record is being made. |
| Connecting       | The server is connecting to Cloudflare. |
| Live             | Visitors can reach the app. |
| Needs your OK    | The name already has a DNS record. |
| Not published    | The app has the address, but it is not published, for example after a rollback or an edit on the server. Press **Publish** in the app. |
| Removing         | The address is being removed from Cloudflare. |
| Cloudflare not connected | The address is published again once you connect an account. |
| Server is offline | Winterflow goes on when the server is back. |
| Error            | The text says what is wrong. **Retry** tries again at once. |

Winterflow never changes a DNS record it did not make without asking. With
**Needs your OK** you see the records in the way, and **Replace record** (or
**Replace records**) puts the tunnel's record in their place. The old records
are not restored when you unpublish.

To unpublish, remove the address from the app, or delete the app. To move an
address to another app, remove it from the first one, wait until it is gone,
then add it to the second.

If Winterflow restarts while an app is being deleted, it may miss that the
delete went through. The app is gone then, but its address stays published.
Press **Release** beside the address in **Settings → Organization →
Cloudflare**.

### What it does not cover

- 32-bit ARM servers. Cloudflare publishes its image for amd64 and arm64 only.
- Rootless Docker.
- Redirects on a tunnel address.
- Names more than one level below the domain: `blog.example.com` works,
  `a.blog.example.com` does not, since Cloudflare's free certificate would not
  cover it.
- Wildcard names, and tcp or udp apps.
- Cloudflare Access, WAF and cache settings, and several Cloudflare accounts.

Tunnels you made by hand keep working; Winterflow does not touch them.

### Known limits

- With everything on one machine (standalone), app saves run one after
  another. A save that waits more than 15 minutes behind another app's deploy
  can end as **Not published**: press **Publish**.
- Also standalone: a server's first address is set up only after the deploy
  that brings it, and may show "The server's agent did not answer in time."
  until then.
- Pointing a live address at another port, or renaming the service it leads to,
  takes it offline until that deploy ends.
- If you limit the token to fewer domains, the DNS records Winterflow made on a
  domain it can no longer see stay at Cloudflare. Remove them by hand.
- After **Disconnect anyway**, connecting again does not take over what was
  left: an address whose old record is still there needs your OK.
- Winterflow checks the records again right before it replaces them. A record
  edited at Cloudflare in the moment between that check and the replacement is
  replaced.

- With **Connect with Cloudflare**, the access is renewed about every hour. If
  Cloudflare's answer to a renewal gets lost on the way, the access may end;
  live addresses stay live, and the page asks you to connect again.

### Connect with Cloudflare instead of a token

For the operator of a Winterflow that has a public address, such as a hosted
one. You register one OAuth client in your own Cloudflare account; your users
then allow access with a click.

1. In Cloudflare, open **Manage Account → OAuth clients** and create a client:

   | Setting               | Value |
   | --------------------- | ----- |
   | Redirect URL          | `WEB_URL` followed by `/auth/cloudflare/callback`, for example `https://winterflow.example.com/auth/cloudflare/callback` |
   | Client authentication | Client Secret Basic |
   | Grant types           | Authorization Code and Refresh Token |
   | Scopes                | `argotunnel.read`, `argotunnel.write`, `dns.read`, `dns.write`, `zone.read`, `offline_access` |

2. Set both values for the API (for a standalone Winterflow, for its one
   process) and restart it:

   ```sh
   CLOUDFLARE_OAUTH_CLIENT_ID=...
   CLOUDFLARE_OAUTH_CLIENT_SECRET=...
   ```

   `install-control-plane.sh` writes the API's environment file anew on every
   run. Keep these two in a file of their own, readable by root only, and add
   it with `systemctl edit winterflow-api`:

   ```ini
   [Service]
   EnvironmentFile=/etc/winterflow/cloudflare-oauth.env
   ```

   `WEB_URL` must be an https address without a path. If something is missing,
   the button does not appear and the log says why.

A new client is private: only members of the Cloudflare account that owns it
can use it. To open it to everybody, make it public at Cloudflare. That needs a
name, a logo, a website and a DNS record that proves the domain is yours, and
cannot be taken back.

Keep the client for as long as somebody is connected through it. Without it the
access can't be renewed, and publishing stops within about an hour. API tokens
keep working beside it.

### What to know about security

- **Tunnel traffic skips Winterflow's request limit.** It does not pass the
  ingress. Set rate limits in Cloudflare if you need them. Your app sees the
  visitor's address in the `CF-Connecting-IP` header.
- **Your Cloudflare account can reach everything the server can.** The
  tunnel's routes are stored at Cloudflare and `cloudflared` runs on the
  server's own network, so whoever controls the account could point a name at
  any port on the server, and at any machine the server can reach, such as your
  router's admin page or another computer on your home network. Protect the
  account with two-factor sign-in.
- A server cannot publish a name by itself. Only an address a signed-in user
  saved is published.

### If it stays on Connecting

Allow outgoing connections to port 7844, both TCP and UDP. Other problems with
the connector, such as an image that could not be pulled, show in the Inbox and
on the Cloudflare settings page. A container of your own named
`winterflow-cloudflared` is never touched; rename it.

After you remove an address, Winterflow keeps its port reserved until
Cloudflare no longer points at it. A save that gives that port to another app
is refused until then.

Delete an app in Winterflow, never by removing its folder on the server. A
folder that is only missing may come back (a disk that is not mounted, for
one), so the port of its Cloudflare address stays reserved for good, even after
you release the address.

### Upgrading

With the API and the agents on separate machines, upgrade the API (the control
plane) first, then the agents. An older API ignores what a newer agent reports
about its tunnel: it writes a warning to its log every minute for each server
until it is upgraded, and nothing else happens.

### Disconnecting, removing and uninstalling

**Disconnect** on the settings page removes every tunnel and DNS record
Winterflow made, then forgets the token. Your apps keep their addresses and are
published again when you connect again. If Winterflow can't remove them (the
token no longer works, or disconnecting keeps failing), **Disconnect anyway**
forgets it all and lists what you have to remove at Cloudflare by hand. Copy
the list before you leave the page: it is not kept.

Uninstalling Winterflow does not clean up Cloudflare. Do it in this order:

- **One machine (standalone):** disconnect Cloudflare, wait until the page
  shows **Connect your account** again, then run
  `install.sh --uninstall` or `--purge`.
- **A server with the agent:** remove the server in Winterflow, wait until the
  settings page no longer lists its addresses, then run
  `install-agent.sh --uninstall` or `--purge`.

Both installers also remove the `winterflow-cloudflared` container.

To enroll a machine again, first remove its old server in Winterflow and wait
until the settings page no longer lists its addresses, then run
`install-agent.sh --reenroll`. The installer removes the old connector. The
machine is a new server now: publish its apps again with **Publish**. Their
stored secrets still work, because the machine keeps its key.

If you uninstalled an agent's server before removing it, remove it in
Winterflow now; that cleans up Cloudflare too. A standalone machine after
`--uninstall` still has its data: install again and disconnect. After `--purge`,
delete by hand in Cloudflare the DNS records with the comment
`Managed by Winterflow (...)` and the tunnels named `winterflow-...` that belong
to that machine.

If you downgrade a server's agent to a version without tunnel support, its
addresses stop working until you update it again. Avoid rolling an app back on
such an agent: a wildcard domain registered for the ingress could then serve a
tunnel address.

### Checklist for a first run with a real account

With a real account these worked: connecting with Cloudflare, renewing that
access, publishing an app, and deleting it with its address, DNS record and
tunnel. The rest has been tested against a stand-in for Cloudflare only. Run
this once with a real account and a test domain, and report what differs.

Items 4, 5, 8, 14 and 15 call Cloudflare's API. Set this up once, in bash, on
your own computer. Type the token at the prompt: written into a command, it would stay
in your shell history. The helper also keeps it out of the process list.

```sh
read -rsp 'API token: ' CF_TOKEN; echo
cf() { printf 'Authorization: Bearer %s\n' "$CF_TOKEN" | curl -sS -H @- "$@"; }
API=https://api.cloudflare.com/client/v4
ACCOUNT_ID=your-account-id   # both ids are on the domain's Overview page
ZONE_ID=your-zone-id
```

Run `unset CF_TOKEN` when you are done.

1. **Permission names.** The token page offers the three permissions under the
   names in the table above.
2. **Missing permission.** A token without DNS Edit is refused, or fails at the
   first publish, with a message that names the permission.
3. **Publish.** `test.example.com` becomes Live. Cloudflare shows one tunnel
   `winterflow-...` and a proxied CNAME with the comment
   `Managed by Winterflow (...)`, 16 letters and digits.
4. **Exact name filters.** With a record `mytest.example.com` already there,
   publishing `test.example.com` reports no conflict and leaves that record
   alone. To see how the tunnel filter matches, ask for part of a tunnel's
   name; Winterflow compares the name again itself.

   ```sh
   cf "$API/accounts/$ACCOUNT_ID/cfd_tunnel?name=winterflow-&is_deleted=false"
   ```
5. **Comment filter.** Listing DNS records with `comment.exact` set to the
   comment from item 3 returns that record only. Winterflow reads the comment
   back and does not depend on the filter.

   ```sh
   cf -G "$API/zones/$ZONE_ID/dns_records" \
     --data-urlencode 'comment.exact=Managed by Winterflow (0123456789abcdef)'
   ```
6. **Existing record.** Create an A record `shop.example.com`, then publish that
   name. The row says **Needs your OK** and shows the record, not an error.
7. **Replace (batch call).** Give the name an A and an AAAA record and press
   **Replace records**. Exactly one record remains, the tunnel's CNAME. That the call
   is all or nothing cannot be provoked by hand; report a name left with part
   of the old records.
8. **A record created during a publish.** Winterflow expects the error codes
   81053, 81057 or 81058 then. To see Cloudflare's code, create a CNAME for a
   name that already has a record.

   ```sh
   cf -X POST "$API/zones/$ZONE_ID/dns_records" \
     -H 'Content-Type: application/json' \
     --data '{"type":"CNAME","name":"test.example.com","content":"example.org","proxied":true}'
   ```
9. **Delete with connections (`cascade=true`).** Unpublish the last address of
   a server: the tunnel disappears. Then, with a separate agent: publish again,
   stop the agent service (its connector keeps running) and remove the server
   in Winterflow. The tunnel still disappears.
10. **Deleted tunnel.** Delete the tunnel in Cloudflare by hand. After the next
    change to an address, or within a day, Winterflow makes a new one.
11. **Deleted record.** Delete a record by hand. It is back within a day.
12. **Revoked token.** Revoke the token, then publish. The page says that
    Cloudflare no longer accepts the token and offers **Replace token**; live
    addresses stay live and nothing is removed.
13. **Disconnect.** No tunnel and no record of Winterflow's remains.
14. **A tunnel that never had a configuration.** Winterflow expects status 404,
    probably with error code 1055, or an empty configuration. Note the status
    and code, then delete the tunnel.

    ```sh
    cf -X POST "$API/accounts/$ACCOUNT_ID/cfd_tunnel" \
      -H 'Content-Type: application/json' \
      --data '{"name":"checklist-test","config_src":"cloudflare"}'
    TUNNEL_ID=the-id-from-the-answer
    cf -i "$API/accounts/$ACCOUNT_ID/cfd_tunnel/$TUNNEL_ID/configurations"
    cf -X DELETE "$API/accounts/$ACCOUNT_ID/cfd_tunnel/$TUNNEL_ID"
    ```
15. **Code 9109.** With a token limited to one domain, ask for the records of
    another domain of the account. Note whether code 9109 comes back for that,
    or only for a token that is no good: Winterflow reads 9109 as a refused
    token and then checks that by listing the domains.

    ```sh
    cf -i "$API/zones/id-of-the-other-domain/dns_records"
    ```

These need an OAuth client as described
[above](#connect-with-cloudflare-instead-of-a-token):

16. **Scopes.** Cloudflare's consent page opens and lists tunnels, DNS and
    zones. If it reports an unknown scope, compare the names with the client's
    list at Cloudflare; the tunnel ones may be called `cloudflare-tunnel.*`.
17. **Connect.** After **Allow** the settings page shows the account and its
    domains. After **Deny** it says that nothing was connected.
18. **Publish**, as in item 3, with this connection.
19. **Renewal.** Leave it for more than an hour, then press **Refresh** under
    Domains, twice in a row. Both work. Do it again after a day.
20. **Connect again.** Press **Connect again** and allow the same account. Wait
    20 minutes, in which Winterflow revokes the access it had before, then press
    **Refresh**. If the page now says that Cloudflare no longer accepts the
    access, revoking the old one also ends the new one: report it.
21. **Access removed.** Remove Winterflow's access in your Cloudflare profile,
    then press **Refresh**. The page asks you to connect again; live addresses
    stay live.
22. **Disconnect.** Nothing of Winterflow's remains, and after 20 minutes the
    access is gone from your Cloudflare profile.

## By hand

This way runs `cloudflared` as a regular Winterflow app in front of the
embedded Caddy ingress. You make the tunnel and its hostnames yourself. Use it
for what the built-in way does not cover, such as a wildcard name or the
Winterflow UI itself. TLS ends at Cloudflare; the tunnel
carries traffic to Caddy, and Caddy fans out to your apps by hostname.

```
browser ──TLS──> Cloudflare edge ──tunnel──> cloudflared (winterflow app)
                                                  │ http://host.docker.internal:INGRESS_HTTP_PORT
                                                  ▼
                                       embedded Caddy (winterflow agent)
                                                  │ 127.0.0.1:<published host port>
                                                  ▼
                                             your apps
```

### 1. Create the tunnel

In the Cloudflare Zero Trust dashboard: **Networks → Tunnels → Create a
tunnel** (remotely managed). Copy the tunnel token.

### 2. Create a `cloudflared` app in winterflow

Compose file:

```yaml
services:
  cloudflared:
    image: cloudflare/cloudflared:latest
    restart: unless-stopped
    command: tunnel --no-autoupdate run
    environment:
      - TUNNEL_TOKEN=${TUNNEL_TOKEN}
    extra_hosts:
      - "host.docker.internal:host-gateway"
```

Add a variable named `TUNNEL_TOKEN`, mark it **encrypted**, and paste the
token. It is stored ECIES-encrypted in the app's git history and only
decrypted on the agent at deploy time.

The `extra_hosts` entry is required on Linux: it maps
`host.docker.internal` to the docker host so the container can reach the
Caddy ingress that runs inside the winterflow agent process.

### 3. Route public hostnames to Caddy

In the tunnel's **Public Hostnames**, point each hostname at the same origin:

| Public hostname        | Service                          |
| ---------------------- | -------------------------------- |
| `app1.example.com`     | `http://host.docker.internal:80` |
| `app2.example.com`     | `http://host.docker.internal:80` |
| `flow.example.com`     | `http://host.docker.internal:8080` (the winterflow UI itself, `WEB_PORT`) |

Use the ingress's HTTP port: 80 unless `INGRESS_HTTP_PORT` in the server's
environment says otherwise (the Domains page shows it). cloudflared preserves the
original `Host` header, so one origin entry per hostname is enough — Caddy
routes by hostname from there. A wildcard hostname (`*.example.com`) also
works; add the wildcard CNAME pointing at `<tunnel-id>.cfargotunnel.com`
to your DNS zone yourself.

### 4. Turn on the ingress and add the domain with TLS off

In **Settings → Server · {name} → Domains**, turn on **Use ingress** in the
Ingress section at the top and save; the proxy starts at once, no restart
needed. Then add the names the tunnel
serves — `*.example.com` covers every single-label subdomain — and pick
**Off — behind Cloudflare Tunnel or another proxy**.
Cloudflare already terminates TLS at the edge; with no inbound 80/443,
Let's Encrypt issuance can't complete behind a tunnel, so winterflow serves
these hostnames over plain HTTP only and never asks for a certificate.

### 5. Configure app domains in winterflow

On each app's page, under **Configuration → Domains**, add the hostname
(pick the domain from the suggestions and type the label) and set the
upstream port to the app's published host port. The row shows the
**TLS off** badge it inherits from the domain, and the app's Overview lists
the address as **Behind your proxy** (its link opens `https://`). An
unknown hostname under the wildcard answers a plain 404.

### 6. Let the rate limiter see real visitors

The ingress throttles per client IP (**Requests per second per visitor** and
**Burst** under **Advanced** in the Ingress section). Behind the tunnel every
request reaches Caddy from the cloudflared container, so all visitors would
share that one IP — and one bucket. Tell the ingress to trust the tunnel's
client-IP header by listing the docker bridge range cloudflared connects
from under **Advanced → Trusted proxies** on the Domains page, then save:

```
172.16.0.0/12
```

`172.16.0.0/12` holds Docker's default bridge and compose networks; if your
daemon allocates from another pool, use the subnet `docker network inspect`
shows for the cloudflared app's network. The setting becomes Caddy's own
`trusted_proxies`: a request from a trusted peer is keyed on
`CF-Connecting-IP` (falling back to the rightmost untrusted
`X-Forwarded-For` hop, then the peer). Requests from any other address are
keyed on that address and their headers are ignored, so a direct client
can't forge its way past the limit. A save applies it at once.

The trusted range must contain only proxies that overwrite
`CF-Connecting-IP` with the visitor's address, as cloudflared and
Cloudflare's edge do: a trusted peer can name any client. Caddy also passes
a trusted peer's `X-Forwarded-For`, `X-Forwarded-Proto` and
`X-Forwarded-Host` on to your apps as-is (an untrusted peer's are replaced),
so anything an app decides from them — the client address it logs, whether
the request was HTTPS, the host it builds links for — is only as honest as
every address in the range. `172.16.0.0/12` trusts every container on the
default docker networks, any of which could send its own headers, so don't
run anything there that you don't control or that passes a client's own
`CF-Connecting-IP` through — narrow the range to the cloudflared network's
subnet if you do.

The client-IP lookup is strict: a `CF-Connecting-IP` that itself lies inside
a trusted range is treated as one more proxy hop and skipped, and the client
becomes the next `X-Forwarded-For` hop (else the peer). Visitors whose
address is inside a trusted range therefore share a bucket — another reason
to keep the range narrow.

Using the Cloudflare **proxy** (orange cloud, an A record to this server,
usually with a Cloudflare Origin certificate in **Certificate** mode) instead
of a tunnel? Trust Cloudflare's edge ranges instead — the current list is at
<https://www.cloudflare.com/ips/>; at the time of writing (one per line or
separated by commas, at most 200):

```
173.245.48.0/20,103.21.244.0/22,103.22.200.0/22,103.31.4.0/22,141.101.64.0/18,108.162.192.0/18,190.93.240.0/20,188.114.96.0/20,197.234.240.0/22,198.41.128.0/17,162.158.0.0/15,104.16.0.0/13,104.24.0.0/14,172.64.0.0/13,131.0.72.0/22,2400:cb00::/32,2606:4700::/32,2803:f800::/32,2405:b500::/32,2405:8100::/32,2a06:98c0::/29,2c0f:f248::/32
```

### Notes

- Because nothing binds public 80/443, winterflow can run unprivileged:
  set `INGRESS_HTTP_PORT=8081` in the server's environment (for example —
  `8080` is taken by the UI's `WEB_PORT` default), restart winterflow and
  point the tunnel there. The two ingress ports are the only ingress options
  left in the environment.
- Other TLS modes, for hosts that don't go through the tunnel: a loaded
  certificate (Certificate mode) also serves any **Auto TLS** hostname it
  matches — Caddy requests no Let's Encrypt certificate for a host a loaded
  certificate already covers. And with Auto TLS an unknown host under a
  wildcard fails the TLS handshake (there is no certificate for it) rather
  than answering the 404, which only plain-HTTP (TLS off) and Certificate
  hosts get.
- cloudflared reconnects on its own and winterflow restarts it like any
  app. If winterflow itself is down, the tunnel app is still a plain
  compose project: `apps/cloudflared/.winterflow/run.sh up -d` brings it
  up manually.
