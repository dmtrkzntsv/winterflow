# Agent settings: backups, monitoring, app ports and ingress in the UI

Date: 2026-12-15. Status: approved by the owner on 2026-12-15. Builds on the agent's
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
- **Problems are in the Inbox.**

Everything else below is a proposal; the ones worth checking are under
"My calls".

## Non-goals

- Moving what the agent needs before it can start or connect (data folder,
  certificates, hub address, log level).
- Moving `INGRESS_HTTP_PORT` and `INGRESS_HTTPS_PORT`: they depend on system
  permissions and on what else uses the ports. The UI shows them read-only.
- The API's own options (catalog, alerts, sign-in).
- Sending these problems to notification channels (email, Telegram and so on).
  They are in the Inbox, on the settings page and in the log.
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
2. The problem itself in an event. Lost while the agent is offline.
3. **A small event with a hash of the current state, sent on every change and
   once a minute; the API reads the settings again when its copy differs.
   Chosen.** Any lost or late message is repaired within a minute, and an
   offline server keeps its last known state. It doesn't ride on the status
   report, which is skipped while Docker is down.

This shows the current state. A problem that came and went between two reads is
only in the agent's log.

## The settings

| Section | Key | Copied from | Default | Allowed |
|---|---|---|---|---|
| `backups` | `retention_days` | `BACKUP_RETENTION_DAYS` | 180 | 0..36500, 0 = no limit |
| `monitoring` | `enabled` | `METRICS_ENABLED` | true | |
| | `disk_interval_minutes` | `METRICS_DISK_INTERVAL` | 60 | 0 = off, else 5..525600 |
| `ports` | `low`, `high` | `EXPOSE_PORT_RANGE` | 20000, 29999 | 1..65535, low <= high |
| `ingress` | `enabled` | `INGRESS_ENABLED` | false | |
| | `acme_email` | `INGRESS_ACME_EMAIL` | empty | empty or one plain address, at most 254 bytes, no `{` or `}` |
| | `rate_limit_rps` | `INGRESS_RATE_LIMIT_RPS` | 50 | 0 = no limit, else up to 100000; fractions allowed |
| | `rate_limit_burst` | `INGRESS_RATE_LIMIT_BURST` | 100 | 1..1000000 |
| | `trusted_proxies` | `INGRESS_TRUSTED_PROXIES` | none | at most 200 IPs or CIDRs |

Bounds live in `internal/domain/command` next to `ExecSettings`. The API
checks a save with them, and the agent checks it again. Braces are refused in
the email because Caddy expands `{env.X}` and `{file.X}` there, which would let
a setting read files and variables on the server.

## Copying from env

At start, before anything reads a setting, the agent checks whether it has ever
had these sections: they are in `settings.json` or in the last good copy (see
below). **If not, it writes them from env,** all in one atomic write that keeps
the rest of the file.

- A fresh install can still be prepared through env.
- It runs once: a later change to an env line does nothing.
- A section or file that disappears later is **not** copied from env again; it
  comes back from the last good copy.
- A last good copy that exists but can't be used (unreadable, not JSON, or
  holding none of the four sections) still counts as "copied once", so env is
  never written into `settings.json` again, not at a start, a read or a save
  of other sections. Wherever a value would come from that copy, env's value
  stands in for it in memory, then the default, also after a restart and for
  the sections still missing after one was saved. While that is so the error
  `file.lost` says "Neither settings.json nor its last good copy can be used,
  so the environment's values are used where they are set. Keep those lines,
  then check and save each section here." (for a broken `settings.json`: fix
  it or remove it first, since saves are refused; without it env still
  applies), `env.unused` is not reported, and the section and value warnings
  name the environment as the source. Retention still counts as clean only
  when read from `settings.json`, so cleanup stays paused. Once a save leaves
  the four sections clean, the last good copy is written again and this ends.
- What is copied is what the agent **runs with today**. A negative retention or
  a malformed port range copies the default, an unusable trusted proxy is left
  out and the others kept, a disk interval under 5 minutes becomes 5. Anything
  changed on the way is reported. Intervals are rounded up to whole minutes.
- If the file is broken or can't be written at that first start, the agent runs
  on the env values, reports it, tries again at the next start, and the page
  says to keep the env lines until then.
- **Known limit:** deleting both `settings.json` and the last good copy looks
  like a first start, so it copies from env again, or from the defaults if the
  lines are gone. It amounts to a reset, and the page says the settings were
  just created and from what.

Once copied, env variables of moved options that are still set are reported at
every start and on the settings page:

> INGRESS_ENABLED and BACKUP_RETENTION_DAYS are still set in the server's
> environment but no longer used. Change these options here; you can remove
> those lines.

Reports name the variable, never its value: anything can be in an env line.

**Monitoring and the API.** `METRICS_ENABLED` also tells the API whether to
store metrics. In standalone that would let an old env line break the new
switch, so a standalone API always stores what arrives and the variable is
only copied. That covers the storing, the charts and the alert history. The
distributed API keeps it as the operator's option, read from the API's own
environment.

## A broken file

Today a `settings.json` that doesn't parse means defaults. Here that would
switch ingress off and could shorten retention, so one typo and a reboot would
take every site down or delete backups.

- After a save or a hand edit that read completely clean, the agent keeps a
  copy in `settings.last-good.json` (0600), written only when the content
  changed. A file with a bad value in one of the four sections never becomes
  the last good copy; `exec` doesn't matter here, since it never falls back to it.
- While the file doesn't parse, a section is missing, or a value is missing or
  unusable, the last good value applies, then the default. Each case is
  reported by name.
- **No backup is deleted automatically, by any rule, while retention can't be
  read cleanly from `settings.json`.** The last good value may be the shorter one the user
  was just changing. Backups keep running, and the problem says cleanup is
  paused.
- A save is refused while the file doesn't parse, so a hand edit is never
  overwritten.

`exec` keeps its current rules: default or nearest allowed value.

## Applying a change

| Setting | Takes effect |
|---|---|
| Retention | at the next backup and the next daily cleanup; one already running finishes with the old value |
| Port range | for the next port given out; apps keep the ports they have |
| Monitoring, disk interval | at once: the reporter and the disk scan stop or start |
| Ingress on or off | at once: the proxy starts or stops |
| Other ingress options | at once, by reloading the proxy; the email is used for the next certificate request |

No change needs an agent restart.

`settings.save` writes the file, applies **the sections it carries**, then
answers with the settings and problems. A hand edit of `ingress` or
`monitoring` applies at the next agent start, or when that section is saved.
Until then a warning says the file differs from what is running, so saving
Commands never applies someone's unfinished ingress edit.

**A value that is saved but can't be applied stays saved and is reported**, for
example ingress on while port 80 is taken. Saving again, which the page offers
as "Try again", retries it.

A save replaces whole sections, so a section with a missing, empty (`null`) or
unknown key is refused: a forgotten `enabled` must not switch ingress off.

**Two people editing.** Each section in an answer has a `base`, a hash of its
stored values. A save of a new section sends it back, and the agent refuses the
save when the section has changed since: "These settings were changed
meanwhile. Reload and try again." Backups already work this way. Without it, a
page opened while ingress was off would turn it off again when only the email
was changed.

**Keeping routing on a failed reload.** Today a reload that can't read the app
folders or the domain list loads a configuration without them, which takes
every site offline. Since more actions now reload the proxy, such a reload is
refused: the previous routing stays and the problem is reported. The same goes
for a folder that is missing although the running configuration has routes (a
lost mount reads as "no apps" today), and for a domain file that exists but
can't be read (skipped silently today). One app's bad routing is still only
left out, as today. Adding or removing a domain is refused in the same cases,
because it would recreate the missing list with one entry in it. Saving an app
is refused while the apps folder is missing, for the same reason.

**Locks and lifetimes.**
- Saves are applied one at a time. The settings file's lock is never held
  while the proxy or the reporter starts, stops or reloads, and the proxy gets
  a snapshot of its settings instead of reading the store under its own lock.
- Certificate events only record a problem; they take none of these locks.
- `settings.save` joins `OffBridge` and `OutlivesStream`, since starting the
  proxy can take a moment and a reconnect must not cut it short. The answer can
  still get lost; the page then says it doesn't know the outcome and shows the
  settings the next event brings.
- An app or domain command that needs a reload while the proxy is busy waits at
  most 30 seconds. After that it answers with a warning, and the reload runs
  once the proxy is free, so a slow start can't hold up the standalone bridge.
- One goroutine owns the proxy and two own monitoring, each for the agent's
  lifetime however often they are switched.

Stopping ingress closes its ports. Ordinary requests in progress finish;
WebSockets are closed, as they already are on every reload.

**The `ingress` feature.** The domain pages and the app editor depend on it,
and it is fixed at registration today. For an agent with these settings, the
API derives it from its copy of the settings (is the proxy running) instead of
the registration, so there is one source and nothing to race. The agent's
domain commands check the setting instead of env.

## Problems

```json
{"id": "ingress.running", "section": "ingress", "key": "enabled", "severity": "error",
 "message": "Ingress isn't running: port 80 or 443 is already taken by another program."}
```

`id` names the problem and stays the same while its text changes (a
certificate's holds the hostname). `section` is one of the settings sections or
`file`; `key` may be empty. `error` means something isn't working; `warning`
means it works but differs from what was asked; `info` means nothing is wrong. Messages are whole sentences and hold nothing that changes
by itself (no times, no counters), so an unchanged problem stays the same
problem. Text from Caddy or a certificate authority is cut to 300 bytes and
stripped of control characters. A problem is logged when it appears or changes,
and once when it clears. The agent keeps and sends at most 500, and a page
shows the first 50 of a section.

| What is wrong | Severity |
|---|---|
| The file can't be read, parsed or written; cleanup of old backups is paused | error |
| Neither the file nor its last good copy can be used, so env stands in (`file.lost`) | error |
| The last good copy can't be written (`file.last_good`) | warning |
| A value or section in the file is missing or unusable | warning |
| An env value was changed or left out when copied, until its line is removed | warning |
| Env lines that are no longer used | info |
| A hand edit isn't applied yet | warning |
| Ingress is on but not running: port taken, no permission, its port is the API's port, the proxy refused to start | error |
| `INGRESS_HTTP_PORT` or `INGRESS_HTTPS_PORT` isn't a valid port, so the default is used | warning |
| A reload failed and the previous routing is still active | error |
| A certificate couldn't be issued or renewed: the hostname and the reason | error |
| `trusted_proxies` trusts every address (`0.0.0.0/0`, `::/0`) | warning |
| The last disk scan failed | warning |

Certificate problems matter because that is the only place a refused ACME
email shows up. A small module next to `winterflow_rate_limit` subscribes to
Caddy's `cert_failed` and `cert_obtained` events. A problem goes away when the
certificate arrives, when the hostname no longer gets its certificate
automatically, or when ingress is turned off. This covers what the certificate
authority refuses; a failure to store or load a certificate stays in the log.

Warnings about a single app's routing stay where they are, in the answer to
that app's save. An app that can't get a port still fails its save; the text
now points to the App ports setting instead of `EXPOSE_PORT_RANGE`.

## Problems in the Inbox

The Inbox lists alerts: active ones pinned on top, then a history of what
started and what was resolved, with unread marks and a count in the sidebar.
Errors and warnings become entries there. `info` stays on the settings page,
since keeping old env lines for a while is fine.

- A new problem is pinned on top with its message as the title, the server and
  how long it has lasted, and counts as unread. Errors have the red mark,
  warnings an amber one. When it clears, a resolved entry follows. A problem
  whose text changes stays one entry.
- An entry opens the settings page that fixes it, not Monitoring.
- The Inbox's filters, "Mark all as read" and history limits apply as they do
  to alerts. The banner on a server's Monitoring page lists its errors too.
- Problems aren't alert rules: there is nothing to configure, and they can't be
  switched off or deleted by mistake. Alert rules also keep one state per
  server, while a server can have several problems at once.

**How.** Migration `0027` adds `server_problems`, the open problems per server
(`server_id`, problem id, section, severity, message, since; removed with the
server). The start and the end of one are ordinary `alert_events` rows without
a rule. The existing alert routes return both, and the existing `alert` event
updates the browser.

- The API compares the problems of a settings answer with the open ones. Each
  is opened or closed by one conditional write together with its Inbox entry,
  so several API replicas make one entry.
- It does this only for an answer whose `rev` is the newest the agent
  announced. A late answer would otherwise resolve a problem that still exists
  and report it again a minute later.
- **Known limit:** a hash has no order. If one API process lags behind another
  at the moment a problem changes, it can write a needless resolved and started
  pair; the next event, within a minute, settles on the right state. A sequence
  by clock isn't used, because small boards boot with a wrong clock.
- **Known limit:** certificate and disk scan problems live in the agent's
  memory. After an agent restart one that still holds is gone until it
  happens again, so the Inbox shows it resolved, then as a new entry.
- An offline server's problems stay as last known. A server whose agent went
  back to a version without these settings has its problems removed without an
  entry.

## Agent and API

- `command.Settings` and `SettingsSaveRequest` get the four sections. A save
  replaces the sections it carries and needs at least one.
- `SettingsResponse` adds `problems`, `bases`, `rev`, `ingress` (`running`,
  `http_port`, `https_port`) and `monitoring` (what runs now). `warning` stays for an older API.
- `rev` is a short hash of the rest of the answer. The agent sends it in a new
  `agent.settings` event on every change and once a minute, together with
  whether metrics and the disk scan are running. An older API logs the unknown
  event and carries on.
- On that event the API compares `rev` with its stored row. If they differ, it
  sends `settings.get`, one at a time per server; the next event tries again
  after a failure. This replaces the read at connect for these agents. Answers
  that arrive out of order are repaired the same way, because the row is always
  compared with what the agent has now.
- The settings row needs no migration: its JSON holds the whole answer beside
  the sections. An older API replica that writes the row during an update drops
  `rev`, so the next event reads it again.
- A section the row doesn't have reads as "not reported yet", never as zeros.
- Each API process sends its browsers a `server_settings` event naming the
  server when the stored `rev` differs from the one it last announced, so every
  replica's browsers hear of it. A page also reads again when its event stream
  reconnects or it becomes visible, since it may have missed one.
- `get-settings` answers the stored settings with problems, bases and ingress
  state; `update-settings` accepts any of the sections.
- A new feature, `settings_server`, marks agents that know these sections.
  Without it the API refuses to save them ("update the server's agent to use
  this"): an older agent would ignore them and report success. For the same
  reason the API turns an answer without `rev` to such a save into a failure.

**Turning monitoring off ends the samples**, so a firing CPU or disk alert would
never clear. While a server's last `agent.settings` event says metrics aren't
running, each API process drops that server's firing metric alerts silently,
forgets its recent samples and ignores late ones. With only the disk scan off,
the same goes for app disk usage, and the agent stops sending the last
measurement. This follows the event, not the stored settings: those can be an
old answer or a hand edit that isn't applied yet, and a dropped alert doesn't
come back. Server-down and app-down alerts are unaffected.

## The UI

- **Domains** is always in the menu. At the top is Ingress: the switch, the
  ports it listens on (read-only), the Let's Encrypt email and, under
  Advanced, the request limit and trusted proxies. While ingress is off, the
  page says what it does and offers the switch. When it is on but not running,
  the domain list stays visible below the error.
- **Agent** is a new page with Commands (moved from Overview), Backups,
  Monitoring and App ports. Each section saves on its own.
- A section lists its problems above its fields, errors before warnings. File
  and env problems are at the top of the Agent page.
- **Outside Settings, problems are in the Inbox** (see above), and the sidebar
  count shows them from any page.
- Two changes ask first:
  - turning ingress off: "Every domain on this server stops working until you
    turn it on again."
  - shortening retention, including from no limit: "Copies older than 30 days
    will be deleted. This can't be undone."
- News from the server never overwrites a form with unsaved changes; the page
  says the settings changed and offers to reload. An app editor open while
  ingress is switched off keeps its hostnames and doesn't drop them from the
  save.
- With monitoring off, a server's charts keep their history and say monitoring
  is off, with a link to the setting. Processes stays available, since it is
  read on request.
- An offline server's settings are shown as last reported and can't be saved,
  like Commands today.

## Upgrade notes

- The env lines can be removed once the settings page says they are no longer
  used, not before: until then the copy may have failed.
- A downgraded agent reads env again and ignores the new sections. If the env
  lines are gone, it runs on the old defaults, **with ingress off**. Keep the
  lines until you're sure you won't go back. Worse, without
  `BACKUP_RETENTION_DAYS` it keeps backups for 180 days, so a retention of 0
  or above 180 set in the UI loses every copy older than 180 days for good at
  the next run or daily cleanup: set that line to the UI's value before going
  back.
- `.env.example`, the ship env examples, the generated env in
  `scripts/install.sh`, the README and the Cloudflare tunnel recipe change
  with the code. The installer stops listing the moved options except the
  ingress ports; `.env.example` says they are copied once.

## Tests

- Copying: each option set, unset, unusable and out of range gives what the
  agent runs with today; a second start changes nothing; a broken or
  unwritable file at the first start; sections, the file or both files removed
  later.
- Broken file: ingress stays on, a save is refused, and neither a backup run
  nor the daily cleanup deletes anything, also without a last good copy.
- Applying: ingress on, off and on again many times; a taken port is reported
  and "Try again" clears it; unreadable app or domain folders keep routing; an
  open WebSocket; app saves and domain changes during a settings save (race
  run in CI); saves of two sections at once keep both; a stale save is refused.
- Problems: each row of the table appears and clears, and is logged once, also
  with Docker down. An email with `{env.X}` is refused and never expanded.
- API: a changed `rev` triggers one read, a failed or late answer is repaired,
  an older replica's write is repaired, two processes both notify, the
  `ingress` feature follows, an old agent is refused. Contract tests on both
  databases.
- Inbox: a problem appears once with two API processes, changes its text
  without a new entry, resolves, survives an API restart and an offline server;
  a late answer changes nothing; another organization never sees it; an entry
  opens the right page; `info` never appears.
- Alerts: monitoring off, disk scan only off, late samples, a late settings
  answer, a restart with a firing alert, two evaluators.
- Web: each form, both confirmations, a form with unsaved changes, the app
  editor during a switch, older agents.
- By hand: turn ingress on and off in a browser, with port 80 free and taken;
  one run of the distributed setup.

## My calls

1. Problems travel by a hash the agent sends once a minute and on change.
2. A last good copy protects ingress and retention from a broken file, and no
   backup is deleted while retention can't be read.
3. A value that can't be applied stays saved and is reported, not undone.
4. A save based on settings someone changed meanwhile is refused.
5. A reload that can't read the apps or domains keeps the previous routing.
6. Certificate failures count as problems.
7. In the Inbox, problems are entries of their own, not an alert rule. Errors
   and warnings appear there; leftover env lines only in Settings.
8. A new Agent page, with ingress on the Domains page.
9. Turning ingress off and shortening retention ask first.
10. In standalone, `METRICS_ENABLED` no longer limits the API.
11. Turning monitoring off clears its firing alerts without a notification.

Left to the builder: file and type names inside these packages, the exact
wording of messages, and how the store caches the file between reads.
