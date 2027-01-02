# The local UI of a server connected to Winterflow cloud

A server you connected to Winterflow cloud also has the web UI on its own
address. When the cloud can't be reached, or your internet is down, you open
the server itself and go on: your apps run either way, and this is how you
manage them meanwhile. It also works while the cloud is up.

You sign in there with a **recovery key**, not with your account. Make one now
and keep it where you can reach it without the cloud.

A server that is not connected to the cloud is not affected by any of this: it
keeps its address, its port and its sign-in.

## Recovery keys

In Winterflow cloud: Settings → Server → Recovery keys → **Add key**. The key is
shown once, with the address to open and the fingerprint of the server's
certificate. Copy or download it before you close the window.

Or on the server itself, also when the cloud is down. The sign-in page and the
Recovery keys page show the command for that server, which depends on how
Winterflow was installed:

| Installed with | Command |
|---|---|
| `install-agent.sh` | `sudo winterflow-agent recovery-key` |
| `install.sh`, then `winterflow connect` | `sudo winterflow recovery-key` |
| ship | `sudo /opt/<service>/winterflow-agent recovery-key` (`/opt/<service>/winterflow` if you connected a standalone) |

It makes a key and prints it. With `list` after it, it lists the keys, and with
`delete <id>` it deletes one:

```sh
sudo winterflow-agent recovery-key list
sudo winterflow-agent recovery-key delete <id>
```

If you wrote the service yourself and its settings are in another file, name
that file: `recovery-key --env-file <file>`.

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
before you update.

Your browser warns about the certificate the first time, since the server made
it itself. Compare the fingerprint the browser shows with the one on the
Recovery keys page (or the one `recovery-key` prints), and go on only if they
are the same. It changes about every two years, when the certificate is
renewed.

These lines in the server's settings file change it. The file is
`/etc/winterflow/winterflow.env`, `/etc/winterflow/agent.env` for the agent
installer, or with ship `/etc/<service>/agent.env` (`winterflow.env` for a
standalone you connected). Restart the service afterwards
(`sudo systemctl restart winterflow` or `winterflow-agent`, or `sudo ship
restart` with the name you installed):

| Line | What it does |
|---|---|
| `WEB_PORT=7443` | The port. `0` turns the local UI off. |
| `WEB_LISTEN_ADDR=192.0.2.10` | Listen on this address only. Empty: on all. |
| `WEB_TLS=off` | Plain HTTP, for your own proxy in front (see below). |

With `WEB_PORT=0` nothing listens and no local database is opened. The cloud
manages the server as before, and the recovery keys are kept for when you turn
it on again.

## What works there

| Works | In Winterflow cloud only |
|---|---|
| Apps: create, edit, start, stop, restart, update, rename, roll back, delete | Templates, the catalog, upgrading all apps of a template |
| Logs, commands and their history | Alerts and notifications |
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
sent afterwards for what happened meanwhile. Three things to know:

- It needs the local database, so nothing is recorded with `WEB_PORT=0`.
- The server's clock must be right. If it is more than 5 minutes off, the cloud
  takes nothing until it is corrected.
- Charts keep the last hour by the minute and older times in longer steps, in
  the cloud and on the server alike.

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
shows the command), or `sudo winterflow connect --reenroll`, and restart the
service:

- Your apps, their data and their stored secrets stay. The server keeps its
  key file, `agent.key`. Only `--new-key` makes another one, and then you have
  to enter every secret again.
- All recovery keys and local sign-ins are removed. Make a new key. If you made
  one before restarting the service, the sign-in page asks you to restart it.

## When something is wrong

Problems of the local UI never stop the apps or the connection to the cloud.
They are listed in Settings → Server → Agent and in the log.

- **"The local UI isn't running: port ... is already taken"**: free the port or
  set another `WEB_PORT`. Winterflow tries again by itself, at the latest after
  ten minutes.
- **The local database is damaged**: Winterflow puts it aside as
  `console.sqlite.broken` and makes a new one. Everybody has to sign in again,
  and the local charts start over. Nothing else is in it.
- **Opening `console.sqlite` with another program fails ("database is
  locked")**: the running UI holds it. Stop the service first.
- **"The apps folder is missing; check that its disk is mounted."**: Winterflow
  found no apps where there were some, for example an empty disk or an empty
  folder where the disk should be mounted. It changes nothing and keeps the
  apps in its lists. Mount the right disk; no restart is needed.
- **You emptied the apps folder on purpose**: delete `apps-folder.mark` in the
  server's certificate folder (`HUB_CERT_DIR` in the settings file) and restart
  the service. The server then starts with no apps.
- **The certificate is missing**: the server can't reach Winterflow cloud until
  you connect it again, but the local UI still takes recovery keys. It knows the
  server's id from `hub.json` in the agent's data folder, or from `AGENT_ID` in
  the settings file. A server connected by an older release may have neither;
  its local UI then stays off until you connect it again.
