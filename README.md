# WinterFlow

Self-hosted app deployment for small always-on home servers — mini-PCs,
Raspberry Pi-class boards, anything Linux that runs Docker. Deploy Docker
Compose apps from a web UI: every app is a git repository under the hood, every
change is a revision you can roll back, secrets are end-to-end encrypted, and
an optional embedded reverse proxy (Caddy) can serve your apps with
automatic HTTPS (off by default — turn it on in **Settings → Server →
Domains**).

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh | sudo bash
```

The one-liner is **non-interactive**: it installs with sane defaults (web UI
on port 8080, a dedicated `winterflow` service user, Docker installed if
missing) — piped scripts can't prompt, so it never asks and never hangs.
Customize with flags:

```sh
curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh | sudo bash -s -- --port 9090
```

Prefer to be asked? Download first, then run — the installer prompts for the
port and the service user when it has a real terminal:

```sh
curl -fsSLO https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh
sudo bash install.sh
```

Either way, the installer downloads the latest prebuilt release for your
machine (linux amd64 / arm64 / arm), verifies its checksum, and sets it up
as a hardened systemd service:

- offers to install Docker and the compose plugin when they are missing,
- runs as an unprivileged service user (never root),
- writes `/etc/winterflow/winterflow.env` with a generated JWT secret,
- keeps data (SQLite database, certs, app repos) in `/var/lib/winterflow`,
- routes logs to a dedicated journald namespace with rotation caps, and
- caps the service's CPU and memory so orchestration bursts cannot
  overheat a small fanless box. Your app containers are not limited.

All options: `--port`, `--listen`, `--user`, `--version`, resource caps, `--dry-run`,
`--uninstall`, `--purge` — see `bash install.sh --help`.

**Requirements:** Linux with systemd. Docker is installed for you if missing.

## First run

Open `http://<server-ip>:8080/register` (the installer prints the exact URL)
and create the admin account. Your server is already registered — add your
first app from the **Apps** page (**New app**).

The sidebar leads to **Apps**, **Monitoring**, the **Inbox** (alert history),
**Templates** and **Settings** (Server, Organization, Account); ⌘K / Ctrl+K
opens the command palette from anywhere.

Useful commands:

```sh
systemctl status winterflow
journalctl --namespace winterflow -u winterflow -f   # follow logs
winterflow version                                   # installed version
winterflow help                                      # CLI commands
```

The service runs `winterflow serve`; more subcommands will land under the
same CLI.

Configuration lives in `/etc/winterflow/winterflow.env`;
[`.env.example`](.env.example) documents every option. Backups, monitoring,
app ports and the ingress are changed in the web UI instead (**Settings →
Server → Agent** and **→ Domains**) and apply without a restart.

## Updating

Rerun the install one-liner: it downloads the latest release and restarts the
service, keeping your config and data. Pin a specific release with
`--version v0.1.0` (versions are semver, `vMAJOR.MINOR.PATCH`).

`API_PORT` and `API_LISTEN_ADDR` are now `WEB_PORT` and `WEB_LISTEN_ADDR`, and
the installer renames them in its config file. If a systemd drop-in of
`winterflow` sets the port or address, in an `Environment=` line or a file it
loads with `EnvironmentFile=`, the rerun may stop before changing Winterflow and
name the file and the line:

- An old name: rename it to the new one.
- An `Environment=` line: systemd ranks the config file above it, so move the
  setting to a file loaded by `EnvironmentFile=`, or into the config file.
- Going back to a release from before the rename: any such setting stops the
  rerun. Comment it out for the install and put it back afterwards under the
  names that release reads (`API_PORT`, `API_LISTEN_ADDR`).

Upgrading from a release that used JWT sign-in? See [docs/upgrading-auth.md](docs/upgrading-auth.md).
Upgrading from a release that read backup, monitoring, app port or ingress
options from the env file? See [docs/upgrading-settings.md](docs/upgrading-settings.md).
To connect Claude or Codex over MCP, see [docs/mcp-setup.md](docs/mcp-setup.md).
To manage a server connected to Winterflow cloud when the cloud can't be
reached, or to take it out of the cloud, see
[docs/local-control.md](docs/local-control.md). Where the database is, and how to
restore a copy of it: [docs/database.md](docs/database.md). Updating a server
that runs `winterflow-agent`? See
[docs/upgrading-local-control.md](docs/upgrading-local-control.md).

## Uninstall

```sh
curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh | sudo bash -s -- --uninstall
```

`--uninstall` keeps your config and data; `--purge` deletes everything.

## Build from source

Requires Go 1.27+ and (for the web UI) node + pnpm:

```sh
git clone https://github.com/dmtrkzntsv/winterflow.git
cd winterflow
make build                  # bundles the SPA + compiles bin/standalone
sudo ./scripts/install.sh   # picks up bin/standalone automatically
```

`make web` runs the frontend dev server; `go test ./...` and `make lint` cover
the backend and web checks. See [AGENTS.md](AGENTS.md) for the contributor
guide and [CLAUDE.md](CLAUDE.md) for the architecture overview.

## Releases

Releases are cut by hand from `main` once CI is green on it:
`gh workflow run release.yml --ref main` (or the Actions tab). The
[release workflow](.github/workflows/release.yml) tags the commit and uploads
the prebuilt binaries.

- **Versioning** is semver, `vMAJOR.MINOR.PATCH`. Pass the version to the
  workflow (`-f version=v0.2.0`; it must be above the latest release), or
  leave it empty to bump the latest release's patch (`v0.1.0` → `v0.1.1`).
- **Assets** per release: `winterflow-linux-{amd64|arm64|arm}` (standalone) and
  `agent-linux-{amd64|arm64|arm}` (the same program under its earlier name,
  for servers that still have it) raw binaries plus `checksums.txt`. The
  installers and the agent self-updater rely on this exact naming — it is defined in
  [.goreleaser.yaml](.goreleaser.yaml) and must stay in sync with
  `scripts/install.sh` and the self-updater.
- **Dry run locally**: `goreleaser release --snapshot --clean` builds
  everything without tagging or publishing (requires Go, node + pnpm).
- **Re-run**: dispatching it again releases whatever `main` points at; a
  commit that is already released is skipped.

## Topologies

The default **standalone** binary runs everything — HTTP API, embedded web UI,
agent, and the Docker Compose orchestrator — in one process over SQLite.

The same codebase also builds a horizontally scalable **distributed** topology
(`api` ⇄ Redis ⇄ `hub` ⇄ `agent` over mTLS gRPC) for managing many servers
from one control plane; see [CLAUDE.md](CLAUDE.md) for how the pieces fit.

A server **connected** to Winterflow cloud (or to your own control plane) runs
the same `winterflow` program and has its own web UI for when the cloud can't be
reached. It can leave the cloud again with `winterflow disconnect` and then is a
standalone with its apps and its history. See
[docs/local-control.md](docs/local-control.md).

## License

[The O'Saasy License](LICENSE.md) — free to use, modify, and self-host; you
may not offer it as a competing hosted service.
