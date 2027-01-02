# The local UI of a server connected to Winterflow cloud

A server you connected to Winterflow cloud also has the web UI on its own
address. When the cloud can't be reached, or your internet is down, you open
the server itself and go on: your apps run either way, and this is how you
manage them meanwhile. It also works while the cloud is up.

You sign in there with a **recovery key**, not with your account. Make one now
and keep it where you can reach it without the cloud.

A server that is not connected to the cloud is not affected by any of this: it
keeps its address, its port and its sign-in.

If you don't want the cloud any more, [leave it](#leaving-winterflow-cloud): the
server then is a standalone with its own account, and its history stays.

## Recovery keys

In Winterflow cloud: Settings → Server → Recovery keys → **Add key**. The key is
shown once, with the address to open and the fingerprint of the server's
certificate. Copy or download it before you close the window.

Or on the server itself, also when the cloud is down. The sign-in page and the
Recovery keys page show the command for that server, which depends on how
Winterflow was installed:

| Installed with | Command |
|---|---|
| `install-agent.sh`, or `install.sh` and then `winterflow connect` | `sudo winterflow recovery-key` |
| ship | `sudo /opt/<service>/winterflow-agent recovery-key` (`/opt/<service>/winterflow` if you connected a standalone) |

It makes a key and prints it. With `list` after it, it lists the keys, and with
`delete <id>` it deletes one:

```sh
sudo winterflow recovery-key list
sudo winterflow recovery-key delete <id>
```

If you wrote the service yourself and its settings are in another file, name
that file: `recovery-key --env-file <file>`. When the page shows
`--env-file SETTINGS_FILE`, another Winterflow on the machine has its settings in
`/etc/winterflow`: put this server's file there, or you would make a key for the
other one.

- A key signs in **once**, the last one too. The browser stays signed in
  afterwards.
- After signing in, the page says how many keys are left. Make another before
  you sign out. Without one, make a key in Winterflow cloud or with the command
  above, which also works when the cloud is down. A server can have up to 20 unused keys.
- Deleting a key signs out every browser that signed in with it. A page that is
  still open there can show live updates for up to 60 seconds more.
- Restoring a backup that covers Winterflow's own files, which only Winterflow
  cloud can start, can bring back keys you deleted. Look at the list afterwards
  and delete them again.
- A key opens one server only.
- When you remove a member from your organization, Winterflow offers to delete
  the keys they made.

## The address

By default the local UI answers on port **7443** on every address of the
server: `https://<server address>:7443`. Anyone who can reach that port sees
the sign-in page, and nothing more without a key. On a server with a public
address, use a firewall or `WEB_LISTEN_ADDR` if you don't want that.

This is also so for a server you connected earlier: updating Winterflow to a
release with the local UI is enough to open port 7443 on all its addresses. To
limit it, set `WEB_LISTEN_ADDR` to one address, or `WEB_PORT=0` for no local UI,
before you update. The installer has `--listen` and `--port` for it, see
[upgrading-local-control.md](upgrading-local-control.md).

Your browser warns about the certificate the first time, since the server made
it itself. Compare the fingerprint the browser shows with the one on the
Recovery keys page (or the one `recovery-key` prints), and go on only if they
are the same. It changes about every two years, when the certificate is
renewed.

These lines in the server's settings file change it. The file is
`/etc/winterflow/winterflow.env`, or with ship `/etc/<service>/agent.env`
(`winterflow.env` for a standalone you connected). Restart the service
afterwards (`sudo systemctl restart winterflow`, or `sudo ship restart` with the
name you installed):

| Line | What it does |
|---|---|
| `WEB_PORT=7443` | The port. `0` turns the local UI off. |
| `WEB_LISTEN_ADDR=192.0.2.10` | Listen on this address only. Empty: on all. |
| `WEB_TLS=off` | Plain HTTP, for your own proxy in front (see below). |

With `WEB_PORT=0` nothing listens. The cloud manages the server as before, the
server still records its history, and the recovery keys are kept for when you
turn the local UI on again.

## What works there

| Works | In Winterflow cloud only |
|---|---|
| Apps: create, edit, start, stop, restart, update, rename, roll back, delete | Templates, the catalog, upgrading all apps of a template |
| Logs, commands and their history, the Inbox | Changing alert rules, notifications and their channels |
| Domains, storages, backups and restores | Members, accounts, API tokens |
| Registries, networks, volumes, processes | The Cloudflare connection |
| Server settings, charts, recovery keys | MCP |
| Shared variables: reading only, secrets by name | Changing shared variables, updating Winterflow |

Two kinds of changes are refused there with "Change this in Winterflow
cloud.", because the cloud keeps records that would no longer match:

- Apps made from a template: editing, renaming, rolling back, updating and
  deleting. Start, stop, restart, logs, commands and backups work.
- Apps with an address published through Cloudflare: changing that address,
  pinning the port behind it to another one, rolling back and deleting.
  Everything else about them can be edited.

This stays so after you remove the server in the cloud, until you connect it
again and save the app there.

Restoring a backup that covers Winterflow's own files is refused with "This
backup covers Winterflow's own files on the server. Restore it in Winterflow
cloud.", because it would bring back an old configuration of the apps.

What you change locally appears in the cloud by itself, at once or when the
server is connected again. If the same app was changed on the other side while
you were editing, your save is refused with "This app was changed meanwhile.
Reload and try again." Nothing is overwritten.

While the cloud can't be reached, the server goes on recording its charts and
the commands that were run. When it is connected again, the cloud asks for what
it missed, so the charts there have no gap and all commands are listed. This
takes about a minute, and up to 20 minutes for the last of it. Alerts are not
sent afterwards for what happened meanwhile. This works with `WEB_PORT=0` too.
Two things to know:

- The server's clock must be right. If it is more than 5 minutes off, the cloud
  takes nothing until it is corrected.
- Charts keep the last hour by the minute and older times in longer steps, in
  the cloud and on the server alike.

## Alerts

The server checks your organization's alert rules itself and lists its alerts
and its settings problems in the local Inbox, also while the cloud can't be
reached. The rules are the ones the cloud sent last, and you change them in the
cloud.

- **Only Winterflow cloud sends notifications.** While it can't be reached, no
  e-mail or message goes out: an alert then only shows in the local UI.
- There is no "server down" alert here. A server that is down can't say so, and
  the cloud does.
- The local Inbox and the one in the cloud are separate lists. Archiving an item
  in one leaves it in the other.
- Before the cloud has sent any rules, and with a Winterflow API too old to send
  them, the Inbox lists the settings problems only.

## The server's history

Charts, the history of the commands you ran and what the local UI lists are in
one database file on the server, connected to the cloud or not. A server that
was a standalone before you connected it goes on with the same file.

It is the file in the `DATABASE_URL` line of the settings file
(`sqlite://<path>`), or `winterflow.sqlite` in the agent's data folder without
one. A connected server doesn't use Postgres: with a Postgres address in that
line it uses the file in the data folder.

Winterflow makes a copy beside it every day and before an update changes the
database. It keeps the newest two, `.copy-1` and `.copy-2`, and skips a copy
when the disk has no room for it; the log says so. They protect you from a
damaged file, not from a broken disk. A connected server takes one by itself
when the file is damaged. On a server that isn't connected you do it, see
[database.md](database.md).

The `console.sqlite` of an older release is taken over once.

## A proxy in front

Set `WEB_TLS=off` if your own reverse proxy handles HTTPS. Then:

- Run the proxy on the same machine, connecting to `127.0.0.1`, and have it
  send `X-Forwarded-Proto: https`, so the sign-in cookie is sent over HTTPS
  only, and `X-Forwarded-For` with the visitor's address.
- Set `WEB_LISTEN_ADDR=127.0.0.1`, so nobody reaches the plain HTTP port
  directly.

A proxy on another machine or in a container works too, but its headers are
ignored: all its visitors count as one address, share one limit for sign-in
attempts, and have 24 connections at once between them.

## Removing a server and connecting it again

After you remove a server in Winterflow cloud, its apps and its local UI go on.
Within about ten minutes the server stops trying to connect, and its local UI
says "Winterflow cloud no longer accepts this server". The server can't tell a
removal from a mistake, so the message names both and what to do in each case.

To connect it again, run the installer with `--reenroll` (the Remove dialog
shows the command), or the command below and then restart the service:

| Installed with | Command |
|---|---|
| `install-agent.sh`, or `install.sh` and then `winterflow connect` | `sudo winterflow connect --reenroll` |
| ship, a standalone you connected | `sudo /opt/<service>/winterflow connect --reenroll --env-file /etc/<service>/winterflow.env` |
| ship, `winterflow/agent` | `cd /var/lib/<service> && sudo /opt/<service>/winterflow-agent connect --reenroll --cert-dir agent/certs --data-dir agent --env-out agent/enroll.env` |

The first two refuse a settings file with an `AGENT_ID` line, because that is
the old server: delete the lines `AGENT_ID`, `HUB_HOST` and `HUB_PORT` first. In
the third, put the lines of `agent/enroll.env` into `/etc/<service>/agent.env`
afterwards, in place of the old ones. With a control plane of your own, add
`--url <its address>`.

If the installer is stopped while it waits for the code (Ctrl-C, a lost
connection) or nobody enters the code, the server goes on with the connection
it had, but without its recovery keys: make a new one.

Then:

- Your apps, their data and their stored secrets stay. The server keeps its
  key file, `agent.key`. Only `--new-key` makes another one, and then you have
  to enter every secret again.
- All recovery keys and local sign-ins are removed. Make a new key. If you made
  one before restarting the service, the sign-in page asks you to restart it.
- The server's history stays, under its new id.

### When somebody else takes the server over

Add `--new-owner` to `--reenroll`. Once the code is entered, this also deletes
the history: the database, every copy of it and the output of the commands that
were run. **The apps, their files and their stored secrets stay on the server.**
Delete the apps first if the new owner must not have them.

Winterflow has to be stopped for this. The installer does that by itself:

```sh
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --reenroll --new-owner
```

With a command from the table above, stop the service first and start it
afterwards:

```sh
sudo systemctl stop winterflow
sudo winterflow connect --reenroll --new-owner
sudo systemctl start winterflow
```

With ship's `winterflow/agent`, also name the database:
`--database /var/lib/<service>/agent/winterflow.sqlite`, or the file in
`DATABASE_URL` if `/etc/<service>/agent.env` has that line.

## Leaving Winterflow cloud

`winterflow disconnect` takes the server out of the cloud and makes it a
standalone: you manage it on its own address, with an email address and a
password that you choose. It works also when the cloud can't be reached or no
longer exists.

What stays: your apps, which are not restarted, their files and stored secrets,
backups, charts, the history of commands and alerts, the alert rules, the shared
variables, and the address, port and certificate of the local UI.

What ends:

- Managing this server from the cloud, for everybody in your organization. You
  are the only member on the server; add others there.
- The recovery keys, and everybody who is signed in with one.
- Alert notifications, until you add a channel on the server. Channels you made
  there before you connected it work again.
- Addresses published through Cloudflare, see [below](#cloudflare-afterwards).

Two things to know before:

- **You can't connect the server to the cloud again while it is in use.** That is
  not possible yet.
- **Don't install an older release afterwards.** It doesn't know a disconnected
  server and runs it as one that lost its connection. Nobody can take the server
  over that way and nothing is lost, but you can't sign in until the newer
  release is back. The installers of this release refuse an older one.

### Step by step

1. Update Winterflow first, and let the service run. It doesn't have to, but it
   checks more when it does.
2. Run the command for your server:

   | Installed with | Command |
   |---|---|
   | `install-agent.sh`, or `install.sh` and then `winterflow connect` | `sudo winterflow disconnect` |
   | ship, `winterflow/agent` | `sudo /opt/<service>/winterflow-agent disconnect` |
   | ship, a standalone you connected | `sudo /opt/<service>/winterflow disconnect` |

   If the settings are in another file, add `--env-file <file>`.
3. It tries everything on a copy of the database, lists what stays and what
   ends, and asks. Answer `y`.
4. Choose the email address and the password you sign in with from now on.
5. Winterflow restarts by itself. The command waits until the server is a
   standalone, mostly some seconds, and shows the address and the certificate's
   fingerprint, which is the one from before. Web addresses of your apps are
   away for some seconds meanwhile.
6. Sign in there. For alert notifications, add a channel under Settings →
   Notifications.

The cloud then shows the server as **Disconnected** and keeps its history until
you remove it. If the cloud couldn't be reached at that moment, it shows the
server as offline, and isn't told later: remove the server there.

The command can ask you for something first:

- **"... doesn't say that this server is connected to Winterflow cloud"**: add
  the line `CLOUD_CONNECTED=true` to the settings file it names. Leave the line
  there afterwards. It makes sure that nobody can register on the server while
  the disk with its data is away.
- **"Winterflow cloud has not sent this server's variables yet"**: an app uses
  shared variables that are not on the server. Let the server be online in the
  cloud for a minute, and try again.

In a script, `--yes` skips the question, and the command reads three lines: the
email address, and the password twice. Give them from a file that only root can
read, not on the command line.

### If it is interrupted

Until you typed the password the second time, nothing is changed: after Ctrl-C,
a lost connection or an error the server is connected as before, and the command
says "Nothing was changed."

From "This server is disconnected from Winterflow cloud." on, it is decided.
Winterflow finishes it by itself, also after Ctrl-C, a power cut or a reboot.
Until then there is no web UI and the apps run on. Run the same command again to
see how far it is: it changes nothing more, and waits again.

- **"Winterflow isn't running. Now start the service ..."**: do that. The rest
  happens when it starts.
- **"... it isn't a standalone yet"**: the command waited two minutes. The log it
  names says what is missing, for example room on the disk. Free some, and
  Winterflow goes on by itself, at the latest after ten minutes. If the log says
  nothing, an older Winterflow may still be running: restart the service.
- **"The database ... is missing"**: its disk isn't mounted. Mount it and wait;
  Winterflow goes on by itself. Only if the file is gone for good, run the
  command from that message. It makes an empty file, and the server starts
  without its charts and its alert history.
- **"... so it stays connected to Winterflow cloud, as it was before"**: the
  database could not be changed, five times in a row. Fix what the message says
  and run the command again.

### If the data is on a disk of its own

If the service's folder (`/var/lib/winterflow`) is a disk, name it in
`/etc/fstab`. Winterflow then starts only when it is mounted.

If you mount it by hand and start Winterflow without it, the server doesn't know
that it was disconnected, and its log says that its certificate is missing.
**Don't connect it again**: stop the service, mount the disk and start the
service. Everything is there again. Nobody can register on the server meanwhile.

### Cloudflare afterwards

The command names the addresses that stop working. They stay in the settings of
your apps, and the server removes its connector, `winterflow-cloudflared`, by
itself. The cloud removes its tunnel and the DNS records once it knows that the
server left, or when you remove the server there.

To bring an address back, connect your Cloudflare account on the server (Settings
→ Organization → Cloudflare) and press **Publish** at the address. If the cloud's
DNS record is still there, Winterflow asks before it replaces it.

## When something is wrong

Problems of the local UI never stop the apps or the connection to the cloud.
They are listed in Settings → Server → Agent and in the log.

- **"The local UI isn't running: port ... is already taken"**: free the port or
  set another `WEB_PORT`. Winterflow tries again by itself, at the latest after
  ten minutes.
- **The server's database is damaged or missing**: Winterflow goes on with the
  newest copy that is good and keeps the damaged file beside it, with `.broken-`
  and the time in its name. Everybody has to sign in again, and what was
  recorded since the copy is missing. Without a good copy the message says which
  files there are and what to do. The apps and the connection to the cloud go on
  meanwhile.
- **Opening the database with another program fails ("database is locked")**:
  the running service holds it. Stop the service first.
- **"... is the database of another Winterflow on this machine"**: early
  installers could put a standalone beside a connected server, in the same
  folders. The connected one leaves the standalone's database alone, so it has
  no local UI. Remove one of the two, or give the connected one a file of its
  own with a `DATABASE_URL=sqlite://<full path>` line in its settings.
- **"Winterflow is running on this server"** when you connect a server or use
  `--new-owner`: stop the service, run the command again, and start the service
  when it has finished.
- **"The apps folder is missing; check that its disk is mounted."**: Winterflow
  found no apps where there were some, for example an empty disk or an empty
  folder where the disk should be mounted. It changes nothing and keeps the
  apps in its lists. Mount the right disk; no restart is needed.
- **You emptied the apps folder on purpose**: delete `apps-folder.mark` in the
  server's certificate folder (`HUB_CERT_DIR` in the settings file) and restart
  the service. The server then starts with no apps.
- **The certificate is missing**: check first that the disk with the server's
  data is mounted. If it is, the server can't reach Winterflow cloud until
  you connect it again, but the local UI still takes recovery keys. It knows the
  server's id from `hub.json` in the agent's data folder, or from `AGENT_ID` in
  the settings file. A server connected by an older release may have neither;
  its local UI then stays off until you connect it again.
