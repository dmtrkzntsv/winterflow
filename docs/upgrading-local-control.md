# Upgrading: connected servers get a web UI of their own

This is about servers connected to Winterflow cloud (or to your own control
plane) with `install-agent.sh`. A standalone Winterflow, the one from
`install.sh`, keeps its address, its port and its sign-in.

From this release on, a connected server also has the web UI on its own
address, for when the cloud can't be reached. What it is for and how you sign
in is in [local-control.md](local-control.md). There is also just one program
now, `winterflow`; `winterflow-agent` was the other one.

## What opens

After the update the server listens on port **7443**, on all its addresses,
where nothing listened before. Whoever can reach that port sees the sign-in
page. Nobody gets in without a recovery key, and a server has none until you
make one.

To limit it, give the installer one of these:

```sh
# no web UI on the server, no open port
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --port 0
# only from the server itself, for example through an SSH tunnel
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --listen 127.0.0.1
```

Later you change it in `/etc/winterflow/winterflow.env` (`WEB_PORT`,
`WEB_LISTEN_ADDR`) and restart the service with
`sudo systemctl restart winterflow`. The installer doesn't change a settings
file that is already there, and says so when you give it these options then.

## How to update

Run the installer again, as you did the first time:

```sh
curl -fsSL https://get.winterflow.dev/agent | sudo bash
```

The **update button** in the web UI doesn't do this. On a server installed by
these scripts the service can't write to the folder its program is in, so the
program stays the one that the installer put there.

If you use ship, `ship update` is all you need. Its service, settings file and
program keep the name `winterflow-agent`, and port 7443 opens there too: set
`WEB_PORT=0` or `WEB_LISTEN_ADDR` in `/etc/<service>/agent.env` before you
update if you don't want that.

## What the installer does with `winterflow-agent`

| | Before | After |
|---|---|---|
| Program | `/usr/local/bin/winterflow-agent` | `/usr/local/bin/winterflow` (`winterflow-agent` is a link to it) |
| Service | `winterflow-agent` | `winterflow` |
| Settings | `/etc/winterflow/agent.env` | `/etc/winterflow/winterflow.env` |
| Data and certificate | `/var/lib/winterflow` | the same |

Your apps keep running. The server stays connected with the same certificate,
stored secrets still open, and the settings you added go along, as do the
drop-ins you made with `systemctl edit winterflow-agent`. For a few seconds no
Winterflow runs on the server.

It goes in this order, so that the server always has one that works:

1. It checks everything that could stand in the way. If something does, it says
   what and changes nothing.
2. It writes the new program, settings and service beside the old ones.
3. It stops `winterflow-agent` and starts `winterflow`.
4. It waits until `winterflow` keeps running and its web UI answers.
5. Only then `winterflow` starts with the machine, and the old service and its
   settings file are removed.

If `winterflow` doesn't come up, the installer removes the new files, starts
`winterflow-agent` again and ends with an error. The same happens when you
press Ctrl-C or the connection breaks. After a power cut the machine starts the
service that was in charge; run the installer again to finish.

Two things are good to know:

- Commands and scripts of your own that name the service need the new name:
  `systemctl status winterflow`,
  `journalctl --namespace winterflow -u winterflow`.
- If you switched the service off yourself, running the installer switches it
  on again, as it always did.

## When the installer stops

It changes nothing in these cases, and the message says what to do:

- **Both `winterflow` and `winterflow-agent` are installed**, and they are two
  servers. Remove one of them first.
- **The machine has a standalone Winterflow.** `install-agent.sh` doesn't
  replace it, and `install.sh` doesn't replace a connected server.
- **A backup is being restored.** Run the installer again when that is done.
- **The settings file of a connected server is missing, empty or cut** and it
  isn't certain where its files are. Put the file back.
- **The settings file ends within its `DATABASE_URL` line** and it isn't certain
  which file the server's database is. Complete the line.
- **A drop-in names the old program or settings file**, or comes from somewhere
  other than `/etc/systemd/system`. Change or remove it.
- **A folder from the settings isn't there**, for example because its disk is
  not mounted.
- **The service was not written by this installer**, for example with ship.
- **`--binary` names a standalone from an earlier release**, which can't run a
  connected server. Build it again.

Removing is as careful. `install.sh --uninstall` and `--purge` refuse a
connected server, since its service is called `winterflow` too: remove it with
`install-agent.sh --uninstall`. `--purge` of either script deletes nothing when
the settings file is missing or empty, or when the files don't agree on whether
the server is connected. It says what it found and which folders you can delete
by hand. `install-agent.sh --purge` deletes the server's database and its copies
when the settings name that file (`DATABASE_URL`, a line the installer writes);
any other `winterflow.sqlite` may be a standalone's, so it stops. A
`winterflow-agent` that updated itself doesn't have the line: run the installer
once, then purge. It also stops when
another service on the machine uses the same folders or user, because it would
delete what is that one's; `--uninstall` keeps all files.

## What changes on a standalone

- **Its SQLite database is locked while Winterflow runs.** Other programs get
  "database is locked", also a nightly `sqlite3 winterflow.sqlite .backup`. Back
  up `winterflow.sqlite.copy-1` beside it instead, which Winterflow makes every
  day.
- **The database is checked at every start.** If it is damaged, Winterflow goes
  on with it as before, but reports it in the Inbox and makes no copies of it.
  If there is a good copy, the web UI stays off until you decide, and the log
  names the command.
- **Without its database** (missing, locked, a Postgres that is down) Winterflow
  no longer ends. The apps, their ingress, backups and source updates go on, the
  web UI stays off, the log says why, and it is tried again by itself.

## Going back

```sh
curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --version v0.1.1
```

installs that release under its own names again, moving the settings back the
same way. It works for a server that was connected by such a release. One that
was connected by this release or a later one can't go back, and the installer
says so.
