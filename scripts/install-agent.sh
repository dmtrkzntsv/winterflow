#!/usr/bin/env bash
#
# Install WinterFlow on a server and connect it to a WinterFlow control plane.
#
# The control plane runs elsewhere (the hosted one at
# https://app.winterflow.dev, or your own). The server connects out to a hub
# over mTLS and deploys apps with 'docker compose'. It also serves a web UI of
# its own, for when the control plane can't be reached; it opens with a
# recovery key only. This script:
#   - downloads the latest prebuilt release for this machine (or builds from
#     source when run inside a repo checkout with Go installed),
#   - offers to install Docker and the compose plugin when they are missing,
#   - installs the program to /usr/local/bin/winterflow,
#   - asks which unprivileged user the service should run as (a dedicated
#     system user by default),
#   - writes /etc/winterflow/winterflow.env and a hardened systemd unit (not
#     started yet),
#   - connects the server: prints a short code, you enter it in the web UI
#     (Servers -> Add server), and the signed certificate is stored in
#     /var/lib/winterflow/certs, readable only by the service user,
#   - enables + starts the service.
#
# Earlier releases installed the program winterflow-agent, with a service of
# that name and /etc/winterflow/agent.env. Running this script again moves such
# a server to the names above: its apps keep running, its data, certificate and
# settings stay, and winterflow-agent is removed only once winterflow is up. If
# winterflow doesn't come up, winterflow-agent is started again. See
# docs/upgrading-local-control.md.
#
# Logs go to a dedicated journald namespace ("winterflow") capped in size and
# age:
#   view:    journalctl --namespace winterflow -u winterflow -f
#   delete:  journalctl --namespace winterflow --vacuum-time=1s
#
# Usage:
#   # Piped: NON-INTERACTIVE with sane defaults (sudo cannot forward the
#   # keyboard to a piped script). The enrollment code is still printed and
#   # polled for without a terminal. Pass options to customize:
#   curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install-agent.sh | sudo bash
#   curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install-agent.sh | sudo bash -s -- --url https://api.example.com
#
#   # Interactive (asks the API URL + service user): download first, then run.
#   curl -fsSLO https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install-agent.sh
#   sudo bash install-agent.sh
#
# Rerunning refreshes the program and the unit and restarts the service; an
# already connected machine keeps its certificate and is not enrolled again
# unless --reenroll is given (after the server was removed in Winterflow):
#   curl -fsSL https://get.winterflow.dev/agent | sudo bash -s -- --url <url> --reenroll
#
# On a server that was disconnected from Winterflow cloud a run only replaces
# the program and restarts the service: its settings stay, and it can't be
# connected again yet.
#
# Options:
#   --url URL        Control plane API to enroll with (default:
#                    https://api.winterflow.dev). Asked interactively with the
#                    default pre-filled; piped runs use it silently.
#   --port PORT      Port of the server's own web UI (default: 7443). 0 turns
#                    that UI off and opens no port. Only for a settings file
#                    without WEB_PORT: later, change it there.
#   --listen ADDR    IP address the server's own web UI listens on (default:
#                    every address). 127.0.0.1 keeps it to this machine. Only
#                    for a settings file without WEB_LISTEN_ADDR.
#   --binary PATH    Prebuilt program to install. Default: build
#                    ./cmd/standalone when run from a repo checkout, otherwise
#                    download the latest GitHub release for this OS/arch.
#   --version TAG    Release to download instead of the latest, e.g. v0.1.0
#                    (a bare 260823.1 works too). Ignored with --binary or a
#                    repo build. A release from before the server's own web UI
#                    is installed as winterflow-agent, as it was then.
#   --user NAME      Run the service as NAME instead of asking. Created as a
#                    system user if it does not exist. Must not be root. A
#                    rerun keeps the user the service has.
#   --cpu-quota PCT  CPU cap for the service in percent of one core (default:
#                    (cores-1)*100, min 100). App containers are not affected.
#   --memory-max SZ  Hard memory cap for the service (default: half of RAM,
#                    clamped to 512M..2G).
#   --yes            Non-interactive: assume "yes" to all prompts (including
#                    installing Docker if missing) and keep the default service
#                    user (winterflow) and URL unless --user/--url say otherwise.
#   --reenroll       Connect an already connected machine again, after the
#                    server was removed in Winterflow: stops the service,
#                    deletes its recovery keys, and with them every sign-in to
#                    its own web UI, even when no code is entered afterwards,
#                    and enrolls again with the same key, so the secrets stored
#                    on this machine still open. Its history stays. The old
#                    server is never reactivated. Its Cloudflare Tunnel
#                    connector container and token are removed.
#   --new-owner      With --reenroll, for a machine that somebody else takes
#                    over: once the code is entered, also delete the server's
#                    history: its database with every copy, and the output of
#                    the commands run in its apps. The apps, their files and
#                    their secrets stay.
#   --new-key        With --reenroll: make a new key. The secrets stored on
#                    this machine can't be read any more and have to be
#                    entered again. The old key is kept as
#                    agent.key.old-<timestamp>. Asks unless --yes.
#   --dry-run        Print the unit/config and the plan that would be used and
#                    exit without changing anything. Does not require root,
#                    but on an installed server run it as root: the settings
#                    file can't be read otherwise.
#   --uninstall      Stop and remove the service, program, and unit file, and
#                    the Cloudflare Tunnel connector container, if Winterflow
#                    made one. Config, certificate and data are kept. Remove
#                    the server in the web UI first, so the tunnel and DNS
#                    records at Cloudflare are removed too.
#   --purge          Like --uninstall, but also delete the config,
#                    certificate, data, and the service user (unless it is a
#                    real login account, which is kept). Irreversible; asks
#                    unless --yes. The server must be removed in the web UI.
#                    Refused when another service uses the same folders or user.
#   -h, --help       Show this help.

set -euo pipefail

# WF_INSTALL_ROOT prefixes every path below, so tests can run the installer
# against a scratch directory (with stubbed systemctl/runuser). Unset in real
# use.
INSTALL_ROOT="${WF_INSTALL_ROOT:-}"

CONFIG_DIR="${INSTALL_ROOT}/etc/winterflow"
# Root writes it, so not in a folder of the service user: see note_unclaimed_key.
UNCLAIMED_KEY="${CONFIG_DIR}/agent.key.unclaimed"
# The unit's working directory. The server's data and certificate are in
# AGENT_DIR and CERT_DIR, which an existing settings file may have elsewhere.
DATA_DIR="${INSTALL_ROOT}/var/lib/winterflow"
# 1: the settings are lost, and the folders are those found_folders found.
FOUND=0
AGENT_DIR="$DATA_DIR"
CERT_DIR="${DATA_DIR}/certs"
SYSTEMD_DIR="${INSTALL_ROOT}/etc/systemd/system"
JOURNAL_NAMESPACE="winterflow"
JOURNAL_CONF="${INSTALL_ROOT}/etc/systemd/journald@${JOURNAL_NAMESPACE}.conf"
DOCKER_INSTALL_URL="https://get.docker.com"
GITHUB_REPO="dmtrkzntsv/winterflow"
DEFAULT_API_URL="https://api.winterflow.dev"
DEFAULT_UI_PORT=7443
# Exit status of earlier releases when the hub keeps refusing the certificate;
# the unit must not restart those (RestartPreventExitStatus).
AGENT_DENIED_EXIT=78

# The program and its service are called winterflow (LAYOUT new). Releases
# from before the server's own web UI are winterflow-agent (LAYOUT old).
unit_of() { printf '%s' "${SYSTEMD_DIR}/$1.service"; }
program_of() { printf '%s' "${INSTALL_ROOT}/usr/local/bin/$1"; }
env_of() { if [ "$1" = winterflow ]; then printf '%s' "${CONFIG_DIR}/winterflow.env"; else printf '%s' "${CONFIG_DIR}/agent.env"; fi; }
use_layout() {
    # use_layout new|old: the names this run installs, and the other ones.
    LAYOUT="$1"
    if [ "$LAYOUT" = new ]; then
        SERVICE_NAME=winterflow; OTHER_NAME=winterflow-agent
    else
        SERVICE_NAME=winterflow-agent; OTHER_NAME=winterflow
    fi
    BINARY_DEST="$(program_of "$SERVICE_NAME")"
    ENV_FILE="$(env_of "$SERVICE_NAME")"
    UNIT_FILE="$(unit_of "$SERVICE_NAME")"
}
use_layout new

SERVICE_USER="winterflow"
SERVICE_GROUP="winterflow"
USER_EXPLICIT=0
API_URL="$DEFAULT_API_URL"
URL_EXPLICIT=0
WEB_PORT=""
WEB_LISTEN_ADDR=""
CPU_QUOTA=""
MEMORY_MAX=""
BINARY_SRC=""
RELEASE_VERSION=""
ASSUME_YES=0
DRY_RUN=0
UNINSTALL=0
PURGE=0
REENROLL=0
NEW_KEY=0
NEW_OWNER=0
# The database --new-owner has enroll delete; connect finds it by itself.
OWNER_DB=""

HAS_LOG_NAMESPACE=0
sysd_ver=""

# Temp dir for a downloaded release binary; cleaned up on exit.
WORK_DIR=""
# 1 once an old release enrolls where no key was: see note_unclaimed_key.
MAKES_KEY=0
# The name this run moves the server from, "" when it moves nothing.
FROM=""
# How far a move is, which says what on_exit has to put back: "", staged (new
# files are there) or stopped (the old service is, too).
MOVE=""
# Whether the old service was enabled or running before the move.
FROM_ON=0
ENV_BACKUP=""         # the settings file as it was before this run connected the server again
# 1 while a server is being connected, from before its service is stopped until
# it is started again: see end_connect.
CONNECTING=0
CONNECT_PID=""        # the running `winterflow connect`
CONNECT_STARTS=0      # 1 while it may run and CONNECT_PID not say so yet
CONNECT_BEFORE=""     # the process started in the background before it
HAD_CERT=0            # whether it had a certificate before, and which
CERT_BEFORE=""
HISTORY_BEFORE=""     # the file with the server's history before --new-owner
on_exit() {
    local status=$?
    # Nothing may cut this short: it may be what starts the old service again.
    trap '' INT TERM HUP PIPE
    set +e
    note_unclaimed_key
    end_connect
    undo_move
    drop_halves
    [ -z "$WORK_DIR" ] || rm -rf "$WORK_DIR"
    exit "$status"
}
trap on_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
trap 'exit 141' PIPE

# --- shared: log ---
log()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[1;31merror:\033[0m %s\n' "$*" >&2; exit 1; }
# --- end shared ---

usage() {
    # Print the header comment block (everything up to the first non-comment
    # line). When piped there is no script file to read; point at the repo.
    if [ -f "$0" ]; then
        awk 'NR==1{next} !/^#/{exit} {sub(/^# ?/,""); print}' "$0"
    else
        echo "WinterFlow agent installer."
        echo "Options: https://github.com/${GITHUB_REPO}/blob/main/scripts/install-agent.sh"
    fi
}

# --- shared: prompts ---
prompt_read() {
    # prompt_read "prompt" -> sets REPLY. Only reads when stdin is a real
    # terminal. Piped runs (curl | sudo bash) get NO prompts: sudo's use_pty
    # (default on modern distros) relays the pipe, not the keyboard, so a
    # /dev/tty read would hang with no way to type OR Ctrl-C out. Callers
    # fall back to their defaults instead.
    REPLY=""
    if [ -t 0 ]; then
        read -r -p "$1" REPLY
    else
        return 1
    fi
}

confirm() {
    # confirm "question" -> 0 on yes. Yes on empty input, --yes, or when no
    # terminal is available to ask (non-interactive install).
    if [ "$ASSUME_YES" -eq 1 ]; then
        return 0
    fi
    local REPLY
    prompt_read "$1 [Y/n] " || REPLY=""
    case "$REPLY" in
        [nN]|[nN][oO]) return 1 ;;
        *) return 0 ;;
    esac
}

ask() {
    # ask "question" "default" -> echo the answer. The default on empty input,
    # --yes, or no terminal. The prompt goes to the terminal, not stdout, so
    # this is safe inside $(...).
    local prompt="$1" default="$2" REPLY
    if [ "$ASSUME_YES" -eq 1 ]; then
        printf '%s' "$default"
        return 0
    fi
    prompt_read "${prompt} [${default}] " || REPLY=""
    printf '%s' "${REPLY:-$default}"
}
# --- end shared ---

# --- shared: users ---
is_valid_user_name() {
    # useradd's portable name rule, minus root: a typo (or a uid-0 account)
    # must never land as "User=" in the unit.
    [ "$1" != root ] || return 1
    printf '%s' "$1" | grep -qE '^[a-z_][a-z0-9_-]*$' || return 1
    ! id -u "$1" >/dev/null 2>&1 || [ "$(id -u "$1")" -ne 0 ]
}

validate_user_name() {
    is_valid_user_name "$1" || die "invalid service user '$1': use lowercase\
 letters, digits, '_' and '-', and not root (uid 0)"
}

# The primary group of an existing account is not always <name> (user-private
# groups are a convention, not a rule), so resolve it instead of assuming.
resolve_group() {
    if id "$SERVICE_USER" >/dev/null 2>&1; then
        SERVICE_GROUP="$(id -gn "$SERVICE_USER")"
    else
        SERVICE_GROUP="$SERVICE_USER"
    fi
}

ensure_service_user() {
    # Create the service user when missing (behind a confirm) and offer the
    # docker group: the service drives docker compose through the socket.
    if id "$SERVICE_USER" >/dev/null 2>&1; then
        log "User '${SERVICE_USER}' already exists, running the service as it"
    else
        echo
        echo "'${SERVICE_USER}' does not exist yet. It will be created as an"
        echo "unprivileged system user (no login shell, home ${DATA_DIR})."
        if confirm "Create system user '${SERVICE_USER}'?"; then
            useradd --system --user-group \
                --home-dir "$DATA_DIR" --no-create-home \
                --shell /usr/sbin/nologin "$SERVICE_USER"
            log "Created system user '${SERVICE_USER}'"
        else
            die "refusing to install without a service user; rerun with --user NAME to use an existing account"
        fi
    fi
    resolve_group

    # The agent drives docker compose, which needs access to the Docker socket.
    if getent group docker >/dev/null 2>&1 && ! id -nG "$SERVICE_USER" | tr ' ' '\n' | grep -qx docker; then
        echo
        echo "The service deploys apps via 'docker compose', which requires access"
        echo "to the Docker socket. Note: docker group membership is effectively"
        echo "root-equivalent on the host — this is inherent to driving Docker."
        if confirm "Add '${SERVICE_USER}' to the 'docker' group?"; then
            usermod -aG docker "$SERVICE_USER"
            log "Added '${SERVICE_USER}' to the docker group"
        else
            warn "skipping docker group; app deployments will fail until '${SERVICE_USER}' can reach the Docker socket"
        fi
    fi
}
# --- end shared ---

# --- shared: download ---
fetch_url() {
    # fetch_url URL DEST — HTTPS only; curl or wget, whichever is present.
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1"
    elif command -v wget >/dev/null 2>&1; then
        wget -q --https-only -O "$2" "$1"
    else
        return 1
    fi
}

detect_platform() {
    # Sets RELEASE_OS and RELEASE_ARCH (arch as Go spells it). The release
    # asset naming built from them is a contract with .goreleaser.yaml and the
    # agent self-updater.
    RELEASE_OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
    [ "$RELEASE_OS" = "linux" ] || die "prebuilt binaries are linux-only (this is ${RELEASE_OS}); build from source (see --help)"
    case "$(uname -m)" in
        x86_64|amd64)  RELEASE_ARCH=amd64 ;;
        aarch64|arm64) RELEASE_ARCH=arm64 ;;
        armv6l|armv7l) RELEASE_ARCH=arm ;;
        *) die "no prebuilt binary for $(uname -m); build from source (see --help)" ;;
    esac
}

download_release() {
    # Fetch this script's binary (release_asset_name) and its checksum from
    # GitHub releases into WORK_DIR and point BINARY_SRC at it.
    local asset base
    asset="$(release_asset_name)"
    if [ -n "$RELEASE_VERSION" ]; then
        case "$RELEASE_VERSION" in v*) ;; *) RELEASE_VERSION="v${RELEASE_VERSION}" ;; esac
        base="https://github.com/${GITHUB_REPO}/releases/download/${RELEASE_VERSION}"
    else
        base="https://github.com/${GITHUB_REPO}/releases/latest/download"
    fi
    WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/winterflow-install.XXXXXX")"
    log "Downloading ${base}/${asset}"
    fetch_url "${base}/${asset}" "${WORK_DIR}/${asset}" \
        || die "download failed: ${base}/${asset} (no such release, or no network?)"
    fetch_url "${base}/checksums.txt" "${WORK_DIR}/checksums.txt" \
        || die "download failed: ${base}/checksums.txt"
    if command -v sha256sum >/dev/null 2>&1; then
        (cd "$WORK_DIR" && grep "[[:space:]]${asset}\$" checksums.txt | sha256sum -c --quiet -) \
            || die "checksum mismatch for ${asset}: corrupted or tampered download"
        log "Checksum verified"
    else
        warn "sha256sum not found; skipping checksum verification"
    fi
    chmod 755 "${WORK_DIR}/${asset}"
    BINARY_SRC="${WORK_DIR}/${asset}"
}
# --- end shared ---

# --- shared: docker ---
install_docker() {
    # Docker's official convenience script. It knows every distro layout we
    # care about (Debian/Ubuntu/Raspberry Pi OS, Fedora, CentOS, openSUSE),
    # wires up the package repo, and installs the compose plugin with it.
    local script status
    script="$(mktemp "${TMPDIR:-/tmp}/get-docker.XXXXXX")"
    log "Downloading ${DOCKER_INSTALL_URL}"
    if ! fetch_url "$DOCKER_INSTALL_URL" "$script"; then
        rm -f "$script"
        die "could not download ${DOCKER_INSTALL_URL} (curl or wget required)"
    fi
    log "Running Docker's installer (this can take a few minutes)"
    status=0
    sh "$script" || status=$?
    rm -f "$script"
    [ "$status" -eq 0 ] || die "Docker installation failed (exit ${status}); install it manually and rerun"
}

install_compose_plugin() {
    # Only reachable when Docker itself is already installed, so its package
    # repo is configured and the plugin is one package away.
    if command -v apt-get >/dev/null 2>&1; then
        apt-get update -qq && apt-get install -y docker-compose-plugin
    elif command -v dnf >/dev/null 2>&1; then
        dnf install -y docker-compose-plugin
    elif command -v yum >/dev/null 2>&1; then
        yum install -y docker-compose-plugin
    elif command -v zypper >/dev/null 2>&1; then
        zypper --non-interactive install docker-compose-plugin
    else
        return 1
    fi
}

ensure_docker() {
    # Docker is the runtime for every deployed app; offer to install it rather
    # than sending the user away mid-install.
    if ! command -v docker >/dev/null 2>&1; then
        echo
        echo "Docker is required: the agent deploys apps by shelling out to"
        echo "'docker compose', and it is not installed on this machine."
        echo "Docker's official install script (${DOCKER_INSTALL_URL}) sets up the"
        echo "package repo for this distro and installs the engine, containerd and"
        echo "the compose plugin. Review it first if you prefer:"
        echo "  curl -fsSL ${DOCKER_INSTALL_URL} | less"
        if confirm "Download and run Docker's official install script?"; then
            install_docker
        else
            die "docker is required (the agent deploys apps via the docker compose CLI)"
        fi
        command -v docker >/dev/null 2>&1 \
            || die "docker is still not on PATH after installation; install it manually and rerun"
        log "Docker installed"
    fi

    # A fresh install (or a stopped unit) leaves the daemon down; compose needs it.
    if ! docker info >/dev/null 2>&1; then
        log "Starting the docker service"
        systemctl enable --now docker >/dev/null 2>&1 || true
        docker info >/dev/null 2>&1 \
            || warn "the docker daemon is not responding; app deployments will fail until it is up"
    fi

    if ! docker compose version >/dev/null 2>&1; then
        echo
        echo "Docker is installed but the compose v2 plugin ('docker compose') is"
        echo "not, and every app is deployed with it."
        if confirm "Install the docker-compose-plugin package?"; then
            install_compose_plugin \
                || die "could not install the compose plugin automatically; install docker-compose-plugin and rerun"
            docker compose version >/dev/null 2>&1 \
                || die "the compose plugin is still missing after installation; install it manually and rerun"
            log "Docker compose plugin installed"
        else
            die "the 'docker compose' plugin is required (docker compose version failed)"
        fi
    fi

    # Containers log via the json-file driver, which does NOT rotate by default:
    # one chatty app can fill the SSD. Offer daemon-wide rotation if unset.
    DOCKER_DAEMON_JSON="${DOCKER_DAEMON_JSON:-/etc/docker/daemon.json}"
    if [ ! -f "$DOCKER_DAEMON_JSON" ]; then
        echo
        echo "Docker's default json-file log driver never rotates container logs."
        echo "Recommended: cap them at 10MB x 3 files per container via"
        echo "${DOCKER_DAEMON_JSON} (applies to containers created afterwards)."
        if confirm "Write ${DOCKER_DAEMON_JSON} with log rotation and restart docker?"; then
            install -d -m 755 /etc/docker
            cat > "$DOCKER_DAEMON_JSON" <<'JSON'
{
  "log-driver": "json-file",
  "log-opts": { "max-size": "10m", "max-file": "3" }
}
JSON
            systemctl restart docker || warn "docker restart failed; restart it manually to apply log rotation"
            log "Docker container log rotation configured"
        else
            warn "skipping: container logs will grow unbounded until you configure log-opts"
        fi
    elif ! grep -q 'log-opts' "$DOCKER_DAEMON_JSON"; then
        warn "${DOCKER_DAEMON_JSON} has no log-opts: container logs grow unbounded."
        warn "add: \"log-driver\": \"json-file\", \"log-opts\": {\"max-size\": \"10m\", \"max-file\": \"3\"}"
    fi
}
# --- end shared ---

# --- shared: connector ---
remove_connector() {
    # The agent's Cloudflare tunnel connector is a container of its own, so it
    # outlives the service: remove it, when its label says Winterflow made it.
    # Call it once the service stopped, which would make it again. Never hangs.
    # Returns 0 when no connector of ours is left, 1 when one may be: Docker
    # did not answer or could not remove it (which it says).
    local name="winterflow-cloudflared" label="dev.winterflow.tunnel" out line id
    local unsure="could not ask Docker about the container winterflow-cloudflared (the Cloudflare Tunnel connector); if it is there with the label dev.winterflow.tunnel, remove it with: docker rm -f winterflow-cloudflared"
    command -v docker >/dev/null 2>&1 || return 0
    if ! out="$(timeout -k 5 20 docker container inspect --format '{{.Id}} {{json .Config.Labels}}' "$name" 2>&1)"; then
        case "$out" in
            *[Nn]"o such container"*) ;;
            *) warn "$unsure"; return 1 ;;
        esac
        return 0
    fi
    # Docker may print warnings around the answer: take the line with the id.
    if ! line="$(grep -m 1 -E '^[0-9a-f]+ (\{|null)' <<<"$out")"; then
        warn "$unsure"
        return 1
    fi
    id="${line%% *}"
    case "$line" in
        *"\"${label}\":"*) ;;
        *) warn "keeping the container ${name}: it has no ${label} label, so Winterflow did not create it."
           return 0 ;;
    esac
    if [ "$DRY_RUN" -eq 1 ]; then
        log "Would remove the Cloudflare Tunnel connector (container ${name})."
    elif timeout -k 5 60 docker rm -f "$id" >/dev/null 2>&1; then
        log "Removed the Cloudflare Tunnel connector (container ${name})."
    else
        warn "could not remove the container ${name}; remove it with: docker rm -f ${name}"
        return 1
    fi
}
# --- end shared ---

# --- shared: limits ---
default_cpu_quota() {
    # Leave one core of headroom so orchestration bursts (docker compose,
    # git) cannot pin every core and spike temperatures.
    local cores quota
    cores="$(nproc 2>/dev/null || echo 2)"
    quota=$(( (cores - 1) * 100 ))
    [ "$quota" -ge 100 ] || quota=100
    printf '%s' "$quota"
}

default_memory_max() {
    # Half of RAM, clamped to 512M..2G — sized to the actual box, from
    # Raspberry Pi-class boards up, instead of assuming a roomy host.
    local mem_kb half_mb
    mem_kb="$(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null || echo 0)"
    if [ "${mem_kb:-0}" -gt 0 ] 2>/dev/null; then
        half_mb=$(( mem_kb / 2048 ))
        [ "$half_mb" -ge 512 ]  || half_mb=512
        [ "$half_mb" -le 2048 ] || half_mb=2048
        printf '%sM' "$half_mb"
    else
        printf '1G'
    fi
}
# --- end shared ---

# --- shared: ip ---
is_ipv4() {
    # Four decimal octets, without leading zeros (Go refuses those).
    local octet='(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])'
    [[ "$1" =~ ^${octet}(\.${octet}){3}$ ]]
}

is_ip() {
    # An IPv4 or IPv6 address and nothing else: no brackets, port, zone or
    # name. It goes into an env file, so the whole string is matched (grep
    # would accept a good line beside an injected one).
    local LC_ALL=C a="$1" part n=0 parts
    ! is_ipv4 "$a" || return 0
    [[ "$a" == *:* && "$a" =~ ^[0-9A-Fa-f:.]+$ ]] || return 1
    if [[ "$a" == *.* ]]; then
        # An IPv4 tail stands for the last two groups.
        is_ipv4 "${a##*:}" || return 1
        a="${a%:*}:0:0"
    fi
    # At most one "::", and no single ":" at either end.
    case "$a" in *:::*|*::*::*) return 1 ;; esac
    [[ "$a" != :* || "$a" == ::* ]] && [[ "$a" != *: || "$a" == *:: ]] || return 1
    IFS=: read -ra parts <<<"$a"
    for part in "${parts[@]}"; do
        [ -n "$part" ] || continue
        [[ "$part" =~ ^[0-9A-Fa-f]{1,4}$ ]] || return 1
        n=$((n + 1))
    done
    if [[ "$a" == *::* ]]; then [ "$n" -le 7 ]; else [ "$n" -eq 8 ]; fi
}
# --- end shared ---

# --- shared: env-file ---
env_file_value() {
    # env_file_value FILE KEY -> KEY's value in FILE (last one wins), empty
    # when absent. Parsed, never sourced. As systemd reads an EnvironmentFile:
    # blanks around the name and the value are dropped.
    [ -f "$1" ] || return 0
    sed -n "/^[[:space:]]*$2[[:space:]]*=/{s/^[^=]*=[[:space:]]*//;s/[[:space:]]*\$//;p;}" "$1" | tail -n 1
}
# --- end shared ---

# --- shared: web-port-names ---
# WEB_PORT and WEB_LISTEN_ADDR were called API_PORT and API_LISTEN_ADDR.
# Newer programs read both, the new name first; older ones know only the old,
# and without it they would listen on a random port on every interface. So
# the program about to be installed decides, pinned or not: one that does not
# contain the new name gets the old line too, with the same value.
WEB_OLD_NAMES=0
WEB_NO_LISTEN=0
check_web_names() {
    # check_web_names PROGRAM: sets WEB_OLD_NAMES. Both programs read both
    # variables, so one name stands for the two. Also sets WEB_NO_LISTEN: a
    # program with neither address name listens on every address.
    if LC_ALL=C grep -aqF WEB_PORT "$1"; then WEB_OLD_NAMES=0; else WEB_OLD_NAMES=1; fi
    if LC_ALL=C grep -aqF -e WEB_LISTEN_ADDR -e API_LISTEN_ADDR "$1"; then WEB_NO_LISTEN=0; else WEB_NO_LISTEN=1; fi
}
web_env_value() {
    # web_env_value FILE NEW OLD -> NEW's value in FILE, else OLD's. The last
    # line wins; an empty value, quoted or not, counts as unset, as in the API.
    local v
    v="$(env_file_value "$1" "$2")"
    case "${v//[[:space:]]/}" in
        ''|'""'|"''") v="$(env_file_value "$1" "$3")" ;;
    esac
    printf '%s' "$v"
}
plain_number() {
    # plain_number VALUE -> a number without a + and leading zeros, as the
    # service reads it; anything else unchanged.
    if [[ "$1" =~ ^\+?0*([0-9]+)$ ]]; then printf '%s' "${BASH_REMATCH[1]}"; else printf '%s' "$1"; fi
}
web_env_bare() {
    # web_env_bare VALUE -> without quotes and blanks, as the service reads it.
    printf '%s' "$1" | tr -d "\"'[:space:]"
}
web_env_port() {
    # web_env_port FILE -> the port the service uses, 0 for none. An absent
    # or unusable one is 8080 for the service too.
    local port
    port="$(web_env_bare "$(web_env_value "$1" WEB_PORT API_PORT)")"
    # However 0 is spelled, the service reads it as 0.
    ! [[ "$port" =~ ^[+-]?0+$ ]] || port=0
    port="$(plain_number "$port")"
    if ! [[ "$port" =~ ^[0-9]{1,5}$ ]] || [ "$port" -gt 65535 ]; then port=8080; fi
    printf '%s' "$port"
}
web_compat_comment() {
    printf '# read only by releases before the %s rename; safe to remove after upgrading' "$1"
}
render_web_env() {
    # render_web_env NEW OLD VALUE -> NEW=VALUE, and OLD=VALUE for an older
    # program.
    printf '%s=%s\n' "$1" "$3"
    [ "$WEB_OLD_NAMES" -eq 0 ] || printf '%s\n%s=%s\n' "$(web_compat_comment "$1")" "$2" "$3"
}
# --- end shared ---

# --- shared: drop-ins ---
# Operators keep their own settings in drop-ins of the unit. Which of them
# wins over the installer's env file is not worked out (systemd ranks them by
# directive, order and resets): where one could be read differently, the run
# stops.
web_dropin_entries() {
    # web_dropin_entries UNIT ENV_FILE: every place the unit's drop-ins set the
    # web port or address, as "kind, name, line, file" separated by \037. kind
    # is env for an Environment= line, file for a file an EnvironmentFile=
    # names (blank when it sets nothing), unread for what cannot be read (said
    # here). The folders are all systemd takes a unit's drop-ins from.
    local unit="${1##*/}" main="$2" conf path f n text word kind found s=$'\037'
    local names='(WEB_PORT|API_PORT|WEB_LISTEN_ADDR|API_LISTEN_ADDR)'
    for conf in "${INSTALL_ROOT}"{/etc,/run,/usr/local/lib,/usr/lib}/systemd/system/{"$unit",service}.d/*.conf; do
        [ -e "$conf" ] || continue
        if [ ! -r "$conf" ]; then
            warn "cannot read ${conf}: check it and the files it names for the web port and address"
            printf 'unread%s%s%s\n' "$s" "$s$s" "$conf"
            continue
        fi
        while IFS=: read -r n text; do
            while IFS= read -r word; do
                word="${word//[\"\']/}"
                [[ "$word" =~ ^${names}= ]] || continue
                printf 'env%s%s%s%s%s%s\n' "$s" "${BASH_REMATCH[1]}" "$s" "$n" "$s" "$conf"
            done < <(grep -oE "([^[:space:]\"']|\"[^\"]*\"|'[^']*')+" <<<"${text#*=}" || true)
        done < <(grep -nE '^[[:space:]]*Environment[[:space:]]*=' "$conf" || true)
        while IFS= read -r path; do
            # A leading - makes the file optional.
            found=0
            [ "${path#-}" = "$path" ] || found=1
            path="${path#-}"
            [ -n "$path" ] || continue
            case "$path" in
                *%*) warn "cannot follow ${path} in ${conf}: check it for the web port and address"
                     printf 'unread%s%s%s\n' "$s" "$s$s" "$path"
                     continue ;;
            esac
            [ "${INSTALL_ROOT}${path}" != "$main" ] || continue
            while IFS= read -r f; do
                found=1
                if [ "$f" = "$main" ] || [ ! -f "$f" ]; then continue; fi
                if [ ! -r "$f" ]; then
                    warn "cannot read ${f}: check it for the web port and address"
                    printf 'unread%s%s%s\n' "$s" "$s$s" "$f"
                    continue
                fi
                while IFS=: read -r n text; do
                    [[ "$text" =~ ^[[:space:]]*${names} ]] || continue
                    word="${BASH_REMATCH[1]}"
                    kind=file
                    [[ ! "$text" =~ =[[:space:]]*(\"\"|\'\')?[[:space:]]*$ ]] || kind=blank
                    printf '%s%s%s%s%s%s%s\n' "$kind" "$s" "$word" "$s" "$n" "$s" "$f"
                done < <(grep -nE "^[[:space:]]*${names}[[:space:]]*=" "$f" || true)
            done < <(compgen -G "${INSTALL_ROOT}${path}" || true)
            if [ "$found" -eq 0 ]; then
                warn "cannot read ${path}, named in ${conf}: check it for the web port and address"
                printf 'unread%s%s%s\n' "$s" "$s$s" "$path"
            fi
        done < <(sed -n '/^[[:space:]]*EnvironmentFile[[:space:]]*=/{s/^[^=]*=[[:space:]]*//;s/[[:space:]]*$//;p;}' "$conf")
    done
}

web_deciding_files() {
    # web_deciding_files UNIT ENV_FILE -> the drop-ins' files that set the web
    # port or address, or could not be read: while there is one, ENV_FILE's
    # values may not be the ones in use.
    web_dropin_entries "$1" "$2" 2>/dev/null \
        | awk -F '\037' '!seen[$4]++ { printf "%s%s", sep, $4; sep = " and " }'
}

check_web_dropins() {
    # check_web_dropins UNIT ENV_FILE [ALSO]: stops, before any change, where a
    # drop-in's web port or address could be read differently after the run.
    # ALSO is another place such a setting may move to.
    local kind name line file new older=0
    if [ "$WEB_OLD_NAMES" -eq 1 ] || [ "$WEB_NO_LISTEN" -eq 1 ]; then older=1; fi
    while IFS=$'\037' read -r kind name line file; do
        case "$kind" in
            env|file|blank) ;;
            unread)
                [ "$older" -eq 0 ] \
                    || die "${file} cannot be checked, and it may set the web port or address, which this older release reads differently. Winterflow was not changed."
                continue ;;
            *) continue ;;
        esac
        new="WEB_${name#*_}"
        if [ "$older" -eq 1 ]; then
            die "${file} line ${line} sets ${name}, and this older release reads such a setting differently. Winterflow was not changed. Comment the line out for the install, and afterwards put it back under a name this release reads."
        fi
        [ "$kind" != blank ] \
            || die "${file} line ${line} sets ${name} to nothing, which would clear what ${2} keeps. Winterflow was not changed. Remove that line and rerun."
        [ "$kind" != env ] \
            || die "${file} line ${line} sets ${name} in Environment=, which systemd ranks below ${2}. Winterflow was not changed. Move it as ${new} to a file loaded by EnvironmentFile=${3:-} and rerun."
        [ "$name" = "$new" ] \
            || die "${file} line ${line} sets ${name}, which ${2} would now override. Winterflow was not changed. Rename it to ${new} there and rerun."
    done <<<"$(web_dropin_entries "$1" "$2")"
}
# --- end shared ---

# --- shared: connected ---
env_path() {
    # env_path FILE KEY DEFAULT -> the folder KEY names in FILE, else DEFAULT,
    # as a full path: the server's unit runs in its data folder.
    local v
    v="$(env_file_value "$1" "$2")"
    v="${v#[\"\']}"; v="${v%[\"\']}"
    [ -n "$v" ] || v="$3"
    case "$v" in /*) ;; *) v="${INSTALL_ROOT}/var/lib/winterflow/${v}" ;; esac
    printf '%s' "$v"
}

env_connected() {
    # env_connected FILE: whether the server with that env file is connected to
    # Winterflow cloud, as the service decides it. The file's name doesn't say:
    # a standalone's and a connected server's are both winterflow.env.
    local v data
    [ -f "$1" ] || return 1
    v="$(env_file_value "$1" CLOUD_CONNECTED | tr -d "\"'[:space:]")"
    [ "$v" != 1 ] && [ "${v,,}" != true ] || return 0
    data="$(env_path "$1" AGENT_DATA_DIR data)"
    [ -e "${data}/hub.json" ] || [ -L "${data}/hub.json" ]
}
# --- end shared ---

# --- shared: others ---
units_using() {
    # units_using OURS THING... -> the services, but the ones in OURS, that
    # name a THING: a folder (or something in it), or a whole line of a unit
    # like User=NAME. Read are the unit, its drop-ins and the settings files it
    # loads. Whoever deletes a THING asks this first.
    local ours=" $1 " dir unit name text env thing seen=" "
    shift
    for dir in etc/systemd/system run/systemd/system usr/local/lib/systemd/system usr/lib/systemd/system lib/systemd/system; do
        for unit in "${INSTALL_ROOT}/${dir}"/*.service; do
            name="${unit##*/}"
            case "${ours}${seen}" in *" ${name%.service} "*|*" ${name} "*) continue ;; esac
            [ -f "$unit" ] || continue
            text="$(cat "$unit" "${unit}.d"/*.conf 2>/dev/null)" || true
            while IFS= read -r env; do
                env="${env#-}"
                [ ! -f "$env" ] || text="${text}"$'\n'"$(cat "$env" 2>/dev/null)" || true
            done <<<"$(sed -n 's/^[[:space:]]*EnvironmentFile[[:space:]]*=[[:space:]]*//p' <<<"$text")"
            text="$(sed -e '/^[[:space:]]*[#;]/d' -e 's/[[:space:]]*=[[:space:]]*/=/' -e 's/^[[:space:]]*//;s/[[:space:]]*$//' <<<"$text")"
            for thing in "$@"; do
                case "$thing" in
                    # /var/lib/winterflow-control is another folder.
                    /*) [[ "$text" =~ (^|[^A-Za-z0-9_.])"$thing"([^A-Za-z0-9_.-]|$) ]] || continue ;;
                    *) grep -qxF -- "$thing" <<<"$text" || continue ;;
                esac
                seen="${seen}${name} "
                printf '%s\n' "$name"
                break
            done
        done
    done
}

no_files() {
    # no_files FOLDER: whether there is no file in it, or no such folder. One
    # that can't be read through may have some.
    local f
    [ -d "$1" ] || return 0
    f="$(find "$1/" ! -type d -print -quit 2>/dev/null)" && [ -z "$f" ]
}

user_goes() {
    # user_goes USER: whether --purge deletes that user: only a service
    # account, never the login account of a person. Then others may not use it.
    local uid
    uid="$(id -u "$1" 2>/dev/null)" || return 1
    [ "$1" != "${SUDO_USER:-}" ] && [ "$uid" -lt 1000 ]
}
# --- end shared ---

# --- shared: server ---
pem_hex() {
    # pem_hex FILE -> the first PEM block in FILE, as hex digits.
    awk '/-----BEGIN /{on=1; next} /-----END /{exit} on' "$1" 2>/dev/null | base64 -d 2>/dev/null | od -An -v -tx1 | tr -d ' \n'
}

der_item() {
    # der_item HEX POS: where the content of the DER item at POS starts
    # (DER_BODY) and ends (DER_END). Fails when that is not in HEX.
    local len n
    [ "${#1}" -ge $(($2 + 4)) ] || return 1
    len=$((16#${1:$(($2 + 2)):2})); DER_BODY=$(($2 + 4))
    if [ "$len" -ge 128 ]; then
        n=$(((len - 128) * 2))
        [ "$n" -ge 2 ] && [ "$n" -le 8 ] && [ "${#1}" -ge $((DER_BODY + n)) ] || return 1
        len=$((16#${1:$DER_BODY:$n})); DER_BODY=$((DER_BODY + n))
    fi
    DER_END=$((DER_BODY + len * 2))
    [ "$DER_END" -le "${#1}" ]
}

self_made() {
    # self_made AGENT_CRT: whether a standalone made it, which signs its own.
    # The one of a connected server comes from a CA. The machine may have no
    # openssl, so this reads the issuer and the subject itself.
    local hex pos issuer
    hex="$(pem_hex "$1")" || return 1
    der_item "$hex" 0 && der_item "$hex" "$DER_BODY" || return 1
    pos="$DER_BODY"
    if [ "${hex:$pos:2}" = a0 ]; then der_item "$hex" "$pos" || return 1; pos="$DER_END"; fi
    der_item "$hex" "$pos" && der_item "$hex" "$DER_END" || return 1 # serial number, algorithm
    pos="$DER_END"; der_item "$hex" "$pos" || return 1
    issuer="${hex:$pos:$((DER_END - pos))}"
    der_item "$hex" "$DER_END" || return 1 # validity
    pos="$DER_END"; der_item "$hex" "$pos" || return 1
    [ "$issuer" = "${hex:$pos:$((DER_END - pos))}" ]
}

own_ca() {
    # own_ca FOLDER: whether its ca.crt is the one that ca.key beside it is
    # for. Standalones of the first releases had a CA of their own. Connecting
    # such a server puts another ca.crt there and leaves the key.
    local key
    [ -f "$1/ca.key" ] && [ -f "$1/ca.crt" ] || return 1
    key="$(pem_hex "$1/ca.key")" || return 1
    # The public key, 65 bytes that start with 04, ends the key file.
    [ "${#key}" -gt 130 ] || return 1
    key="${key: -130}"
    [ "${key:0:2}" = 04 ] && [[ "$(pem_hex "$1/ca.crt")" == *"$key"* ]]
}

connection_traces() {
    # connection_traces FILE -> every trace of a connection to Winterflow
    # cloud of the server with that env file, one on a line. All are looked at,
    # whatever the file says: any of them may be what is left. Those in the
    # folders of a winterflow-agent of an earlier release are that one's.
    local env="$1" data="${INSTALL_ROOT}/var/lib/winterflow" unit="${INSTALL_ROOT}/etc/systemd/system/winterflow.service"
    local agent_env="${1%/*}/agent.env" theirs=" " key v f dir name found
    for key in CLOUD_CONNECTED WINTERFLOW_API_URL AGENT_ID HUB_HOST; do
        [ -f "$env" ] || break
        v="$(env_file_value "$env" "$key" | tr -d "\"'[:space:]")"
        case "$key,${v,,}" in *,|CLOUD_CONNECTED,0|CLOUD_CONNECTED,f|CLOUD_CONNECTED,false|HUB_HOST,localhost) ;; *) echo "${env} (${key})" ;; esac
    done
    for f in "$unit" "${unit}.d"/*.conf; do
        ! grep -qiE '^[[:space:]]*Environment[[:space:]]*=.*CLOUD_CONNECTED=(1|t|true)([^a-z]|$)' "$f" 2>/dev/null || echo "$f"
    done
    for f in "$env".old-*; do [ ! -e "$f" ] || echo "$f"; done
    if [ -f "$agent_env" ]; then
        theirs=" $(env_path "$agent_env" AGENT_DATA_DIR data) $(env_path "$agent_env" HUB_CERT_DIR "${data}/certs") "
    fi
    {
        # Files of the apps can have any name.
        if [ -d "$data" ]; then
            find "${data}/" -maxdepth 4 \( -name apps-data -o -name apps \) -prune -o ! -type d -print 2>/dev/null || echo "${data} (can't be read)"
        fi
        for dir in "$(env_path "$env" AGENT_DATA_DIR data)" "$(env_path "$env" HUB_CERT_DIR data/hub-certs)"; do
            case "$dir/" in "${data}/"*) continue ;; esac
            [ ! -d "$dir" ] || find "${dir%/}/" -maxdepth 1 ! -type d -print 2>/dev/null || echo "${dir} (can't be read)"
        done
    } | while IFS= read -r f; do
        dir="${f%/*}"; name="${f##*/}"; found=0
        case "$name" in *"(can't be read)") echo "$f"; continue ;; esac
        case "$theirs" in *" ${dir} "*) continue ;; esac
        case "$name" in
            hub.json|hub.json.old-*|disconnected.json|recovery-keys.json|console.sqlite*|console.key|console.crt|enroll.env|agent.crt.old-*|agent.key.old-*|ca.crt.old-*) found=1 ;;
            agent.crt) self_made "$f" || own_ca "$dir" || found=1 ;;
            ca.crt) own_ca "$dir" || found=1 ;;
            agent.key) [ -e "${dir}/agent.crt" ] || found=1 ;;
        esac
        [ "$found" -eq 0 ] || printf '%s\n' "$f"
    done
}

some_of() {
    # some_of LINES -> the first three of them, in one line.
    awk 'NR <= 3 { printf "%s%s", (NR > 1 ? ", " : ""), $0 } END { if (NR > 3) printf " and %d more", NR - 3 }' <<<"$1"
}

unit_program() {
    # unit_program UNIT_FILE -> the program the unit starts.
    sed -n 's/^[[:space:]]*ExecStart[[:space:]]*=[[:space:]]*[-@:+!]*\([^[:space:]]*\).*/\1/p' "$1" 2>/dev/null | tail -n 1
}

installed_user() {
    # installed_user SERVICE UNIT_FILE -> the user an installed service runs
    # as, drop-ins included. Its files belong to that user.
    local u
    [ -f "$2" ] || return 0
    u="$(systemctl show -p User --value "$1" 2>/dev/null)" || u=""
    [ -n "$u" ] || u="$(sed -n 's/^[[:space:]]*User[[:space:]]*=[[:space:]]*//p' "$2" | tail -n 1)"
    printf '%s' "$u"
}

put_program() {
    # put_program SRC DEST: in one step, so a full disk or a cut leaves the
    # program that was there.
    local tmp
    tmp="$(mktemp "${2%/*}/.winterflow.$$.XXXXXX")" || return 1
    if install -m 755 -o root -g root "$1" "$tmp" && mv -fT "$tmp" "$2"; then return 0; fi
    rm -f "$tmp"
    return 1
}
# --- end shared ---

# --- shared: disconnected ---
# A server that was disconnected from Winterflow cloud is a standalone with an
# owner, whatever its settings say: they may still have CLOUD_CONNECTED, and its
# certificate is one it made itself. Installers only update its program.
env_disconnected() {
    # env_disconnected FILE: whether the server with that env file is one, as
    # the service decides it. Without the file: whether the data of one is in a
    # folder where an installer puts it.
    local f
    f="$(env_path "$1" AGENT_DATA_DIR data)/disconnected.json"
    if [ -e "$f" ] || [ -L "$f" ]; then return 0; fi
    [ ! -f "$1" ] || return 1
    f="${DATA_DIR}/disconnected.json"
    [ -e "$f" ] || [ -L "$f" ]
}

update_disconnected() {
    # update_disconnected GET_PROGRAM: replaces the program and restarts the
    # service. The settings, unit, certificate and key stay. GET_PROGRAM sets
    # BINARY_SRC. A unit is only written when --uninstall removed it.
    local data kept owner made=0 tmp
    data="$(env_path "$ENV_FILE" AGENT_DATA_DIR data)"
    log "This server was disconnected from Winterflow cloud: only its program is updated"
    [ -s "$ENV_FILE" ] || die "${ENV_FILE} is $([ -e "$ENV_FILE" ] && echo empty || echo missing), and the server in ${DATA_DIR} was disconnected from Winterflow cloud. Nothing was changed. Put its settings file back and rerun, or move ${DATA_DIR} away to install a new server."
    if [ -e "$UNIT_FILE" ] || [ -L "$UNIT_FILE" ]; then
        [ "$(unit_program "$UNIT_FILE")" = "$BINARY_DEST" ] \
            || die "the service ${SERVICE_NAME} (${UNIT_FILE}) was not written by this installer: it starts $(unit_program "$UNIT_FILE"). Nothing was changed. Update it with what installed it (ship, for one)."
        kept="$(installed_user "$SERVICE_NAME" "$UNIT_FILE")"
        if [ "$USER_EXPLICIT" -eq 1 ] && [ -n "$kept" ] && [ "$SERVICE_USER" != "$kept" ]; then
            warn "--user ${SERVICE_USER} is not applied: the service keeps its user ${kept}"
        fi
    else
        made=1
        # Its files are the earlier service's user's.
        owner="$(stat -Lc %U "$(env_path "$ENV_FILE" HUB_CERT_DIR "${DATA_DIR}/certs")/agent.key" 2>/dev/null)" || owner=""
        case "$owner" in ''|root|UNKNOWN) ;; *) SERVICE_USER="$owner" ;; esac
        validate_user_name "$SERVICE_USER"
        resolve_group
    fi
    if [ "$DRY_RUN" -eq 1 ]; then
        log "Dry run: would replace ${BINARY_DEST} and restart ${SERVICE_NAME}, changing nothing now."
        [ "$made" -eq 0 ] || echo "Would also write ${UNIT_FILE}, which is missing, and enable it."
        echo "Kept as they are: ${ENV_FILE}, and the certificate, key and data."
        return 0
    fi
    # A restore that is cut short leaves the app stopped.
    [ ! -e "${data}/backups/restoring.json" ] || ! systemctl is-active --quiet "$SERVICE_NAME" \
        || die "a backup of one of the apps is being restored, and restarting ${SERVICE_NAME} would stop it midway. Nothing was changed. Rerun when it has finished."
    "$1"
    [ -x "$BINARY_SRC" ] || die "binary is not executable: ${BINARY_SRC}"
    # An older one would take it for a connected server, or for a new one that
    # anybody can register on.
    LC_ALL=C grep -aqF disconnected.json "$BINARY_SRC" \
        || die "this release is older and doesn't know servers that were disconnected from Winterflow cloud. Nothing was changed. Install a newer release."
    log "Installing ${BINARY_DEST}"
    put_program "$BINARY_SRC" "$BINARY_DEST" || die "could not write ${BINARY_DEST}; the service still runs the program that was there"
    if [ "$made" -eq 1 ]; then
        log "Writing ${UNIT_FILE}"
        tmp="$(mktemp "${UNIT_FILE%/*}/.winterflow.XXXXXX")" || die "could not write ${UNIT_FILE}"
        if ! { render_unit > "$tmp" && chmod 644 "$tmp" && mv -fT "$tmp" "$UNIT_FILE"; }; then
            rm -f "$tmp"
            die "could not write ${UNIT_FILE}"
        fi
        systemctl daemon-reload
        systemctl enable "$SERVICE_NAME"
    fi
    log "Restarting ${SERVICE_NAME}.service"
    systemctl restart "$SERVICE_NAME" || true
    sleep 2
    systemctl is-active --quiet "$SERVICE_NAME" \
        || die "the service did not come up; see why with: systemctl status ${SERVICE_NAME}"
    log "Service is running."
    echo
    if [ "$(web_env_port "$ENV_FILE")" -eq 0 ]; then
        echo "The web UI is switched off (WEB_PORT=0 in ${ENV_FILE})."
    else
        echo "Open Winterflow at the same address as before and sign in with your email address and password."
    fi
}
# --- end shared ---

# --- shared: repo-program ---
repo_program() {
    # Run from a repo checkout: points BINARY_SRC at its bin/standalone, the
    # program winterflow, and builds it when it is not there.
    local repo_root
    [ -z "$BINARY_SRC" ] && [ -f "$0" ] || return 0
    repo_root="$(cd "$(dirname "$0")/.." && pwd)"
    if [ -x "${repo_root}/bin/standalone" ]; then
        BINARY_SRC="${repo_root}/bin/standalone"
        log "Using prebuilt binary ${BINARY_SRC}"
    elif [ -f "${repo_root}/go.mod" ] && command -v go >/dev/null 2>&1; then
        # Bundle the web UI first so go:embed ships it inside the binary.
        # Without a bundle the binary still works, but serves the API only.
        if command -v pnpm >/dev/null 2>&1; then
            log "Building web UI bundle (embedded into the binary)"
            (cd "$repo_root" && pnpm --dir web install --frozen-lockfile && pnpm --dir web run build)
        elif [ -f "${repo_root}/web/dist/index.html" ]; then
            log "pnpm not found; embedding the existing web/dist bundle"
        else
            warn "pnpm not found and web/dist has no build: the binary will serve the API only."
            warn "install node+pnpm and rerun, or copy a built web/dist here first"
        fi
        log "Building standalone binary from ${repo_root}"
        # CGO off: the backup helper runs this binary inside alpine (no glibc).
        (cd "$repo_root" && CGO_ENABLED=0 go build -o bin/standalone ./cmd/standalone)
        BINARY_SRC="${repo_root}/bin/standalone"
    fi
}
# --- end shared ---

# The asset to download: winterflow, or agent for a release from before the
# server's own web UI (installed as winterflow-agent).
ASSET=winterflow
release_asset_name() {
    detect_platform
    if [ "$ASSET" = agent ]; then
        printf 'agent-%s-%s' "$RELEASE_OS" "$RELEASE_ARCH"
    else
        printf 'winterflow-%s-%s' "$RELEASE_OS" "$RELEASE_ARCH"
    fi
}

program_layout() {
    # program_layout PROGRAM -> new for the program winterflow that runs a
    # connected server; old for a winterflow-agent, and for a winterflow from
    # before it could do that. Asked of the program, not of --version: the
    # release may be the latest one, or a build of your own.
    local help
    if ! LC_ALL=C grep -aqF CLOUD_CONNECTED "$1"; then echo old; return 0; fi
    help="$(timeout -k 5 20 "$1" help </dev/null 2>&1)" || true
    case "$help" in
        *"winterflow-agent <command>"*) echo old ;;
        *) echo new ;;
    esac
}

check_program() {
    # An agent installed from a standalone of before CLOUD_CONNECTED would not
    # run: that program knows no connection, and without a command it only
    # prints its usage. It is not run to find out.
    ! LC_ALL=C grep -aqF CLOUD_CONNECTED "$1" || return 0
    ! LC_ALL=C grep -aqF -e 'WinterFlow standalone' -e 'bootstrap.BootstrapStandalone' "$1" \
        || die "${1} is a standalone winterflow from an earlier release, which can't run a connected server. Nothing was changed. Build it again (make build), or name another program with --binary."
}

get_program() {
    # Sets BINARY_SRC and the layout: --binary PATH, a repo checkout around
    # this script, or (the curl | bash path) a release from GitHub.
    repo_program
    if [ -z "$BINARY_SRC" ]; then
        download_release
        if [ "$(program_layout "$BINARY_SRC")" = old ]; then
            log "This release has no web UI of the server's own: installing its winterflow-agent"
            rm -rf "$WORK_DIR"
            ASSET=agent
            download_release
        fi
    fi
    [ -x "$BINARY_SRC" ] || die "binary is not executable: ${BINARY_SRC}"
    check_program "$BINARY_SRC"
    use_layout "$(program_layout "$BINARY_SRC")"
}

is_valid_api_url() {
    # https, or http to this machine (a local control plane). Anything else
    # would send the enrollment over a link anyone on the path can read.
    case "$1" in
        https://?*) ;;
        http://localhost|http://localhost[:/]*|http://127.0.0.1|http://127.0.0.1[:/]*|http://\[::1\]|http://\[::1\][:/]*) ;;
        *) return 1 ;;
    esac
    ! printf '%s' "$1" | grep -q '[[:space:]]'
}

agent_enrolled() {
    [ -f "${CERT_DIR}/agent.crt" ]
}

knows_hub() {
    # knows_hub FILE: whether the server would find its hub.
    grep -qE '^[[:space:]]*HUB_HOST[[:space:]]*=' "$1" 2>/dev/null \
        || { [ "$LAYOUT" = new ] && [ -f "${AGENT_DIR}/hub.json" ]; }
}

has_key() {
    [ -e "${CERT_DIR}/agent.key" ] || [ -L "${CERT_DIR}/agent.key" ]
}

key_sum() {
    [ ! -L "${CERT_DIR}/agent.key" ] || return 1
    sha256sum 2>/dev/null < "${CERT_DIR}/agent.key"
}

note_unclaimed_key() {
    # Releases before --new-key leave the key they made when nobody enters the
    # code. Its checksum says later that it is that one, which opens nothing,
    # and not one that somebody put back from a backup.
    local sum
    if [ "$MAKES_KEY" -eq 0 ] || agent_enrolled || [ ! -f "${CERT_DIR}/agent.key" ]; then return 0; fi
    sum="$(key_sum)" || return 0
    printf '%s\n' "$sum" 2>/dev/null > "$UNCLAIMED_KEY" || true
}

unclaimed_key() {
    local sum
    if [ ! -f "$UNCLAIMED_KEY" ] || agent_enrolled; then return 1; fi
    sum="$(key_sum)" && [ "$sum" = "$(cat "$UNCLAIMED_KEY")" ]
}

needs_key() {
    # Whether this machine has an agent key, or data whose secrets only that
    # key opens (the agent's own check, which knows more, comes with enroll).
    local f
    if has_key && ! unclaimed_key; then return 0; fi
    for f in "${CERT_DIR}/apps-folder.mark" "${AGENT_DIR}/vars/snapshot.json"; do
        if [ -e "$f" ] || [ -L "$f" ]; then return 0; fi
    done
    for f in "${AGENT_DIR}/apps-data" "${AGENT_DIR}/storages"; do
        [ -z "$(ls -A "$f" 2>/dev/null)" ] || return 0
    done
    return 1
}

release_keeps_key() {
    # Releases before --new-key make a new key over the old one when they
    # enroll. The help, which goes to stderr, exits 1.
    local help
    help="$(timeout -k 5 20 "$BINARY_SRC" enroll --help </dev/null 2>&1)" || true
    case "$help" in *-new-key*) ;; *) return 1 ;; esac
}

release_forgets_owner() {
    # Whether the program to install has --new-owner.
    local help cmd=connect
    [ "$LAYOUT" = new ] || cmd=enroll
    help="$(timeout -k 5 20 "$BINARY_SRC" "$cmd" --help </dev/null 2>&1)" || true
    case "$help" in *-new-owner*) ;; *) return 1 ;; esac
}

agent_database() {
    # agent_database ENV_FILE -> the full path of a connected server's database,
    # as the service finds it. Fails where that can't be told, and for a link to
    # a folder, but with "link" after the file.
    local v
    v="$(env_file_value "$1" DATABASE_URL)"
    v="${v#[\"\']}"; v="${v%[\"\']}"
    case "$v" in
        sqlite://?*) v="${v#sqlite://}"; case "$v" in /*) ;; *) v="${DATA_DIR}/${v}" ;; esac ;;
        *) v="${AGENT_DIR}/winterflow.sqlite" ;;
    esac
    case "$v" in *[\"\'\\\$\#]*) return 1 ;; esac
    [ ! -d "$v" ] || { [ "${2:-}" = link ] && [ -L "$v" ]; } || return 1
    printf '%s' "$v"
}

named_database() {
    # named_database ENV_FILE -> that path, only when the settings name the file.
    # The default one may be a standalone's that was here before.
    case "$(env_file_value "$1" DATABASE_URL)" in sqlite://?*|[\"\']sqlite://?*) agent_database "$@" ;; *) return 1 ;; esac
}

standalone_database() {
    # standalone_database ENV_FILE -> the full path of a standalone's database,
    # nothing for one on Postgres. Fails where that can't be told.
    local v
    v="$(env_file_value "$1" DATABASE_URL)"
    v="${v#[\"\']}"; v="${v%[\"\']}"
    case "$v" in
        '') printf '%s/winterflow.sqlite' "$DATA_DIR" ;;
        postgres://?*|postgresql://?*) ;;
        sqlite://?*) agent_database "$1" ;;
        *) return 1 ;;
    esac
}

# What a database's files have after its name. The same list, in the same order,
# as besideKinds in internal/infra/db/localdb/files.go: change both.
DB_BESIDE='\.restore(-by-hand)?|\.replaced-[0-9]+|\.copy-[0-9]+|\.before-connect(-[0-9]+)?|\.broken(-[0-9]+)?|\.adopted(-[0-9]+)?|\.setting-aside|\.rehearsal|\.copied'

database_names() {
    # database_names NAME -> the files in the current folder of the database
    # NAME that are there, each ended by a NUL, and no other's whose name goes on
    # from its name; what localdb.Remove removes, in its order: the database
    # last, so that no copy can take its place.
    local f
    for f in ".$1"*; do
        [[ ! "${f#".$1"}" =~ ^($DB_BESIDE)?-[0-9]+\.tmp(-wal|-shm|-journal)?$ ]] || ! there "./$f" || printf '%s\0' "$f"
    done
    for f in "$1"*; do
        [[ ! "${f#"$1"}" =~ ^($DB_BESIDE)(-wal|-shm|-journal)?$ ]] || ! there "./$f" || printf '%s\0' "$f"
    done
    for f in "$1-wal" "$1-shm" "$1-journal" "$1"; do ! there "./$f" || printf '%s\0' "$f"; done
}

there() { [ -e "$1" ] || [ -L "$1" ]; }

enter_folder() {
    # enter_folder FOLDER, in a subshell: goes there, and fails when a folder on
    # the way, from the data folder on, is a link. The service's user can write
    # there, and could lead root's rm to any place. Asked of the folder it is in
    # by then, which no later link can change. rm by name alone follows none.
    local want data
    want="$(realpath -ms "$1")"; data="$(realpath -ms "$DATA_DIR")"
    case "$want/" in "$data/"*) want="$(realpath -m "$data")${want#"$data"}" ;; esac
    cd -P -- "$1" 2>/dev/null && [ "$(env pwd -P; echo .)" = "$want"$'\n.' ]
}

purge_database() (
    # purge_database DB STANDALONE: deletes the agent's database beside a
    # standalone, whose database STANDALONE is, empty for one on Postgres.
    name="${1##*/}"
    if ! there "$1"; then
        warn "${1}, which the agent's settings named as its database, isn't there. If the agent has one, delete it by hand."
        return 0
    fi
    if ! enter_folder "${1%/*}/" || [ -L "./$name" ]; then
        warn "${1}, which the agent's settings named as its database, is a link or in a folder behind one; nothing of it was deleted. Delete it by hand if it is the agent's."
        return 0
    fi
    # Only when none of its files is the standalone's: a name that was cut or
    # written by hand may be the beginning of that one's, or a copy of it. The
    # default file counts for one on Postgres too: from its time on SQLite it
    # may hold the only copy of its accounts.
    for f in ${2:+"$2"} "${DATA_DIR}/winterflow.sqlite"; do
        f="$(realpath -m "$f")"
        while IFS= read -r -d '' theirs; do
            while IFS= read -r -d '' own; do
                [ ! "./$own" -ef "${f%/*}/$theirs" ] || { database_stays; return 0; }
            done < <(database_names "$name")
        done < <(cd -P -- "${f%/*}/" 2>/dev/null && database_names "${f##*/}")
    done
    while IFS= read -r -d '' f; do
        # A temporary one is a folder with a copy in it; all others are files.
        case "$f" in "$name") r="" ;; ".$name"*.tmp) r=r ;; *) r="" ;; esac
        rm -f$r -- "$f" || { warn "could not delete ${f} of the agent's database ${1}; delete them by hand"; break; }
    done < <(database_names "$name")
)

database_stays() { log "The agent's database, if it has one, stays: it may be the standalone's."; }

# --- What is installed -------------------------------------------------------

install_kind() {
    # install_kind NAME -> none, agent (a server connected to a control plane:
    # its service, or the settings --uninstall kept), standalone, unsure (its
    # settings don't say that it is connected, but something else does), foreign
    # (a service this script didn't write) or unread.
    local unit env
    unit="$(unit_of "$1")"; env="$(env_of "$1")"
    if [ -e "$unit" ] || [ -L "$unit" ]; then
        if [ "$(unit_program "$unit")" != "$(program_of "$1")" ]; then echo foreign; return 0; fi
    elif [ ! -e "$env" ]; then
        echo none; return 0
    fi
    if [ -e "$env" ] && [ ! -r "$env" ]; then echo unread; return 0; fi
    if [ "$1" != winterflow ] || env_connected "$env"; then echo agent
    elif [ -n "$(connection_traces "$env")" ]; then echo unsure
    else echo standalone; fi
}

use_folders() {
    # use_folders ENV_FILE: where that server keeps its data and certificate.
    # Folders that were found stay: that file doesn't name them.
    [ -f "$1" ] && [ "$FOUND" -eq 0 ] || return 0
    AGENT_DIR="$(env_path "$1" AGENT_DATA_DIR data)"
    CERT_DIR="$(env_path "$1" HUB_CERT_DIR "${DATA_DIR}/certs")"
}

found_folders() {
    # Sets AGENT_DIR and CERT_DIR for a server whose settings are lost, from
    # where its certificate and hub.json are: this script's folders, or
    # those of a standalone that was connected. Fails when that isn't certain.
    local f dir hits=0 a="" c=""
    for dir in "$DATA_DIR" "${DATA_DIR}/data"; do
        f="${dir}/certs"; [ "$dir" = "$DATA_DIR" ] || f="${dir}/hub-certs"
        if [ -f "${dir}/hub.json" ] && [ -f "${f}/agent.key" ] && [ -f "${f}/agent.crt" ] && ! self_made "${f}/agent.crt"; then
            hits=$((hits + 1)); a="$dir"; c="$f"
        fi
    done
    [ "$hits" -eq 1 ] && ! traces_outside "$a" "$c" || return 1
    AGENT_DIR="$a"; CERT_DIR="$c"
}

traces_outside() {
    # traces_outside FOLDER FOLDER [files]: whether there are traces anywhere
    # else, but what the settings file itself says; with "files", only among
    # the server's own files, not in what is under /etc.
    local f
    while IFS= read -r f; do
        case "$f" in "$(env_of winterflow) ("*) continue ;; "${INSTALL_ROOT}/etc/"*) [ "${3:-}" != files ] || continue ;; esac
        case "${f%/*}" in ''|"$1"|"$2") ;; *) return 0 ;; esac
    done <<<"$(connection_traces "$(env_of winterflow)")"
    return 1
}

settings_cut() {
    # settings_cut FILE: whether a server's settings file was emptied or cut:
    # its files are not all in the folders that it names, or leaves to their
    # default. Files of an earlier connection elsewhere don't count when both
    # folders are named and the server is there.
    local a c dir
    a="$(env_path "$1" AGENT_DATA_DIR data)"; c="$(env_path "$1" HUB_CERT_DIR "${DATA_DIR}/certs")"
    traces_outside "${a%/}" "${c%/}" files || return 1
    # A folder elsewhere that isn't there may be a disk that is not mounted:
    # check_folders says so. A piece of the usual path is a cut one.
    for dir in "$a" "$c"; do
        case "${DATA_DIR}/" in "$dir"*) continue ;; esac
        case "$dir/" in "${DATA_DIR}/"*) ;; *) [ -d "$dir" ] || return 1 ;; esac
    done
    [ -z "$(env_file_value "$1" AGENT_DATA_DIR)" ] || [ -z "$(env_file_value "$1" HUB_CERT_DIR)" ] && return 0
    { [ ! -f "${c}/agent.crt" ] && [ ! -f "${c}/agent.key" ]; } \
        || { [ ! -f "${a}/hub.json" ] && [ -z "$(env_file_value "$1" HUB_HOST)" ]; }
}

refuse_lost_settings() {
    # A server whose settings are lost has its apps and certificate where they
    # said. On other folders this run would connect a new server without them.
    local env found
    env="$(env_of winterflow)"
    case "$KIND_NEW,$KIND_OLD" in standalone,*) return 0 ;; none,agent) env="$(env_of winterflow-agent)" ;; esac
    # With both installed, refuse_others compares their folders.
    if [ -f "$env" ] && { [ "$KIND_NEW" = none ] || [ "$KIND_OLD" = none ]; } && settings_cut "$env"; then
        if found_folders; then
            FOUND=1
            log "${env} is empty or cut; this server's files are in ${AGENT_DIR} and ${CERT_DIR}"
            [ "$KIND_NEW" = none ] || KIND_NEW=agent
            return 0
        fi
        found="$(connection_traces "$(env_of winterflow)")"
        die "${env} is empty or cut: it doesn't name the folders with this server's files (found: $(some_of "$found")). Nothing was changed. Put that file back as it was, with AGENT_DATA_DIR and HUB_CERT_DIR in it, and rerun."
    fi
    env="$(env_of winterflow)"
    case "$KIND_NEW" in none|unsure) ;; *) return 0 ;; esac
    if [ "$KIND_OLD" = none ] && [ ! -e "$env" ]; then
        if found_folders; then
            log "${env} is missing; this server's files are in ${AGENT_DIR} and ${CERT_DIR}"
            [ "$KIND_NEW" = none ] || KIND_NEW=agent
            return 0
        fi
        # Nothing, or all of it where a new settings file will say.
        if ! traces_outside "$DATA_DIR" "${DATA_DIR}/certs"; then
            [ "$KIND_NEW" = none ] || KIND_NEW=agent
            return 0
        fi
    elif [ "$KIND_NEW" = none ]; then
        return 0
    fi
    found="$(connection_traces "$env")"
    die "this server is, or was, connected to Winterflow cloud (found: $(some_of "$found")), but ${env} is missing or doesn't say so. Nothing was changed. Put that file back as it was, with CLOUD_CONNECTED=true, AGENT_DATA_DIR and HUB_CERT_DIR in it, and rerun."
}

folders_of() {
    printf '%s %s' "$(env_path "$1" AGENT_DATA_DIR data)" "$(env_path "$1" HUB_CERT_DIR "${DATA_DIR}/certs")"
}

refuse_others() {
    # Stops, with nothing changed, where this script would put a second
    # Winterflow on the machine or write over one that is not its own. Sets
    # KIND_NEW and KIND_OLD.
    local n k both
    KIND_NEW="$(install_kind winterflow)"; KIND_OLD="$(install_kind winterflow-agent)"
    for n in winterflow winterflow-agent; do
        k="$KIND_NEW"; [ "$n" = winterflow ] || k="$KIND_OLD"
        case "$k" in
            foreign) die "the service ${n} ($(unit_of "$n")) was not written by this installer: it starts $(unit_program "$(unit_of "$n")"). Nothing was changed. Update it with what installed it (ship, for one), or remove it first." ;;
            unread)  die "cannot read $(env_of "$n"), so what is installed here can't be told. Nothing was changed. Run this as root (sudo)." ;;
        esac
    done
    refuse_lost_settings
    both="Both winterflow ($(env_of winterflow)) and winterflow-agent ($(env_of winterflow-agent)) are installed on this machine, and they are two servers. Nothing was changed."
    case "${KIND_NEW},${KIND_OLD}" in
        standalone,agent) die "${both} Keep one: remove the standalone winterflow with install.sh --uninstall and its settings file, or winterflow-agent with install-agent.sh --uninstall and its settings file, then rerun." ;;
        standalone,*) die "winterflow is installed on this machine as a standalone server ($(env_of winterflow)), and install-agent.sh, which once installed winterflow-agent, would write over it. Nothing was changed. To update it, run install.sh. To connect it to Winterflow cloud, run: sudo $(program_of winterflow) connect. If it was uninstalled and only that file is left, move the file away and rerun." ;;
        agent,agent)
            # An interrupted move leaves both, with one server's folders.
            [ "$(folders_of "$(env_of winterflow)")" = "$(folders_of "$(env_of winterflow-agent)")" ] \
                || die "${both} Remove the one you don't need, with its settings file, then rerun." ;;
    esac
}

find_disconnected() {
    # Whether the server here was disconnected from Winterflow cloud. Then the
    # names are those it has. refuse_others has the last word on a machine
    # with a service that isn't this script's, or with two servers.
    local n k
    KIND_NEW="$(install_kind winterflow)"; KIND_OLD="$(install_kind winterflow-agent)"
    case "${KIND_NEW},${KIND_OLD}" in
        *foreign*|*unread*) return 1 ;;
        standalone,agent|unsure,agent|agent,agent) [ "$(folders_of "$(env_of winterflow)")" = "$(folders_of "$(env_of winterflow-agent)")" ] || return 1 ;;
    esac
    for n in winterflow winterflow-agent; do
        k="$KIND_NEW"; [ "$n" = winterflow ] || k="$KIND_OLD"
        [ "$k" != none ] && env_disconnected "$(env_of "$n")" || continue
        if [ "$n" = winterflow ]; then use_layout new; else use_layout old; fi
        return 0
    done
    # Its data without any settings.
    [ "${KIND_NEW},${KIND_OLD}" = none,none ] && env_disconnected "$ENV_FILE"
}

get_same_program() {
    # Sets BINARY_SRC to a program of the kind the server runs. An agent that
    # updated itself may have the newest release under its old name.
    if [ "$LAYOUT" = old ]; then ASSET=agent; else repo_program; fi
    [ -n "$BINARY_SRC" ] || download_release
    [ -x "$BINARY_SRC" ] || die "binary is not executable: ${BINARY_SRC}"
    [ "$LAYOUT" = new ] || [ "$(program_layout "$BINARY_SRC")" = old ] \
        || die "the service on this machine is winterflow-agent, and ${BINARY_SRC} is not a winterflow-agent. Nothing was changed. Rerun without --binary, or with that program."
}

find_move() {
    # Sets FROM when the server has to be moved to this layout's names. The
    # service under those names counts as the server's only once it is enabled,
    # which a move does after it has seen the service work. Until then a rerun
    # starts the move again, from files that are still whole.
    local this other
    if [ "$LAYOUT" = new ]; then this="$KIND_NEW"; other="$KIND_OLD"; else this="$KIND_OLD"; other="$KIND_NEW"; fi
    FROM=""
    [ "$other" = agent ] || return 0
    if [ -e "$(unit_of "$OTHER_NAME")" ]; then
        if [ "$this" != agent ] || [ ! -e "$UNIT_FILE" ] || ! systemctl is-enabled --quiet "$SERVICE_NAME" 2>/dev/null; then FROM="$OTHER_NAME"; fi
    elif [ "$this" = none ]; then
        FROM="$OTHER_NAME"
    fi
}

settings_lines() {
    # settings_lines FILE -> its lines that are not blank or a comment.
    grep -vE '^[[:space:]]*([#;]|$)' "$1" || true
}

check_move() {
    # Everything that can stop a move, before anything is written.
    local old_unit old_env dir f here names='winterflow-agent|agent\.env'
    # That name is also the user's, the log's and the data folder's.
    [ "$FROM" = winterflow-agent ] || names='bin/winterflow([^A-Za-z0-9_.-]|$)|winterflow\.env'
    old_unit="$(unit_of "$FROM")"; old_env="$(env_of "$FROM")"
    [ -f "$old_env" ] || die "the service ${FROM} has no settings file ${old_env}, so it can't be moved to ${SERVICE_NAME}. Nothing was changed."
    if [ "$LAYOUT" = old ]; then
        for f in HUB_HOST HUB_PORT AGENT_ID; do
            grep -qE "^[[:space:]]*${f}[[:space:]]*=" "$old_env" \
                || die "this release is older than the one installed, and the server has settings it can't use (${old_env} has no ${f}). Nothing was changed. Install a newer release."
        done
        agent_enrolled || die "this release is older than the one installed, and the server is not connected. Nothing was changed. Install a newer release, or remove the installed one first with --uninstall."
    fi
    # Drop-ins in the unit's own folder are carried over; the others are not
    # this script's to move, and without them the service would run differently.
    for dir in /etc/systemd/system.control /run/systemd/system /run/systemd/system.control /usr/local/lib/systemd/system /usr/lib/systemd/system; do
        dir="${INSTALL_ROOT}${dir}/${FROM}.service.d"
        [ -z "$(ls -A "$dir" 2>/dev/null)" ] \
            || die "${dir} has settings of the service ${FROM}, which this installer doesn't carry over to ${SERVICE_NAME}. Nothing was changed. Move them to ${old_unit}.d and rerun."
    done
    here="${UNIT_FILE}.d"
    for f in "${old_unit}.d"/*; do
        [ -e "$f" ] || [ -L "$f" ] || continue
        [ -f "$f" ] && [ -r "$f" ] || die "${f} can't be read, so it can't be carried over to ${here}. Nothing was changed. Remove it or fix it, and rerun."
        ! settings_lines "$f" | grep -qE "$names" \
            || die "${f} names $(program_of "$FROM") or ${old_env}, which are about to go. Nothing was changed. Change or remove those lines and rerun."
        [ ! -e "${here}/${f##*/}" ] || cmp -s "$f" "${here}/${f##*/}" \
            || die "${here}/${f##*/} is there already and differs from ${f}. Nothing was changed. Keep one of the two and rerun."
    done
    for f in "$here"/*; do
        [ ! -e "$f" ] || [ -e "${old_unit}.d/${f##*/}" ] \
            || die "${f} would change the service ${SERVICE_NAME}, and ${FROM} doesn't have it. Nothing was changed. Remove that file, or copy it to ${old_unit}.d, and rerun."
    done
}

check_folders() {
    # A folder that isn't there may be a disk that is not mounted: without its
    # certificate the server would look like a new one.
    local f
    for f in "$AGENT_DIR" "$CERT_DIR"; do
        case "$f/" in "${DATA_DIR}/"*) continue ;; esac
        [ -d "$f" ] || die "the server keeps its files in ${f}, which isn't there. Nothing was changed. Mount it, or correct the settings file, and rerun."
    done
}

refuse_restore() {
    # A restore that is cut short leaves the app stopped.
    [ ! -e "${AGENT_DIR}/backups/restoring.json" ] || ! systemctl is-active --quiet "$1" \
        || die "a backup of one of the apps is being restored, and restarting ${1} would stop it midway. Nothing was changed. Rerun when it has finished."
}

# --- The server's own web UI --------------------------------------------------

ui_port() {
    # ui_port ENV_FILE -> the port of a connected server's own web UI, 0 for
    # none. As the service reads it: absent or unusable is the default.
    local given port
    given="$(plain_number "$(web_env_bare "$(web_env_value "$1" WEB_PORT API_PORT)")")"
    port="$(web_env_port "$1")"
    if [ "$port" = 8080 ] && [ "$given" != 8080 ]; then port="$DEFAULT_UI_PORT"; fi
    printf '%s' "$port"
}

ui_listen() {
    web_env_bare "$(web_env_value "$1" WEB_LISTEN_ADDR API_LISTEN_ADDR)"
}

ui_scheme() {
    local tls
    tls="$(web_env_bare "$(env_file_value "$1" WEB_TLS)")"
    if [ "${tls,,}" = off ]; then printf http; else printf https; fi
}

url_host() {
    case "$1" in *:*) printf '[%s]' "$1" ;; *) printf '%s' "$1" ;; esac
}

ui_here() {
    # ui_here ENV_FILE -> the address to reach the UI at from this machine.
    local a
    a="$(ui_listen "$1")"
    case "$a" in ''|0.0.0.0) a=127.0.0.1 ;; ::) a=::1 ;; esac
    printf '%s' "$a"
}

ui_taken() {
    # ui_taken ENV_FILE: whether something answers on the UI's port already. In
    # a move the service is stopped by now, and an address that isn't this
    # machine's would keep the connection waiting for minutes.
    # shellcheck disable=SC2016
    timeout 5 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$(ui_here "$1")" "$(ui_port "$1")" 2>/dev/null
}

ui_answers() {
    # ui_answers ENV_FILE: whether Winterflow answers on the UI's port.
    local url
    if ! command -v curl >/dev/null 2>&1; then ui_taken "$1"; return; fi
    url="$(ui_scheme "$1")://$(url_host "$(ui_here "$1")"):$(ui_port "$1")/api/v1/auth/state"
    curl -ksf --noproxy '*' --max-time 5 -o /dev/null "$url" 2>/dev/null
}

is_public_ip() {
    # is_public_ip ADDRESS: one that the internet can route to.
    case "$1" in
        *:*) case "${1,,}" in 2001:db8:*|2001:0db8:*) return 1 ;; 2???:*|3???:*) return 0 ;; *) return 1 ;; esac ;;
        0.*|10.*|127.*|169.254.*|192.168.*|192.0.2.*|198.51.100.*|203.0.113.*|198.1[89].*) return 1 ;;
        172.1[6-9].*|172.2[0-9].*|172.3[01].*) return 1 ;;
        100.6[4-9].*|100.[7-9][0-9].*|100.1[01][0-9].*|100.12[0-7].*) return 1 ;;
        22[4-9].*|23[0-9].*|24[0-9].*|25[0-5].*) return 1 ;;
        *) is_ipv4 "$1" ;;
    esac
}

render_ui_notice() {
    # render_ui_notice ENV_FILE DECIDING ADDRESSES -> where the server's own
    # web UI is, how to get in, and who can reach it. DECIDING names the
    # drop-ins' files that set its port or address: then none is claimed.
    local port listen a public="" first="" host
    port="$(ui_port "$1")"; listen="$(ui_listen "$1")"
    if [ -n "$2" ]; then
        echo "The server's own web UI, for when Winterflow cloud can't be reached: its port"
        echo "and address are set in ${2} (a drop-in of the service)."
    elif [ "$port" -eq 0 ]; then
        echo "The server's own web UI is switched off (WEB_PORT=0 in ${1})."
        return 0
    else
        for a in $3; do
            [ -n "$first" ] || first="$a"
            if [ -z "$public" ] && is_public_ip "$a"; then public="$a"; fi
        done
        case "$listen" in
            ''|0.0.0.0|::) host="${first:-localhost}" ;;
            *) host="$listen"; public=""; if is_public_ip "$listen"; then public="$listen"; fi ;;
        esac
        echo "The server's own web UI, for when Winterflow cloud can't be reached:"
        echo "  $(ui_scheme "$1")://$(url_host "$host"):${port}"
        if [ "$(ui_scheme "$1")" = https ]; then
            echo "  (your browser will warn about the certificate: the server made it itself)"
        fi
    fi
    echo "It opens with a recovery key only. Make one now and keep it safe:"
    echo "  sudo ${BINARY_DEST} recovery-key"
    if [ -n "$public" ]; then
        echo
        echo "This server has a public address (${public}), so the sign-in page can be reached"
        echo "from the internet, unless a firewall is in front of it. Nobody gets in without a"
        echo "recovery key. To limit who can reach it, allow port ${port} in your firewall only"
        echo "from where you need it, or set one of these in ${1}:"
        echo "  WEB_LISTEN_ADDR=127.0.0.1   only from this machine (an SSH tunnel)"
        echo "  WEB_PORT=0                  no web UI and no open port"
        echo "and run: sudo systemctl restart ${SERVICE_NAME}"
    fi
}

set_web_options() {
    # set_web_options FILE KEPT: --port and --listen go into a settings file
    # this run makes, unless KEPT, the one it is made from, has them. FILE is
    # the new text of KEPT itself on a rerun: then the options change nothing.
    local rerun=0
    if [ -f "$2" ] && [ "$2" = "$ENV_FILE" ]; then rerun=1; fi
    if [ -n "$WEB_PORT" ]; then
        if [ "$rerun" -eq 1 ] || grep -qE '^[[:space:]]*(WEB|API)_PORT[[:space:]]*=' "$1"; then
            warn "--port ${WEB_PORT} is not applied: ${2} is kept; set WEB_PORT there and restart the service"
        else
            printf 'WEB_PORT=%s\n' "$WEB_PORT" >> "$1" || return 1
        fi
    fi
    if [ -n "$WEB_LISTEN_ADDR" ]; then
        if [ "$rerun" -eq 1 ] || grep -qE '^[[:space:]]*(WEB|API)_LISTEN_ADDR[[:space:]]*=' "$1"; then
            warn "--listen ${WEB_LISTEN_ADDR} is not applied: ${2} is kept; set WEB_LISTEN_ADDR there and restart the service"
        else
            printf 'WEB_LISTEN_ADDR=%s\n' "$WEB_LISTEN_ADDR" >> "$1" || return 1
        fi
    fi
    # Once is enough.
    WEB_PORT=""; WEB_LISTEN_ADDR=""
}

# --- Renderers (shared by install and --dry-run) ------------------------------

DB_COMMENT="# This server's database, with its history."
# What the installer wrote there when a connected server had no use for it.
OLD_DB_COMMENT="# Not used while the server is connected. 'winterflow connect' needs the line."

default_database() {
    # The file that settings without DATABASE_URL get.
    local dir="$AGENT_DIR"
    # Settings are lost: one that was a standalone first has it a folder up.
    if { [ "$FOUND" -eq 1 ] || [ ! -s "$(env_of "${FROM:-$SERVICE_NAME}")" ]; } && [ "$dir" = "${DATA_DIR}/data" ] && [ ! -s "${dir}/winterflow.sqlite" ] && [ -s "${DATA_DIR}/winterflow.sqlite" ]; then dir="$DATA_DIR"; fi
    printf '%s/winterflow.sqlite' "$dir"
}

render_database_line() {
    # winterflow connect asks which server a settings file is about, and this
    # is one of the three lines that say it.
    echo "$DB_COMMENT"
    env_folder_line DATABASE_URL "sqlite://$(default_database)"
}

render_env_file() {
    cat <<EOF
# WinterFlow configuration of a server connected to a control plane.
# Loaded by systemd (EnvironmentFile); see .env.example in the repo for all options.

LOG_LEVEL=info
AGENT_DATA_DIR=${AGENT_DIR}
HUB_CERT_DIR=${CERT_DIR}
CLOUD_CONNECTED=true
EOF
    [ "$LAYOUT" = new ] || return 0
    render_database_line
    echo
    render_web_help
}

render_web_help() {
    cat <<EOF
# The server's own web UI, for when the control plane can't be reached. It
# opens with a recovery key only: sudo ${BINARY_DEST} recovery-key
# WEB_PORT: 7443 when not set; 0 turns the UI off and opens no port.
# WEB_LISTEN_ADDR: every address when not set; 127.0.0.1 keeps the UI to this
# machine.
#WEB_PORT=7443
#WEB_LISTEN_ADDR=127.0.0.1
EOF
}

render_journald_conf() {
    cat <<EOF
# Rotation policy for the '${JOURNAL_NAMESPACE}' journal namespace
# (written by install-agent.sh; applies only to winterflow logs, never the
# system journal).
#
# View:    journalctl --namespace ${JOURNAL_NAMESPACE} -u ${SERVICE_NAME} -f
# Delete:  journalctl --namespace ${JOURNAL_NAMESPACE} --vacuum-time=1s
[Journal]
Storage=persistent
SystemMaxUse=200M
SystemMaxFileSize=20M
MaxRetentionSec=1month
EOF
}

render_unit() {
    local log_ns_line="" command="$BINARY_DEST" about="WinterFlow agent (hub client + orchestrator)" other=""
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        log_ns_line="LogNamespace=${JOURNAL_NAMESPACE}"
    fi
    if [ "$LAYOUT" = new ]; then
        command="${BINARY_DEST} serve"
        about="WinterFlow (connected to a control plane)"
        # Two of them on one server's data would fight over its apps. Only
        # while a move is under way are both there.
        ! env_disconnected "$ENV_FILE" || about="WinterFlow"
        other=$'\n'"Conflicts=winterflow-agent.service"$'\n'"After=winterflow-agent.service"
    fi
    cat <<EOF
[Unit]
Description=${about}
Documentation=https://github.com/${GITHUB_REPO}
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service${other}
EOF
    cat <<EOF

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_GROUP}
EnvironmentFile=${ENV_FILE}
WorkingDirectory=${DATA_DIR}
ExecStart=${command}
Restart=on-failure
RestartSec=5
# Earlier releases, which --version can install, exit ${AGENT_DENIED_EXIT} when the
# hub keeps refusing the certificate (the server was removed): restarting would
# only hammer the hub. Since then the agent goes on without the cloud.
RestartPreventExitStatus=${AGENT_DENIED_EXIT}

# Logging: dedicated journald namespace with size/age caps (rotation policy
# in ${JOURNAL_CONF}), plus a rate limit so a
# runaway log loop cannot flood the journal.
${log_ns_line}
LogRateLimitIntervalSec=30s
LogRateLimitBurst=10000

# Resource limits: keep orchestration bursts (docker compose, git) from
# pinning every core or eating the host's memory — thermal safety on small
# machines. App containers run under dockerd and are NOT limited by these.
CPUQuota=${CPU_QUOTA}%
CPUWeight=90
MemoryMax=${MEMORY_MAX}
TasksMax=512
LimitNOFILE=65536

# Allow binding the ingress ports 80/443 without root.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE

# Hardening. The Docker socket stays writable: app deployment shells out to
# 'docker compose'. /mnt and /media (the usual mount points of USB disks and
# NFS/CIFS shares) stay writable for local backup storages; any other folder
# needs a drop-in, see docs/recipes/backup-storage.md.
NoNewPrivileges=true
ProtectSystem=strict
ReadWritePaths=${DATA_DIR}
ReadWritePaths=-/run/docker.sock
ReadWritePaths=-/var/run/docker.sock
ReadWritePaths=-/mnt
ReadWritePaths=-/media
ProtectHome=true
PrivateTmp=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true

[Install]
WantedBy=multi-user.target
EOF
}

have_privdrop() {
    command -v runuser >/dev/null 2>&1 || command -v setpriv >/dev/null 2>&1
}

run_as_service_user() {
    # The key must be created by (and owned by) the service user, so the
    # enrollment runs as it, not as root.
    if command -v runuser >/dev/null 2>&1; then
        runuser -u "$SERVICE_USER" -- env HOME="$DATA_DIR" "$@"
    else
        setpriv --reuid="$SERVICE_USER" --regid="$SERVICE_GROUP" --init-groups -- env HOME="$DATA_DIR" "$@"
    fi
}

valid_enroll_value() {
    # valid_enroll_value KEY VALUE — the enrollment output comes from the
    # control plane and from a directory the service user can write; root
    # accepts only plain values for the four keys it knows.
    local v="$2" n
    case "$1" in
        HUB_HOST)  printf '%s' "$v" | grep -qE '^[A-Za-z0-9.:-]+$' ;;
        HUB_PORT)  printf '%s' "$v" | grep -qE '^[0-9]{1,5}$' || return 1
                   n=$((10#$v)); [ "$n" -ge 1 ] && [ "$n" -le 65535 ] ;;
        AGENT_ID)  printf '%s' "$v" | grep -qE '^[A-Za-z0-9-]+$' ;;
        WINTERFLOW_API_URL) printf '%s' "$v" | grep -qE '^https?://[]A-Za-z0-9.:/_[-]+$' ;;
        *) return 1 ;;
    esac
}

checked_enroll_lines() {
    # checked_enroll_lines FILE — print the four enrollment lines, validated.
    # Anything else in the file, a missing or repeated key, or a bad value
    # fails the whole file. Never returns an unvalidated byte.
    local file="$1" content line key val k seen=" "
    if [ ! -f "$file" ] || [ -L "$file" ]; then
        warn "enrollment output ${file} is missing or not a regular file"
        return 1
    fi
    content="$(cat "$file")" || return 1
    while IFS= read -r line || [ -n "$line" ]; do
        [ -n "$line" ] || continue
        key="${line%%=*}"
        val="${line#*=}"
        if [ "$key" = "$line" ] || ! valid_enroll_value "$key" "$val"; then
            warn "refusing enrollment output: unexpected or invalid line for '${key}'"
            return 1
        fi
        case "$seen" in *" ${key} "*) warn "refusing enrollment output: ${key} repeated"; return 1 ;; esac
        seen="${seen}${key} "
    done <<<"$content"
    for k in HUB_HOST HUB_PORT AGENT_ID WINTERFLOW_API_URL; do
        case "$seen" in *" ${k} "*) ;; *) warn "refusing enrollment output: ${k} missing"; return 1 ;; esac
        while IFS= read -r line; do
            case "$line" in "${k}="*) printf '%s\n' "$line" ;; esac
        done <<<"$content"
    done
}

# --- Settings file ------------------------------------------------------------

place_env() {
    # place_env TMP FILE: root owns the settings file. The one of winterflow
    # can be read by the service's group, for the program's own commands.
    local mode=600 group=root
    if [ "$2" = "$(env_of winterflow)" ]; then mode=640; group="$SERVICE_GROUP"; fi
    chown "root:${group}" "$1" && chmod "$mode" "$1" && mv -fT "$1" "$2"
}

write_env_file() {
    # write_env_file [ENROLL_ENV|keep|drop] — the settings file = the base
    # settings (kept when the file exists) + CLOUD_CONNECTED=true + the
    # validated enrollment lines, replacing earlier ones ("keep" leaves those
    # as they are, "drop" and nothing remove them). Every step is checked:
    # callers run it in a condition, where errexit is off.
    local enroll_env="${1:-}" tmp lines="" replaced="CLOUD_CONNECTED|HUB_HOST|HUB_PORT|AGENT_ID|WINTERFLOW_API_URL"
    case "$enroll_env" in
        keep) replaced="CLOUD_CONNECTED" ;;
        ''|drop) ;;
        *) lines="$(checked_enroll_lines "$enroll_env")" || return 1 ;;
    esac
    tmp="$(mktemp "${CONFIG_DIR}/.winterflow-settings.$$.XXXXXX")" || return 1
    if edit_env_file "$replaced" "$lines" > "$tmp" && set_web_options "$tmp" "$ENV_FILE" && place_env "$tmp" "$ENV_FILE"; then return 0; fi
    rm -f "$tmp"
    return 1
}

edit_env_file() {
    # edit_env_file REPLACED LINES -> the new settings file.
    local cut=0
    if [ -f "$ENV_FILE" ]; then
        [ "$FOUND" -eq 0 ] || set -- "${1}|AGENT_DATA_DIR|HUB_CERT_DIR" "$2"
        if database_cut "$ENV_FILE"; then set -- "${1}|DATABASE_URL" "$2"; cut=1; fi
        database_comment "$cut" < "$ENV_FILE" | sed -E "/^[[:space:]]*(${1})[[:space:]]*=/d" || return 1
        end_line "$ENV_FILE"
        # The service has no default for its certificate's folder.
        if [ "$FOUND" -eq 1 ] || [ -z "$(env_file_value "$ENV_FILE" AGENT_DATA_DIR)" ]; then env_folder_line AGENT_DATA_DIR "$AGENT_DIR" || return 1; fi
        if [ "$FOUND" -eq 1 ] || [ -z "$(env_file_value "$ENV_FILE" HUB_CERT_DIR)" ]; then env_folder_line HUB_CERT_DIR "$CERT_DIR" || return 1; fi
        echo "CLOUD_CONNECTED=true" || return 1
        if [ "$LAYOUT" = new ] && { [ "$cut" -eq 1 ] || [ -z "$(env_file_value "$ENV_FILE" DATABASE_URL)" ]; }; then render_database_line || return 1; fi
    else
        render_env_file || return 1
    fi
    [ -z "$2" ] || printf '%s\n' "$2"
}

end_line() {
    # A last line without its end would swallow the one added after it.
    [ -z "$(tail -c 1 "$1")" ] || echo
}

env_folder_line() {
    # env_folder_line KEY FOLDER -> the line, quoted where a blank needs it.
    case "$2" in *[!A-Za-z0-9_./@:+-]*) printf '%s="%s"\n' "$1" "$2" ;; *) printf '%s=%s\n' "$1" "$2" ;; esac
}

other_database() {
    # other_database PIECE FILE: whether PIECE, the beginning of a database's address,
    # may have named another file than the usual one: one that it fits is there,
    # or it is too short to say in which folder the file was, and the line isn't
    # under this script's own comment.
    local f default
    default="$(default_database)"
    while IFS= read -r -d '' f; do
        [[ "sqlite://$f" == "$1"* ]] && ! [[ "$f" =~ ($DB_BESIDE)(-wal|-shm|-journal)?$ ]] && [ ! "$f" -ef "$default" ] || continue
        case "${f##*/}" in winterflow.sqlite) return 0 ;; console.sqlite) continue ;; esac
        [ "$(head -c 15 "$f" 2>/dev/null | tr -d '\0')" != "SQLite format 3" ] || return 0
    done < <(find "$DATA_DIR" "$AGENT_DIR" -maxdepth 2 \( -name apps-data -o -name apps \) -prune -o -type f -size +0 -print0 2>/dev/null)
    [[ "$1" != "sqlite://${DATA_DIR}/"* ]] || return 1
    case "$(tail -n 2 "$2" | head -n 1)" in "$DB_COMMENT"|"$OLD_DB_COMMENT") return 1 ;; esac
}

database_line() {
    # database_line FILE -> whole; cut: the file ends within the line for the
    # database, and it was the one this script writes; or unsure: it ends there,
    # and what is left may have named any file.
    local line value full usual path
    full="sqlite://$(default_database)"; usual="$full"
    if [ ! -s "$1" ] || [ -z "$(tail -c 1 "$1")" ]; then echo whole; return 0; fi
    line="$(tail -n 1 "$1")"; line="${line#"${line%%[![:space:]]*}"}"
    if [[ "$line" =~ ^DATABASE_URL[[:space:]]*=[[:space:]]*(.*)$ ]]; then
        value="${BASH_REMATCH[1]}"; value="${value%"${value##*[![:space:]]}"}"
        case "$value" in
            \"?*\"|\'?*\') value="${value:1:${#value}-2}"; line=closed ;;
            \"*|\'*) value="${value:1}"; line=open ;;
        esac
        # Settings are lost, and the piece is of the other usual place, which has none.
        if [ "$FOUND" -eq 1 ] && [ ! -s "${DATA_DIR}/winterflow.sqlite" ] && [[ "sqlite://${DATA_DIR}/winterflow.sqlite" == "$value"* ]]; then usual="sqlite://${DATA_DIR}/winterflow.sqlite"; fi
        if [ "$line" != open ]; then
            # Postgres, for one, is not for a connected server, which goes by its default.
            case "$value" in sqlite://?*) ;; *) [[ -z "$value" || "sqlite://" == "$value"* ]] || { echo whole; return 0; } ;; esac
            # A service that was started with a piece of the name has made a file there.
            path="$(named_database "$1")" || path=""
            if [ "$value" = "$full" ] || { [ -n "$path" ] && [ -e "$path" ] && [[ "$usual" != "$value"* || ! -s "${full#sqlite://}" ]]; }; then echo whole; return 0; fi
        fi
    elif [ -n "$line" ] && [[ "DATABASE_URL" == "$line"* ]]; then
        value=""
    else
        echo whole; return 0
    fi
    # An earlier release's history is in console.sqlite until it is taken over.
    if [[ "$usual" == "$value"* ]] && { [ -s "${full#sqlite://}" ] || [ -s "${AGENT_DIR}/console.sqlite" ]; } && ! other_database "$value" "$1"; then echo cut; else echo unsure; fi
}

database_cut() {
    # database_cut FILE: whether its line for the database has to be written again.
    [ "$LAYOUT" = new ] && [ "$(database_line "$1")" = cut ]
}

database_comment() {
    # database_comment CUT: filters a settings file. The comment an earlier
    # installer wrote is no longer true. With CUT the line goes, and is written
    # again with its comment; so does what is left of its name. Only whole lines
    # of the installer's own are touched.
    if [ "$1" -eq 1 ]; then sed -E -e "/^(${DB_COMMENT//./\\.}|${OLD_DB_COMMENT//./\\.})\$/d" -e '${/^[[:space:]]*[A-Z_]+$/d;}'
    elif [ "$LAYOUT" = new ]; then sed "s/^${OLD_DB_COMMENT//./\\.}\$/${DB_COMMENT}/"
    else cat; fi
}

check_database_line() {
    # Stops, with nothing changed, where a cut line doesn't say which file the
    # database is: the server would go on with a new, empty one.
    local env state
    env="$(env_of "${FROM:-$SERVICE_NAME}")"
    if [ "$LAYOUT" = old ] && [ "$NEW_OWNER" -eq 0 ]; then return 0; fi
    state="$(database_line "$env")"
    [ "$state" != whole ] || return 0
    if [ "$LAYOUT" = new ] && [ "$state" = cut ]; then
        log "${env} ends within its line DATABASE_URL; this server's database is $(default_database)"
        return 0
    fi
    die "${env} ends within its line DATABASE_URL, or names a file there that doesn't exist, so which file is this server's database, with its history, can't be told. Nothing was changed. Complete that line with sqlite:// and the file's full path, end it with a line break, and rerun."
}

check_owner_database() {
    # --new-owner deletes the history in the file that the settings name. One
    # that isn't there is no history, when there is another that may be it.
    local env db f
    env="$(env_of "${FROM:-$SERVICE_NAME}")"
    [ "$(database_line "$env")" = whole ] && db="$(named_database "$env")" || return 0
    for f in "${AGENT_DIR}/winterflow.sqlite" "${DATA_DIR}/winterflow.sqlite"; do
        [ -s "$f" ] && [ "$(realpath -m "$f")" != "$(realpath -m "$db")" ] || continue
        [ -s "$db" ] || die "${env} (DATABASE_URL) names ${db}, which isn't there, but there is ${f}. So --new-owner can't tell which history is this server's. Nothing was changed. Correct that line, then rerun."
        # connect says it by itself.
        [ "$LAYOUT" = new ] || warn "--new-owner deletes the history in ${db}, which the settings name. ${f} stays: if that is this server's too, delete it by hand."
        return 0
    done
}

moved_env_file() {
    # moved_env_file OLD -> the settings of the service moved from, for the one
    # moved to: everything stays, and the folders get their full paths.
    local key folder value drop=CLOUD_CONNECTED cut=0
    if database_cut "$1"; then drop="CLOUD_CONNECTED|DATABASE_URL"; cut=1; fi
    database_comment "$cut" < "$1" | sed -E "/^[[:space:]]*(${drop})[[:space:]]*=/d; s/^(# WinterFlow) agent configuration\.\$/\1 configuration of a server connected to a control plane./" \
        | while IFS= read -r line || [ -n "$line" ]; do
            for key in AGENT_DATA_DIR HUB_CERT_DIR; do
                [[ "$line" =~ ^[[:space:]]*${key}[[:space:]]*= ]] || continue
                [ "$FOUND" -eq 0 ] || continue 2
                value="${line#*=}"; value="${value#"${value%%[![:space:]]*}"}"
                case "$value" in /*|\"/*|\'/*) ;; *) continue 2 ;; esac
            done
            printf '%s\n' "$line"
        done || return 1
    echo "CLOUD_CONNECTED=true" || return 1
    for key in AGENT_DATA_DIR HUB_CERT_DIR; do
        folder="$AGENT_DIR"; [ "$key" = AGENT_DATA_DIR ] || folder="$CERT_DIR"
        # The last line is the one that counts.
        value=""; [ "$FOUND" -eq 1 ] || value="$(env_file_value "$1" "$key")"
        case "$value" in /*|\"/*|\'/*) ;; *) env_folder_line "$key" "$folder" || return 1 ;; esac
    done
    [ "$LAYOUT" = new ] || return 0
    { [ "$cut" -eq 0 ] && [ -n "$(env_file_value "$1" DATABASE_URL)" ]; } || render_database_line || return 1
    if ! grep -qE '^[[:space:]]*#?[[:space:]]*WEB_PORT[[:space:]]*=' "$1"; then echo; render_web_help; fi
}

# --- Running the service ------------------------------------------------------

came_up() {
    # came_up NAME [ENV_FILE]: whether the service runs, and keeps running for
    # longer than systemd waits before it restarts one that failed. With
    # ENV_FILE the server's own web UI has to answer as well. Waits up to 90 s,
    # however long each question takes, and then for the last answer (5 s).
    local pid="" cur steady=0 starts=0 down=0 i until=$((SECONDS + 90))
    for ((i = 0; i < 90 && SECONDS < until; i++)); do
        if systemctl is-active --quiet "$1"; then
            cur="$(systemctl show -p MainPID --value "$1" 2>/dev/null)" || cur=""
            cur="pid${cur}"
            if [ "$cur" != "$pid" ]; then
                pid="$cur"; steady=0; starts=$((starts + 1))
                [ "$starts" -le 3 ] || return 1
            fi
            steady=$((steady + 1))
            if [ "$steady" -gt 8 ] && { [ -z "${2:-}" ] || ui_answers "$2"; }; then return 0; fi
        else
            steady=0; down=$((down + 1))
            # One that failed for good, or ended and isn't started again.
            ! systemctl is-failed --quiet "$1" || return 1
            [ "$down" -le 3 ] || [ "$(systemctl is-active "$1" 2>/dev/null)" != inactive ] || return 1
        fi
        sleep 1
    done
    return 1
}

journal_hint() {
    local ns=""
    [ "$HAS_LOG_NAMESPACE" -eq 0 ] || ns="--namespace ${JOURNAL_NAMESPACE} "
    printf 'journalctl %s-u %s' "$ns" "$1"
}

# --- The move from winterflow-agent to winterflow ------------------------------

drop_halves() {
    # The files this run was still writing. Each is written under such a name,
    # with this process's id in it, and then takes the place of the real one.
    # Those of other runs stay: one may be writing them right now.
    [ "$DRY_RUN" -eq 0 ] || return 0
    rm -f "${BINARY_DEST%/*}"/.winterflow.$$.?????? "${BINARY_DEST%/*}"/.winterflow-agent.$$ \
        "${UNIT_FILE%/*}"/.winterflow.$$.?????? "$CONFIG_DIR"/.winterflow-settings.$$.?????? 2>/dev/null
}

put_link() {
    # winterflow-agent stays as a link, so the command still works.
    local tmp dest
    dest="$(program_of winterflow-agent)"
    [ "$(readlink "$dest" 2>/dev/null)" != winterflow ] || return 0
    tmp="${dest%/*}/.winterflow-agent.$$"
    if ln -sfn winterflow "$tmp" && mv -fT "$tmp" "$dest"; then return 0; fi
    rm -f "$tmp"
    warn "could not make ${dest} a link to winterflow; the command is now winterflow"
}

place_unit() {
    # In one step: systemd never reads half of it.
    local tmp
    tmp="$(mktemp "${UNIT_FILE%/*}/.winterflow.$$.XXXXXX")" || return 1
    if render_unit > "$tmp" && chmod 644 "$tmp" && mv -fT "$tmp" "$UNIT_FILE"; then return 0; fi
    rm -f "$tmp"
    return 1
}

stage_move() {
    # Puts the new names' files beside the old ones. The old service doesn't
    # notice, and until the new one is enabled a restart of the machine starts
    # the old one.
    local old_env old_d new_d="${UNIT_FILE}.d" tmp f copied=() full="Nothing of ${FROM} was changed"
    old_env="$(env_of "$FROM")"; old_d="$(unit_of "$FROM").d"
    MOVE=staged
    [ ! -L "$old_env" ] || log "${old_env} is a link: its content goes into ${ENV_FILE}, and the file it names stays"
    tmp="$(mktemp "${CONFIG_DIR}/.winterflow-settings.$$.XXXXXX")" || die "cannot write to ${CONFIG_DIR}. ${full}"
    if ! { moved_env_file "$old_env" > "$tmp" && set_web_options "$tmp" "$old_env" && place_env "$tmp" "$ENV_FILE"; }; then
        rm -f "$tmp"
        die "could not write ${ENV_FILE}. ${full}"
    fi
    # What a run that was cut short was copying.
    rm -f "$new_d"/.winterflow.[0-9]*.??????
    for f in "$old_d"/*; do
        [ -e "$f" ] || continue
        if [ "${#copied[@]}" -eq 0 ]; then
            log "Carrying over the drop-ins in ${old_d}"
            mkdir -p "$new_d" || die "could not make ${new_d}. ${full}"
            copied=("$new_d" "$SYSTEMD_DIR")
        fi
        # In one step: a rerun refuses a drop-in that differs from the old one.
        tmp="$(mktemp "${new_d}/.winterflow.$$.XXXXXX")" && cp -pL "$f" "$tmp" && { sync "$tmp" 2>/dev/null || sync; } && mv -fT "$tmp" "${new_d}/${f##*/}" \
            || die "could not copy ${f}. ${full}"
        copied+=("${new_d}/${f##*/}")
    done
    put_program "$BINARY_SRC" "$BINARY_DEST" || die "could not write ${BINARY_DEST}. ${full}"
    place_unit || die "could not write ${UNIT_FILE}. ${full}"
    # A power cut must not leave empty files where whole ones are expected.
    sync "$ENV_FILE" "$BINARY_DEST" "$UNIT_FILE" ${copied[@]+"${copied[@]}"} 2>/dev/null || sync
    systemctl daemon-reload || die "systemctl daemon-reload failed. ${full}"
}

stop_from() {
    if systemctl is-enabled --quiet "$FROM" 2>/dev/null || systemctl is-active --quiet "$FROM"; then FROM_ON=1; fi
    MOVE=stopped
    log "Stopping ${FROM}"
    systemctl stop "$FROM" 2>/dev/null || ! systemctl is-active --quiet "$FROM" \
        || die "could not stop ${FROM}"
}

commit_move() {
    # From here on the server is the new service's, now and after a restart.
    systemctl enable "$SERVICE_NAME" || die "could not enable ${SERVICE_NAME}"
    # Of an agent that was uninstalled only the settings file may be left.
    [ ! -e "$(unit_of "$FROM")" ] || systemctl disable "$FROM" 2>/dev/null || die "could not disable ${FROM}"
    MOVE=""
}

clean_other() {
    # Removes what is left of the other name once this one works.
    local unit env
    if [ "$OTHER_THERE" -eq 1 ]; then
        unit="$(unit_of "$OTHER_NAME")"; env="$(env_of "$OTHER_NAME")"
        rm -rf "$unit" "${unit}.d"
        rm -f "$env"
        systemctl daemon-reload || true
        systemctl reset-failed "$OTHER_NAME" 2>/dev/null || true
        log "Removed the service ${OTHER_NAME} and ${env}"
        # The rotation policy is kept as it is, but for the name in its comment.
        [ ! -f "$JOURNAL_CONF" ] || sed -i "s/^\(# View: .* -u \)${OTHER_NAME} -f\$/\1${SERVICE_NAME} -f/" "$JOURNAL_CONF" || true
    fi
    if [ "$LAYOUT" = new ]; then
        put_link
    elif [ "$OTHER_THERE" -eq 1 ]; then
        rm -f "$(program_of "$OTHER_NAME")"
    fi
}

run_move() {
    # The whole move of an enrolled server. Cut short anywhere, it ends with
    # one service running: see on_exit for a signal or an error, and the order
    # of the steps for a power cut (docs/upgrading-local-control.md).
    local ui=""
    log "Moving this server from ${FROM} to ${SERVICE_NAME}; its apps keep running"
    stage_move
    if [ "$LAYOUT" = new ]; then
        ui="$ENV_FILE"
        echo
        if [ "$(ui_port "$ui")" -eq 0 ]; then
            ui=""
        elif [ -n "$(web_deciding_files "$UNIT_FILE" "$ui")" ]; then
            warn "the web UI's port or address is set in a drop-in, so whether it answers is not checked"
            ui=""
        else
            log "The server gets a web UI of its own on port $(ui_port "$ui"), which was not open before (--port 0 leaves it off)"
        fi
    fi
    stop_from
    if [ -n "$ui" ] && ui_taken "$ui"; then
        warn "port $(ui_port "$ui") is used by another program, so the server's own web UI can't open. The server runs without it; choose another port with WEB_PORT in ${ENV_FILE}"
        ui=""
    fi
    log "Starting ${SERVICE_NAME}"
    systemctl start "$SERVICE_NAME" || die "${SERVICE_NAME} did not start"
    came_up "$SERVICE_NAME" "$ui" || die "${SERVICE_NAME} did not come up"
    commit_move
    log "${SERVICE_NAME} is running"
}

undo_move() {
    # Called on the way out, when a move didn't get through: the old service
    # runs again, and what was put beside it goes.
    local i f lines
    [ -n "$MOVE" ] || return 0
    if [ "$MOVE" = stopped ]; then
        warn "the move to ${SERVICE_NAME} did not go through: putting ${FROM} back"
        # shellcheck disable=SC2046
        lines="$(timeout -k 5 20 $(journal_hint "$SERVICE_NAME") -n 20 --no-pager -q 2>/dev/null)"
        [ -z "$lines" ] || printf "The last lines of %s's log:\n%s\n" "$SERVICE_NAME" "$lines" >&2
        systemctl disable "$SERVICE_NAME" >/dev/null 2>&1
        systemctl stop "$SERVICE_NAME" >/dev/null 2>&1
        if [ "$FROM_ON" -eq 1 ]; then
            systemctl enable "$FROM" >/dev/null 2>&1
            systemctl reset-failed "$FROM" >/dev/null 2>&1
            systemctl start "$FROM" >/dev/null 2>&1
        fi
    fi
    rm -f "$UNIT_FILE" "$ENV_FILE"
    [ -z "$ENV_BACKUP" ] || rm -f "$ENV_BACKUP"
    for f in "$(unit_of "$FROM").d"/*; do rm -f "${UNIT_FILE}.d/${f##*/}"; done
    rm -f "${UNIT_FILE}.d"/.winterflow.[0-9]*.??????
    rmdir "${UNIT_FILE}.d" 2>/dev/null
    rm -f "$BINARY_DEST"
    [ "$LAYOUT" = new ] || put_link
    systemctl daemon-reload >/dev/null 2>&1
    if [ "$MOVE" = staged ]; then
        MOVE=""
        warn "the files written for ${SERVICE_NAME} were removed; ${FROM} was not touched"
        return 0
    fi
    MOVE=""
    if [ "$FROM_ON" -eq 0 ]; then
        warn "${FROM} is as it was before: installed, and not running"
        return 0
    fi
    for ((i = 0; i < 15; i++)); do
        if systemctl is-active --quiet "$FROM"; then
            warn "${FROM} is enabled and running again, with its own settings. The apps were not touched. Rerun this installer to try the move again."
            return 0
        fi
        sleep 1
    done
    warn "${FROM} IS NOT RUNNING. Its files are in place: start it with: sudo systemctl start ${FROM}"
    warn "and see why it stops with: sudo $(journal_hint "$FROM") -e"
}

# --- Enrollment ----------------------------------------------------------------

refuse_away() {
    # Stops for a server that was disconnected from Winterflow cloud when the
    # disk with its data isn't mounted. Nothing but the mark of its database,
    # which is beside the certificate, tells it from a connected one then.
    local n dir mark
    for n in winterflow winterflow-agent; do
        [ -f "$(env_of "$n")" ] || continue
        mark="$(env_path "$(env_of "$n")" HUB_CERT_DIR "${DATA_DIR}/certs")/database.mark"
        grep -qs '"state":"owned"' "$mark" || continue
        dir="$(env_path "$(env_of "$n")" AGENT_DATA_DIR data)"
        die "this server was disconnected from Winterflow cloud and has an owner (${mark}), but ${dir}/disconnected.json is not there. Nothing was changed. Check that the disk with ${dir} is mounted, then rerun. If that disk is gone for good, remove ${mark} and rerun with --reenroll to connect the server again."
    done
}

needs_enrollment() {
    ! agent_enrolled || [ "$REENROLL" -eq 1 ]
}

connect_server() {
    # Runs `winterflow connect` as root, which gives the files it makes the
    # folders' owner, and returns its exit code (0 enrolled, 2 gave up after 10
    # codes, 3 already enrolled, 1 other). Everything but the URL it takes from
    # the settings file. Its output (the code and instructions) goes straight
    # to the terminal: not captured, so it shows live, piped or not.
    local status=0 args=()
    if agent_enrolled || [ "$NEW_OWNER" -eq 1 ]; then args+=(--reenroll); fi
    [ "$NEW_OWNER" -eq 0 ] || args+=(--new-owner)
    [ "$NEW_KEY" -eq 0 ] || args+=(--new-key --yes)
    echo
    log "Connecting this machine with ${API_URL}"
    # In the background, since bash runs a trap only once the command in front
    # ended, and a code is waited for up to 100 minutes. A lost connection must
    # not cut it while it writes the certificate: end_connect ends it.
    CONNECT_BEFORE="${!-}"; CONNECT_STARTS=1
    (
        trap '' HUP
        exec env -u AGENT_DATA_DIR -u HUB_CERT_DIR -u DATABASE_URL "$BINARY_DEST" connect --no-restart-hint \
            --env-file "$ENV_FILE" --url "$API_URL" ${args[@]+"${args[@]}"} \
            --hostname "$(hostname 2>/dev/null || echo winterflow)"
    ) </dev/null &
    CONNECT_PID=$!
    CONNECT_STARTS=0
    wait "$CONNECT_PID" || status=$?
    CONNECT_PID=""
    return "$status"
}

forget_tunnel() {
    # The new enrollment is another server: the old one's connector goes, and
    # then the plain tunnel token it reads. tunnel.json stays (held ports).
    local f
    if remove_connector && [ ! -L "${AGENT_DIR}/tunnel" ]; then
        for f in "${AGENT_DIR}/tunnel/token" "${AGENT_DIR}/tunnel/".token-*; do
            [ -e "$f" ] || [ -L "$f" ] || continue
            # Docker makes a folder of a token file that is missing. What is
            # left is no reason to stop.
            rm -f "$f" 2>/dev/null || rmdir "$f" 2>/dev/null \
                || warn "could not remove ${f}, a leftover of the old tunnel; remove it by hand"
        done
    fi
}

cert_sum() {
    sha256sum 2>/dev/null < "${CERT_DIR}/agent.crt"
}

connect_new() {
    # Enrolls a server that runs as winterflow. The earlier certificate and
    # settings stay until the new ones are there, so a server whose code nobody
    # entered runs on as it was, without its recovery keys. However this ends
    # early, on_exit calls end_connect.
    local status=0 tmp old
    CERT_BEFORE="$(cert_sum)" || CERT_BEFORE=""
    if agent_enrolled; then HAD_CERT=1; fi
    CONNECTING=1
    # In a move the service is the old one, and stopped already.
    [ -n "$MOVE" ] || stop_unit
    if [ "$HAD_CERT" -eq 1 ]; then
        log "Connecting again: ${SERVICE_NAME} is stopped; agent.key stays, and the certificate until there is a new one"
        log "The server's recovery keys are deleted, so nobody is signed in to its own web UI any more"
    fi
    if [ "$HAD_CERT" -eq 1 ] || [ -z "$MOVE" ]; then
        forget_keys || die "could not remove the recovery keys of the earlier connection from ${AGENT_DIR}"
    fi
    # What an earlier enrollment left would stand against the new one.
    if grep -qE '^[[:space:]]*(HUB_HOST|HUB_PORT|AGENT_ID|WINTERFLOW_API_URL)[[:space:]]*=' "$ENV_FILE"; then
        old="${ENV_FILE}.old-$(date -u +%Y%m%dT%H%M%SZ)"
        # Only a whole copy may ever be put back.
        tmp="$(mktemp "${CONFIG_DIR}/.winterflow-settings.$$.XXXXXX")" && cp -p "$ENV_FILE" "$tmp" && mv -fT "$tmp" "$old" \
            || die "could not copy ${ENV_FILE}"
        ENV_BACKUP="$old"
        write_env_file drop || die "could not write ${ENV_FILE}"
    fi
    if [ "$NEW_OWNER" -eq 1 ]; then
        for old in "${AGENT_DIR}/console.sqlite" "$(agent_database "$ENV_FILE")"; do [ ! -s "$old" ] || HISTORY_BEFORE="$old"; done
    fi
    connect_server || status=$?
    if [ "$status" -eq 0 ]; then
        [ "$HAD_CERT" -eq 0 ] || forget_tunnel
        return 0
    fi
    case "$status" in
        2) warn "enrollment gave up: no code was entered in time." ;;
        *) warn "enrollment failed (exit ${status}); see the message above." ;;
    esac
    exit 1
}

end_connect() {
    # Called on the way out, when connecting didn't get through to a running
    # service: an error, no code, Ctrl-C or a lost connection. The server goes
    # on with the new connection if it has it, else with the earlier one.
    local i now keys
    [ "$CONNECTING" -eq 1 ] || return 0
    CONNECTING=0
    if [ "$CONNECT_STARTS" -eq 1 ] && [ "${!-}" != "$CONNECT_BEFORE" ]; then CONNECT_PID="${!-}"; fi
    if [ -n "$CONNECT_PID" ]; then
        # It may be storing the certificate, so it gets the time for it.
        kill -TERM "$CONNECT_PID" 2>/dev/null
        for ((i = 0; i < 150; i++)); do
            kill -0 "$CONNECT_PID" 2>/dev/null || break
            sleep 0.2
        done
        kill -KILL "$CONNECT_PID" 2>/dev/null
        wait "$CONNECT_PID" 2>/dev/null
    fi
    now="$(cert_sum)" || now=""
    if [ -n "$now" ] && [ "$now" != "$CERT_BEFORE" ]; then
        # connect writes this line last, so it may not have got there.
        if [ "$API_URL" != "$DEFAULT_API_URL" ] && [ -z "$(env_file_value "$ENV_FILE" WINTERFLOW_API_URL)" ]; then
            printf '\nWINTERFLOW_API_URL=%s\n' "$API_URL" >> "$ENV_FILE" || warn "could not add WINTERFLOW_API_URL=${API_URL} to ${ENV_FILE}; do it by hand"
        fi
        [ "$HAD_CERT" -eq 0 ] || forget_tunnel
        systemctl enable "$SERVICE_NAME" 2>/dev/null
        if [ -n "$MOVE" ]; then
            # The old service has no use for the new certificate.
            [ ! -e "$(unit_of "$FROM")" ] || systemctl disable "$FROM" 2>/dev/null
            MOVE=""
        fi
        systemctl restart "$SERVICE_NAME"
        say_running "this server got its new certificate before this installer ended, so it is connected: ${SERVICE_NAME} is enabled and runs with the new connection. Rerun this installer to finish"
        return 0
    fi
    # Before a service runs again, which makes a new one.
    if [ -n "$HISTORY_BEFORE" ] && [ ! -e "$HISTORY_BEFORE" ]; then
        warn "the code was entered, so --new-owner has deleted this server's history already (${HISTORY_BEFORE} and its copies): it is gone, and the server goes on without it"
    fi
    if [ -n "$MOVE" ]; then
        return 0 # undo_move brings the old service back
    elif [ "$HAD_CERT" -eq 1 ]; then
        settings_back
        systemctl enable "$SERVICE_NAME" 2>/dev/null
        systemctl restart "$SERVICE_NAME"
        keys="without recovery keys; make one with: sudo ${BINARY_DEST} recovery-key"
        [ ! -e "${AGENT_DIR}/recovery-keys.json" ] || keys="and its recovery keys"
        say_running "this server was not connected again: ${SERVICE_NAME} runs again with its earlier connection, ${keys}"
        warn "rerun this installer with --reenroll to get a new code"
    else
        settings_back
        warn "this server was not connected: ${SERVICE_NAME} is installed but disabled and stopped; rerun this installer to get a new code"
    fi
}

settings_back() {
    # What they say about the earlier connection counts until there is a new one.
    [ -z "$ENV_BACKUP" ] || mv -fT "$ENV_BACKUP" "$ENV_FILE" || warn "could not put ${ENV_BACKUP} back as ${ENV_FILE}; do it by hand"
}

say_running() {
    # say_running TEXT: TEXT, if the service runs.
    if systemctl is-active --quiet "$SERVICE_NAME"; then warn "$1"; return 0; fi
    warn "${SERVICE_NAME} IS NOT RUNNING. Start it with: sudo systemctl start ${SERVICE_NAME}"
    warn "and see why it stops with: sudo $(journal_hint "$SERVICE_NAME") -e"
}

enroll_agent() {
    # Runs `winterflow-agent enroll` as the service user and returns its exit
    # code (0 enrolled, 2 gave up after 10 codes, 3 already enrolled, 1 other).
    # Its output (the code and instructions) goes straight to the terminal:
    # not captured, so it shows live, piped or not. Writes ENROLL_ENV; merging
    # it into agent.env is a separate step (write_env_file). It also writes
    # ${AGENT_DIR}/hub.json (the hub and the hub certificates the API trusts).
    # The key that is there stays, unless --new-key (the installer has asked).
    local status=0 more=()
    [ "$NEW_KEY" -eq 0 ] || more=(--new-key --yes)
    [ "$NEW_OWNER" -eq 0 ] || more+=(--reenroll --new-owner --database "$OWNER_DB")
    ENROLL_ENV="${CERT_DIR}/enroll.env"
    rm -f "$ENROLL_ENV"
    echo
    log "Enrolling this machine with ${API_URL}"
    run_as_service_user "$BINARY_DEST" enroll \
        --url "$API_URL" --cert-dir "$CERT_DIR" --env-out "$ENROLL_ENV" \
        --data-dir "$AGENT_DIR" ${more[@]+"${more[@]}"} \
        --hostname "$(hostname 2>/dev/null || echo winterflow-agent)" </dev/null || status=$?
    return "$status"
}

stop_unit() {
    systemctl disable --now "$SERVICE_NAME" 2>/dev/null || true
}

forget_keys() {
    # The recovery keys are the old connection's, and without one no sign-in
    # works. Enrolling removes them too, but not in earlier releases (--version).
    rm -f "${AGENT_DIR}/recovery-keys.json"
}

set_aside_enrollment() {
    # --reenroll: stop the agent, move its certificate and CA aside (never the
    # key: it opens the secrets stored here, and enroll uses it again), move
    # hub.json aside (the hub the API last moved the old server to; it would
    # override the new enrollment's HUB_HOST/HUB_PORT) and drop the
    # enrollment lines from agent.env (a copy of the old file is kept beside
    # it, root-only), so the enrollment below runs as on a fresh machine.
    # Every step but the tunnel's leftovers is checked: callers run it in a
    # condition.
    local ts f
    ts="$(date -u +%Y%m%dT%H%M%SZ)" || return 1
    log "Re-enrolling: stopping ${SERVICE_NAME}; the old enrollment is kept as *.old-${ts}, agent.key stays"
    log "The server's recovery keys are deleted, so nobody is signed in to its local UI any more"
    stop_unit
    forget_tunnel
    forget_keys || return 1
    for f in agent.crt ca.crt; do
        if [ -e "${CERT_DIR}/${f}" ]; then
            mv -f "${CERT_DIR}/${f}" "${CERT_DIR}/${f}.old-${ts}" || return 1
        fi
    done
    if [ -e "${AGENT_DIR}/hub.json" ]; then
        mv -f "${AGENT_DIR}/hub.json" "${AGENT_DIR}/hub.json.old-${ts}" || return 1
    fi
    if [ -f "$ENV_FILE" ]; then
        cp -p "$ENV_FILE" "${ENV_FILE}.old-${ts}" || return 1
        write_env_file "" || return 1
    fi
}

enroll_old() {
    # Enrolls a winterflow-agent of an earlier release: the same steps those
    # releases were installed with.
    local enroll_status=0
    if [ "$REENROLL" -eq 1 ] && agent_enrolled; then
        if ! set_aside_enrollment; then
            stop_unit
            die "could not set the old enrollment aside in ${CERT_DIR} / ${ENV_FILE}; ${SERVICE_NAME} is disabled and stopped"
        fi
    elif ! agent_enrolled; then
        # Without its certificate an agent may still run, and have keys.
        stop_unit
        forget_keys || die "could not remove the recovery keys of the earlier connection from ${AGENT_DIR}; ${SERVICE_NAME} is installed but disabled and stopped"
    fi
    if ! have_privdrop; then
        stop_unit
        die "runuser or setpriv (util-linux) is required to enroll as '${SERVICE_USER}'; ${SERVICE_NAME} is installed but disabled and stopped"
    fi
    if { ! has_key || unclaimed_key; } && ! release_keeps_key; then MAKES_KEY=1; fi
    enroll_agent || enroll_status=$?
    case "$enroll_status" in
        0)
            if ! write_env_file "$ENROLL_ENV"; then
                rm -f "$ENROLL_ENV"
                stop_unit
                warn "could not store the enrollment result in ${ENV_FILE}"
                warn "${SERVICE_NAME} is installed but disabled and stopped; rerun this installer with --reenroll"
                exit 1
            fi
            rm -f "$ENROLL_ENV"
            ;;
        2)
            rm -f "$ENROLL_ENV"
            stop_unit
            warn "enrollment gave up: no code was entered in time."
            warn "${SERVICE_NAME} is installed but disabled and stopped; rerun this installer to get a new code"
            exit 1
            ;;
        *)
            rm -f "$ENROLL_ENV"
            stop_unit
            warn "enrollment failed (exit ${enroll_status}); see the message above."
            warn "${SERVICE_NAME} is installed but disabled and stopped; fix the cause and rerun this installer"
            exit 1
            ;;
    esac
}

refuse_unsure_purge() {
    # refuse_unsure_purge OURS BESIDE UNSURE LEFT: --purge deletes data only when
    # everything there is says that it is a connected server's. What a
    # standalone may have left is not this script's to delete. LEFT: the server
    # was connected and then disconnected; its certificate is its own since.
    local env found="" real="$4" why="" f n db own=$'\n'
    env="$(env_of winterflow)"
    if [ "$3" -eq 1 ]; then
        why="${env} doesn't say that winterflow is connected, but there is $(some_of "$(connection_traces "$env")")"
    elif [ "$2" -eq 1 ] || no_files "$DATA_DIR"; then
        return 0 # only the agent's own files go, or none are there
    elif [ -z "$1" ]; then
        why="no settings file says whose data is in ${DATA_DIR}"
    fi
    if [ -z "$why" ] && [[ " $1 " == *" winterflow "* ]]; then
        found="$(connection_traces "$env")"
        ! grep -qE '/(hub\.json|agent\.crt|ca\.crt)$' <<<"$found" || real=1
        if [ ! -s "$env" ]; then
            why="${env} is missing or empty, but there is $(some_of "$found")"
        elif ! grep -qF "${env} (CLOUD_CONNECTED)" <<<"$found" && ! { grep -q '/hub\.json$' <<<"$found" && grep -q '/agent\.crt$' <<<"$found" && env_connected "$env"; }; then
            why="${env} doesn't say that this server is connected, but there is $(some_of "$found")"
        elif [ "$real" -eq 0 ] && [ -n "$(env_file_value "$env" ENCRYPTION_KEY)$(env_file_value "$env" JWT_SECRET)" ]; then
            why="${env} says that this server is connected, but it has a standalone's ENCRYPTION_KEY, and there is no hub.json or certificate of a connection"
        fi
    elif [ -z "$why" ] && [ ! -s "$(env_of winterflow-agent)" ]; then
        why="$(env_of winterflow-agent) is missing or empty"
    fi
    if [ -z "$why" ]; then
        for n in $1; do
            # Connected under either name; "winterflow" alone may be a standalone.
            if [ "$n" = winterflow ] && [ "$real" -eq 0 ]; then continue; fi
            db="$(named_database "$(env_of "$n")")" && own="${own}$(realpath -m "$db")"$'\n'
        done
        while IFS= read -r f; do
            case "${f##*/}" in
                '') ;;
                agent.crt) ! self_made "$f" || { [ "$4" -eq 1 ] && [ "${f%/*}" = "${CERT_DIR%/}" ]; } || why="${f} is a standalone's" ;;
                database.mark) [ "${f%/*}" = "${CERT_DIR%/}" ] || why="${f} is a standalone's" ;;
                *)
                    # With its copies. One that was a standalone first has its key.
                    db="$(realpath -m "${f%/*}")/winterflow.sqlite"
                    if [[ "$own" != *$'\n'"$db"$'\n'* ]] && { [ "$real" -eq 0 ] || [ -z "$(env_file_value "$env" ENCRYPTION_KEY)$(env_file_value "$env" JWT_SECRET)" ]; }; then
                        why="${f} may be a standalone's database: the settings (DATABASE_URL) don't name it as this server's"
                    fi ;;
            esac
        done <<<"$(find "${DATA_DIR}/" -maxdepth 4 \( -name apps-data -o -name apps \) -prune -o \( -name agent.crt -o -name database.mark -o -name 'winterflow.sqlite*' -size +0 \) -print 2>/dev/null)"
    fi
    [ -z "$why" ] || die "${why}. So this script can't tell whether the data is a connected server's or a standalone's. Nothing was removed. --uninstall removes the service and keeps all files. If you don't need them, delete ${CONFIG_DIR} and ${DATA_DIR} by hand."
}

uninstall() {
    # Removes this script's services under either name. A standalone server on
    # the machine is install.sh's and stays.
    local n unit ours="" foreign="" beside=0 kept="" f="" bins="" connector=0 unsure=0 left=0 db="" standalone="" user=()
    KIND_NEW="$(install_kind winterflow)"; KIND_OLD="$(install_kind winterflow-agent)"
    for n in winterflow winterflow-agent; do
        case "$([ "$n" = winterflow ] && echo "$KIND_NEW" || echo "$KIND_OLD")" in
            agent)      ours="${ours:+${ours} }${n}" ;;
            unsure)
                # Beside the agent of an earlier release it is not this one's.
                if [ "$KIND_OLD" = agent ]; then beside=1; unsure=1; else ours="${ours:+${ours} }${n}"; fi ;;
            standalone) beside=1 ;;
            foreign)    foreign="${foreign:+${foreign} and }${n}" ;;
            unread)     die "cannot read $(env_of "$n"), so what is installed here can't be told. Nothing was changed. Run this as root (sudo)." ;;
        esac
    done
    if [ -z "$ours" ]; then
        [ -z "$foreign" ] || die "the service ${foreign} was not written by this installer. Nothing was changed. Remove it with what installed it (ship, for one)."
        [ "$beside" -eq 0 ] || die "only a standalone winterflow is installed here, no winterflow-agent and no server connected to a control plane. Nothing was changed. Remove the standalone with: install.sh --uninstall"
    fi
    # Ship's winterflow, for one, has the same settings and data folders.
    [ "$PURGE" -eq 0 ] || [ -z "$foreign" ] \
        || die "the service ${foreign} was not written by this installer, and may keep its data in the same folders: --purge could delete its database, keys and apps. Nothing was changed. Use --uninstall, which removes ${ours} and keeps all files, or remove ${foreign} first with what installed it (ship, for one)."
    for n in $ours; do
        use_folders "$(env_of "$n")"
        ! env_disconnected "$(env_of "$n")" || left=1
    done
    if [ "$ours" = winterflow ] && [ ! -e "$(env_of winterflow)" ]; then found_folders || true; fi
    if [ "$USER_EXPLICIT" -eq 0 ]; then
        for n in $ours; do
            kept="$(installed_user "$n" "$(unit_of "$n")")"
            [ -z "$kept" ] || SERVICE_USER="$kept"
        done
        validate_user_name "$SERVICE_USER"
    fi
    if [ "$PURGE" -eq 1 ] && [ "$beside" -eq 0 ]; then
        ! user_goes "$SERVICE_USER" || user=("User=${SERVICE_USER}")
        kept="$(units_using "winterflow winterflow-agent" "$DATA_DIR" ${user[@]+"${user[@]}"} | tr '\n' ' ')"
        [ -z "$kept" ] || die "other services on this machine use ${DATA_DIR} or the user '${SERVICE_USER}': ${kept% }. --purge would delete what is theirs. Nothing was changed. Use --uninstall, which keeps all files, or remove those services first."
    fi
    [ "$PURGE" -eq 0 ] || refuse_unsure_purge "$ours" "$beside" "$unsure" "$left"
    # There is one connector container on a machine. Beside another server it
    # may be that one's, unless this server has the token it runs with.
    if { [ "$beside" -eq 0 ] && [ -z "$foreign" ]; } || [ -e "${AGENT_DIR}/tunnel/token" ]; then connector=1; fi
    for n in ${ours:-winterflow winterflow-agent}; do kept="$(env_of "$n")"; f="${f:+${f}, }${kept}"; done
    if [ "$DRY_RUN" -eq 1 ]; then
        log "Dry run: would stop and remove the ${ours:-winterflow} service and program, changing nothing now."
        [ "$PURGE" -eq 0 ] || echo "Would also delete ${f}, the certificate, the server's data and the service user."
        [ "$connector" -eq 0 ] || remove_connector || true
        exit 0
    fi
    if [ "$PURGE" -eq 1 ]; then
        # Piped stdin means the confirm below cannot actually ask anyone —
        # never let an irreversible purge default to yes.
        if [ "$ASSUME_YES" -eq 0 ] && [ ! -t 0 ]; then
            die "refusing to purge without a terminal to confirm on; rerun with --yes to proceed"
        fi
        echo "This will PERMANENTLY delete ${f}, ${AGENT_DIR} (the server's"
        echo "certificate, history, deployed app repos, backups state) and the"
        echo "'${SERVICE_USER}' user, if it is a dedicated service account."
        [ "$left" -eq 0 ] || echo "The owner's account, its password and the encryption key go with them."
        echo "Running app containers are NOT stopped; stop them first if needed."
        [ "$left" -eq 1 ] || echo "The server stays listed in the web UI until you remove it there."
        confirm "Purge everything?" || die "aborted"
    fi
    for n in $ours; do
        log "Uninstalling ${n} service"
        systemctl disable --now "$n" 2>/dev/null || true
    done
    if [ "$connector" -eq 1 ]; then
        remove_connector || true # it has said why
    else
        log "A container winterflow-cloudflared, if there is one, stays: it may be the other Winterflow's here."
    fi
    for n in $ours; do
        unit="$(unit_of "$n")"
        rm -f "$unit"
        [ "$PURGE" -eq 0 ] || rm -rf "${unit}.d"
        bins="${bins:+${bins} }${n}"
    done
    for n in $bins; do rm -f "$(program_of "$n")"; done
    # The old name's link goes with the program it names.
    if [ "$(readlink "$(program_of winterflow-agent)" 2>/dev/null)" = winterflow ] && [ ! -e "$(program_of winterflow)" ]; then
        rm -f "$(program_of winterflow-agent)"
    fi
    systemctl daemon-reload
    log "Removed service and binary."
    if [ "$PURGE" -eq 0 ]; then
        log "Kept: ${f}, ${AGENT_DIR} (certificate: ${CERT_DIR}), logs, and the '${SERVICE_USER}' user."
        log "To remove them too, rerun with --purge."
        exit 0
    fi
    for n in $ours; do db="$(named_database "$(env_of "$n")" link)" && break || db=""; done
    for n in ${ours:-winterflow winterflow-agent}; do rm -f "$(env_of "$n")" "$(env_of "$n")".old-*; done
    # A run that was killed leaves the settings it was writing.
    rm -f "$UNCLAIMED_KEY" "$CONFIG_DIR"/.winterflow-settings.[0-9]*.??????
    if [ "$beside" -eq 1 ]; then
        # A standalone install shares these directories: leave its
        # config, data and user alone, remove only the agent's files.
        warn "$(env_of winterflow) exists (standalone install): keeping ${DATA_DIR} and the '${SERVICE_USER}' user, removing only the agent's certificate, recovery keys and, where its settings name one of its own, database"
        if [ "$CERT_DIR" = "$(env_path "$(env_of winterflow)" HUB_CERT_DIR data/hub-certs)" ]; then
            warn "keeping ${CERT_DIR}: the standalone's key is there too"
        else
            rm -rf "$CERT_DIR"
        fi
        if there "$AGENT_DIR" && [ "$AGENT_DIR" != "$(env_path "$(env_of winterflow)" AGENT_DATA_DIR data)" ]; then
            (enter_folder "$AGENT_DIR" && rm -f recovery-keys.json recovery-keys.lock console.sqlite* hub.json hub.json.old-* serve.lock disconnect.lock \
                disconnected.json disconnected.failed .disconnected-*.tmp encryption.key database-copy.request database-copy.answer .database-copy-*.tmp) \
                || warn "could not delete the agent's recovery keys, hub.json, encryption key and locks in ${AGENT_DIR}, or it is a link or in a folder behind one. Delete them by hand if they are the agent's."
        fi
        if [ -n "$db" ] && standalone="$(standalone_database "$(env_of winterflow)")"; then purge_database "$db" "$standalone"; else database_stays; fi
        log "Purged the agent's config and certificate."
        exit 0
    fi
    rmdir "$CONFIG_DIR" 2>/dev/null || true
    rm -rf "$DATA_DIR"
    for f in "$AGENT_DIR" "$CERT_DIR" ${db:+"$db"}; do
        [ ! -e "$f" ] || warn "${f} is outside ${DATA_DIR} and was kept; remove it by hand"
    done
    if user_goes "$SERVICE_USER"; then
        userdel "$SERVICE_USER" 2>/dev/null || warn "could not delete user '${SERVICE_USER}'; remove it manually"
    elif id "$SERVICE_USER" >/dev/null 2>&1; then
        warn "keeping user '${SERVICE_USER}' (uid $(id -u "$SERVICE_USER")): looks like a login account, not a dedicated service user"
    fi
    log "Purged the server's config, certificate, and data."
    exit 0
}

keep_user() {
    # keep_user NAME: a rerun runs the service as the user it has, whose files
    # the server's are.
    local kept owner
    kept="$(installed_user "$1" "$(unit_of "$1")")"
    [ -n "$kept" ] || return 0
    if [ "$USER_EXPLICIT" -eq 0 ]; then
        SERVICE_USER="$kept"; USER_EXPLICIT=1
        validate_user_name "$SERVICE_USER"
    elif [ "$SERVICE_USER" != "$kept" ] && agent_enrolled; then
        owner="$(stat -Lc %U "${CERT_DIR}/agent.crt" 2>/dev/null)" || owner=""
        [ "$owner" = "$SERVICE_USER" ] \
            || die "${1} runs as ${kept}, and its files are that user's: as ${SERVICE_USER} it could not read them. Nothing was changed. Rerun without --user, or give ${AGENT_DIR} and ${CERT_DIR} to ${SERVICE_USER} first."
    fi
    resolve_group
}

print_plan() {
    # The --dry-run output: what a run with these options would write and do.
    local new_key="" new_owner="" plan_env="$ENV_FILE" cmd
    log "Dry run: printing generated files, changing nothing."
    echo
    echo "### ${ENV_FILE}"
    if [ -n "$FROM" ]; then
        moved_env_file "$(env_of "$FROM")" | grep -vE '^[[:space:]]*(#|$)' | sed -E 's/^([^=]*(SECRET|PASSWORD|TOKEN|KEY)[^=]*)=.*/\1=(hidden)/I'
    elif [ -f "$ENV_FILE" ]; then
        echo "# kept as it is, with CLOUD_CONNECTED=true"
        render_env_file
    else
        render_env_file
        [ -z "$WEB_PORT" ] || echo "WEB_PORT=${WEB_PORT}"
        [ -z "$WEB_LISTEN_ADDR" ] || echo "WEB_LISTEN_ADDR=${WEB_LISTEN_ADDR}"
    fi
    if [ "$LAYOUT" = old ]; then echo "# HUB_HOST, HUB_PORT, AGENT_ID and WINTERFLOW_API_URL are added by enrollment"; fi
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        echo
        echo "### ${JOURNAL_CONF}"
        render_journald_conf
    else
        warn "systemd ${sysd_ver:-unknown} < 245: no journal namespace; logs go to the shared system journal"
    fi
    echo
    echo "### ${UNIT_FILE}"
    render_unit
    echo
    echo "### download"
    if [ -n "$BINARY_SRC" ]; then
        echo "binary: ${BINARY_SRC}"
    else
        echo "asset: $(release_asset_name) (installed as ${BINARY_DEST})"
        echo "a release from before the server's own web UI: asset $(ASSET=agent; release_asset_name), installed as winterflow-agent"
    fi
    if [ -n "$FROM" ]; then
        echo
        echo "### move from ${FROM} to ${SERVICE_NAME}"
        echo "1. the files above are written beside those of ${FROM}$([ -z "$(ls "$(unit_of "$FROM").d" 2>/dev/null)" ] || echo ", and its drop-ins are copied")"
        echo "2. ${FROM} is stopped"
        echo "3. ${SERVICE_NAME} is started, and has to stay up$([ "$LAYOUT" = old ] || echo " and answer on its web UI's port")"
        echo "4. ${SERVICE_NAME} is enabled and ${FROM} disabled; $(unit_of "$FROM") and $(env_of "$FROM") are removed"
        echo "if step 3 fails, ${FROM} is enabled and started again and the files of step 1 are removed"
        plan_env="$(env_of "$FROM")"
    fi
    echo
    echo "### enrollment"
    [ "$NEW_KEY" -eq 0 ] || new_key=" --new-key --yes"
    [ "$NEW_OWNER" -eq 0 ] || new_owner=" --new-owner"
    if [ "$LAYOUT" = new ]; then
        cmd="winterflow connect --env-file ${ENV_FILE} --url ${API_URL}"
        if agent_enrolled && [ "$REENROLL" -eq 1 ]; then
            echo "re-enroll: ${SERVICE_NAME} is stopped; agent.key stays, and the history; the recovery keys"
            echo "(${AGENT_DIR}/recovery-keys.json) are deleted, then:"
            echo "${cmd} --reenroll${new_owner}${new_key}"
            [ -z "$new_owner" ] || echo "once the code is entered, the history of the earlier owner (the database and its copies) is deleted"
            echo "the certificate is replaced once the code is entered; until then the earlier one stays, and"
            echo "${SERVICE_NAME} is started with it again when no code is entered"
            if remove_connector; then
                echo "once the code is entered, the old tunnel token (${AGENT_DIR}/tunnel/token) is deleted"
            fi
        elif agent_enrolled; then
            echo "already enrolled: ${CERT_DIR}/agent.crt exists, enrollment is skipped"
            [ -n "$FROM" ] || echo "the program and unit are refreshed and ${SERVICE_NAME} is restarted"
            echo "to enroll again (after removing the server in Winterflow), rerun with --reenroll"
        else
            if [ -e "${AGENT_DIR}/recovery-keys.json" ]; then
                echo "${SERVICE_NAME} is stopped; the recovery keys (${AGENT_DIR}/recovery-keys.json) are deleted, then:"
            fi
            [ -z "$new_owner" ] || new_owner=" --reenroll${new_owner}"
            echo "${cmd}${new_owner}"
            echo "on success ${SERVICE_NAME} is enabled and started as '${SERVICE_USER}'"
        fi
        echo
        echo "### the server's own web UI"
        if [ -f "$plan_env" ]; then
            render_ui_notice "$plan_env" "$(web_deciding_files "$(unit_of "$(basename "${FROM:-$SERVICE_NAME}")")" "$plan_env")" ""
        else
            echo "port ${WEB_PORT:-$DEFAULT_UI_PORT}, address ${WEB_LISTEN_ADDR:-every one of this machine}"
        fi
        return 0
    fi
    cmd="winterflow-agent enroll --url ${API_URL} --cert-dir ${CERT_DIR} --env-out <temp file> --data-dir ${AGENT_DIR}${new_key}"
    [ -z "$new_owner" ] || cmd="${cmd} --reenroll --new-owner --database $(agent_database "$plan_env" || echo "<not known>")"
    if agent_enrolled && [ "$REENROLL" -eq 1 ]; then
        echo "re-enroll: ${SERVICE_NAME} is stopped; agent.key stays; agent.crt, ca.crt, hub.json and the"
        echo "HUB_HOST/HUB_PORT/AGENT_ID/WINTERFLOW_API_URL lines of ${ENV_FILE} are"
        echo "set aside as *.old-<timestamp>; the recovery keys (${AGENT_DIR}/recovery-keys.json) are deleted, then:"
        if remove_connector; then
            echo "delete the old tunnel token (${AGENT_DIR}/tunnel/token), then:"
        fi
        echo "$cmd"
        echo "run as '${SERVICE_USER}'; on success ${SERVICE_NAME} is enabled and started"
    elif agent_enrolled; then
        echo "already enrolled: ${CERT_DIR}/agent.crt exists, enrollment is skipped"
        echo "the binary and unit are refreshed and ${SERVICE_NAME} is restarted"
        echo "to enroll again (after removing the server in Winterflow), rerun with --reenroll"
    else
        if [ -e "${AGENT_DIR}/recovery-keys.json" ]; then
            echo "${SERVICE_NAME} is stopped; the recovery keys (${AGENT_DIR}/recovery-keys.json) are deleted, then:"
        fi
        echo "$cmd"
        echo "run as '${SERVICE_USER}'; on success ${SERVICE_NAME} is enabled and started"
    fi
}

plan_install() {
    # What is there and what this run does with it, for the layout at hand.
    # Stops, with nothing changed, where it can't.
    local this
    find_move
    OTHER_THERE=0
    if [ "$LAYOUT" = new ]; then this="$KIND_OLD"; else this="$KIND_NEW"; fi
    if [ "$this" = agent ]; then OTHER_THERE=1; fi
    use_folders "$(env_of "${FROM:-$SERVICE_NAME}")"
    # An older release finds its hub by the settings only.
    [ "$FOUND" -eq 0 ] || [ "$LAYOUT" = new ] \
        || die "$(env_of "${FROM:-$SERVICE_NAME}") is empty or cut, and this older release can't do without what it said. Nothing was changed. Put that file back as it was, or install a newer release."
    [ -z "$FROM" ] || check_move
    check_folders
    check_database_line
    keep_user "${FROM:-$SERVICE_NAME}"
    if [ "$LAYOUT" = old ] && [ -n "${WEB_PORT}${WEB_LISTEN_ADDR}" ]; then
        die "--port and --listen are for the server's own web UI, which this release doesn't have under the name winterflow-agent. Nothing was changed. Rerun without them, or install a newer release."
    fi
}

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --url)        API_URL="${2:?--url needs a value}"; URL_EXPLICIT=1; shift 2 ;;
            --port)       WEB_PORT="$(plain_number "${2:?--port needs a value}")"; shift 2
                          [[ "$WEB_PORT" =~ ^[0-9]{1,5}$ ]] && [ "$WEB_PORT" -le 65535 ] \
                              || die "--port needs a port from 1 to 65535, or 0 for no web UI, got: ${WEB_PORT}" ;;
            --listen)     WEB_LISTEN_ADDR="${2:?--listen needs an address}"
                          is_ip "$2" || die "--listen needs an IPv4 or IPv6 address, got: $2"
                          shift 2 ;;
            --binary)     BINARY_SRC="${2:?--binary needs a path}"
                          # A bare name would be looked up in PATH when it is run.
                          case "$BINARY_SRC" in /*) ;; *) BINARY_SRC="${PWD}/${BINARY_SRC}" ;; esac
                          shift 2 ;;
            --version)    RELEASE_VERSION="${2:?--version needs a tag}"; shift 2 ;;
            --user)       SERVICE_USER="${2:?--user needs a name}"; USER_EXPLICIT=1; shift 2 ;;
            --cpu-quota)  CPU_QUOTA="${2:?--cpu-quota needs a value}"; shift 2 ;;
            --memory-max) MEMORY_MAX="${2:?--memory-max needs a value}"; shift 2 ;;
            --yes)        ASSUME_YES=1; shift ;;
            --dry-run)    DRY_RUN=1; shift ;;
            --uninstall)  UNINSTALL=1; shift ;;
            --purge)      UNINSTALL=1; PURGE=1; shift ;;
            --reenroll)   REENROLL=1; shift ;;
            --new-key)    NEW_KEY=1; shift ;;
            --new-owner)  NEW_OWNER=1; shift ;;
            -h|--help)    usage; exit 0 ;;
            *) die "unknown option: $1 (see --help)" ;;
        esac
    done

    [ "$NEW_KEY" -eq 0 ] || [ "$REENROLL" -eq 1 ] || die "--new-key goes with --reenroll"
    [ "$NEW_OWNER" -eq 0 ] || [ "$REENROLL" -eq 1 ] || die "--new-owner goes with --reenroll"
    validate_user_name "$SERVICE_USER"
    resolve_group
    is_valid_api_url "$API_URL" || die "--url must be an https:// URL (http:// only for localhost), got: ${API_URL}"
    API_URL="${API_URL%/}"

    if [ -z "$CPU_QUOTA" ]; then
        CPU_QUOTA="$(default_cpu_quota)"
    fi
    case "$CPU_QUOTA" in
        ''|*[!0-9]*) die "--cpu-quota must be a number (percent), got: ${CPU_QUOTA}" ;;
    esac

    if [ -z "$MEMORY_MAX" ]; then
        MEMORY_MAX="$(default_memory_max)"
    fi

    if [ "$DRY_RUN" -eq 0 ]; then
        [ "$(id -u)" -eq 0 ] || die "must run as root (try: sudo $0)"
        command -v systemctl >/dev/null 2>&1 || die "systemd is required (systemctl not found)"
    fi

    if [ "$UNINSTALL" -eq 1 ]; then uninstall; fi

    local disconnected=0
    if find_disconnected; then
        disconnected=1
        [ "$REENROLL" -eq 0 ] || die "Connecting a server that is already in use is not available yet. Nothing was changed."
    else
        refuse_others
        refuse_away
    fi

    # Journald namespaces (LogNamespace=) need systemd >= 245. Older systems fall
    # back to the shared system journal (still rotated by global journald policy).
    sysd_ver="$(systemctl --version 2>/dev/null | awk 'NR==1{print $2; exit}')"
    if [ -n "${sysd_ver:-}" ] && [ "$sysd_ver" -ge 245 ] 2>/dev/null; then
        HAS_LOG_NAMESPACE=1
    fi

    if [ "$disconnected" -eq 1 ]; then
        update_disconnected get_same_program
        [ -z "$WEB_PORT" ] || warn "--port ${WEB_PORT} is not applied: ${ENV_FILE} is kept; set WEB_PORT there and restart the service"
        [ -z "$WEB_LISTEN_ADDR" ] || warn "--listen ${WEB_LISTEN_ADDR} is not applied: ${ENV_FILE} is kept; set WEB_LISTEN_ADDR there and restart the service"
        exit 0
    fi

    # --- Dry run --------------------------------------------------------------

    if [ "$DRY_RUN" -eq 1 ]; then
        if [ -f "$BINARY_SRC" ]; then
            check_program "$BINARY_SRC"
            use_layout "$(program_layout "$BINARY_SRC")"
        fi
        plan_install
        print_plan
        exit 0
    fi

    # Ask before anything changes, and never let a run without a terminal
    # default to yes.
    if [ "$NEW_KEY" -eq 1 ] && [ "$ASSUME_YES" -eq 0 ]; then
        [ -t 0 ] || die "--new-key makes the secrets stored on this machine unreadable; to do that without a terminal to confirm on, rerun with --yes"
        echo "With a new key the secrets stored on this machine (of its apps and storages,"
        echo "and the shared ones) can't be read any more: they have to be entered again."
        echo "The old key is kept as agent.key.old-<timestamp>."
        prompt_read "Make a new key? [y/N] " || true
        case "$REPLY" in [yY]|[yY][eE][sS]) ;; *) die "aborted; nothing was changed" ;; esac
    fi

    # --- Piped install is non-interactive -------------------------------------

    # curl | sudo bash cannot prompt (see prompt_read); say what will happen
    # instead of silently choosing, and how to choose differently.
    if [ ! -t 0 ] && [ "$ASSUME_YES" -eq 0 ]; then
        echo
        log "Piped install (no terminal on stdin): using defaults, no questions."
        echo "    control plane ${API_URL}, service user '${SERVICE_USER}' (an installed service keeps its own), Docker installed if missing"
        echo
        echo "    To customize:            ... | sudo bash -s -- --url https://api.example.com --user me"
        echo "    For interactive prompts: curl -fsSLO https://raw.githubusercontent.com/${GITHUB_REPO}/main/scripts/install-agent.sh"
        echo "                             sudo bash install-agent.sh"
        echo
        ASSUME_YES=1
    fi

    # --- Preflight ------------------------------------------------------------

    # Everything that can refuse this run goes before Docker, which may get
    # installed or restarted.
    get_program
    plan_install
    refuse_restore "${FROM:-$SERVICE_NAME}"
    if [ "$LAYOUT" = old ] && needs_enrollment && needs_key && ! release_keeps_key; then
        local this="the latest one so far"
        if [ -n "$RELEASE_VERSION" ]; then this="$RELEASE_VERSION"; fi
        if [ -z "$WORK_DIR" ]; then this="this binary, ${BINARY_SRC}"; fi
        die "this release of the agent replaces the key in ${CERT_DIR} when it enrolls, and the secrets stored on this machine could not be read any more. Nothing was changed. Enrolling this machine needs a newer release than ${this}"
    fi
    if [ "$NEW_OWNER" -eq 1 ]; then
        release_forgets_owner || die "this release can't delete the history of a server's earlier owner. Nothing was changed. --new-owner needs a newer release"
        [ "$LAYOUT" = new ] || OWNER_DB="$(agent_database "$(env_of "${FROM:-$SERVICE_NAME}")")" \
            || die "$(env_of "${FROM:-$SERVICE_NAME}") (DATABASE_URL) doesn't say which file the server's database is, so --new-owner can't delete it. Nothing was changed. Correct that line, then rerun"
        check_owner_database
    fi
    if [ "$LAYOUT" = new ] && ! needs_enrollment && ! knows_hub "$(env_of "${FROM:-$SERVICE_NAME}")"; then
        die "this server has a certificate, but neither $(env_of "${FROM:-$SERVICE_NAME}") (HUB_HOST) nor ${AGENT_DIR}/hub.json says where its hub is. Nothing was changed. To connect it again, rerun this installer with --reenroll"
    fi
    ensure_docker

    # --- Control plane URL ----------------------------------------------------

    # --url (or --yes, or a piped run) skips the question.
    if [ "$URL_EXPLICIT" -eq 0 ] && [ "$ASSUME_YES" -eq 0 ] && needs_enrollment; then
        echo
        echo "Which WinterFlow control plane should this machine join? Press Enter"
        echo "for the hosted one, or type the URL of your own."
        while :; do
            answer="$(ask "API URL" "$API_URL")"
            if is_valid_api_url "$answer"; then
                API_URL="${answer%/}"
                break
            fi
            warn "'${answer}' is not an https:// URL (http:// only for localhost)"
        done
    fi

    # --- Service user ---------------------------------------------------------

    # The service must not run as root. Ask which account to use, defaulting to a
    # dedicated system user; the account that invoked sudo is offered as an
    # alternative. --user NAME (or --yes) skips the question.
    INVOKING_USER="${SUDO_USER:-}"
    if [ "$INVOKING_USER" = "root" ]; then
        INVOKING_USER=""
    fi

    if [ "$USER_EXPLICIT" -eq 0 ] && [ "$ASSUME_YES" -eq 0 ]; then
        echo
        echo "Which user should the WinterFlow agent run as? It must not be root,"
        echo "so a compromise of the service does not directly compromise the host."
        echo
        echo "  1) ${SERVICE_USER} - create a dedicated system user (recommended)"
        if [ -n "$INVOKING_USER" ]; then
            echo "  2) ${INVOKING_USER} - the account you ran sudo from"
            echo "  3) another name - type it below"
        else
            echo "  2) another name - type it below"
        fi
        echo
        default_user="$SERVICE_USER"
        while :; do
            answer="$(ask "Choice (number or user name)" "1")"
            case "$answer" in
                1) SERVICE_USER="$default_user"; break ;;
                2) if [ -n "$INVOKING_USER" ]; then
                       SERVICE_USER="$INVOKING_USER"
                   else
                       SERVICE_USER="$(ask "User name" "$default_user")"
                   fi
                   break ;;
                3) if [ -n "$INVOKING_USER" ]; then
                       SERVICE_USER="$(ask "User name" "$default_user")"
                       break
                   fi
                   warn "no such choice; pick a number from the list or type a user name"
                   ;;
                [0-9]*) warn "no such choice; pick a number from the list or type a user name" ;;
                *) if is_valid_user_name "$answer"; then
                       SERVICE_USER="$answer"
                       break
                   fi
                   warn "'${answer}' is not a usable user name (lowercase letters, digits, '_' and '-'; not root)"
                   ;;
            esac
        done
        validate_user_name "$SERVICE_USER"
    fi

    ensure_service_user

    # --- Filesystem layout ----------------------------------------------------

    log "Creating ${DATA_DIR}, ${CERT_DIR} and ${CONFIG_DIR}"
    install -d -m 750 -o "$SERVICE_USER" -g "$SERVICE_GROUP" "$DATA_DIR"
    [ -d "$AGENT_DIR" ] || install -d -m 750 -o "$SERVICE_USER" -g "$SERVICE_GROUP" "$AGENT_DIR"
    # The private key lives here: the service user only.
    install -d -m 700 -o "$SERVICE_USER" -g "$SERVICE_GROUP" "$CERT_DIR"
    install -d -m 750 -o root -g "$SERVICE_GROUP" "$CONFIG_DIR"

    # --- Log rotation (journald namespace) ------------------------------------

    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        if [ -f "$JOURNAL_CONF" ]; then
            log "Keeping existing journal rotation policy ${JOURNAL_CONF}"
        else
            log "Writing ${JOURNAL_CONF} (log rotation: 200M cap, 1 month retention)"
            render_journald_conf > "$JOURNAL_CONF"
        fi
        # Pick up policy changes if the namespaced journald is already running.
        systemctl try-restart "systemd-journald@${JOURNAL_NAMESPACE}.service" 2>/dev/null || true
    else
        warn "systemd ${sysd_ver:-unknown} < 245: journal namespaces unavailable;"
        warn "logs go to the shared system journal (rotated by global journald policy)"
    fi

    # --- Program, config, unit ------------------------------------------------

    local moved=0
    if [ -n "$FROM" ] && agent_enrolled && knows_hub "$(env_of "$FROM")"; then
        run_move
        clean_other
        OTHER_THERE=0
        moved=1
    elif [ -n "$FROM" ]; then
        # Not connected, so no service of it has to go on. It is put back all
        # the same when nobody enters the code.
        log "Moving this machine from ${FROM} to ${SERVICE_NAME}"
        stage_move
        stop_from
    else
        if [ "$OTHER_THERE" -eq 1 ]; then
            # A move was cut short right after ${SERVICE_NAME} took over.
            systemctl disable --now "$OTHER_NAME" 2>/dev/null || true
        fi
        log "Installing ${BINARY_DEST}"
        put_program "$BINARY_SRC" "$BINARY_DEST" || die "could not write ${BINARY_DEST}; the service still runs the program that was there"
        if [ -f "$ENV_FILE" ]; then
            log "Keeping existing config ${ENV_FILE}"
        else
            log "Writing ${ENV_FILE}"
        fi
        write_env_file keep || die "could not write ${ENV_FILE}"
        # Written, not enabled until enrollment succeeded.
        log "Writing ${UNIT_FILE}"
        place_unit || die "could not write ${UNIT_FILE}"
        systemctl daemon-reload
    fi

    # --- Enrollment -----------------------------------------------------------

    if ! needs_enrollment; then
        log "Already enrolled (${CERT_DIR}/agent.crt exists): keeping the certificate"
        log "To enroll again (after removing the server in Winterflow), rerun with --reenroll"
        if ! knows_hub "$ENV_FILE"; then
            stop_unit
            warn "${ENV_FILE} has no HUB_HOST: the agent could not find its hub."
            warn "${SERVICE_NAME} is installed but disabled and stopped; to enroll again rerun this installer with --reenroll"
            exit 1
        fi
    elif [ "$LAYOUT" = new ]; then
        connect_new
        [ -z "$MOVE" ] || commit_move
        moved=0
    else
        enroll_old
        moved=0
    fi

    # --- Enable + start -------------------------------------------------------

    local ui=""
    if [ "$moved" -eq 0 ]; then
        log "Enabling and (re)starting ${SERVICE_NAME}.service"
        systemctl enable "$SERVICE_NAME"
        # restart, not enable --now: on a rerun the service is already running the
        # old binary, and enable --now leaves a running unit alone.
        systemctl restart "$SERVICE_NAME"
        CONNECTING=0
        if ! came_up "$SERVICE_NAME"; then
            warn "service did not come up; inspect with: $(journal_hint "$SERVICE_NAME") -e"
            exit 1
        fi
        log "Service is running."
        clean_other
        if [ "$LAYOUT" = new ] && [ "$(ui_port "$ENV_FILE")" -ne 0 ] && [ -z "$(web_deciding_files "$UNIT_FILE" "$ENV_FILE")" ] && ! ui_answers "$ENV_FILE"; then
            warn "the server's own web UI doesn't answer on port $(ui_port "$ENV_FILE"); another program may use it. See why with: $(journal_hint "$SERVICE_NAME") -e"
        fi
    fi

    echo
    log "Done. Useful commands:"
    echo "  systemctl status ${SERVICE_NAME}"
    echo "  $(journal_hint "$SERVICE_NAME") -f     # follow logs"
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        echo "  journalctl --namespace ${JOURNAL_NAMESPACE} --vacuum-time=1s   # delete all winterflow logs"
        echo "  (rotation policy: ${JOURNAL_CONF})"
    fi
    echo "  config: ${ENV_FILE}, data: ${AGENT_DIR}"
    echo
    echo "The server connects to its hub in a few seconds and shows up as online"
    echo "in the web UI of Winterflow cloud."
    if [ "$LAYOUT" = new ]; then
        echo
        render_ui_notice "$ENV_FILE" "$(web_deciding_files "$UNIT_FILE" "$ENV_FILE")" "$(hostname -I 2>/dev/null || true)"
    fi
}

main "$@"
