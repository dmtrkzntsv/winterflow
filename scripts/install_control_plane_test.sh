#!/usr/bin/env bash
#
# Tests for scripts/install-control-plane.sh. Uses --dry-run against a scratch
# WF_INSTALL_ROOT, so nothing on the host is touched and root is not required.
# Run: bash scripts/install_control_plane_test.sh
set -uo pipefail

SCRIPT="$(cd "$(dirname "$0")" && pwd)/install-control-plane.sh"
FAILURES=0
# No test sees or changes the accounts of this machine.
. "$(dirname "$0")/fake_users.sh"

pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n     %s\n' "$1" "$2"; FAILURES=$((FAILURES + 1)); }
assert_contains() { if grep -qF -- "$3" <<<"$2"; then pass "$1"; else fail "$1" "missing: $3"; fi; }
assert_not_contains() { if grep -qF -- "$3" <<<"$2"; then fail "$1" "unexpected: $3"; else pass "$1"; fi; }

# section OUTPUT PATH -> the dry-run block printed under "### PATH".
section() {
    awk -v h="### $2" '$0 == h { on = 1; next } on && /^### / { exit } on { print }' <<<"$1"
}

bash -n "$SCRIPT" && pass "syntax check" || fail "syntax check" "bash -n failed"

src="$(cat "$SCRIPT")"
assert_contains "script body runs via a main wrapper" "$src" 'main "$@"'
assert_not_contains "never reads /dev/tty (hangs under sudo use_pty)" "$src" "</dev/tty"

SECRET="s3cr3t-r2-value"
export WINTERFLOW_R2_ENDPOINT="https://acct.r2.cloudflarestorage.com"
export WINTERFLOW_R2_ACCESS_KEY_ID="key-id-123"
export WINTERFLOW_R2_SECRET_ACCESS_KEY="$SECRET"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"; fake_users_remove' EXIT

# new_root NAME OS_ID -> a scratch install root with /etc/os-release.
new_root() {
    local r="$tmp/$1"
    mkdir -p "$r/etc"
    printf 'ID=%s\nVERSION_ID="12"\n' "$2" > "$r/etc/os-release"
    printf '%s' "$r"
}
debian="$(new_root debian debian)"
# dry ARGS -> dry-run output with the scratch root stripped from paths.
dry() {
    local o s=0
    o="$(WF_INSTALL_ROOT="$debian" bash "$SCRIPT" --dry-run "$@" 2>&1)" || s=$?
    printf '%s\n' "${o//$debian/}"
    return "$s"
}

# --- help / validation --------------------------------------------------------

help_out="$(bash "$SCRIPT" --help)" || fail "--help exits 0" "exit $?"
for opt in --web-url --port --hub-addr --capacity --redis-bind --redis-host --version --r2-bucket --yes --dry-run --uninstall; do
    assert_contains "--help documents ${opt}" "$help_out" "$opt"
done
dry --nonsense >/dev/null && fail "unknown option rejected" "exit 0" || pass "unknown option rejected"
dry --web-url http://flow.example.com >/dev/null && fail "plain http web url rejected" "exit 0" || pass "plain http web url rejected"
dry --port 70000 >/dev/null && fail "invalid api port rejected" "exit 0" || pass "invalid api port rejected"
dry --hub-addr 'bad/host:50051' >/dev/null && fail "invalid hub address rejected" "exit 0" || pass "invalid hub address rejected"
dry --hub-addr hub.example.com:8080 --port 8080 >/dev/null && fail "api and hub ports must differ" "exit 0" || pass "api and hub ports must differ"
dry --capacity abc >/dev/null && fail "non-numeric capacity rejected" "exit 0" || pass "non-numeric capacity rejected"
dry --redis-bind 'not an ip' >/dev/null && fail "invalid redis bind rejected" "exit 0" || pass "invalid redis bind rejected"
for w in 0.0.0.0 ::; do
    dry --redis-bind "$w" >/dev/null && fail "wildcard redis bind ${w} rejected" "exit 0" || pass "wildcard redis bind ${w} rejected"
done
assert_contains "cd / before running commands" "$src" "cd /"
dry --r2-bucket 'Bad_Bucket' >/dev/null && fail "invalid bucket rejected" "exit 0" || pass "invalid bucket rejected"

# --- refuses_without_r2_env ---------------------------------------------------

for v in WINTERFLOW_R2_ENDPOINT WINTERFLOW_R2_ACCESS_KEY_ID WINTERFLOW_R2_SECRET_ACCESS_KEY; do
    out_nor2="$(env -u "$v" WF_INSTALL_ROOT="$debian" bash "$SCRIPT" --dry-run 2>&1)" \
        && fail "refuses_without_r2_env: ${v} unset" "exit 0" || pass "refuses_without_r2_env: ${v} unset"
    assert_contains "refuses_without_r2_env: names ${v}" "$out_nor2" "$v"
done
out_nor2="$(env -u WINTERFLOW_R2_ENDPOINT -u WINTERFLOW_R2_ACCESS_KEY_ID -u WINTERFLOW_R2_SECRET_ACCESS_KEY \
    WF_INSTALL_ROOT="$debian" bash "$SCRIPT" --dry-run 2>&1)"
for v in WINTERFLOW_R2_ENDPOINT WINTERFLOW_R2_ACCESS_KEY_ID WINTERFLOW_R2_SECRET_ACCESS_KEY; do
    assert_contains "refuses_without_r2_env: all unset names ${v}" "$out_nor2" "$v"
done
WINTERFLOW_R2_ENDPOINT=http://acct.r2.cloudflarestorage.com dry >/dev/null \
    && fail "plain http R2 endpoint rejected" "exit 0" || pass "plain http R2 endpoint rejected"

# --- refuses_non_debian -------------------------------------------------------

fedora="$(new_root fedora fedora)"
out_fed="$(WF_INSTALL_ROOT="$fedora" bash "$SCRIPT" --dry-run 2>&1)" \
    && fail "refuses_non_debian: exits non-zero" "exit 0" || pass "refuses_non_debian: exits non-zero"
assert_contains "refuses_non_debian: says why" "$out_fed" "Debian or Ubuntu"
ubuntu="$(new_root ubuntu ubuntu)"
WF_INSTALL_ROOT="$ubuntu" bash "$SCRIPT" --dry-run >/dev/null 2>&1 \
    && pass "ubuntu accepted" || fail "ubuntu accepted" "exit $?"
mint="$(new_root mint linuxmint)"; printf 'ID_LIKE="ubuntu debian"\n' >> "$mint/etc/os-release"
WF_INSTALL_ROOT="$mint" bash "$SCRIPT" --dry-run >/dev/null 2>&1 \
    && pass "ID_LIKE debian accepted" || fail "ID_LIKE debian accepted" "exit $?"

# --- downloads_from_r2_with_sigv4 ---------------------------------------------

out="$(dry --web-url https://flow.example.com --port 8090 --hub-addr hub-01.example.com:50051 --capacity 500 \
    --redis-bind 100.64.0.7 --redis-host cp.tail1234.ts.net)" || fail "dry-run exits 0" "exit $?: $out"

assert_contains "downloads_from_r2_with_sigv4: sigv4" "$out" '--aws-sigv4 "aws:amz:auto:s3"'
assert_contains "downloads_from_r2_with_sigv4: latest api" "$out" "https://acct.r2.cloudflarestorage.com/ship/winterflow/latest/winterflow-api-linux-"
assert_contains "downloads_from_r2_with_sigv4: latest hub" "$out" "/ship/winterflow/latest/winterflow-hub-linux-"
assert_contains "downloads_from_r2_with_sigv4: checksums" "$out" "/ship/winterflow/latest/SHA256SUMS"
assert_not_contains "downloads_from_r2_with_sigv4: secret never printed" "$out" "$SECRET"
assert_not_contains "secret not on the curl command line" "$src" 'SECRET_ACCESS_KEY" "'
out_ver="$(dry --version 260101.1 --r2-bucket other-bucket)"
assert_contains "--version picks the channel" "$out_ver" "/other-bucket/winterflow/v260101.1/winterflow-api-linux-"
# Releases before the rename sign sessions with JWT_SECRET (an empty one is
# accepted): a pinned install writes it into the API env too, same value.
compat_comment="# read only by releases before the ENCRYPTION_KEY rename; safe to remove after upgrading"
api_ver="$(section "$out_ver" /etc/winterflow/control-plane-api.env)"
assert_contains "pinned: api env keeps ENCRYPTION_KEY" "$api_ver" "ENCRYPTION_KEY=<generated>"
assert_contains "pinned: api env gets the compat JWT_SECRET" "$api_ver" "$(printf '%s\nJWT_SECRET=<generated>' "$compat_comment")"
assert_not_contains "pinned: hub env never gets JWT_SECRET" "$(section "$out_ver" /etc/winterflow/control-plane-hub.env)" "JWT_SECRET"
assert_not_contains "pinned: state file has no JWT_SECRET" "$(section "$out_ver" /etc/winterflow/control-plane.env)" "JWT_SECRET"
# The web port's names follow the downloaded API, which a dry run has not.
assert_not_contains "pinned dry run: no old port name" "$api_ver" "API_PORT"
assert_not_contains "pinned: state file has the new name only" "$(section "$out_ver" /etc/winterflow/control-plane.env)" "API_PORT"
assert_not_contains "unpinned: api env has no compat line" "$(section "$(dry)" /etc/winterflow/control-plane-api.env)" "$compat_comment"
assert_contains "checksums verified in the script" "$src" "sha256sum -c"

assert_contains "caddy snippet sets the client address" "$out" "header_up X-Forwarded-For {client_ip}"

# --- units_and_env ------------------------------------------------------------

api_env="$(section "$out" /etc/winterflow/control-plane-api.env)"
hub_env="$(section "$out" /etc/winterflow/control-plane-hub.env)"
api_unit="$(section "$out" /etc/systemd/system/winterflow-api.service)"
hub_unit="$(section "$out" /etc/systemd/system/winterflow-hub.service)"
[ -n "$api_env" ] && [ -n "$hub_env" ] && [ -n "$api_unit" ] && [ -n "$hub_unit" ] \
    && pass "units_and_env: all four files printed" || fail "units_and_env: all four files printed" "$out"

assert_contains "units_and_env: api postgres" "$api_env" "DATABASE_URL=postgres://winterflow:"
assert_contains "units_and_env: api postgres db" "$api_env" "@127.0.0.1:5432/winterflow"
assert_contains "units_and_env: api port" "$api_env" "WEB_PORT=8090"
assert_contains "units_and_env: api listens on loopback only" "$api_env" "WEB_LISTEN_ADDR=127.0.0.1"
assert_contains "units_and_env: state file port" "$(section "$out" /etc/winterflow/control-plane.env)" "WEB_PORT=8090"
assert_not_contains "units_and_env: no old port name" "$out" "API_PORT"
assert_not_contains "units_and_env: no old address name" "$out" "API_LISTEN_ADDR"
assert_contains "units_and_env: api web url" "$api_env" "WEB_URL=https://flow.example.com"
assert_contains "units_and_env: api cors origin" "$api_env" "CORS_ALLOW_ORIGINS=https://flow.example.com"
assert_contains "units_and_env: api encryption key" "$api_env" "ENCRYPTION_KEY="
assert_not_contains "units_and_env: api has no JWT_SECRET" "$api_env" "JWT_SECRET"
assert_contains "units_and_env: api signs with the pki dir" "$api_env" "HUB_CERT_DIR=/var/lib/winterflow-control/pki"
assert_contains "units_and_env: api unit" "$api_unit" "ExecStart=/usr/local/bin/winterflow-api"
assert_contains "units_and_env: api user" "$api_unit" "User=winterflow-api"
assert_contains "units_and_env: api env file" "$api_unit" "EnvironmentFile=/etc/winterflow/control-plane-api.env"
assert_contains "units_and_env: api after redis" "$api_unit" "redis-server@winterflow.service"
assert_contains "units_and_env: api hardened" "$api_unit" "ProtectSystem=strict"

assert_contains "units_and_env: hub public addr" "$hub_env" "HUB_PUBLIC_ADDR=hub-01.example.com:50051"
assert_contains "units_and_env: hub capacity" "$hub_env" "HUB_CAPACITY=500"
assert_contains "units_and_env: hub listen port" "$hub_env" "HUB_PORT=50051"
assert_contains "units_and_env: hub cert dir" "$hub_env" "HUB_CERT_DIR=/var/lib/winterflow-control/hub-certs"
assert_not_contains "units_and_env: hub has no CA key" "$hub_env" "ca.key"
assert_not_contains "units_and_env: hub not on the pki dir" "$hub_env" "/var/lib/winterflow-control/pki"
assert_not_contains "units_and_env: hub has no db" "$hub_env" "DATABASE_URL"
assert_not_contains "units_and_env: hub has no encryption key" "$hub_env" "ENCRYPTION_KEY"
assert_contains "units_and_env: hub unit" "$hub_unit" "ExecStart=/usr/local/bin/winterflow-hub"
assert_contains "units_and_env: hub user" "$hub_unit" "User=winterflow-hub"
assert_contains "units_and_env: hub env file" "$hub_unit" "EnvironmentFile=/etc/winterflow/control-plane-hub.env"
assert_contains "units_and_env: hub stop timeout" "$hub_unit" "TimeoutStopSec=150"
assert_contains "units_and_env: journal namespace" "$out" "LogNamespace=winterflow"

plan="$(section "$out" plan)"
assert_contains "pki: hub host and redis names" "$plan" "winterflow-hub pki --dir /var/lib/winterflow-control/pki --host hub-01.example.com"
assert_contains "pki: redis on loopback" "$plan" "--redis-host 127.0.0.1"
assert_contains "pki: tailscale name" "$plan" "--redis-host cp.tail1234.ts.net"
fq="$(hostname -f 2>/dev/null || hostname)"
assert_not_contains "redis_sans_exclude_fqdn_by_default" "$plan" "--redis-host $fq"
assert_contains "pki: CA key owned by the api user" "$plan" "ca.key: winterflow-api 0600"
assert_contains "pki: hub gets only the CA cert and its pair" "$plan" "/var/lib/winterflow-control/hub-certs: ca.crt hub.crt hub.key"
assert_contains "postgres: role created only if absent" "$plan" "create role and database 'winterflow' if absent"
assert_contains "finish: proxy target" "$out" "127.0.0.1:8090"
assert_contains "finish: open the hub port" "$out" "TCP 50051"
assert_contains "finish: url" "$out" "https://flow.example.com"
assert_contains "finish: back up the CA" "$out" "Back up /var/lib/winterflow-control/pki/ca.key and ca.crt"
assert_contains "pki: hub-trust step in the plan" "$plan" "winterflow-api hub-trust --cert /var/lib/winterflow-control/pki/hub.crt"
assert_not_contains "finish: no all-interfaces caveat" "$out" "every interface"
assert_not_contains "state never under the agent's data dir" "$out" "/var/lib/winterflow/"
assert_not_contains "state never under the agent's data dir (script)" "$src" '/var/lib/winterflow"'

# --- uninstall ----------------------------------------------------------------

out_un="$(dry --uninstall)" || fail "uninstall dry-run exits 0" "exit $?: $out_un"
assert_contains "uninstall: stops the units" "$out_un" "systemctl disable --now winterflow-api winterflow-hub"
assert_contains "uninstall: removes the units" "$out_un" "rm -f /etc/systemd/system/winterflow-api.service /etc/systemd/system/winterflow-hub.service"
assert_contains "uninstall: removes the binaries" "$out_un" "/usr/local/bin/winterflow-api /usr/local/bin/winterflow-hub"
assert_contains "uninstall: disables the redis instance" "$out_un" "systemctl disable --now redis-server@winterflow.service"
assert_contains "uninstall: removes the redis drop-in" "$out_un" "rm -f /etc/systemd/system/redis-server@winterflow.service.d/winterflow.conf"
assert_contains "uninstall: keeps the control-plane data" "$out_un" "kept: /var/lib/winterflow-control"
assert_contains "uninstall: keeps the env files" "$out_un" "/etc/winterflow/control-plane.env"
assert_contains "uninstall: keeps the redis config" "$out_un" "/etc/redis/redis-winterflow.conf"
assert_contains "uninstall: keeps the database" "$out_un" "PostgreSQL database 'winterflow'"
assert_not_contains "uninstall: never removes data" "$out_un" "rm -rf"
assert_not_contains "uninstall: default redis untouched" "$out_un" "redis-server.service"
assert_not_contains "uninstall: no download" "$out_un" "aws-sigv4"
env -u WINTERFLOW_R2_ENDPOINT -u WINTERFLOW_R2_ACCESS_KEY_ID -u WINTERFLOW_R2_SECRET_ACCESS_KEY \
    WF_INSTALL_ROOT="$debian" bash "$SCRIPT" --dry-run --uninstall >/dev/null 2>&1 \
    && pass "uninstall needs no R2 variables" || fail "uninstall needs no R2 variables" "exit $?"

# --- redis_instance_tls_only --------------------------------------------------

redis_conf="$(section "$out" /etc/redis/redis-winterflow.conf)"
assert_contains "redis_instance_tls_only: no plain port" "$redis_conf" "port 0"
assert_contains "redis_instance_tls_only: tls port" "$redis_conf" "tls-port 6380"
assert_contains "redis_instance_tls_only: password" "$redis_conf" "requirepass "
assert_contains "redis_instance_tls_only: binds loopback and extra" "$redis_conf" "bind 127.0.0.1 100.64.0.7"
assert_contains "redis_instance_tls_only: password auth, no client certs" "$redis_conf" "tls-auth-clients no"
assert_contains "redis_instance_tls_only: cert readable by redis" "$redis_conf" "tls-key-file /etc/redis/winterflow-tls/redis.key"
assert_contains "redis_instance_tls_only: own data dir" "$redis_conf" "dir /var/lib/redis/winterflow"
assert_contains "redis users: aclfile in the data dir (redis can rewrite it)" "$redis_conf" "aclfile /var/lib/redis/winterflow/users.acl"
acl_dry="$(section "$out" /var/lib/redis/winterflow/users.acl)"
assert_contains "redis users: aclfile starts with the admin user" "$acl_dry" "user default on sanitize-payload #<sha256 of REDIS_PASSWORD> ~* &* +@all"
hub_env_dry="$(section "$out" /etc/winterflow/control-plane-hub.env)"
assert_contains "redis users: local hub logs in as its own user" "$hub_env_dry" "REDIS_USERNAME=hub:hub-01.example.com"
assert_contains "redis users: local hub password from hub-trust" "$hub_env_dry" "REDIS_PASSWORD=<from hub-trust --redis-env-out>"
api_env_dry="$(section "$out" /etc/winterflow/control-plane-api.env)"
assert_not_contains "redis users: the API is the admin (no user name)" "$api_env_dry" "REDIS_USERNAME"
assert_contains "redis users: the API keeps the admin password" "$api_env_dry" "REDIS_PASSWORD=<generated>"
assert_contains "redis users: plan passes --redis-env-out" "$plan" "hub-trust --cert /var/lib/winterflow-control/pki/hub.crt --redis-env-out <temp file>"
assert_contains "redis users: plan names the redis env" "$plan" "REDIS_ADDR, REDIS_PASSWORD, REDIS_TLS, REDIS_CA_CERT_PATH passed in the environment"
assert_contains "redis users: plan names the hub user" "$plan" "hub's Redis user hub:hub-01.example.com"
for f in "$api_env" "$hub_env"; do
    assert_contains "redis_instance_tls_only: env tls" "$f" "REDIS_TLS=true"
    assert_contains "redis_instance_tls_only: env addr" "$f" "REDIS_ADDR=127.0.0.1:6380"
done
assert_not_contains "default redis instance untouched" "$src" "/etc/redis/redis.conf"

# The instance survives a bind address that is not up yet (a Tailscale IP at
# boot): a drop-in for this instance only keeps restarting it.
dropin="$(section "$out" /etc/systemd/system/redis-server@winterflow.service.d/winterflow.conf)"
assert_contains "redis drop-in: no start limit" "$dropin" "StartLimitIntervalSec=0"
assert_contains "redis drop-in: restart delay" "$dropin" "RestartSec=5s"
assert_contains "redis drop-in: after network-online" "$dropin" "After=network-online.target"
assert_contains "redis drop-in: wants network-online" "$dropin" "Wants=network-online.target"
assert_contains "redis drop-in: after tailscaled with --redis-bind" "$dropin" "After=tailscaled.service"
dropin_plain="$(section "$(dry)" /etc/systemd/system/redis-server@winterflow.service.d/winterflow.conf)"
assert_contains "redis drop-in: always written" "$dropin_plain" "StartLimitIntervalSec=0"
assert_not_contains "redis drop-in: tailscaled only with --redis-bind" "$dropin_plain" "tailscaled"
assert_not_contains "redis drop-in: never for the default instance" "$src" "redis-server.service.d"

# --- rerun_keeps_password -----------------------------------------------------

rerun="$(new_root rerun debian)"
mkdir -p "$rerun/etc/winterflow"
cat > "$rerun/etc/winterflow/control-plane.env" <<'EOF'
POSTGRES_PASSWORD=aaaa1111bbbb2222
REDIS_PASSWORD=cccc3333dddd4444
ENCRYPTION_KEY=eeee5555ffff6666
WEB_URL=https://kept.example.com
API_PORT=8181
HUB_PUBLIC_ADDR=hub-kept.example.com:50052
HUB_CAPACITY=42
REDIS_BIND=10.0.0.9
REDIS_HOSTS=kept.tail.ts.net
EOF
out_rerun="$(WF_INSTALL_ROOT="$rerun" bash "$SCRIPT" --dry-run 2>&1)" || fail "rerun dry-run exits 0" "exit $?: $out_rerun"
out_rerun="${out_rerun//$rerun/}"
# Dry-run shows kept secrets only as a sha256 fingerprint (first 8 hex).
fp() { printf '<kept sha256:%s>' "$(printf '%s' "$1" | sha256sum | cut -c1-8)"; }
pg_fp="$(fp aaaa1111bbbb2222)"; redis_fp="$(fp cccc3333dddd4444)"; key_fp="$(fp eeee5555ffff6666)"
assert_contains "rerun_keeps_password: postgres" "$(section "$out_rerun" "/etc/winterflow/control-plane-api.env")" "postgres://winterflow:${pg_fp}@"
assert_contains "rerun_keeps_password: redis api" "$(section "$out_rerun" "/etc/winterflow/control-plane-api.env")" "REDIS_PASSWORD=${redis_fp}"
assert_not_contains "rerun: hub env never has the admin password" "$(section "$out_rerun" "/etc/winterflow/control-plane-hub.env")" "REDIS_PASSWORD=${redis_fp}"
assert_contains "rerun: hub env user follows the kept hub" "$(section "$out_rerun" "/etc/winterflow/control-plane-hub.env")" "REDIS_USERNAME=hub:hub-kept.example.com"
assert_contains "rerun_keeps_password: redis conf" "$(section "$out_rerun" "/etc/redis/redis-winterflow.conf")" "requirepass ${redis_fp}"
assert_contains "rerun_keeps_password: state file" "$(section "$out_rerun" "/etc/winterflow/control-plane.env")" "POSTGRES_PASSWORD=${pg_fp}"
assert_contains "rerun keeps the encryption key" "$out_rerun" "ENCRYPTION_KEY=${key_fp}"
for raw in aaaa1111bbbb2222 cccc3333dddd4444 eeee5555ffff6666; do
    assert_not_contains "dry-run masks kept secret ${raw:0:4}..." "$out_rerun" "$raw"
done
assert_contains "rerun keeps settings: web url" "$out_rerun" "WEB_URL=https://kept.example.com"
# The fixture's state file is from before the port was called WEB_PORT.
for f in control-plane.env control-plane-api.env; do
    assert_contains "rerun renames the port: $f" "$(section "$out_rerun" "/etc/winterflow/$f")" "WEB_PORT=8181"
done
assert_not_contains "rerun: old port name gone" "$out_rerun" "API_PORT"
out_port="$(WF_INSTALL_ROOT="$rerun" bash "$SCRIPT" --dry-run --port 8282 2>&1)"
assert_contains "rerun: --port overrides the kept old name" "$out_port" "WEB_PORT=8282"
ports="$(new_root ports debian)"
mkdir -p "$ports/etc/winterflow"
# port_of STATE -> the port a rerun over that state file gives the API.
port_of() {
    printf '%s\n' "$1" > "$ports/etc/winterflow/control-plane.env"
    section "$(WF_INSTALL_ROOT="$ports" bash "$SCRIPT" --dry-run 2>&1 | sed "s#$ports##g")" /etc/winterflow/control-plane-api.env | sed -n 's/^WEB_PORT=//p'
}
[ "$(port_of $'API_PORT=8181\nWEB_PORT=8383')" = 8383 ] && pass "state: the new port name wins" || fail "state: the new port name wins" "$(port_of $'API_PORT=8181\nWEB_PORT=8383')"
[ "$(port_of $'WEB_PORT=\nAPI_PORT=8181')" = 8181 ] && pass "state: an empty new name takes the old" || fail "state: an empty new name takes the old" "$(port_of $'WEB_PORT=\nAPI_PORT=8181')"
[ "$(port_of '  API_PORT=8181')" = 8181 ] && pass "state: leading blanks" || fail "state: leading blanks" "$(port_of '  API_PORT=8181')"
# 0 would be a random port to an older API: refused before any download.
for l in WEB_PORT=0 API_PORT=0 WEB_PORT=00; do
    printf '%s\n' "$l" > "$ports/etc/winterflow/control-plane.env"
    o="$(WF_INSTALL_ROOT="$ports" bash "$SCRIPT" --dry-run 2>&1)" && fail "state: $l refused" "exit 0" || assert_contains "state: $l refused" "$o" "invalid API port"
done
[ "$(port_of 'API_PORT = 8181')" = 8181 ] && pass "state: blanks before =" || fail "state: blanks before =" "$(port_of 'API_PORT = 8181')"
printf 'WEB_PORT = 0\n' > "$ports/etc/winterflow/control-plane.env"
o="$(WF_INSTALL_ROOT="$ports" bash "$SCRIPT" --dry-run 2>&1)" && fail "state: WEB_PORT = 0 refused" "exit 0" || assert_contains "state: WEB_PORT = 0 refused" "$o" "invalid API port"
[ "$(port_of A=1)" = 8080 ] && pass "state: no port is the default" || fail "state: no port is the default" "$(port_of A=1)"
assert_contains "rerun keeps settings: hub addr" "$out_rerun" "HUB_PUBLIC_ADDR=hub-kept.example.com:50052"
assert_contains "rerun keeps settings: redis bind" "$out_rerun" "bind 127.0.0.1 10.0.0.9"
assert_contains "rerun keeps settings: redis names" "$out_rerun" "--redis-host kept.tail.ts.net"
assert_not_contains "rerun generates nothing new" "$out_rerun" "<generated>"
out_flag="$(WF_INSTALL_ROOT="$rerun" bash "$SCRIPT" --dry-run --capacity 7 2>&1)"
assert_contains "rerun: a flag overrides a kept setting" "$out_flag" "HUB_CAPACITY=7"
assert_contains "fresh install generates passwords" "$out" "<generated>"

# A state file from before the rename keeps its JWT_SECRET under the new
# name: the same value (a new key would make stored channels unreadable),
# in the state file and the API env, and no JWT_SECRET line is written back.
legacy="$(new_root legacy debian)"
mkdir -p "$legacy/etc/winterflow"
sed 's/^ENCRYPTION_KEY=/JWT_SECRET=/' "$rerun/etc/winterflow/control-plane.env" > "$legacy/etc/winterflow/control-plane.env"
out_legacy="$(WF_INSTALL_ROOT="$legacy" bash "$SCRIPT" --dry-run 2>&1)" || fail "legacy rerun dry-run exits 0" "exit $?: $out_legacy"
out_legacy="${out_legacy//$legacy/}"
assert_contains "legacy rerun: state file renames JWT_SECRET" "$(section "$out_legacy" "/etc/winterflow/control-plane.env")" "ENCRYPTION_KEY=${key_fp}"
assert_contains "legacy rerun: api env gets the same key" "$(section "$out_legacy" "/etc/winterflow/control-plane-api.env")" "ENCRYPTION_KEY=${key_fp}"
assert_not_contains "legacy rerun: no JWT_SECRET line written" "$(section "$out_legacy" "/etc/winterflow/control-plane.env")$(section "$out_legacy" "/etc/winterflow/control-plane-api.env")" "JWT_SECRET="
assert_not_contains "legacy rerun: no new key generated" "$out_legacy" "<generated>"
assert_contains "legacy rerun: says it renamed the key" "$out_legacy" "The kept JWT_SECRET becomes ENCRYPTION_KEY"
printf 'JWT_SECRET=not-hex!\n' > "$legacy/etc/winterflow/control-plane.env"
out_legacy_bad="$(WF_INSTALL_ROOT="$legacy" bash "$SCRIPT" --dry-run 2>&1)" \
    && fail "legacy rerun: a bad JWT_SECRET is refused" "exit 0" \
    || assert_contains "legacy rerun: a bad JWT_SECRET is refused" "$out_legacy_bad" "JWT_SECRET is not a hex string"

# A pinned rerun writes the compat line with the kept key's value.
out_legacy_pin="$(WF_INSTALL_ROOT="$rerun" bash "$SCRIPT" --dry-run --version v260101.1 2>&1)"
out_legacy_pin="${out_legacy_pin//$rerun/}"
assert_contains "pinned rerun: compat JWT_SECRET is the kept key" "$(section "$out_legacy_pin" /etc/winterflow/control-plane-api.env)" "JWT_SECRET=${key_fp}"

# A state file without the key recovers it from the API env file (either
# name) instead of generating one stored channels could not use.
for name in ENCRYPTION_KEY JWT_SECRET; do
    rec="$(new_root "recover-$name" debian)"
    mkdir -p "$rec/etc/winterflow"
    grep -v '^ENCRYPTION_KEY=' "$rerun/etc/winterflow/control-plane.env" > "$rec/etc/winterflow/control-plane.env"
    printf 'LOG_LEVEL=info\n%s=eeee5555ffff6666\n' "$name" > "$rec/etc/winterflow/control-plane-api.env"
    out_rec="$(WF_INSTALL_ROOT="$rec" bash "$SCRIPT" --dry-run 2>&1)" || fail "recover $name: dry-run exits 0" "exit $?: $out_rec"
    out_rec="${out_rec//$rec/}"
    assert_contains "recover $name: state file gets the api env's key" "$(section "$out_rec" /etc/winterflow/control-plane.env)" "ENCRYPTION_KEY=${key_fp}"
    assert_contains "recover $name: api env keeps it" "$(section "$out_rec" /etc/winterflow/control-plane-api.env)" "ENCRYPTION_KEY=${key_fp}"
    assert_not_contains "recover $name: nothing generated" "$out_rec" "<generated>"
    assert_contains "recover $name: says so" "$out_rec" "Recovered ENCRYPTION_KEY from ${name}"
done
printf 'ENCRYPTION_KEY=not-hex!\n' > "$rec/etc/winterflow/control-plane-api.env"
out_rec_bad="$(WF_INSTALL_ROOT="$rec" bash "$SCRIPT" --dry-run 2>&1)" \
    && fail "recover: a bad api env key is refused" "exit 0" \
    || assert_contains "recover: a bad api env key is refused" "$out_rec_bad" "control-plane-api.env: ENCRYPTION_KEY is not a hex string"

# A tampered state file is refused rather than written into units/env.
bad="$(new_root bad debian)"; mkdir -p "$bad/etc/winterflow"
printf 'POSTGRES_PASSWORD=x; rm -rf /\n' > "$bad/etc/winterflow/control-plane.env"
WF_INSTALL_ROOT="$bad" bash "$SCRIPT" --dry-run >/dev/null 2>&1 \
    && fail "invalid kept password refused" "exit 0" || pass "invalid kept password refused"

# --- real runs against a scratch root with stubbed system tools --------------

# Exercises download + checksum, the kept secrets, Postgres provisioning, the
# certificate copies and the service start. Stubs on PATH stand in for id -u
# (root check), apt-get, systemctl, runuser, psql, Redis, curl and the
# ownership commands; the "downloaded" hub binary plays `pki`. Skipped when
# the tests already run as root.
if [ "$(id -u)" -eq 0 ]; then
    pass "stubbed install runs skipped (running as root)"
else
    real_id="$(command -v id)"
    real_install="$(command -v install)"
    make_stubs() {
        # make_stubs ROOT — stubs in ROOT/stubs, R2 objects in ROOT/r2.
        local r="$1" bin="$1/stubs" a
        mkdir -p "$bin" "$r/r2"
        cat > "$bin/id" <<STUB
#!/bin/sh
if [ "\$1" = "-u" ] && [ \$# -eq 1 ]; then echo 0; exit 0; fi
if [ "\$1" = "-u" ]; then echo 999; exit 0; fi
case "\$1" in winterflow-*|redis|postgres) exit 0 ;; esac
exec "$real_id" "\$@"
STUB
        cat > "$bin/install" <<STUB
#!/bin/bash
args=()
while [ \$# -gt 0 ]; do case "\$1" in -o|-g) shift 2 ;; *) args+=("\$1"); shift ;; esac; done
exec "$real_install" "\${args[@]}"
STUB
        printf '#!/bin/sh\necho "systemctl $*" >> "%s/calls"\ncase "$1" in --version) echo "systemd 255";; cat) [ ! -e "%s/no-$2" ] || exit 1;; esac\nexit 0\n' "$r" "$r" > "$bin/systemctl"
        printf '#!/bin/sh\necho "apt-get $*" >> "%s/calls"\nexit 0\n' "$r" > "$bin/apt-get"
        # runuser: logs its argv (a secret must never be in it), then runs
        # the command after --.
        printf '#!/bin/sh\necho "runuser $*" >> "%s/runuser-args"\nwhile [ $# -gt 0 ] && [ "$1" != -- ]; do shift; done\nshift\nexec "$@"\n' "$r" > "$bin/runuser"
        printf '#!/bin/sh\nshift\nexec "$@"\n' > "$bin/timeout"
        printf '#!/bin/sh\nv=7.0.15; [ ! -e "%s/redis-6" ] || v=6.0.16\necho "Redis server v=$v sha=00000000:0 malloc=jemalloc-5.3.0 bits=64"\n' "$r" > "$bin/redis-server"
        printf '#!/bin/sh\necho PONG\n' > "$bin/redis-cli"
        printf '#!/bin/sh\necho cp.example.com\n' > "$bin/hostname"
        printf '#!/bin/sh\ncase "$1" in -s) echo Linux;; -m) echo x86_64;; esac\n' > "$bin/uname"
        for a in chown useradd sleep; do printf '#!/bin/sh\nexit 0\n' > "$bin/$a"; done
        printf '#!/bin/sh\necho "createdb $*" >> "%s/calls"\n' "$r" > "$bin/createdb"
        # psql: answers the installer's queries; a CREATE ROLE is logged with
        # its password and makes the role exist.
        cat > "$bin/psql" <<STUB
#!/bin/sh
sql="\$(cat)"
case "\$sql" in
    "SELECT 1") echo 1 ;;
    "SHOW port") echo 5432 ;;
    *pg_roles*) [ -e "$r/role" ] && echo 1 ;;
    *datdba*) echo winterflow ;;
    *pg_database*) [ -e "$r/db" ] && echo 1 ;;
    CREATE*) echo "psql \$sql" >> "$r/calls"; : > "$r/role" ;;
esac
exit 0
STUB
        # curl: logs its arguments and stdin (the config), serves r2/<name>.
        cat > "$bin/curl" <<STUB
#!/bin/sh
if [ "\$1" = "--version" ]; then echo "curl 8.5.0 (x86_64-pc-linux-gnu)"; exit 0; fi
echo "curl \$*" >> "$r/curl-args"
cat >> "$r/curl-stdin"
out=""; url=""
while [ \$# -gt 0 ]; do case "\$1" in -o) out="\$2"; shift 2 ;; *) url="\$1"; shift ;; esac; done
cp "$r/r2/\${url##*/}" "\$out"
STUB
        cat > "$r/r2/winterflow-hub-linux-amd64" <<'STUB'
#!/bin/sh
# fake winterflow-hub: only the pki subcommand
[ "$1" = pki ] || exit 0
case "$*" in *"--dir "*) [ ! -e "$(dirname "$0")/../../../pki-fail" ] || exit 1 ;; esac
shift
host=""
while [ $# -gt 0 ]; do case "$1" in --dir) dir="$2"; shift 2 ;; --host) [ -n "$host" ] || host="$2"; echo "$1 $2" >> "$dir/pki-args"; shift 2 ;; *) echo "$1 $2" >> "$dir/pki-args"; shift 2 ;; esac; done
for f in ca hub redis; do echo "$f cert" > "$dir/$f.crt"; echo "$f key" > "$dir/$f.key"; done
echo "host=$host" >> "$dir/hub.crt"
echo changed
STUB
        # fake winterflow-api: only hub-trust and hub-retire. It logs its
        # arguments and the database and Redis it was given; hub-trust writes
        # the hub's Redis user (hub:<the certificate's host>, a new password
        # each time) to --redis-env-out. Marker files beside the pki dir make
        # it refuse once as retired (retire-once), always fail (trust-fail)
        # or write a tampered (trust-badenv) or no (trust-noenv) env file.
        cat > "$r/r2/winterflow-api-linux-amd64" <<'STUB'
#!/bin/sh
# WEB_PORT WEB_LISTEN_ADDR: this fake knows the new names (see api_program)
redis_env="REDIS_ADDR=$REDIS_ADDR REDIS_PASSWORD=$REDIS_PASSWORD REDIS_TLS=$REDIS_TLS REDIS_CA_CERT_PATH=$REDIS_CA_CERT_PATH"
if [ "$1" = hub-retire ]; then
    base="$(dirname "$HUB_CERT_DIR")"
    echo "$* DATABASE_URL=$DATABASE_URL $redis_env" >> "$base/hub-retire-calls"
    if [ -e "$base/retire-fail" ]; then echo "hub-retire: boom"; exit 1; fi
    if [ -e "$base/retire-none-redisfail" ]; then printf 'hub-retire: no active hub certificate of hub "%s" to retire (already retired, or a wrong hub id)\nredis hub user: delete hub:%s: boom (rerun hub-retire to finish)\n' "$3" "$3"; exit 1; fi
    if [ -e "$base/retire-none" ]; then echo "hub-retire: nothing to retire: no active hub certificate of hub \"$3\" to retire"; exit 3; fi
    echo "retired 1 hub certificate(s)"; exit 0
fi
[ "$1" = hub-trust ] || exit 0
shift
cert="$2"; out="$4"; d="$(dirname "$cert")"; base="$(dirname "$d")"
echo "hub-trust $* DATABASE_URL=$DATABASE_URL HUB_CERT_DIR=$HUB_CERT_DIR $redis_env" >> "$base/hub-trust-calls"
if [ -e "$base/trust-fail" ]; then echo "hub-trust: boom"; exit 1; fi
if [ -e "$base/retire-once" ]; then rm "$base/retire-once"; echo "hub-trust: this hub certificate was retired; issue a new one"; exit 1; fi
[ "$3" = --redis-env-out ] || { echo "hub-trust: no --redis-env-out"; exit 1; }
n=$(( $(cat "$base/trust-n" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$base/trust-n"
host="$(sed -n 's/^host=//p' "$cert" | tr '[:upper:]' '[:lower:]')"
if [ -e "$base/trust-noenv" ]; then :
elif [ -e "$base/trust-badenv" ]; then printf 'REDIS_USERNAME=hub:%s\nREDIS_PASSWORD=hubpw-%s-abcdefghijkl\nLD_PRELOAD=/tmp/x.so\n' "$host" "$n" > "$out"
else printf 'REDIS_USERNAME=hub:%s\nREDIS_PASSWORD=hubpw-%s-abcdefghijkl\n' "$host" "$n" > "$out"; fi
echo "trusted hub certificate; Redis credentials written to $out"
STUB
        (cd "$r/r2" && sha256sum winterflow-api-linux-amd64 winterflow-hub-linux-amd64 > SHA256SUMS)
        chmod +x "$bin"/*
        mkdir -p "$r/etc" "$r/usr/local/bin" "$r/etc/systemd/system" "$r/etc/redis" "$r/var/lib/redis"
        printf 'ID=debian\n' > "$r/etc/os-release"
        : > "$r/calls"; : > "$r/curl-args"; : > "$r/curl-stdin"; : > "$r/runuser-args"
    }
    run_cp() {
        # run_cp ROOT [args] -> output in RUN_OUT, status in RUN_STATUS
        local r="$1"; shift
        RUN_STATUS=0
        RUN_OUT="$(PATH="$r/stubs:$PATH" WF_INSTALL_ROOT="$r" TMPDIR="$r" \
            bash "$SCRIPT" --yes --web-url https://flow.example.com "$@" </dev/null 2>&1)" || RUN_STATUS=$?
    }
    kept() { sed -n "s/^$2=//p" "$1/etc/winterflow/control-plane.env"; }

    r1="$tmp/real1"; mkdir -p "$r1"; make_stubs "$r1"
    run_cp "$r1" --redis-host cp.tail.ts.net
    [ "$RUN_STATUS" -eq 0 ] && pass "real run: installer succeeds" || fail "real run: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    pg_pw="$(kept "$r1" POSTGRES_PASSWORD)"; redis_pw="$(kept "$r1" REDIS_PASSWORD)"; enc="$(kept "$r1" ENCRYPTION_KEY)"
    grep -qE '^[0-9a-f]{64}$' <<<"$pg_pw" && grep -qE '^[0-9a-f]{64}$' <<<"$redis_pw" && grep -qE '^[0-9a-f]{64}$' <<<"$enc" \
        && pass "real run: secrets generated" || fail "real run: secrets generated" "pg=$pg_pw redis=$redis_pw enc=$enc"
    [ "$pg_pw" != "$redis_pw" ] && pass "real run: distinct secrets" || fail "real run: distinct secrets" "same"
    [ "$(stat -c %a "$r1/etc/winterflow/control-plane.env")" = 600 ] && pass "real run: state file 0600" || fail "real run: state file 0600" "$(stat -c %a "$r1/etc/winterflow/control-plane.env")"
    assert_contains "real run: role created with the kept password" "$(cat "$r1/calls")" "CREATE ROLE winterflow LOGIN PASSWORD '${pg_pw}'"
    assert_contains "real run: database created" "$(cat "$r1/calls")" "createdb -O winterflow winterflow"
    assert_contains "real run: api env uses it" "$(cat "$r1/etc/winterflow/control-plane-api.env")" "postgres://winterflow:${pg_pw}@127.0.0.1:5432/winterflow"
    assert_contains "real run: redis conf password" "$(cat "$r1/etc/redis/redis-winterflow.conf")" "requirepass ${redis_pw}"
    hub_env="$(cat "$r1/etc/winterflow/control-plane-hub.env")"
    assert_not_contains "real run: hub env never has the admin password" "$hub_env" "$redis_pw"
    assert_contains "real run: hub env has the hub's user" "$hub_env" "REDIS_USERNAME=hub:cp.example.com"
    assert_contains "real run: hub env has the hub's password" "$hub_env" "REDIS_PASSWORD=hubpw-1-abcdefghijkl"
    [ "$(stat -c %a "$r1/etc/winterflow/control-plane-hub.env")" = 600 ] && pass "real run: hub env 0600" || fail "real run: hub env 0600" "$(stat -c %a "$r1/etc/winterflow/control-plane-hub.env")"
    assert_contains "real run: api env keeps the admin password" "$(cat "$r1/etc/winterflow/control-plane-api.env")" "REDIS_PASSWORD=${redis_pw}"
    acl="$r1/var/lib/redis/winterflow/users.acl"
    redis_hash="$(printf '%s' "$redis_pw" | sha256sum | cut -d' ' -f1)"
    [ "$(cat "$acl" 2>/dev/null)" = "user default on sanitize-payload #${redis_hash} ~* &* +@all" ] \
        && pass "real run: aclfile holds the admin user" || fail "real run: aclfile holds the admin user" "$(cat "$acl" 2>/dev/null)"
    [ "$(stat -c %a "$acl")" = 600 ] && pass "real run: aclfile 0600" || fail "real run: aclfile 0600" "$(stat -c %a "$acl")"
    assert_contains "real run: redis conf names the aclfile" "$(cat "$r1/etc/redis/redis-winterflow.conf")" "aclfile $acl"
    [ -z "$(ls -A "$r1/var/lib/winterflow-control/api")" ] \
        && pass "real run: hub-trust's temp file removed" || fail "real run: hub-trust's temp file removed" "$(ls -A "$r1/var/lib/winterflow-control/api")"
    assert_not_contains "real run: secret never on curl's command line" "$(cat "$r1/curl-args")" "$SECRET"
    assert_contains "real run: secret passed on curl's stdin" "$(cat "$r1/curl-stdin")" "$SECRET"
    assert_contains "real run: sigv4" "$(cat "$r1/curl-args")" "--aws-sigv4 aws:amz:auto:s3"
    [ -x "$r1/usr/local/bin/winterflow-api" ] && [ -x "$r1/usr/local/bin/winterflow-hub" ] \
        && pass "real run: binaries installed" || fail "real run: binaries installed" "missing"
    assert_contains "real run: pki for the hub host" "$(cat "$r1/var/lib/winterflow-control/pki/pki-args")" "--host cp.example.com"
    assert_contains "real run: pki redis on loopback" "$(cat "$r1/var/lib/winterflow-control/pki/pki-args")" "--redis-host 127.0.0.1"
    assert_contains "real run: pki redis tailscale name" "$(cat "$r1/var/lib/winterflow-control/pki/pki-args")" "--redis-host cp.tail.ts.net"
    [ "$(stat -c %a "$r1/var/lib/winterflow-control/pki/ca.key")" = 600 ] && pass "real run: ca.key 0600" || fail "real run: ca.key 0600" "$(stat -c %a "$r1/var/lib/winterflow-control/pki/ca.key")"
    [ "$(ls "$r1/var/lib/winterflow-control/hub-certs" | tr '\n' ' ')" = "ca.crt hub.crt hub.key " ] \
        && pass "real run: hub cert dir has no CA key" || fail "real run: hub cert dir has no CA key" "$(ls "$r1/var/lib/winterflow-control/hub-certs")"
    [ -f "$r1/etc/redis/winterflow-tls/redis.key" ] && [ ! -e "$r1/etc/redis/winterflow-tls/ca.key" ] \
        && pass "real run: redis gets its pair, not the CA key" || fail "real run: redis gets its pair, not the CA key" "$(ls "$r1/etc/redis/winterflow-tls")"
    [ -f "$r1/etc/systemd/system/winterflow-api.service" ] && [ -f "$r1/etc/systemd/system/winterflow-hub.service" ] \
        && pass "real run: units written" || fail "real run: units written" "missing"
    assert_contains "real run: redis instance restarted" "$(cat "$r1/calls")" "systemctl restart redis-server@winterflow.service"
    assert_contains "real run: redis drop-in installed" "$(cat "$r1/etc/systemd/system/redis-server@winterflow.service.d/winterflow.conf" 2>/dev/null)" "StartLimitIntervalSec=0"
    grep -q "daemon-reload" "$r1/calls" && [ "$(grep -n 'daemon-reload' "$r1/calls" | head -1 | cut -d: -f1)" -lt "$(grep -n 'restart redis-server@winterflow' "$r1/calls" | cut -d: -f1)" ] \
        && pass "real run: daemon-reload before redis restart" || fail "real run: daemon-reload before redis restart" "$(cat "$r1/calls")"
    assert_not_contains "real run: default redis untouched" "$(cat "$r1/calls")" "redis-server.service"
    assert_contains "real run: services restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-api winterflow-hub"
    assert_not_contains "real run: nothing installed with apt" "$(cat "$r1/calls")" "apt-get install"
    assert_contains "real run: finish names the proxy target" "$RUN_OUT" "127.0.0.1:8080"
    assert_contains "real run: finish says to back up the CA" "$RUN_OUT" "Back up $r1/var/lib/winterflow-control/pki/ca.key and ca.crt"
    assert_contains "real run: finish says what losing the CA costs" "$RUN_OUT" "re-joining every hub and re-enrolling every agent"
    trust_calls="$(cat "$r1/var/lib/winterflow-control/hub-trust-calls")"
    assert_contains "real run: hub-trust on the hub certificate" "$trust_calls" "hub-trust --cert $r1/var/lib/winterflow-control/pki/hub.crt"
    assert_contains "real run: hub-trust gets the API database" "$trust_calls" "DATABASE_URL=postgres://winterflow:${pg_pw}@127.0.0.1:5432/winterflow"
    assert_contains "real run: hub-trust gets the CA dir" "$trust_calls" "HUB_CERT_DIR=$r1/var/lib/winterflow-control/pki"
    assert_contains "real run: hub-trust writes the hub's credentials" "$trust_calls" "--redis-env-out $r1/var/lib/winterflow-control/api/.hub-redis."
    assert_contains "real run: hub-trust gets the API's Redis" "$trust_calls" "REDIS_ADDR=127.0.0.1:6380 REDIS_PASSWORD=${redis_pw} REDIS_TLS=true REDIS_CA_CERT_PATH=$r1/var/lib/winterflow-control/pki/ca.crt"
    assert_not_contains "real run: redis password never in runuser's argv" "$(cat "$r1/runuser-args")" "$redis_pw"
    [ "$(grep -c . "$r1/var/lib/winterflow-control/hub-trust-calls")" -eq 1 ] && pass "real run: hub-trust runs once" || fail "real run: hub-trust runs once" "$trust_calls"
    assert_contains "real run: hub-trust runs as the api user" "$(cat "$r1/runuser-args")" "runuser -u winterflow-api -- $r1/usr/local/bin/winterflow-api hub-trust"
    assert_not_contains "real run: postgres password never in runuser's argv" "$(cat "$r1/runuser-args")" "$pg_pw"
    assert_not_contains "real run: DATABASE_URL never in runuser's argv" "$(cat "$r1/runuser-args")" "DATABASE_URL"
    [ ! -e "$r1/var/lib/winterflow-control/hub-retire-calls" ] && pass "real run: no hub-retire on a first install" || fail "real run: no hub-retire on a first install" "$(cat "$r1/var/lib/winterflow-control/hub-retire-calls")"

    # Rerun: same secrets, the existing role is kept, unchanged Redis is not restarted.
    : > "$r1/calls"; : > "$r1/db"
    run_cp "$r1"
    [ "$RUN_STATUS" -eq 0 ] && pass "rerun: installer succeeds" || fail "rerun: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    [ "$(kept "$r1" POSTGRES_PASSWORD)" = "$pg_pw" ] && [ "$(kept "$r1" REDIS_PASSWORD)" = "$redis_pw" ] && [ "$(kept "$r1" ENCRYPTION_KEY)" = "$enc" ] \
        && pass "rerun_keeps_password: real rerun" || fail "rerun_keeps_password: real rerun" "secrets changed"
    assert_contains "real run: api env has the encryption key" "$(cat "$r1/etc/winterflow/control-plane-api.env")" "ENCRYPTION_KEY=${enc}"
    assert_not_contains "rerun: role not created again" "$(cat "$r1/calls")" "CREATE ROLE"
    assert_not_contains "rerun: database not created again" "$(cat "$r1/calls")" "createdb"
    assert_contains "rerun: redis names kept" "$(kept "$r1" REDIS_HOSTS)" "cp.tail.ts.net"
    assert_contains "rerun: services restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-api winterflow-hub"
    assert_not_contains "rerun: unchanged redis not restarted" "$(cat "$r1/calls")" "systemctl restart redis-server@winterflow.service"
    assert_contains "rerun: hub user reset, new password in the hub env" "$(cat "$r1/etc/winterflow/control-plane-hub.env")" "REDIS_PASSWORD=hubpw-2-abcdefghijkl"
    # The aclfile keeps the hubs' users the API saved; a stale admin line
    # is replaced (and Redis restarted to load it).
    printf 'user default on sanitize-payload #%s ~* &* +@all\nuser hub:hub-02.example.com on sanitize-payload #abc ~hub:status:hub-02.example.com resetchannels -@all +get\n' "$redis_hash" > "$acl"
    : > "$r1/calls"
    run_cp "$r1"
    assert_contains "rerun: hub users kept in the aclfile" "$(cat "$acl")" "user hub:hub-02.example.com on"
    assert_not_contains "rerun: matching admin line, redis not restarted" "$(cat "$r1/calls")" "systemctl restart redis-server@winterflow.service"
    printf 'user default on nopass ~* &* +@all\nuser hub:hub-02.example.com on sanitize-payload #abc ~hub:status:hub-02.example.com resetchannels -@all +get\n' > "$acl"
    : > "$r1/calls"
    run_cp "$r1"
    [ "$(head -n 1 "$acl")" = "user default on sanitize-payload #${redis_hash} ~* &* +@all" ] \
        && pass "rerun: stale admin line replaced" || fail "rerun: stale admin line replaced" "$(cat "$acl")"
    assert_contains "rerun: hub users kept after the admin fix" "$(cat "$acl")" "user hub:hub-02.example.com on"
    [ "$(grep -c '^user default ' "$acl")" -eq 1 ] && pass "rerun: one admin line" || fail "rerun: one admin line" "$(cat "$acl")"
    assert_contains "rerun: fixed admin line restarts redis" "$(cat "$r1/calls")" "systemctl restart redis-server@winterflow.service"
    : > "$r1/calls"
    run_cp "$r1" --redis-bind 10.1.1.1
    assert_contains "rerun: new redis bind written" "$(cat "$r1/etc/redis/redis-winterflow.conf")" "bind 127.0.0.1 10.1.1.1"
    assert_contains "rerun: changed redis config restarts redis" "$(cat "$r1/calls")" "systemctl restart redis-server@winterflow.service"

    # A retired hub certificate is reissued once, then trusted.
    : > "$r1/calls"; : > "$r1/var/lib/winterflow-control/hub-trust-calls"; : > "$r1/var/lib/winterflow-control/retire-once"
    echo "old" > "$r1/var/lib/winterflow-control/pki/pki-args"
    run_cp "$r1"
    [ "$RUN_STATUS" -eq 0 ] && pass "retired cert: installer succeeds" || fail "retired cert: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    [ "$(grep -c . "$r1/var/lib/winterflow-control/hub-trust-calls")" -eq 2 ] && pass "retired cert: trusted again after reissue" || fail "retired cert: trusted again after reissue" "$(cat "$r1/var/lib/winterflow-control/hub-trust-calls")"
    [ "$(grep -c -- '--host cp.example.com' "$r1/var/lib/winterflow-control/pki/pki-args")" -eq 2 ] && pass "retired cert: pki ran twice" || fail "retired cert: pki ran twice" "$(cat "$r1/var/lib/winterflow-control/pki/pki-args")"
    assert_contains "retired cert: says it is reissuing" "$RUN_OUT" "was retired; issuing a new one"

    # Any other hub-trust failure stops the install with its message.
    : > "$r1/var/lib/winterflow-control/trust-fail"; : > "$r1/calls"
    run_cp "$r1"
    [ "$RUN_STATUS" -ne 0 ] && pass "hub-trust failure: installer fails" || fail "hub-trust failure: installer fails" "status 0"
    assert_contains "hub-trust failure: names the step and the error" "$RUN_OUT" "winterflow-api hub-trust failed: hub-trust: boom"
    assert_not_contains "hub-trust failure: services not restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-api"
    rm -f "$r1/var/lib/winterflow-control/trust-fail"

    # Credentials that are tampered with or missing stop the install before
    # the hub env is rewritten.
    hub_env_before="$(cat "$r1/etc/winterflow/control-plane-hub.env")"
    for m in trust-badenv trust-noenv; do
        : > "$r1/var/lib/winterflow-control/$m"; : > "$r1/calls"
        run_cp "$r1"
        [ "$RUN_STATUS" -ne 0 ] && pass "${m}: installer fails" || fail "${m}: installer fails" "status 0"
        assert_contains "${m}: says the credentials were refused" "$RUN_OUT" "the hub's Redis credentials were refused"
        [ "$(cat "$r1/etc/winterflow/control-plane-hub.env")" = "$hub_env_before" ] && pass "${m}: hub env untouched" || fail "${m}: hub env untouched" "changed"
        assert_not_contains "${m}: services not restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-api"
        rm -f "$r1/var/lib/winterflow-control/$m"
    done
    assert_not_contains "tampered env: nothing of it reaches the hub env" "$(cat "$r1/etc/winterflow/control-plane-hub.env")" "LD_PRELOAD"

    # A changed --hub-addr retires the previous hub id's certificates after
    # trusting the new one; the password stays out of every argv.
    cpd="$r1/var/lib/winterflow-control"
    : > "$r1/runuser-args"; rm -f "$cpd/hub-retire-calls"
    run_cp "$r1" --hub-addr Hub-New.example.com:50051
    [ "$RUN_STATUS" -eq 0 ] && pass "changed hub id: installer succeeds" || fail "changed hub id: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "changed hub id: old id retired" "$(cat "$cpd/hub-retire-calls" 2>/dev/null)" "hub-retire --hub cp.example.com DATABASE_URL=postgres://winterflow:${pg_pw}@"
    assert_contains "changed hub id: retire gets the API's Redis (deletes the old user)" "$(cat "$cpd/hub-retire-calls" 2>/dev/null)" "REDIS_ADDR=127.0.0.1:6380 REDIS_PASSWORD=${redis_pw} REDIS_TLS=true"
    assert_contains "changed hub id: hub env names the new hub's user" "$(cat "$r1/etc/winterflow/control-plane-hub.env")" "REDIS_USERNAME=hub:hub-new.example.com"
    [ "$(grep -n 'hub-trust' "$r1/runuser-args" | tail -1 | cut -d: -f1)" -lt "$(grep -n 'hub-retire' "$r1/runuser-args" | cut -d: -f1)" ] \
        && pass "changed hub id: retire after trust" || fail "changed hub id: retire after trust" "$(cat "$r1/runuser-args")"
    assert_not_contains "changed hub id: password never in runuser's argv" "$(cat "$r1/runuser-args")" "$pg_pw"
    [ -z "$(kept "$r1" RETIRE_HUB_IDS)" ] && pass "changed hub id: nothing left to retire" || fail "changed hub id: nothing left to retire" "$(kept "$r1" RETIRE_HUB_IDS)"
    rm -f "$cpd/hub-retire-calls"
    run_cp "$r1"
    [ ! -e "$cpd/hub-retire-calls" ] && pass "unchanged hub id: no retire" || fail "unchanged hub id: no retire" "$(cat "$cpd/hub-retire-calls")"

    # A failed retire is kept and retried by the next run; "nothing to
    # retire" counts as done; moving back to an old id never retires it.
    : > "$cpd/retire-fail"
    run_cp "$r1" --hub-addr hub-third.example.com:50051
    [ "$RUN_STATUS" -eq 0 ] && pass "failed retire: installer still succeeds" || fail "failed retire: installer still succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "failed retire: warns" "$RUN_OUT" "could not retire the certificates of the previous hub id hub-new.example.com"
    [ "$(kept "$r1" RETIRE_HUB_IDS)" = "hub-new.example.com" ] && pass "failed retire: kept for the next run" || fail "failed retire: kept for the next run" "$(kept "$r1" RETIRE_HUB_IDS)"
    # Nothing left to retire but the Redis user's release failed: not done.
    rm -f "$cpd/retire-fail" "$cpd/hub-retire-calls"; : > "$cpd/retire-none-redisfail"
    run_cp "$r1"
    assert_contains "nothing to retire, release failed: warns" "$RUN_OUT" "could not retire the certificates of the previous hub id hub-new.example.com"
    [ "$(kept "$r1" RETIRE_HUB_IDS)" = "hub-new.example.com" ] && pass "nothing to retire, release failed: kept for the next run" || fail "nothing to retire, release failed: kept for the next run" "$(kept "$r1" RETIRE_HUB_IDS)"
    rm -f "$cpd/retire-none-redisfail" "$cpd/hub-retire-calls"; : > "$cpd/retire-none"
    run_cp "$r1"
    assert_contains "failed retire: retried" "$(cat "$cpd/hub-retire-calls" 2>/dev/null)" "hub-retire --hub hub-new.example.com"
    [ -z "$(kept "$r1" RETIRE_HUB_IDS)" ] && pass "nothing to retire: done" || fail "nothing to retire: done" "$(kept "$r1" RETIRE_HUB_IDS)"
    rm -f "$cpd/retire-none" "$cpd/hub-retire-calls"; : > "$cpd/retire-fail"
    run_cp "$r1" --hub-addr cp.example.com:50051
    [ "$(kept "$r1" RETIRE_HUB_IDS)" = "hub-third.example.com" ] && pass "moved back: only the left id pending" || fail "moved back: only the left id pending" "$(kept "$r1" RETIRE_HUB_IDS)"
    rm -f "$cpd/retire-fail" "$cpd/hub-retire-calls"
    run_cp "$r1" --hub-addr hub-third.example.com:50051
    [ -z "$(kept "$r1" RETIRE_HUB_IDS)" ] || fail "moved back again: current id never pending" "$(kept "$r1" RETIRE_HUB_IDS)"
    assert_not_contains "moved back again: current id never retired" "$(cat "$cpd/hub-retire-calls" 2>/dev/null)" "--hub hub-third.example.com"
    assert_contains "moved back again: old id retired" "$(cat "$cpd/hub-retire-calls" 2>/dev/null)" "--hub cp.example.com"
    run_cp "$r1" --hub-addr cp.example.com:50051

    # A real rerun over a state file from before the rename: its JWT_SECRET
    # becomes ENCRYPTION_KEY with the same value, in the state and API env.
    sed -i 's/^ENCRYPTION_KEY=/JWT_SECRET=/' "$r1/etc/winterflow/control-plane.env"
    run_cp "$r1"
    [ "$RUN_STATUS" -eq 0 ] && pass "legacy real rerun: succeeds" || fail "legacy real rerun: succeeds" "status $RUN_STATUS: $RUN_OUT"
    [ "$(kept "$r1" ENCRYPTION_KEY)" = "$enc" ] && ! grep -q '^JWT_SECRET=' "$r1/etc/winterflow/control-plane.env" \
        && pass "legacy real rerun: state renamed, value kept" || fail "legacy real rerun: state renamed, value kept" "$(grep -E '^(JWT_SECRET|ENCRYPTION_KEY)=' "$r1/etc/winterflow/control-plane.env")"
    api_env_legacy="$(cat "$r1/etc/winterflow/control-plane-api.env")"
    assert_contains "legacy real rerun: api env has the same key" "$api_env_legacy" "ENCRYPTION_KEY=${enc}"
    assert_not_contains "legacy real rerun: api env has no JWT_SECRET" "$api_env_legacy" "JWT_SECRET"

    # An API without the string WEB_PORT (an older release) reads only the
    # old names, so it gets both, pinned or not; the next newer one drops them.
    # api_program ROOT old|new: which one the mirror has.
    api_program() {
        local f="$1/r2/winterflow-api-linux-amd64"
        sed -i '/^# .*WEB_PORT/d; /^# an older fake/d' "$f"
        case "$2" in
            new)  sed -i '1a # WEB_PORT WEB_LISTEN_ADDR: this fake knows the new names' "$f" ;;
            old)  sed -i '1a # an older fake: API_LISTEN_ADDR' "$f" ;;
            deaf) sed -i '1a # an older fake, with no listen address' "$f" ;;
        esac
        (cd "$1/r2" && sha256sum winterflow-*-linux-amd64 > SHA256SUMS)
    }
    web_names() { grep -E '^(WEB|API)_(PORT|LISTEN_ADDR)=' "$1/etc/winterflow/control-plane-api.env" | tr '\n' ' '; }
    new_names="WEB_LISTEN_ADDR=127.0.0.1 WEB_PORT=8080 "
    both_names="WEB_LISTEN_ADDR=127.0.0.1 API_LISTEN_ADDR=127.0.0.1 WEB_PORT=8080 API_PORT=8080 "
    # names_after NAME WANT: the last run succeeded and wrote WANT.
    names_after() { [ "$RUN_STATUS" -eq 0 ] && [ "$(web_names "$r6")" = "$2" ] && pass "web names: $1" || fail "web names: $1" "status $RUN_STATUS, $(web_names "$r6"): $RUN_OUT"; }
    r6="$tmp/real6"; mkdir -p "$r6"; make_stubs "$r6"
    api_program "$r6" old; run_cp "$r6"; names_after "fresh, old program" "$both_names"
    assert_contains "web names: the old line is explained" "$(cat "$r6/etc/winterflow/control-plane-api.env")" "# read only by releases before the WEB_PORT rename; safe to remove after upgrading"
    assert_not_contains "web names: state file has the new name only" "$(cat "$r6/etc/winterflow/control-plane.env")" "API_PORT"
    run_cp "$r6"; names_after "rerun, old program" "$both_names"
    api_program "$r6" new; run_cp "$r6"; names_after "upgrade from old to new" "$new_names"
    run_cp "$r6" --version v9.0.0; names_after "pinned new program" "$new_names"
    api_program "$r6" old; run_cp "$r6" --version v0.1.0; names_after "pinned old program" "$both_names"
    # An API that knows no listen address name would listen everywhere.
    api_program "$r6" new; run_cp "$r6"
    before="$(cat "$r6/etc/winterflow"/*.env)"; bin_before="$(cat "$r6/usr/local/bin/winterflow-api")"
    api_program "$r6" deaf; run_cp "$r6"
    [ "$RUN_STATUS" -ne 0 ] && [ "$(cat "$r6/etc/winterflow"/*.env)" = "$before" ] && [ "$(cat "$r6/usr/local/bin/winterflow-api")" = "$bin_before" ] \
        && pass "no listen address: refused, nothing changed" || fail "no listen address: refused, nothing changed" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "no listen address: says why" "$RUN_OUT" "listen on every address"

    # A downgrade that fails after the binary is replaced leaves an API that
    # still finds its port and address.
    api_program "$r6" new; run_cp "$r6"; names_after "before the failed downgrade, new names only" "$new_names"
    bin_before="$(cat "$r6/usr/local/bin/winterflow-api")"
    : > "$r6/pki-fail"
    api_program "$r6" old; run_cp "$r6"
    [ "$RUN_STATUS" -ne 0 ] && [ "$(cat "$r6/usr/local/bin/winterflow-api")" != "$bin_before" ] \
        && pass "failed downgrade: failed after the binary was replaced" || fail "failed downgrade: failed after the binary was replaced" "status $RUN_STATUS: $RUN_OUT"
    case " $(web_names "$r6")" in
        *" API_LISTEN_ADDR=127.0.0.1 "*) case " $(web_names "$r6")" in *" API_PORT=8080 "*) pass "failed downgrade: old names written" ;; *) fail "failed downgrade: old names written" "$(web_names "$r6")" ;; esac ;;
        *) fail "failed downgrade: old names written" "$(web_names "$r6")" ;;
    esac
    [ "$(stat -c %a "$r6/etc/winterflow/control-plane-api.env")" = 600 ] && pass "failed downgrade: api env 0600" || fail "failed downgrade: api env 0600" "$(stat -c %a "$r6/etc/winterflow/control-plane-api.env")"
    rm "$r6/pki-fail"; run_cp "$r6"; names_after "downgrade, rerun" "$both_names"

    # A drop-in's web settings stop the run where they would be read otherwise.
    dd="$r6/etc/systemd/system/winterflow-api.service.d"; own="$r6/etc/winterflow-own.env"; mkdir -p "$dd"
    # stops NAME PROGRAM DROPIN OWN WANT: nothing changed, output says WANT.
    stops() {
        printf '%s\n' "$3" > "$dd/override.conf"; printf '%s\n' "$4" > "$own"; api_program "$r6" "$2"
        before="$(cat "$r6/etc/winterflow"/*.env)"; bin_before="$(cat "$r6/usr/local/bin/winterflow-api")"
        run_cp "$r6"
        [ "$RUN_STATUS" -ne 0 ] && [ "$(cat "$r6/etc/winterflow"/*.env)" = "$before" ] && [ "$(cat "$r6/usr/local/bin/winterflow-api")" = "$bin_before" ] \
            && pass "drop-in: $1: stops" || fail "drop-in: $1: stops" "status $RUN_STATUS: $RUN_OUT"
        assert_contains "drop-in: $1: says" "$RUN_OUT" "$5"
    }
    loads=$'[Service]\nEnvironmentFile=/etc/winterflow-own.env'
    stops "old name" new "$loads" $'# mine\nAPI_LISTEN_ADDR=0.0.0.0' "${own} line 2 sets API_LISTEN_ADDR"
    stops "Environment= new name" new $'[Service]\nEnvironment=WEB_PORT=9001' "" "${dd}/override.conf line 2 sets WEB_PORT"
    assert_not_contains "drop-in: Environment=: not into the installer's file" "$RUN_OUT" "or into"
    stops "older: a wider address over the loopback one" old "$loads" "API_LISTEN_ADDR=0.0.0.0" "${own} line 1 sets API_LISTEN_ADDR"
    stops "older: new name" old "$loads" "WEB_LISTEN_ADDR=10.0.0.5" "${own} line 1 sets WEB_LISTEN_ADDR"
    printf '%s\n' "$loads" > "$dd/override.conf"; echo WEB_PORT=8080 > "$own"
    api_program "$r6" new; run_cp "$r6"; names_after "a new name in a drop-in's file" "$new_names"
    assert_contains "drop-in: a new name in a file: the address above is not claimed" "$RUN_OUT" "proxy Caddy to what is set there"
    stops "an empty new name" new "$loads" "WEB_LISTEN_ADDR=" "${own} line 1 sets WEB_LISTEN_ADDR to nothing"
    stops "older: a specifier" old $'[Service]\nEnvironmentFile=/etc/%i.env' "" "/etc/%i.env"
    rm -rf "$dd" "$own"
    dd="$r6/run/systemd/system/service.d"; mkdir -p "$dd"
    stops "a runtime drop-in for all services" new $'[Service]\nEnvironment=API_PORT=1' "" "${dd}/override.conf line 2"
    rm -rf "$dd" "$own"

    # A downgrade writes the port in use, even when it fails afterwards.
    for p in 70000:8080 009001:9001; do
        api_program "$r6" new; run_cp "$r6"
        sed -i "s/^WEB_PORT=.*/WEB_PORT=${p%:*}/" "$r6/etc/winterflow/control-plane-api.env"
        : > "$r6/pki-fail"; api_program "$r6" old; run_cp "$r6"; rm "$r6/pki-fail"
        grep -qx "API_PORT=${p#*:}" "$r6/etc/winterflow/control-plane-api.env" \
            && pass "failed downgrade, WEB_PORT=${p%:*}: the port in use" || fail "failed downgrade, WEB_PORT=${p%:*}: the port in use" "$(web_names "$r6")"
    done
    run_cp "$r6" --port 09001
    [ "$RUN_STATUS" -eq 0 ] && grep -qx "API_PORT=9001" "$r6/etc/winterflow/control-plane-api.env" \
        && pass "--port with a leading zero is written normalised" || fail "--port with a leading zero is written normalised" "$(web_names "$r6") $RUN_OUT"
    run_cp "$r6" --port 8080

    before="$(cat "$r6/etc/winterflow"/*.env)"
    api_program "$r6" new; rm "$r6/r2/winterflow-api-linux-amd64"; run_cp "$r6" --port 9999
    [ "$RUN_STATUS" -ne 0 ] && [ "$(cat "$r6/etc/winterflow"/*.env)" = "$before" ] \
        && pass "web names: a failed download leaves the config alone" || fail "web names: a failed download leaves the config alone" "status $RUN_STATUS"

    # The same for the port: a state file with the old name, written anew.
    sed -i 's/^WEB_PORT=.*/API_PORT=8484/' "$r1/etc/winterflow/control-plane.env"
    run_cp "$r1"
    [ "$RUN_STATUS" -eq 0 ] && [ "$(kept "$r1" WEB_PORT)" = 8484 ] && ! grep -q '^API_PORT=' "$r1/etc/winterflow/control-plane.env" \
        && pass "old port name real rerun: state renamed, value kept" || fail "old port name real rerun: state renamed, value kept" "status $RUN_STATUS: $(grep PORT= "$r1/etc/winterflow/control-plane.env")"
    api_env_legacy="$(cat "$r1/etc/winterflow/control-plane-api.env")"
    assert_contains "old port name real rerun: api env" "$api_env_legacy" "WEB_PORT=8484"
    assert_not_contains "old port name real rerun: api env has no old name" "$api_env_legacy" "API_PORT"

    # Real uninstall: units and binaries go, data and config stay.
    : > "$r1/calls"
    RUN_STATUS=0
    RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" bash "$SCRIPT" --uninstall </dev/null 2>&1)" || RUN_STATUS=$?
    [ "$RUN_STATUS" -eq 0 ] && pass "uninstall: succeeds" || fail "uninstall: succeeds" "status $RUN_STATUS: $RUN_OUT"
    [ ! -e "$r1/etc/systemd/system/winterflow-api.service" ] && [ ! -e "$r1/usr/local/bin/winterflow-hub" ] \
        && pass "uninstall: units and binaries removed" || fail "uninstall: units and binaries removed" "still there"
    [ -f "$r1/var/lib/winterflow-control/pki/ca.key" ] && [ -f "$r1/etc/winterflow/control-plane.env" ] && [ -f "$r1/etc/redis/redis-winterflow.conf" ] \
        && pass "uninstall: CA, state and redis config kept" || fail "uninstall: CA, state and redis config kept" "removed"
    [ -f "$r1/var/lib/redis/winterflow/users.acl" ] && pass "uninstall: redis users kept" || fail "uninstall: redis users kept" "removed"
    assert_contains "uninstall: redis instance disabled" "$(cat "$r1/calls")" "systemctl disable --now redis-server@winterflow.service"
    [ ! -e "$r1/etc/systemd/system/redis-server@winterflow.service.d" ] && pass "uninstall: redis drop-in removed" || fail "uninstall: redis drop-in removed" "still there"

    # An agent beside the control plane is fine, under its new name too, which is
    # the standalone's: the control plane is installed, updated and removed.
    r7="$tmp/real7"; mkdir -p "$r7"; make_stubs "$r7"; mkdir -p "$r7/etc/winterflow" "$r7/var/lib/winterflow"
    printf 'CLOUD_CONNECTED=true\nAGENT_DATA_DIR=%s/var/lib/winterflow\n' "$r7" > "$r7/etc/winterflow/winterflow.env"
    was="$(cat "$r7/etc/winterflow/winterflow.env")"
    for args in "" "" "--uninstall"; do
        # shellcheck disable=SC2086 # a word list
        run_cp "$r7" $args
        [ "$RUN_STATUS" -eq 0 ] && pass "beside an agent: '$args' works" || fail "beside an agent: '$args' works" "status $RUN_STATUS: $RUN_OUT"
    done
    [ "$(cat "$r7/etc/winterflow/winterflow.env")" = "$was" ] && pass "beside an agent: its settings stay" || fail "beside an agent: its settings stay" "$(cat "$r7/etc/winterflow/winterflow.env")"
    # The server says so in hub.json too, in the folder its service runs in.
    echo AGENT_DATA_DIR=. > "$r7/etc/winterflow/winterflow.env"; echo '{}' > "$r7/var/lib/winterflow/hub.json"; run_cp "$r7"
    [ "$RUN_STATUS" -eq 0 ] && pass "beside an agent with hub.json: works" || fail "beside an agent with hub.json: works" "status $RUN_STATUS: $RUN_OUT"
    r8="$tmp/real8"; mkdir -p "$r8"; make_stubs "$r8"; mkdir -p "$r8/etc/winterflow"; echo ENCRYPTION_KEY=x > "$r8/etc/winterflow/winterflow.env"; run_cp "$r8"
    [ "$RUN_STATUS" -ne 0 ] && [ ! -e "$r8/usr/local/bin/winterflow-api" ] && pass "beside a standalone: refused" || fail "beside a standalone: refused" "status $RUN_STATUS"
    assert_contains "beside a standalone: says why" "$RUN_OUT" "a standalone WinterFlow install exists"

    # A role that exists without a kept password is refused, not overwritten.
    r2="$tmp/real2"; mkdir -p "$r2"; make_stubs "$r2"; : > "$r2/role"
    run_cp "$r2"
    [ "$RUN_STATUS" -ne 0 ] && pass "existing role without a kept password refused" || fail "existing role without a kept password refused" "status 0"
    assert_contains "existing role: says what to do" "$RUN_OUT" "has no POSTGRES_PASSWORD"
    assert_not_contains "existing role: password not changed" "$(cat "$r2/calls")" "ROLE"

    # Redis 6 has no ACL selectors: refused before anything is installed.
    r5="$tmp/real5"; mkdir -p "$r5"; make_stubs "$r5"; : > "$r5/redis-6"
    run_cp "$r5"
    [ "$RUN_STATUS" -ne 0 ] && pass "redis 6: refused" || fail "redis 6: refused" "status 0"
    assert_contains "redis 6: says why" "$RUN_OUT" "Redis >= 7"
    [ ! -e "$r5/usr/local/bin/winterflow-api" ] && pass "redis 6: nothing installed" || fail "redis 6: nothing installed" "binary installed"

    # A tampered download fails the checksum and installs nothing.
    r3="$tmp/real3"; mkdir -p "$r3"; make_stubs "$r3"
    echo tampered >> "$r3/r2/winterflow-api-linux-amd64"
    run_cp "$r3"
    [ "$RUN_STATUS" -ne 0 ] && pass "checksum mismatch: installer fails" || fail "checksum mismatch: installer fails" "status 0"
    assert_contains "checksum mismatch: says so" "$RUN_OUT" "checksum mismatch for winterflow-api-linux-amd64"
    [ ! -e "$r3/usr/local/bin/winterflow-api" ] && pass "checksum mismatch: nothing installed" || fail "checksum mismatch: nothing installed" "binary installed"

    # Missing packages are installed after asking (--yes answers).
    r4="$tmp/real4"; mkdir -p "$r4"; make_stubs "$r4"; : > "$r4/no-postgresql.service"
    run_cp "$r4"
    assert_contains "missing postgres: installed with apt-get" "$(cat "$r4/calls")" "apt-get install -y postgresql"
    grep -qx "apt-get install -y postgresql" "$r4/calls" && pass "missing postgres: only postgresql installed" || fail "missing postgres: only postgresql installed" "$(grep apt-get "$r4/calls")"
    [ "$RUN_STATUS" -ne 0 ] && pass "missing postgres: still missing after apt fails the run" || fail "missing postgres: still missing after apt fails the run" "status 0"
fi

echo
if [ "$FAILURES" -eq 0 ]; then echo "ALL TESTS PASSED"; else echo "${FAILURES} TEST(S) FAILED"; exit 1; fi
