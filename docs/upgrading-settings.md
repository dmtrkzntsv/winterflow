# Upgrading: server options move from the env file to the web UI

Until this release, how long backups are kept, monitoring, the port range for
app ports and the built-in ingress were set by lines in the server's env file
(`/etc/winterflow/winterflow.env` for the standalone installer), and a change
needed a restart. They are now settings you change in the web UI, and a
change applies at once:

| Option | Was in the env file | Now in the web UI |
|---|---|---|
| How long backups are kept | `BACKUP_RETENTION_DAYS` | Settings → Server → Agent, Backups |
| Collect metrics | `METRICS_ENABLED` | Settings → Server → Agent, Monitoring |
| Disk usage scan | `METRICS_DISK_INTERVAL` | Settings → Server → Agent, Monitoring |
| Port range for app ports | `EXPOSE_PORT_RANGE` | Settings → Server → Agent, App ports |
| Ingress on or off | `INGRESS_ENABLED` | Settings → Server → Domains, Ingress |
| Let's Encrypt email | `INGRESS_ACME_EMAIL` | Settings → Server → Domains, Ingress |
| Request limit | `INGRESS_RATE_LIMIT_RPS`, `INGRESS_RATE_LIMIT_BURST` | Settings → Server → Domains, Ingress, Advanced |
| Trusted proxies | `INGRESS_TRUSTED_PROXIES` | Settings → Server → Domains, Ingress, Advanced |

Two ingress options stay in the env file: `INGRESS_HTTP_PORT` and
`INGRESS_HTTPS_PORT`. They depend on system permissions and on what else uses
those ports, so the Domains page only shows them. On a control plane with
several servers, the API's own `METRICS_ENABLED` also stays: there it decides
whether the API stores metrics at all.

## What happens by itself

At the first start after the update, Winterflow copies the values of those
env lines into a settings file, `settings.json`, in its data folder
(`/var/lib/winterflow/data` for the standalone installer, `/var/lib/winterflow`
for a separate agent). Nothing else changes: your sites, backups and charts
carry on as before.

- It copies what the server was running with. A line it couldn't use before
  (a negative number of days, a port range it couldn't read, an unknown
  word) was replaced by the default back then, so the default is what gets
  copied, and the settings page says which line that was.
- Lines that aren't set copy the defaults: backups kept for 180 days,
  metrics on, a disk scan every hour, app ports 20000 to 29999, ingress off.
- It happens once. After that the env lines are ignored, and changing one
  does nothing.

## What to check

Open **Settings → Server → Agent** once after the update.

- At the top it says "The settings were just created from the server's
  environment." when some of those lines were set, or "The settings were
  just created with the default values." when none was (the installer
  writes them commented out, so this is the usual one). It stays until the
  next restart. Look through Backups, Monitoring and App ports, then
  **Settings → Server → Domains** for the ingress: the values should be the
  ones you had.
- If it says "The settings couldn't be copied from the server's environment
  into …", the env lines are still what Winterflow uses. Keep them, fix what
  the message names (usually the data folder can't be written), and restart
  Winterflow: it tries again at every start.
- Problems also show up in the **Inbox**, with a link to the page that fixes
  them: an ingress that can't start because port 80 is taken, a certificate
  Let's Encrypt refused, a settings file that can't be read.

## When the env lines may go

Once the copy worked, the top of the Agent page lists the lines that are
still set, for example:

> INGRESS_ENABLED and BACKUP_RETENTION_DAYS are still set in the server's
> environment but no longer used. Change these options here; you can remove
> those lines.

From then on you can remove them. Not before: until that message appears the
copy may have failed, and the lines are what keeps your settings.

A line that couldn't be used as written gets its own warning, "… in the
server's environment can't be used as written and isn't used any more. Check
the setting here, then remove that line." Check that setting on the page,
then remove the line.

Removing them is not urgent. If you might go back to an older release,
keep at least `INGRESS_ENABLED` and `BACKUP_RETENTION_DAYS`, set to what the
pages show (see below).

## Going back to an older release

An older release doesn't know the new settings: it reads the env lines again
and ignores what you changed in the web UI. Without the lines it runs with the
old defaults, and two of them do real harm:

- **Backups older than 180 days are deleted, for good.** Without
  `BACKUP_RETENTION_DAYS` an older release keeps copies for 180 days and
  applies that to every copy of every app. If the Backups section says 0
  (keep everything) or more than 180 days, every copy older than 180 days is
  deleted at the next backup run or the daily cleanup, and can't be brought
  back.
- **The ingress is off: every domain on the server stops working** until you
  put `INGRESS_ENABLED=true` back and restart.

App ports would also be taken from 20000 to 29999 again.

So **before** going back, put these two lines in the env file, with the values
the pages show:

- `BACKUP_RETENTION_DAYS=` the number of days in Settings → Server → Agent,
  Backups (`0` if it keeps everything);
- `INGRESS_ENABLED=true` if the ingress is on in Settings → Server → Domains.

The other options (`METRICS_ENABLED`, `METRICS_DISK_INTERVAL`,
`EXPOSE_PORT_RANGE`, `INGRESS_ACME_EMAIL`, `INGRESS_RATE_LIMIT_RPS`,
`INGRESS_RATE_LIMIT_BURST`, `INGRESS_TRUSTED_PROXIES`) are worth setting the
same way if you changed them.

**Upgrading again after going back.** The older release leaves
`settings.json` where it is, so the next upgrade uses it again at once, with
the values it had before you went back. Env changes made in between don't
carry over, and that can delete backups: if the Backups section said 30 days
and, while downgraded, you set `BACKUP_RETENTION_DAYS=0` to keep everything,
the copies older than 30 days are deleted at the first backup run or daily
cleanup after the upgrade. So before upgrading again, either set the
retention you want in `settings.json` (`"backups": {"retention_days": ...}`),
or delete both `settings.json` and `settings.last-good.json` so the env lines
are copied again. Deleting them also resets the limits for app commands to
their defaults.

## Good to know

- **A mistake in `settings.json`.** The file is meant to be changed from the
  web UI, but it can be edited by hand. If an edit breaks it, Winterflow
  keeps using the last settings that read cleanly (kept beside it as
  `settings.last-good.json`), so one typo doesn't switch the ingress off.
  Saving from the web UI is refused until the file is fixed, so your edit is
  never overwritten. While the backup retention can't be read from the file
  itself, no old backup is deleted; backups keep running and the page says
  that cleanup is paused. A hand edit of the ingress or monitoring settings
  applies at the next restart, or when that section is saved in the web UI.
- **Both files unusable.** If `settings.json` lacks the server's settings (or
  is broken) and `settings.last-good.json` exists but can't be read either,
  Winterflow doesn't copy the env lines into the file again, but uses their
  values in memory where the file has none, so the ingress stays as the env
  lines say. The page says "Neither settings.json nor its last good copy can
  be used, so the environment's values are used where they are set." Keep
  those lines, check each section and save it; once all of them are saved
  the last good copy is written again. Old backups aren't deleted until then.
  If `settings.json` itself is broken, fix it or delete it first: saving is
  refused while it is broken, and without it the env values still apply.
- **Deleting both files starts over.** If both `settings.json` and
  `settings.last-good.json` are deleted, the next start looks like the first
  one: the settings are copied from the env lines again, or set to the
  defaults if the lines are gone, which turns the ingress off and sets the
  backup retention to 180 days: copies older than that are then deleted at
  the next backup run or daily cleanup. The page then says the settings were
  just created, and from what.
- **An apps folder on its own disk.** If the apps folder (`apps-data` in the
  data folder) is itself where a separate disk is mounted, and that disk goes
  missing so the folder reads as empty, Winterflow can't tell that from a
  server with no apps. Saving an app at that moment drops the other apps'
  domains from the ingress until the disk is back. When it is, restart
  Winterflow so the ingress reads every app again.
- **Problems after a restart.** A certificate or disk scan problem lives in
  Winterflow's memory. After a restart one that still holds shows in the
  Inbox as resolved, then as a new entry once it happens again.
- **Monitoring off.** Turning metrics off stops the charts (their history
  stays) and quietly ends that server's alerts on measurements (CPU, memory,
  disk, load, bandwidth, temperature, for the server and its apps), without a
  "resolved" notification. Alerts for a server or an app that is down keep
  working.
