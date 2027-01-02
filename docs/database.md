# The server's database

Winterflow keeps accounts, charts, the history of commands and the lists it
shows in one SQLite file on the server. Your apps and their data are not in it.

`DATABASE_URL` in the settings file (`/etc/winterflow/winterflow.env`, with ship
`/etc/<service>/winterflow.env`) names the file. Without that line it is
`winterflow.sqlite` in the service's folder (`/var/lib/winterflow`, with ship
`/var/lib/<service>`). On a server connected to Winterflow cloud it is then
`winterflow.sqlite` in the agent's data folder (`AGENT_DATA_DIR`). A server that
was connected and then [left the cloud](local-control.md#leaving-winterflow-cloud)
goes on with the file it had.

Winterflow makes a copy beside it every day and before an update changes the
database, and keeps the newest two, `.copy-1` and `.copy-2`. They help when the
file is damaged or deleted, not when the disk breaks: keep a backup of your own
elsewhere for that. With Postgres there are no copies, and nothing on this page
applies.

If the file is on a disk of its own, name the disk in `/etc/fstab`.

## When the database can't be used

On a server that isn't connected to Winterflow cloud, the apps, their ingress,
backups and source updates go on without it. The web UI stays off, the log says
why, and Winterflow tries again by itself. Free room on a full disk, or mount
the one that is missing: the web UI then comes back within ten minutes, without
a restart.

A missing database is never replaced by an empty one, on which anybody could
register. Release v0.1.1 and older ones do replace it, so don't start one of
them while the database is away.

If the file is damaged and there is no good copy, Winterflow goes on with it as
long as its accounts can be read, shows that as a problem, and makes no more
copies.

## Restoring a copy

A server that isn't connected to Winterflow cloud never restores a copy by
itself. In an older copy a password may be the old one again, and somebody you
removed may still have an account. So you decide:

```sh
sudo systemctl stop winterflow
sudo winterflow restore-database
sudo systemctl start winterflow
```

With ship, the service has the name you installed, and the program is
`/opt/<service>/winterflow` (`winterflow-agent` if you installed
`winterflow/agent`). When there is a good copy, Winterflow's own message
in the log has the whole command for your server. If the settings are in another file, add `--env-file <file>`.

The command shows when the copy was made and who has an account in it, and asks.
`--yes` answers for you. Then:

- The newest copy that is good takes the database's place. If the newest one is
  damaged, the command says why and offers the one before.
- The database that was there is kept beside it, with `.replaced-` and the time
  in its name. Only `--new-owner` deletes these. The command lists them and the
  room they take, so delete those you don't need. SQLite may keep a `-wal`, a
  `-shm` and a `-journal` file beside a database: delete them together with it.
- What was changed after the copy was made is missing. Check the members, and
  change your password if you changed it since.
- Everybody has to sign in again. API tokens, connected apps and links for
  secrets are gone: make new ones.
- An upgrade of all apps of a template, or a reload of variables, that was under
  way when the copy was made is stopped. Start it again if you still want it.
- On a server that left Winterflow cloud, only copies from after that are used.
  The older ones are removed when it leaves.
- Shared variables and secrets that are newer on the server than in the copy are
  taken over when Winterflow starts.

The command changes nothing when Winterflow is still running, when there is no
good copy, when a copy has no account anybody can sign in with, or when it is
another server's.

If the command is interrupted, or the power goes, the next start finds either
the database as it was or the restored one. Once the copy is ready the restore
can't be taken back: the next start, or running the command again, finishes it
without asking.

A server that is connected to Winterflow cloud restores a copy by itself, see
[local-control.md](local-control.md).
