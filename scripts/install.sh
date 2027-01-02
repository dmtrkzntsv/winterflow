#!/usr/bin/env bash
#
# Install the WinterFlow standalone binary as a systemd service.
#
# The standalone binary runs the HTTP API, the embedded web UI, the agent,
# and the Docker Compose orchestrator in one process over SQLite. This script:
#   - downloads the latest prebuilt release for this machine (or builds from
#     source when run inside a repo checkout with Go installed),
#   - asks which port the web UI should listen on (default 8080),
#   - asks which unprivileged user the service should run as (a dedicated
#     system user, the account you sudo'd from, or one you name) so the
#     service does not run as root,
#   - offers to install Docker and the compose plugin when they are missing
#     (the agent deploys apps by shelling out to 'docker compose'),
#   - installs the binary to /usr/local/bin/winterflow,
#   - writes /etc/winterflow/winterflow.env with a generated encryption key,
#   - creates /var/lib/winterflow for the database, certs, and app data,
#   - installs a hardened systemd unit and starts it.
#
# Logs go to a dedicated journald namespace ("winterflow") capped in size and
# age, so they rotate automatically and can be deleted without touching the
# rest of the system journal:
#   view:    journalctl --namespace winterflow -u winterflow -f
#   delete:  journalctl --namespace winterflow --vacuum-time=1s
#
# Usage:
#   # Piped: NON-INTERACTIVE with sane defaults — sudo cannot forward the
#   # keyboard to a piped script (use_pty), so nothing is ever asked. Pass
#   # options to customize:
#   curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh | sudo bash
#   curl -fsSL https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh | sudo bash -s -- --port 9090
#
#   # Interactive (asks port + service user): download first, then run.
#   curl -fsSLO https://raw.githubusercontent.com/dmtrkzntsv/winterflow/main/scripts/install.sh
#   sudo bash install.sh
#
#   sudo ./scripts/install.sh [options]     # from a repo checkout
#
# On a server that was disconnected from Winterflow cloud a run only replaces
# the program and restarts the service: its settings stay, so options that
# change them have no effect.
#
# Options:
#   --binary PATH    Prebuilt standalone binary to install. Default: build
#                    ./cmd/standalone when run from a repo checkout, otherwise
#                    download the latest GitHub release for this OS/arch.
#   --version TAG    Release to download instead of the latest, e.g. v0.1.0
#                    (a bare 260823.1 works too). Ignored with --binary or a
#                    repo build.
#   --user NAME      Run the service as NAME instead of asking. Created as a
#                    system user if it does not exist. Must not be root.
#                    A rerun keeps the user the service has.
#   --port PORT      Web UI port (default: 8080).
#   --listen ADDR    Address the web UI listens on, an IPv4 or IPv6 address
#                    such as 127.0.0.1 for a proxy on this machine (default:
#                    all interfaces). An existing config file is kept: change
#                    WEB_PORT and WEB_LISTEN_ADDR there instead.
#   --cpu-quota PCT  CPU cap for the service in percent of one core (default:
#                    (cores-1)*100, min 100). Keeps orchestration work from
#                    saturating the box; app containers are not affected.
#   --memory-max SZ  Hard memory cap for the service (default: half of RAM,
#                    clamped to 512M..2G).
#   --yes            Non-interactive: assume "yes" to all prompts (including
#                    installing Docker if missing) and keep the default service
#                    user (winterflow) unless --user says otherwise.
#   --dry-run        Print the unit/config that would be written and exit
#                    without changing anything. Requires root only where
#                    Winterflow is installed already.
#   --uninstall      Stop and remove the service, binary, and unit file, and
#                    the Cloudflare Tunnel connector container, if Winterflow
#                    made one. Config and data are kept; remove them manually.
#                    The tunnel and DNS records at Cloudflare stay: disconnect
#                    Cloudflare in the web UI first.
#   --purge          Like --uninstall, but also delete the config, all data
#                    (database, certs, deployed app repos), logs, and the
#                    service user — unless it is a real login account, which
#                    is kept. Irreversible; asks unless --yes. Refused when
#                    another service uses the same folders or user.
#   -h, --help       Show this help.

set -euo pipefail

# WF_INSTALL_ROOT prefixes the paths of the installation (not Docker's own),
# so tests can run the installer against a scratch directory. --uninstall and
# --purge then remove nothing outside it: no service, container or user.
# Unset in real use.
INSTALL_ROOT="${WF_INSTALL_ROOT:-}"

SERVICE_NAME="winterflow"
BINARY_DEST="${INSTALL_ROOT}/usr/local/bin/winterflow"
CONFIG_DIR="${INSTALL_ROOT}/etc/winterflow"
ENV_FILE="${CONFIG_DIR}/winterflow.env"
DATA_DIR="${INSTALL_ROOT}/var/lib/winterflow"
UNIT_FILE="${INSTALL_ROOT}/etc/systemd/system/${SERVICE_NAME}.service"
# What install-agent.sh of earlier releases installed, on servers it has not
# moved to the name winterflow yet.
AGENT_UNIT="${INSTALL_ROOT}/etc/systemd/system/winterflow-agent.service"
AGENT_BINARY="${INSTALL_ROOT}/usr/local/bin/winterflow-agent"
JOURNAL_NAMESPACE="winterflow"
JOURNAL_CONF="${INSTALL_ROOT}/etc/systemd/journald@${JOURNAL_NAMESPACE}.conf"
DOCKER_INSTALL_URL="https://get.docker.com"
GITHUB_REPO="dmtrkzntsv/winterflow"

SERVICE_USER="winterflow"
SERVICE_GROUP="winterflow"
USER_EXPLICIT=0
WEB_PORT="8080"
PORT_EXPLICIT=0
WEB_LISTEN_ADDR="" # every interface
CPU_QUOTA=""
MEMORY_MAX=""
BINARY_SRC=""
RELEASE_VERSION=""
ASSUME_YES=0
DRY_RUN=0
UNINSTALL=0
PURGE=0

HAS_LOG_NAMESPACE=0
sysd_ver=""

# Temp dir for a downloaded release binary; cleaned up on exit.
WORK_DIR=""
trap '[ -n "$WORK_DIR" ] && rm -rf "$WORK_DIR"' EXIT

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
        echo "WinterFlow installer."
        echo "Options: https://github.com/${GITHUB_REPO}/blob/main/scripts/install.sh"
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

release_asset_name() {
    # winterflow-{os}-{arch}: the standalone GitHub release asset.
    detect_platform
    printf 'winterflow-%s-%s' "$RELEASE_OS" "$RELEASE_ARCH"
}

# --- Config migration --------------------------------------------------------

# --- shared: env-file ---
env_file_value() {
    # env_file_value FILE KEY -> KEY's value in FILE (last one wins), empty
    # when absent. Parsed, never sourced. As systemd reads an EnvironmentFile:
    # blanks around the name and the value are dropped.
    [ -f "$1" ] || return 0
    sed -n "/^[[:space:]]*$2[[:space:]]*=/{s/^[^=]*=[[:space:]]*//;s/[[:space:]]*\$//;p;}" "$1" | tail -n 1
}
# --- end shared ---

# --- shared: legacy-jwt-secret ---
# Releases before the ENCRYPTION_KEY rename read the same secret as
# JWT_SECRET, and also sign sessions with it, accepting an empty one. A
# pinned (--version) install may run such a release, so it writes this line
# too, with the same value.
LEGACY_JWT_COMMENT="# read only by releases before the ENCRYPTION_KEY rename; safe to remove after upgrading"
render_legacy_jwt_secret() {
    # render_legacy_jwt_secret VALUE -> the comment and JWT_SECRET=VALUE.
    printf '%s\nJWT_SECRET=%s\n' "$LEGACY_JWT_COMMENT" "$1"
}
# --- end shared ---

reconcile_encryption_key() {
    # reconcile_encryption_key FILE: a kept env file on a rerun. ENCRYPTION_KEY
    # was called JWT_SECRET; an absent or empty ENCRYPTION_KEY takes the
    # JWT_SECRET value (never a new one: stored alert channels must keep
    # decrypting). A pinned (--version) install then writes the JWT_SECRET
    # compat line with the same value; an unpinned one drops a JWT_SECRET
    # equal to the key and leaves a different one alone (the API ignores it
    # and says so).
    local f="$1" enc jwt keep=0 compat="" tmp
    enc="$(env_file_value "$f" ENCRYPTION_KEY)"
    jwt="$(env_file_value "$f" JWT_SECRET)"
    [ -n "$enc" ] || enc="$jwt"
    if [ -z "$enc" ]; then
        warn "${f} has no ENCRYPTION_KEY: alert channels cannot be saved until one is set"
        return 0
    fi
    if [ -n "$RELEASE_VERSION" ]; then
        compat="$(render_legacy_jwt_secret "$enc")"
    elif [ -n "$jwt" ] && [ "$jwt" != "$enc" ]; then
        keep=1
    fi
    tmp="$(mktemp "${f}.XXXXXX")" || die "cannot write next to ${f}"
    WF_KEY="$enc" WF_COMPAT="$compat" WF_COMMENT="$LEGACY_JWT_COMMENT" awk -v keep="$keep" '
        $0 == ENVIRON["WF_COMMENT"] { next }
        keep && /^[ \t]*JWT_SECRET[ \t]*=/ { print; next }
        /^[ \t]*(ENCRYPTION_KEY|JWT_SECRET)[ \t]*=/ {
            if (!done) {
                print "ENCRYPTION_KEY=" ENVIRON["WF_KEY"]
                if (ENVIRON["WF_COMPAT"] != "") print ENVIRON["WF_COMPAT"]
                done = 1
            }
            next
        }
        { print }
    ' "$f" > "$tmp" || { rm -f "$tmp"; die "cannot rewrite ${f}"; }
    if cmp -s "$tmp" "$f"; then
        rm -f "$tmp"
        return 0
    fi
    cat "$tmp" > "$f"
    rm -f "$tmp"
    log "Updated ENCRYPTION_KEY in ${f} (value kept)"
}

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

refuse_web_off() {
    # refuse_web_off FILE: WEB_PORT=0 switches the web UI off. An older
    # program takes 0 as any free port, on every interface, so it would
    # switch the UI on.
    [ "$WEB_OLD_NAMES" -eq 1 ] && [ -f "$1" ] && [ "$(web_env_port "$1")" -eq 0 ] || return 0
    die "${1} switches the web UI off (WEB_PORT=0), but this release cannot switch the web UI off: it would listen on a random port. Winterflow was not changed. Install a newer release, or set WEB_PORT there to a port from 1 to 65535, and rerun."
}

refuse_no_listen() {
    # refuse_no_listen FILE: a program that knows no listen address name
    # listens on every address, so a restricted one asked for or kept stops
    # the run.
    local addr name from="--listen"
    [ "$WEB_NO_LISTEN" -eq 1 ] || return 0
    addr="$WEB_LISTEN_ADDR"
    for name in WEB_LISTEN_ADDR API_LISTEN_ADDR; do
        case "$addr" in ''|0.0.0.0|::|'[::]') ;; *) break ;; esac
        addr="$(web_env_bare "$(env_file_value "$1" "$name")")"
        from="$1"
    done
    case "$addr" in ''|0.0.0.0|::|'[::]') return 0 ;; esac
    die "This release cannot listen on one address: it would listen on every address, although ${from} asks for ${addr}. Winterflow was not changed. Install a newer release, or drop that address, and rerun."
}

rename_env_line() {
    # rename_env_line FILE NEW OLD [DEFAULT]: in a kept env file OLD's line
    # becomes NEW, in place and with its value. When both are set NEW wins, as
    # in the API. For an older program OLD stays too, with the same value;
    # otherwise it goes. DEFAULT is written for an older program when the
    # file has no value.
    local f="$1" new="$2" old="$3" default="" v prev tmp
    [ "$WEB_OLD_NAMES" -eq 0 ] || default="${4:-}"
    [ -n "$default" ] || grep -qE "^[[:space:]]*(${new}|${old})[[:space:]]*=" "$f" || return 0
    v="$(web_env_value "$f" "$new" "$old")"
    prev="$(web_env_value "$f" "$old" "$new")"
    [ "$(web_env_bare "$v")" = "$(web_env_bare "$prev")" ] || warn "${f} sets ${new} and ${old} to different values: ${new} is kept"
    [ -n "$(web_env_bare "$v")" ] || v="${default:-$v}"
    # An older program takes the text as it is: give it the port in use.
    if [ "$WEB_OLD_NAMES" -eq 1 ] && [ "$new" = WEB_PORT ]; then v="$(web_env_port "$f")"; fi
    tmp="$(mktemp "${f}.XXXXXX")" || die "cannot write next to ${f}"
    WF_LINES="$(render_web_env "$new" "$old" "$v")" WF_COMMENT="$(web_compat_comment "$new")" \
        awk -v new="$new" -v old="$old" '
        $0 == ENVIRON["WF_COMMENT"] { next }
        {
            name = ""
            if (index($0, "=")) {
                name = substr($0, 1, index($0, "=") - 1)
                gsub(/^[ \t\r]+|[ \t\r]+$/, "", name)
            }
        }
        name == new || name == old {
            if (!done) print ENVIRON["WF_LINES"]
            done = 1
            next
        }
        { print }
        END { if (!done) print ENVIRON["WF_LINES"] }
    ' "$f" > "$tmp" || { rm -f "$tmp"; die "cannot rewrite ${f}"; }
    if cmp -s "$tmp" "$f"; then
        rm -f "$tmp"
        return 0
    fi
    # Written in place: the file keeps its mode and owner.
    cat "$tmp" > "$f"
    rm -f "$tmp"
    log "Updated ${new} in ${f}"
}

reconcile_web_names() {
    # Without a port an older program would listen on a random one.
    rename_env_line "$1" WEB_PORT API_PORT 8080
    rename_env_line "$1" WEB_LISTEN_ADDR API_LISTEN_ADDR
}

warn_kept_flags() {
    # warn_kept_flags FILE: a kept env file is not changed by the options.
    [ "$PORT_EXPLICIT" -eq 0 ] \
        || warn "--port ${WEB_PORT} is not applied: ${1} is kept; set WEB_PORT there and restart the service"
    [ -z "$WEB_LISTEN_ADDR" ] \
        || warn "--listen ${WEB_LISTEN_ADDR} is not applied: ${1} is kept; set WEB_LISTEN_ADDR there and restart the service"
}

# --- Renderers (shared by install and --dry-run) ------------------------------

render_env_file() {
    local encryption_key="$1" compat="" listen="" nl=$'\n' host=localhost
    # With one address asked for, nothing else reaches the web UI.
    case "$WEB_LISTEN_ADDR" in
        ''|0.0.0.0|::|::1|127.*) ;;
        *:*) host="[${WEB_LISTEN_ADDR}]" ;;
        *) host="$WEB_LISTEN_ADDR" ;;
    esac
    [ -z "$RELEASE_VERSION" ] || compat="$(render_legacy_jwt_secret "$encryption_key")"
    [ -z "$WEB_LISTEN_ADDR" ] || listen="$(render_web_env WEB_LISTEN_ADDR API_LISTEN_ADDR "$WEB_LISTEN_ADDR")"
    cat <<EOF
# WinterFlow standalone configuration.
# Loaded by systemd (EnvironmentFile); see .env.example in the repo for all options.

LOG_LEVEL=info
$(render_web_env WEB_PORT API_PORT "$WEB_PORT")${listen:+${nl}${listen}}
WEB_URL=http://${host}:${WEB_PORT}

# Generated at install time: the key alert notification channel URLs are
# encrypted with. Rotating it means re-entering every channel URL.
ENCRYPTION_KEY=${encryption_key}${compat:+${nl}${compat}}

DATABASE_URL=sqlite://${DATA_DIR}/winterflow.sqlite
AGENT_DATA_DIR=${DATA_DIR}/data

HUB_CERT_DIR=${DATA_DIR}/data/hub-certs

# Embedded ingress (Caddy) — an optional reverse proxy for your deployed
# apps, off by default so it never fights another proxy or tunnel for
# 80/443. Turn it on, and set its Let's Encrypt email and request limits,
# in the web UI: Settings -> Server -> Domains. Only its ports are set here
# (the unit already grants CAP_NET_BIND_SERVICE for 80/443); winterflow
# stays on WEB_PORT above, and the ports must not equal it. Backups,
# monitoring and app ports are in Settings -> Server -> Agent.
#INGRESS_HTTP_PORT=80
#INGRESS_HTTPS_PORT=443
EOF
}

render_journald_conf() {
    cat <<EOF
# Rotation policy for the '${JOURNAL_NAMESPACE}' journal namespace
# (written by install.sh; applies only to winterflow logs, never the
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
    local log_ns_line=""
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        log_ns_line="LogNamespace=${JOURNAL_NAMESPACE}"
    fi
    cat <<EOF
[Unit]
Description=WinterFlow standalone (API + agent + orchestrator)
Documentation=https://github.com/${GITHUB_REPO}
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_GROUP}
EnvironmentFile=${ENV_FILE}
WorkingDirectory=${DATA_DIR}
ExecStart=${BINARY_DEST} serve
Restart=on-failure
RestartSec=5
# Earlier releases, which --version can install, exit 78 when the hub keeps
# refusing the certificate of a connected server (it was removed): restarting
# would only hammer the hub. Since then the server goes on without the cloud.
RestartPreventExitStatus=78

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

agent_installed() {
    [ -e "$AGENT_UNIT" ] || { [ -e "$AGENT_BINARY" ] && [ ! -L "$AGENT_BINARY" ]; }
}

get_standalone() {
    # --binary PATH, a repo checkout around this script (prebuilt
    # bin/standalone, or build it), or, the curl | bash path, a prebuilt
    # release from GitHub.
    repo_program
    [ -n "$BINARY_SRC" ] || download_release
}

refuse_unread() {
    # refuse_unread TRACES: stops when all they say is that folders can't be
    # read, which says nothing about a connection. A dry run may not be root.
    [ -n "$1" ] || return 0
    grep -qvF "(can't be read)" <<<"$1" \
        || die "what is installed on this machine can't be told: $(some_of "$1"). Nothing was changed. Run this as root (sudo)."
}

refuse_agent() {
    # A server that belongs to Winterflow cloud is install-agent.sh's: this
    # script would put a second Winterflow beside it, or its own unit over it.
    if agent_installed; then
        die "winterflow-agent is installed on this machine (${AGENT_UNIT}), which connects it to Winterflow cloud, or did. A standalone winterflow beside it is not supported. Nothing was changed. Update the agent with install-agent.sh, or remove it first with: install-agent.sh --uninstall"
    fi
    local found
    ! env_disconnected "$ENV_FILE" || return 0 # update_disconnected's
    found="$(connection_traces "$ENV_FILE")"
    refuse_unread "$found"
    [ -z "$found" ] || die "winterflow on this machine is, or was, connected to Winterflow cloud (found: $(some_of "$found")), so install-agent.sh updates it, as it does winterflow-agent, and not install.sh. Nothing was changed. Run: curl -fsSL https://raw.githubusercontent.com/${GITHUB_REPO}/main/scripts/install-agent.sh | sudo bash"
}

refuse_connected() {
    # install-agent.sh moves the agent of earlier releases to this script's
    # names, so the service winterflow may be the one whose server, apps and
    # certificate belong to Winterflow cloud. One that was disconnected from it
    # is a standalone.
    local found
    ! env_disconnected "$ENV_FILE" || return 0
    found="$(connection_traces "$ENV_FILE")"
    refuse_unread "$found"
    [ -z "$found" ] || die "winterflow on this machine is, or was, connected to Winterflow cloud (found: $(some_of "$found")), so install.sh doesn't remove it. Nothing was removed. Remove the service with install-agent.sh --uninstall, which keeps all files. If you don't need them, delete ${CONFIG_DIR} and ${DATA_DIR} by hand."
}

refuse_foreign() {
    # A winterflow that something else installed (ship, for one) has the same
    # unit name, and may keep everything in the same folders.
    local program
    [ -e "$UNIT_FILE" ] || [ -L "$UNIT_FILE" ] || return 0
    program="$(unit_program "$UNIT_FILE")"
    [ "$program" = "$BINARY_DEST" ] \
        || die "the service winterflow (${UNIT_FILE}) was not written by this installer: it starts ${program:-nothing it can read}. Nothing was changed. Update or remove it with what installed it (ship, for one)."
}

refuse_unsure_purge() {
    # --purge deletes data only when it is known to be a standalone's. Called
    # after refuse_connected, so nothing speaks for a connection; this asks
    # what speaks for a standalone. Its settings file always has a key, or
    # its data says that it was disconnected from Winterflow cloud.
    local why=""
    ! no_files "$DATA_DIR" || return 0
    if [ ! -f "$ENV_FILE" ]; then why="is missing"
    elif [ ! -r "$ENV_FILE" ]; then why="can't be read"
    elif [ ! -s "$ENV_FILE" ]; then why="is empty"
    elif [ -z "$(env_file_value "$ENV_FILE" ENCRYPTION_KEY)$(env_file_value "$ENV_FILE" JWT_SECRET)" ] && ! env_disconnected "$ENV_FILE"; then why="has no ENCRYPTION_KEY"
    fi
    [ -z "$why" ] || die "${ENV_FILE} ${why}, so this script can't tell whose data is in ${DATA_DIR}. Nothing was removed. --uninstall removes the service and keeps all files. If you don't need them, delete ${CONFIG_DIR} and ${DATA_DIR} by hand."
}

refuse_shared_purge() {
    # --purge takes the whole settings and data folders, the logs and the user.
    local f others user=()
    ! agent_installed || die "winterflow-agent is installed on this machine too, and --purge would delete its apps and certificate in ${DATA_DIR} with the rest. Nothing was changed. Remove it first with: install-agent.sh --uninstall"
    for f in agent.env hub.env control-plane.env; do
        [ ! -e "${CONFIG_DIR}/${f}" ] \
            || die "${CONFIG_DIR}/${f} belongs to another part of Winterflow on this machine, and --purge would delete it. Nothing was changed. Use --uninstall, which keeps settings and data, or remove that part and its files first."
    done
    ! user_goes "$SERVICE_USER" || user=("User=${SERVICE_USER}")
    others="$(units_using winterflow "$CONFIG_DIR" "$DATA_DIR" ${user[@]+"${user[@]}"} "LogNamespace=${JOURNAL_NAMESPACE}" | tr '\n' ' ')"
    [ -z "$others" ] || die "other services on this machine use ${CONFIG_DIR}, ${DATA_DIR}, the user '${SERVICE_USER}' or Winterflow's log: ${others% }. --purge would delete what is theirs. Nothing was changed. Use --uninstall, which keeps settings and data, or remove those services first."
}

on_host() {
    # on_host COMMAND...: a removal outside INSTALL_ROOT, so not done with one.
    [ -n "$INSTALL_ROOT" ] || "$@"
}

render_first_run() {
    # render_first_run FILE LAN_IP [DECIDING] -> where to open the web UI. Read
    # from the env file: a kept one may have another port than this run's
    # options. DECIDING names the drop-ins' files that set the port or address
    # (or could not be read): then no address is claimed.
    local port addr host
    if env_connected "$1"; then
        echo "This server is managed in Winterflow cloud."
        return 0
    fi
    if [ -n "${3:-}" ]; then
        echo "First run: the web UI's port and address are set in ${3} (a drop-in of the service), not only in ${1}."
        echo "Open /register at the address set there and create the admin account."
        return 0
    fi
    port="$(web_env_port "$1")"
    addr="$(web_env_bare "$(web_env_value "$1" WEB_LISTEN_ADDR API_LISTEN_ADDR)")"
    if [ "$port" -eq 0 ]; then
        echo "The web UI is switched off (WEB_PORT=0 in ${1})."
        return 0
    fi
    case "$addr" in
        ''|0.0.0.0|::) host="${2:-localhost}" ;;
        *) host="$addr" ;;
    esac
    case "$host" in *:*) host="[${host}]" ;; esac
    echo "First run: open http://${host}:${port}/register"
    case "$addr" in
        ''|0.0.0.0|::)
            if [ -n "$2" ]; then
                echo "(or http://localhost:${port}/register on this machine) and create"
                echo "the admin account."
            else
                echo "and create the admin account."
            fi ;;
        127.*|::1|localhost) echo "on this machine and create the admin account." ;;
        *) echo "and create the admin account." ;;
    esac
}

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --binary)     BINARY_SRC="${2:?--binary needs a path}"; shift 2 ;;
            --version)    RELEASE_VERSION="${2:?--version needs a tag}"; shift 2 ;;
            --user)       SERVICE_USER="${2:?--user needs a name}"; USER_EXPLICIT=1; shift 2 ;;
            --port)       WEB_PORT="$(plain_number "${2:?--port needs a value}")"; PORT_EXPLICIT=1; shift 2 ;;
            --listen)     WEB_LISTEN_ADDR="${2:?--listen needs an address}"
                          is_ip "$2" || die "--listen needs an IPv4 or IPv6 address, got: $2"
                          shift 2 ;;
            --cpu-quota)  CPU_QUOTA="${2:?--cpu-quota needs a value}"; shift 2 ;;
            --memory-max) MEMORY_MAX="${2:?--memory-max needs a value}"; shift 2 ;;
            --yes)        ASSUME_YES=1; shift ;;
            --dry-run)    DRY_RUN=1; shift ;;
            --uninstall)  UNINSTALL=1; shift ;;
            --purge)      UNINSTALL=1; PURGE=1; shift ;;
            -h|--help)    usage; exit 0 ;;
            *) die "unknown option: $1 (see --help)" ;;
        esac
    done

    if [ "$USER_EXPLICIT" -eq 0 ] && [ "$UNINSTALL" -eq 0 ]; then
        kept_user="$(installed_user "$SERVICE_NAME" "$UNIT_FILE")"
        if [ -n "$kept_user" ]; then SERVICE_USER="$kept_user"; USER_EXPLICIT=1; fi
    fi
    validate_user_name "$SERVICE_USER"
    resolve_group

    case "$WEB_PORT" in
        ''|*[!0-9]*) die "--port must be a number, got: ${WEB_PORT}" ;;
    esac
    [ "$WEB_PORT" -ge 1 ] && [ "$WEB_PORT" -le 65535 ] || die "--port out of range: ${WEB_PORT}"

    # Default CPU quota: leave one core of headroom so orchestration bursts
    # (docker compose, git) cannot pin every core and spike temperatures.
    if [ -z "$CPU_QUOTA" ]; then
        CPU_QUOTA="$(default_cpu_quota)"
    fi
    case "$CPU_QUOTA" in
        ''|*[!0-9]*) die "--cpu-quota must be a number (percent), got: ${CPU_QUOTA}" ;;
    esac

    # Default memory cap: half of RAM, clamped to 512M..2G — sized to the actual
    # box, from Raspberry Pi-class boards up, instead of assuming a roomy host.
    if [ -z "$MEMORY_MAX" ]; then
        MEMORY_MAX="$(default_memory_max)"
    fi

    if [ "$DRY_RUN" -eq 0 ]; then
        [ "$(id -u)" -eq 0 ] || die "must run as root (try: sudo $0)"
        command -v systemctl >/dev/null 2>&1 || die "systemd is required (systemctl not found)"
    fi

    refuse_foreign
    if [ "$UNINSTALL" -eq 1 ]; then
        refuse_connected
        if [ "$PURGE" -eq 1 ]; then refuse_shared_purge; refuse_unsure_purge; fi
        if [ "$DRY_RUN" -eq 1 ]; then
            log "Dry run: would stop and remove the ${SERVICE_NAME} service and binary, changing nothing now."
            [ "$PURGE" -eq 0 ] || echo "Would also delete ${CONFIG_DIR}, ${DATA_DIR}, the logs and the service user."
            on_host remove_connector || true
            exit 0
        fi
        if [ "$PURGE" -eq 1 ]; then
            # Piped stdin means the confirm below cannot actually ask anyone —
            # never let an irreversible purge default to yes.
            if [ "$ASSUME_YES" -eq 0 ] && [ ! -t 0 ]; then
                die "refusing to purge without a terminal to confirm on; rerun with --yes to proceed"
            fi
            echo "This will PERMANENTLY delete ${CONFIG_DIR}, ${DATA_DIR} (database,"
            echo "certs, deployed app repos), all winterflow logs, and the"
            echo "'${SERVICE_USER}' user, if it is a dedicated service account."
            echo "Running app containers are NOT stopped; stop them first if needed."
            confirm "Purge everything?" || die "aborted"
        fi
        log "Uninstalling ${SERVICE_NAME} service"
        on_host systemctl disable --now "$SERVICE_NAME" 2>/dev/null || true
        on_host remove_connector || true # it has said why
        rm -f "$UNIT_FILE" "$BINARY_DEST"
        # install-agent.sh leaves the agent's old name as a link to this program.
        [ ! -L "$AGENT_BINARY" ] || [ "$(readlink "$AGENT_BINARY")" != winterflow ] || rm -f "$AGENT_BINARY"
        on_host systemctl daemon-reload
        log "Removed service and binary."
        if [ "$PURGE" -eq 1 ]; then
            # Drop the dedicated journal namespace: config, its journald instance,
            # and the on-disk journal files.
            rm -f "$JOURNAL_CONF"
            on_host systemctl stop "systemd-journald@${JOURNAL_NAMESPACE}.service" 2>/dev/null || true
            rm -rf "${INSTALL_ROOT}/var/log/journal"/*."${JOURNAL_NAMESPACE}" "${INSTALL_ROOT}/run/log/journal"/*."${JOURNAL_NAMESPACE}"
            rm -rf "$CONFIG_DIR" "$DATA_DIR"
            if [ -n "$INSTALL_ROOT" ]; then :
            elif user_goes "$SERVICE_USER"; then
                userdel "$SERVICE_USER" 2>/dev/null || warn "could not delete user '${SERVICE_USER}'; remove it manually"
            elif id "$SERVICE_USER" >/dev/null 2>&1; then
                warn "keeping user '${SERVICE_USER}' (uid $(id -u "$SERVICE_USER")): looks like a login account, not a dedicated service user"
            fi
            log "Purged config, data, and logs."
        else
            log "Kept: ${CONFIG_DIR}, ${DATA_DIR}, logs, and the '${SERVICE_USER}' user."
            log "To remove them too, rerun with --purge."
        fi
        exit 0
    fi

    refuse_agent

    # Journald namespaces (LogNamespace=) need systemd >= 245. Older systems fall
    # back to the shared system journal (still rotated by global journald policy).
    sysd_ver="$(systemctl --version 2>/dev/null | awk 'NR==1{print $2; exit}')"
    if [ -n "${sysd_ver:-}" ] && [ "$sysd_ver" -ge 245 ] 2>/dev/null; then
        HAS_LOG_NAMESPACE=1
    fi

    if env_disconnected "$ENV_FILE"; then
        update_disconnected get_standalone
        [ "$DRY_RUN" -eq 1 ] || warn_kept_flags "$ENV_FILE"
        exit 0
    fi

    # --- Dry run --------------------------------------------------------------

    if [ "$DRY_RUN" -eq 1 ]; then
        log "Dry run: printing generated files, changing nothing."
        [ ! -f "$BINARY_SRC" ] || check_web_names "$BINARY_SRC"
        echo
        echo "### ${ENV_FILE}"
        render_env_file "<generated-at-install-time>"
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
        exit 0
    fi

    # --- Piped install is non-interactive -------------------------------------

    # curl | sudo bash cannot prompt (see prompt_read); say what will happen
    # instead of silently choosing, and how to choose differently.
    if [ ! -t 0 ] && [ "$ASSUME_YES" -eq 0 ]; then
        echo
        log "Piped install (no terminal on stdin): using defaults, no questions."
        echo "    port ${WEB_PORT}, service user '${SERVICE_USER}', Docker installed if missing"
        echo
        echo "    To customize:            ... | sudo bash -s -- --port 9090 --user me"
        echo "    For interactive prompts: curl -fsSLO https://raw.githubusercontent.com/${GITHUB_REPO}/main/scripts/install.sh"
        echo "                             sudo bash install.sh"
        echo
        ASSUME_YES=1
    fi

    # --- Preflight ------------------------------------------------------------

    ensure_docker

    get_standalone
    [ -x "$BINARY_SRC" ] || die "binary is not executable: ${BINARY_SRC}"
    check_web_names "$BINARY_SRC"
    refuse_web_off "$ENV_FILE"
    refuse_no_listen "$ENV_FILE"
    check_web_dropins "$UNIT_FILE" "$ENV_FILE" " (or into ${ENV_FILE})"

    # --- Port -----------------------------------------------------------------

    # --port (or --yes) skips the question.
    if [ "$PORT_EXPLICIT" -eq 0 ] && [ "$ASSUME_YES" -eq 0 ]; then
        echo
        echo "Which port should the WinterFlow web UI listen on? You will open"
        echo "http://<this-machine>:<port> in the browser to manage your apps."
        while :; do
            answer="$(ask "Port" "$WEB_PORT")"
            case "$answer" in
                ''|*[!0-9]*) warn "'${answer}' is not a port number (1-65535)" ;;
                *) if [ "$answer" -ge 1 ] && [ "$answer" -le 65535 ]; then
                       WEB_PORT="$(plain_number "$answer")"
                       break
                   fi
                   warn "port out of range (1-65535): ${answer}"
                   ;;
            esac
        done
    fi

    # --- Service user ---------------------------------------------------------

    # The service must not run as root. Ask which account to use, defaulting to a
    # dedicated system user; the account that invoked sudo is offered as an
    # alternative for single-user boxes where matching file ownership is handier.
    # --user NAME (or --yes) skips the question.
    INVOKING_USER="${SUDO_USER:-}"
    if [ "$INVOKING_USER" = "root" ]; then
        INVOKING_USER=""
    fi

    if [ "$USER_EXPLICIT" -eq 0 ] && [ "$ASSUME_YES" -eq 0 ]; then
        echo
        echo "Which user should the WinterFlow service run as? It must not be root,"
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

    log "Creating ${DATA_DIR} and ${CONFIG_DIR}"
    install -d -m 750 -o "$SERVICE_USER" -g "$SERVICE_GROUP" "$DATA_DIR"
    install -d -m 750 -o root -g "$SERVICE_GROUP" "$CONFIG_DIR"

    # An older program finds its port and address whatever fails from here on.
    if [ "$WEB_OLD_NAMES" -eq 1 ] && [ -f "$ENV_FILE" ]; then reconcile_web_names "$ENV_FILE"; fi

    log "Installing binary to ${BINARY_DEST}"
    put_program "$BINARY_SRC" "$BINARY_DEST" || die "could not write ${BINARY_DEST}; the service still runs the program that was there"

    # --- Config ---------------------------------------------------------------

    if [ -f "$ENV_FILE" ]; then
        log "Keeping existing config ${ENV_FILE}"
        reconcile_encryption_key "$ENV_FILE"
        reconcile_web_names "$ENV_FILE"
        warn_kept_flags "$ENV_FILE"
    else
        log "Writing ${ENV_FILE}"
        encryption_key="$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
        render_env_file "$encryption_key" > "$ENV_FILE"
        chown root:"$SERVICE_GROUP" "$ENV_FILE"
        chmod 640 "$ENV_FILE"
    fi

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

    # --- systemd unit ---------------------------------------------------------

    log "Writing ${UNIT_FILE}"
    render_unit > "$UNIT_FILE"

    # --- Enable + start -------------------------------------------------------

    log "Enabling and (re)starting ${SERVICE_NAME}.service"
    systemctl daemon-reload
    systemctl enable "$SERVICE_NAME"
    # restart, not enable --now: on a reinstall the service is already running
    # the old binary, and enable --now leaves a running unit alone.
    systemctl restart "$SERVICE_NAME"

    journal_flags=""
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        journal_flags="--namespace ${JOURNAL_NAMESPACE} "
    fi

    sleep 2
    if systemctl is-active --quiet "$SERVICE_NAME"; then
        log "Service is running."
    else
        warn "service did not come up; inspect with: journalctl ${journal_flags}-u ${SERVICE_NAME} -e"
        exit 1
    fi

    # The user is usually on another machine (this is a home server), so print
    # a reachable address, not just localhost.
    lan_ip="$(hostname -I 2>/dev/null | awk '{print $1}')"

    echo
    log "Done. Useful commands:"
    echo "  systemctl status ${SERVICE_NAME}"
    echo "  journalctl ${journal_flags}-u ${SERVICE_NAME} -f     # follow logs"
    if [ "$HAS_LOG_NAMESPACE" -eq 1 ]; then
        echo "  journalctl --namespace ${JOURNAL_NAMESPACE} --vacuum-time=1s   # delete all winterflow logs"
        echo "  (rotation policy: ${JOURNAL_CONF})"
    fi
    echo "  config: ${ENV_FILE}, data: ${DATA_DIR}"
    echo
    deciding="$(web_deciding_files "$UNIT_FILE" "$ENV_FILE")"
    render_first_run "$ENV_FILE" "$lan_ip" "$deciding"
}

main "$@"
