# The server's database

Winterflow keeps accounts, charts, the history of commands and the lists it
shows in one SQLite file on the server. Your apps and their data are not in it.

`DATABASE_URL` in the settings file (`/etc/winterflow/winterflow.env`, with ship
`/etc/<service>/winterflow.env`) names the file. Without that line it is
`winterflow.sqlite` in the service's folder (`/var/lib/winterflow`, with ship
`/var/lib/<service>`).

Winterflow makes a copy beside it every day and before an update changes the
database, and keeps the newest two, `.copy-1` and `.copy-2`. They help when the
file is damaged or deleted, not when the disk breaks: keep a backup of your own
elsewhere for that. With Postgres there are no copies, and nothing on this page
applies.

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
`/opt/<service>/winterflow`. Winterflow's own message has the whole command for
your server. If the settings are in another file, add `--env-file <file>`.

The command shows when the copy was made and who has an account in it, and asks.
`--yes` answers for you. Then:

- The newest copy that is good takes the database's place. If the newest one is
  damaged, the command says so and offers the one before.
- The database that was there is kept beside it, with `.broken-` and the time in
  its name. The newest two of these are kept.
- What was changed after the copy was made is missing. Check the members, and
  change your password if you changed it since.
- Everybody has to sign in again. API tokens, connected apps and links for
  secrets are gone: make new ones.
- Shared variables and secrets that are newer on the server than in the copy are
  taken over when Winterflow starts.

The command changes nothing when Winterflow is still running, when there is no
good copy, when a copy has no account anybody can sign in with, or when it is
another server's.

If the command is interrupted, or the power goes, the next start finds either
the database as it was or the restored one.

A server that is connected to Winterflow cloud restores a copy by itself, see
[local-control.md](local-control.md).
