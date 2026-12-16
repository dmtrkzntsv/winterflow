# Agent settings: backups, monitoring, app ports and ingress in the UI

Date: 2026-12-15. Status: draft for approval. Builds on the agent's
`settings.json` from `2026-12-14-app-commands-design.md` (#47).

## Intent

Turning on ingress or changing how long backups are kept means editing an env
file on the server and restarting the agent. A wrong value there is silently
replaced by the default. These options move to the server's Settings pages,
take effect without a restart, and say so when something is wrong.

## Decided by the owner

- Backups, monitoring, app ports and ingress move to `settings.json`, which
  the agent owns. The API keeps a copy in its database for the UI.
- **Copy once, then ignore env**: the agent copies the env values into
  `settings.json` at its first start after the update. After that the file is
  the only source.
- Anything wrong is logged by the agent **and** shown in the UI.

Everything else below is a proposal; the ones worth checking are under
"My calls".

## Non-goals

- Moving what the agent needs before it can start or connect (data folder,
  certificates, hub address, log level).
- Moving `INGRESS_HTTP_PORT` and `INGRESS_HTTPS_PORT`: they depend on system
  permissions and on what else uses the ports. The UI shows them read-only.
- The API's own options (catalog, alerts, sign-in).
- Sending these problems to notification channels. UI and log only.
- An MCP tool for settings.

## Approaches

How env and the file relate:

1. The file wins once saved, env is the fallback. No migration, but two
   sources for every value.
2. Env always wins, and such a value is read-only in the UI. Good for
   scripted servers, but the UI can't change what env sets.
3. **Copy once, then ignore env. Chosen by the owner.** One source, so the UI
   always shows what applies. Cost: old env lines stay behind and mislead, so
   the agent names them in the log and the UI.

How a problem reaches the UI (my call):

1. Only in the answer to a save. Misses what breaks later: a port taken after
   a reboot, a certificate refused.
2. An event per problem. Lost while the agent is offline.
3. **A revision in each status report; the API reads the settings again when
   it changed. Chosen.** Nothing is lost, an offline server keeps its last
   known state, and the command history already works this way.

## The settings

| Section | Key | Copied from | Default | Allowed |
|---|---|---|---|---|
| `backups` | `retention_days` | `BACKUP_RETENTION_DAYS` | 180 | 0..36500, 0 = no limit |
| `monitoring` | `enabled` | `METRICS_ENABLED` | true | |
| | `disk_interval_minutes` | `METRICS_DISK_INTERVAL` | 60 | 0 = off, else 5..10080 |
| `ports` | `low`, `high` | `EXPOSE_PORT_RANGE` | 20000, 29999 | 1..65535, low <= high |
| `ingress` | `enabled` | `INGRESS_ENABLED` | false | |
| | `acme_email` | `INGRESS_ACME_EMAIL` | empty | empty or one plain address, at most 254 bytes |
| | `rate_limit_rps` | `INGRESS_RATE_LIMIT_RPS` | 50 | 0 = no limit, else up to 100000 |
| | `rate_limit_burst` | `INGRESS_RATE_LIMIT_BURST` | 100 | 1..1000000 |
| | `trusted_proxies` | `INGRESS_TRUSTED_PROXIES` | none | at most 200 IPs or CIDRs |

Bounds live in `internal/domain/command` next to `ExecSettings`. The API
checks a save with them, and the agent checks it again.

## Copying from env

At start, before anything reads a setting, the agent looks at the four
sections. **A section missing from `settings.json` is written from env;** one
that exists is left alone. All missing sections go in one atomic write.

- No marker is needed, and a fresh install can still be prepared through env.
- It runs once per section: a later change to the env line does nothing.
- A key missing inside an existing section takes its default, not env.
- An unusable env value copies the default; one out of range copies the
  nearest allowed value. A disk interval is rounded up to whole minutes.
- If the file can't be written, the agent runs on the env values for this
  start, reports the problem and tries again at the next start.

Env variables of moved options that are still set are reported at every start
and on the settings page:

> `INGRESS_ENABLED` and `BACKUP_RETENTION_DAYS` are still set in the server's
> environment but no longer used. Change these options here; you can remove
> those lines.

One whose value was unusable is named with the value (cut to 64 bytes). None
of these options is a secret.

**Monitoring and the API.** `METRICS_ENABLED` also tells the API whether to
store metrics. In standalone that would let an old env line break the new
switch, so a standalone API always stores what arrives and the variable is
only copied. The distributed API keeps it as the operator's option, read from
the API's own environment.

## A broken file

Today a `settings.json` that doesn't parse means defaults. For these sections
that would switch ingress off: one typo and a reboot would take every site
down. So after every clean read or save the agent keeps a copy in
`settings.last-good.json` (0600) and uses it while the main file doesn't
parse. With neither readable it uses defaults. Each case is reported, and a
save is still refused until the file is fixed, so a hand edit is never
overwritten.

A single bad value (wrong type, out of range) is handled as today: default or
nearest allowed value, reported by name.

## Applying a change

| Setting | Takes effect |
|---|---|
| Retention | at the next backup and the next daily cleanup |
| Port range | for the next port given out; apps keep the ports they have |
| Monitoring, disk interval | at once: the reporter and the disk scan stop or start |
| Ingress on or off | at once: the proxy starts or stops |
| Other ingress options | at once, by reloading the proxy |

No change needs an agent restart. Ingress and monitoring changes made by
editing the file apply at the next save or agent start.

`settings.save` writes the file, applies it, then answers with the settings
and problems. **A value that is saved but can't be applied stays saved and is
reported**, for example ingress on while port 80 is taken. Saving again, which
the page offers as "Try again", retries it. A reload that fails keeps the
previous routing.

Saves are applied one at a time, in the order they were written. Because
starting the proxy can take a moment, `settings.save` moves off the standalone
bridge's single goroutine. The proxy and the reporter run for the agent's
lifetime, never the request's.

Stopping ingress closes its ports. Connections already open finish on their
own.

**The `ingress` feature** (Domains and hostname editing depend on it) is fixed
at registration today. It has to follow the switch: the agent updates what it
registers with, and the settings answer carries whether the proxy is running,
which the API writes to the server's feature with the settings.

## Problems

```json
{"section": "ingress", "key": "enabled", "severity": "error",
 "message": "Ingress isn't running: port 80 or 443 is already taken by another program."}
```

`section` is one of the settings sections or `file`; `key` may be empty.
`error` means something isn't working; `warning` means it works but differs
from what was asked. Messages are whole sentences for the UI and hold nothing
that changes by itself (no times, no counters), so an unchanged problem is the
same problem. A problem is logged when it appears or changes, and once when
it clears. At most 50 are sent; the rest are counted in a last one.

| What is wrong | Severity |
|---|---|
| The file can't be read, parsed or written | error |
| A value in the file is of the wrong type or out of range | warning |
| An env value wasn't usable when copied; env lines no longer used | warning |
| Ingress is on but not running: port taken, no permission, its port is the API's port, the proxy refused to start | error |
| A proxy reload failed and the previous routing is still active | error |
| A certificate couldn't be obtained: the hostname and the reason | error |
| `trusted_proxies` trusts every address (`0.0.0.0/0`, `::/0`) | warning |
| The last disk scan failed | warning |

Certificate problems matter because that is the only place a refused ACME
email shows up. Caddy already emits `cert_failed` and `cert_obtained`; a small
module next to `winterflow_rate_limit` listens to them. The problem goes away
when the certificate arrives, the hostname leaves the configuration or ingress
is turned off.

Warnings about a single app's routing stay where they are, in the answer to
that app's save. An app that can't get a port still fails its save; the text
now points to the App ports setting instead of `EXPOSE_PORT_RANGE`.

## Agent and API

- `command.Settings` and `SettingsSaveRequest` get the four sections. A save
  replaces the sections it carries and needs at least one.
- `SettingsResponse` adds `problems`, `rev` and `ingress` (`running`,
  `http_port`, `https_port`). `warning` stays for an older API.
- `rev` is a short hash of the rest of the answer. Every `apps.status` carries
  it as `settings_rev`. When it differs from the API's copy, the API sends
  `settings.get`; one at a time per server, and the next report tries again
  after a failure. A problem or a hand edit shows within about 30 seconds.
- Migration `0027` adds `problems`, `rev` and `ingress` to `server_settings`.
- When a process sees a new `rev`, it sends its browsers a `server_settings`
  event naming the server. Each API replica compares with what it last
  announced, not with the row, since another replica may have written that.
- `get-settings` answers the stored settings with problems and ingress state;
  `update-settings` accepts any of the sections.
- A new feature, `settings_server`, marks agents that know these sections.
  Without it the API refuses to save them ("update the server's agent to use
  this"): an older agent would ignore them and report success.
- Turning monitoring off ends the samples, so a firing CPU or disk alert would
  never clear. When the copy changes to off, the API resolves that server's
  firing metric alerts. Server-down and app-down alerts are unaffected.

## The UI

- **Domains** is always in the menu. At the top is Ingress: the switch, the
  ports it listens on (read-only), the Let's Encrypt email and, under
  Advanced, the request limit and trusted proxies. While ingress is off, the
  page says what it does and offers the switch; the domain list follows once
  it runs.
- **Agent** is a new page with Commands (moved from Overview), Backups,
  Monitoring and App ports. Each section saves on its own.
- A section lists its problems above its fields, errors before warnings. File
  and env problems are at the top of the Agent page.
- **Errors also show outside Settings**: one line on the server's app list,
  such as "Ingress isn't running: port 80 or 443 is already taken by another
  program", linking to the page that fixes it. Warnings stay in Settings.
- Two changes ask first:
  - turning ingress off: "The domains of 4 apps stop working until you turn it
    on again."
  - shortening retention, including from no limit: "Copies older than 30 days
    will be deleted. This can't be undone."
- Monitoring pages of a server with monitoring off say so and link to the
  setting, instead of "No data yet".
- An offline server's settings are shown as last reported and can't be saved,
  like Commands today.

## Upgrade notes

- The env lines can be removed once the agent has started on the new version.
- A downgraded agent reads env again and ignores the new sections. If the env
  lines are gone, it runs on the old defaults, **with ingress off**. Keep the
  lines until you're sure you won't go back.
- `.env.example`, the ship env examples, the generated env in
  `scripts/install.sh`, the README and the Cloudflare tunnel recipe change
  with the code. The installer stops listing the moved options except the
  ingress ports; `.env.example` says they are copied once.

## Tests

- Copying: each option set, unset, unusable and out of range; only missing
  sections; a second start changes nothing; a file that can't be written.
- Broken file: the last good copy is used, ingress stays on, a save is refused.
- Applying: ingress on, off and on again; a taken port is reported and "Try
  again" clears it; a failed reload keeps routing; monitoring stops and
  starts without leaking goroutines; saves of two sections at once keep both.
- Problems: each row of the table appears and clears, and is logged once.
- API: a changed `rev` triggers one read, a failed read is retried, two
  replicas both notify their browsers, the `ingress` feature follows, an old
  agent is refused, metric alerts resolve. Contract tests on both databases.
- Web: each form, both confirmations, the app list's error line, older agents.
- By hand: turn ingress on and off in a browser, with port 80 free and taken.

## My calls

1. Problems travel by a revision in the status report.
2. A last good copy protects ingress from a typo in the file.
3. A value that can't be applied stays saved and is reported, not undone.
4. Certificate failures count as problems.
5. Errors also show on the app list; warnings only in Settings.
6. A new Agent page, with ingress on the Domains page.
7. Turning ingress off and shortening retention ask first.
8. In standalone, `METRICS_ENABLED` no longer limits the API.

Left to the builder: file and type names inside these packages, the exact
wording of messages, and how the store caches the file between reads.
