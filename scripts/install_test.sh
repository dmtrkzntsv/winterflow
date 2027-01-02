#!/usr/bin/env bash
#
# Tests for scripts/install.sh. Uses --dry-run so nothing on the host is
# touched and root is not required. Run: bash scripts/install_test.sh
set -uo pipefail

INSTALL_SH="$(cd "$(dirname "$0")" && pwd)/install.sh"
FAILURES=0
# No test sees or changes the accounts of this machine.
. "$(dirname "$0")/fake_users.sh"
# shellcheck source=scripts/fake_certs.sh
. "$(dirname "$0")/fake_certs.sh"

pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n     %s\n' "$1" "$2"; FAILURES=$((FAILURES + 1)); }

assert_contains() {
    # assert_contains "test name" "haystack" "needle"
    if grep -qF -- "$3" <<<"$2"; then pass "$1"; else fail "$1" "missing: $3"; fi
}

assert_not_contains() {
    if grep -qF -- "$3" <<<"$2"; then fail "$1" "unexpected: $3"; else pass "$1"; fi
}

# A dry run reads the installed server: an empty root, not this machine's.
empty="$(mktemp -d)"
trap 'rm -rf "$empty"; fake_users_remove; fake_certs_remove' EXIT
dry() { WF_INSTALL_ROOT="$empty" bash "$INSTALL_SH" --dry-run "$@"; }

# --- Basics -------------------------------------------------------------------

bash -n "$INSTALL_SH" && pass "syntax check" || fail "syntax check" "bash -n failed"

out="$(bash "$INSTALL_SH" --help)" || fail "--help exits 0" "exit $?"
assert_contains "--help documents log rotation" "$out" "journalctl --namespace winterflow --vacuum-time=1s"
assert_contains "--help documents --dry-run" "$out" "--dry-run"
assert_contains "--help documents --cpu-quota" "$out" "--cpu-quota"

bash "$INSTALL_SH" --nonsense >/dev/null 2>&1 && fail "unknown option rejected" "exit 0" || pass "unknown option rejected"

# --- Curl-pipe safety ---------------------------------------------------------

# The curl | bash path: the whole script must parse before anything runs
# (main-wrapper, so a truncated download cannot execute half a script), and
# piped runs must never prompt — sudo's use_pty relays the pipe, not the
# keyboard, so any tty read would hang with no way to type or Ctrl-C out.
src="$(cat "$INSTALL_SH")"
assert_contains "script body runs via a main wrapper" "$src" 'main "$@"'
assert_not_contains "piped runs never read /dev/tty (hangs under sudo use_pty)" "$src" "</dev/tty"
assert_contains "piped install announces non-interactive defaults" "$src" "using defaults, no questions"
assert_contains "piped --purge refuses to default to yes" "$src" "refusing to purge without a terminal to confirm on"

out_pipe="$(cat "$INSTALL_SH" | WF_INSTALL_ROOT="$empty" bash -s -- --dry-run 2>&1)" || fail "piped dry-run exits 0" "exit $?"
assert_contains "piped: env file rendered" "$out_pipe" "WEB_PORT=8080"
assert_contains "piped: unit rendered" "$out_pipe" "User=winterflow"

out_pipe_help="$(cat "$INSTALL_SH" | bash -s -- --help 2>&1)" || fail "piped --help exits 0" "exit $?"
assert_contains "piped --help points at the repo" "$out_pipe_help" "github.com"

# --- Release download ---------------------------------------------------------

# The download itself needs network + a published release, so assert the
# checkable contract: --version is documented, the asset naming matches
# .goreleaser.yaml, every supported arch is mapped, and downloads are
# checksum-verified.
assert_contains "--help documents --version" "$(bash "$INSTALL_SH" --help)" "--version TAG"
assert_contains "asset naming matches goreleaser" "$src" "winterflow-%s-%s"
assert_contains "amd64 mapped" "$src" "x86_64"
assert_contains "arm64 mapped" "$src" "aarch64"
assert_contains "32-bit arm mapped" "$src" "armv7l"
assert_contains "downloads are checksum-verified" "$src" "sha256sum -c"
assert_contains "release download is HTTPS from the project repo" "$src" 'GITHUB_REPO="dmtrkzntsv/winterflow"'
assert_not_contains "no stale CLI claim in the closing message" "$src" "winterflow <command>"

# --- Validation ---------------------------------------------------------------

dry --port abc >/dev/null 2>&1 && fail "non-numeric port rejected" "exit 0" || pass "non-numeric port rejected"
dry --port 70000 >/dev/null 2>&1 && fail "out-of-range port rejected" "exit 0" || pass "out-of-range port rejected"
dry --cpu-quota abc >/dev/null 2>&1 && fail "non-numeric cpu quota rejected" "exit 0" || pass "non-numeric cpu quota rejected"

# --- Docker prerequisites -----------------------------------------------------

# The install path itself needs root and a Docker-less host, so assert the
# contract that is checkable here: the offer is documented, the download is
# HTTPS-only, and the compose plugin is handled separately from the engine.
help_out="$(bash "$INSTALL_SH" --help)"
assert_contains "--help documents the docker install offer" "$help_out" "offers to install Docker and the compose plugin"
src="$(cat "$INSTALL_SH")"
assert_contains "docker installer is fetched over https" "$src" 'DOCKER_INSTALL_URL="https://get.docker.com"'
assert_contains "docker install is behind a confirm" "$src" "Download and run Docker's official install script?"
assert_contains "compose plugin install is behind its own confirm" "$src" "Install the docker-compose-plugin package?"
assert_not_contains "docker install script is never piped straight to a shell" "$src" "| sh -"

# --- Service user -------------------------------------------------------------

dry --user root >/dev/null 2>&1 \
    && fail "--user root rejected" "exit 0" || pass "--user root rejected"
dry --user 'bad name' >/dev/null 2>&1 \
    && fail "--user with invalid characters rejected" "exit 0" || pass "--user with invalid characters rejected"
dry --user '' >/dev/null 2>&1 \
    && fail "empty --user rejected" "exit 0" || pass "empty --user rejected"

out_user="$(dry --user winterflow-svc 2>&1)" || fail "--user dry-run exits 0" "exit $?"
assert_contains "unit: --user applied" "$out_user" "User=winterflow-svc"
assert_contains "unit: group defaults to the user name" "$out_user" "Group=winterflow-svc"

# An existing account keeps its real primary group (user-private groups are a
# convention, not a rule) so the data dir is chgrp-able.
me="$(id -un)"
if [ "$me" != "root" ]; then
    out_me="$(dry --user "$me" 2>&1)" || fail "--user <existing> dry-run exits 0" "exit $?"
    assert_contains "unit: existing user applied" "$out_me" "User=${me}"
    assert_contains "unit: existing user's primary group resolved" "$out_me" "Group=$(id -gn)"
fi

assert_contains "--help documents the service user prompt" "$(bash "$INSTALL_SH" --help)" "Must not be root."

# --- Dry run: generated env file ---------------------------------------------

out="$(dry --port 9090 --cpu-quota 250 --memory-max 1G 2>&1)" \
    || fail "dry-run exits 0" "exit $?"

assert_contains "env: web port applied" "$out" "WEB_PORT=9090"
assert_contains "env: sqlite database" "$out" "DATABASE_URL=sqlite://${empty}/var/lib/winterflow/winterflow.sqlite"
assert_contains "env: encryption key placeholder (not generated in dry-run)" "$out" "ENCRYPTION_KEY=<generated-at-install-time>"
assert_not_contains "env: no legacy JWT_SECRET" "$out" "JWT_SECRET"
assert_contains "env: ingress http port documented" "$out" "#INGRESS_HTTP_PORT=80"
assert_contains "env: ingress https port documented" "$out" "#INGRESS_HTTPS_PORT=443"
# The other ingress options are settings now (Settings -> Server -> Domains):
# copied from env once at the first start, then ignored, so the installer
# no longer lists them.
for moved in INGRESS_ENABLED INGRESS_ACME_EMAIL INGRESS_RATE_LIMIT_RPS INGRESS_RATE_LIMIT_BURST \
    INGRESS_TRUSTED_PROXIES BACKUP_RETENTION_DAYS EXPOSE_PORT_RANGE METRICS_ENABLED METRICS_DISK_INTERVAL; do
    assert_not_contains "env: moved option $moved not listed" "$out" "$moved"
done
assert_contains "env: agent identity directory" "$out" "HUB_CERT_DIR=${empty}/var/lib/winterflow/data/hub-certs"
assert_not_contains "env: no legacy CA subject" "$out" "HUB_CA_SUBJECT"
assert_not_contains "env: no legacy server subject" "$out" "HUB_SERVER_SUBJECT"
assert_not_contains "env: no legacy extensions file" "$out" "HUB_CERT_EXT_PATH"

# --- Port prompt --------------------------------------------------------------

assert_contains "--help documents the port question" "$help_out" "asks which port"
assert_contains "interactive port question exists" "$src" "Which port should the WinterFlow web UI listen on?"
assert_contains "port question skipped with --port/--yes" "$src" 'if [ "$PORT_EXPLICIT" -eq 0 ] && [ "$ASSUME_YES" -eq 0 ]; then'

# --- Dry run: unit — logging must be rotatable & deletable --------------------

assert_contains "unit: dedicated journal namespace" "$out" "LogNamespace=winterflow"
assert_contains "unit: journald log rate limit" "$out" "LogRateLimitIntervalSec="
assert_contains "journald: rotation size cap" "$out" "SystemMaxUse=200M"
assert_contains "journald: rotation file size" "$out" "SystemMaxFileSize=20M"
assert_contains "journald: retention limit" "$out" "MaxRetentionSec=1month"
assert_contains "journald: persistent storage" "$out" "Storage=persistent"

# --- Dry run: unit — resource limits (thermal safety) -------------------------

assert_contains "unit: cpu quota applied" "$out" "CPUQuota=250%"
assert_contains "unit: memory cap applied" "$out" "MemoryMax=1G"
assert_contains "unit: no restart once the hub refused the server" "$out" "RestartPreventExitStatus=78"
assert_contains "unit: task cap" "$out" "TasksMax="
assert_contains "unit: fd limit" "$out" "LimitNOFILE="

# --- Dry run: unit — hardening survives the rework ----------------------------

assert_contains "unit: starts via the serve subcommand" "$out" "ExecStart=${empty}/usr/local/bin/winterflow serve"
assert_contains "unit: runs as service user" "$out" "User=winterflow"
assert_contains "unit: strict protect system" "$out" "ProtectSystem=strict"
assert_contains "unit: no new privileges" "$out" "NoNewPrivileges=true"
assert_contains "unit: bind 80/443 capability" "$out" "AmbientCapabilities=CAP_NET_BIND_SERVICE"
assert_contains "unit: capability bounding set" "$out" "CapabilityBoundingSet=CAP_NET_BIND_SERVICE"
assert_not_contains "unit: no CAP_SYS_PTRACE (disk I/O comes from cgroup io.stat)" "$out" "CAP_SYS_PTRACE"
assert_contains "unit: data dir writable" "$out" "ReadWritePaths=${empty}/var/lib/winterflow"
assert_contains "unit: docker socket writable" "$out" "ReadWritePaths=-/run/docker.sock"
assert_contains "unit: /mnt writable for local storages" "$out" "ReadWritePaths=-/mnt"
assert_contains "unit: /media writable for local storages" "$out" "ReadWritePaths=-/media"
assert_not_contains "unit: never runs as root" "$out" "User=root"

# --- Dry run defaults ---------------------------------------------------------

out_default="$(dry 2>&1)" || fail "default dry-run exits 0" "exit $?"
assert_contains "default port 8080" "$out_default" "WEB_PORT=8080"
assert_not_contains "default: no old port name" "$out_default" "API_PORT"
assert_not_contains "default: every interface, no address line" "$out_default" "LISTEN_ADDR"
# Default memory cap = half of RAM, clamped to 512M..2G (sized to the box:
# Raspberry Pi-class boards get a real cap, big hosts don't over-reserve).
mem_kb="$(awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null || echo 0)"
if [ "${mem_kb:-0}" -gt 0 ]; then
    half_mb=$(( mem_kb / 2048 ))
    [ "$half_mb" -ge 512 ]  || half_mb=512
    [ "$half_mb" -le 2048 ] || half_mb=2048
    assert_contains "default memory cap from RAM" "$out_default" "MemoryMax=${half_mb}M"
else
    assert_contains "default memory cap fallback" "$out_default" "MemoryMax=1G"
fi
# Default CPU quota = (cores-1)*100, floored at 100.
cores="$(nproc 2>/dev/null || echo 2)"
want=$(( (cores - 1) * 100 )); [ "$want" -ge 100 ] || want=100
assert_contains "default cpu quota from core count" "$out_default" "CPUQuota=${want}%"

# --- Pinned release: JWT_SECRET compat line -----------------------------------

# Releases before the rename sign sessions with JWT_SECRET (an empty one is
# accepted), so a pinned install writes it too, with the key's value.
out_pin="$(dry --version v260823.1 2>&1)" || fail "pinned dry-run exits 0" "exit $?"
assert_contains "pinned: encryption key" "$out_pin" "ENCRYPTION_KEY=<generated-at-install-time>"
assert_contains "pinned: compat JWT_SECRET with the same value" "$out_pin" "JWT_SECRET=<generated-at-install-time>"
assert_contains "pinned: compat line explained" "$out_pin" "# read only by releases before the ENCRYPTION_KEY rename; safe to remove after upgrading"

# --- Rerun: JWT_SECRET is renamed to ENCRYPTION_KEY --------------------------

# A rerun keeps the env file but reconciles the key lines, value unchanged
# (a new key would make stored alert channels unreadable). The function is
# exercised on its own: the real rerun path needs root.
mig_tmp="$(mktemp -d)"
eval "$(awk '$0 == "# --- shared: legacy-jwt-secret ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
eval "$(awk '$0 == "# --- shared: env-file ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
eval "$(sed -n '/^reconcile_encryption_key() {$/,/^}$/p' "$INSTALL_SH")"
if declare -F reconcile_encryption_key >/dev/null && declare -F render_legacy_jwt_secret >/dev/null; then
    log() { :; }; warn() { :; }; die() { echo "die: $*" >&2; return 1; }
    compat_comment="# read only by releases before the ENCRYPTION_KEY rename; safe to remove after upgrading"
    reconcile() { RELEASE_VERSION="$2" reconcile_encryption_key "$mig_tmp/$1"; cat "$mig_tmp/$1"; }

    printf 'API_PORT=8080\nJWT_SECRET=abc123def456\nDATABASE_URL=sqlite://x\n' > "$mig_tmp/legacy.env"
    mig="$(reconcile legacy.env "")"
    [ "$mig" = "$(printf 'API_PORT=8080\nENCRYPTION_KEY=abc123def456\nDATABASE_URL=sqlite://x')" ] \
        && pass "rerun migration: renamed in place, value kept" || fail "rerun migration: renamed in place, value kept" "$mig"
    [ "$(reconcile legacy.env "")" = "$mig" ] && pass "rerun migration: idempotent" || fail "rerun migration: idempotent" "$(cat "$mig_tmp/legacy.env")"

    printf 'ENCRYPTION_KEY=\nJWT_SECRET=abc123\n' > "$mig_tmp/empty.env"
    mig="$(reconcile empty.env "")"
    [ "$mig" = "ENCRYPTION_KEY=abc123" ] && pass "rerun migration: an empty ENCRYPTION_KEY takes JWT_SECRET" \
        || fail "rerun migration: an empty ENCRYPTION_KEY takes JWT_SECRET" "$mig"

    printf 'ENCRYPTION_KEY=new\nJWT_SECRET=old\n' > "$mig_tmp/both.env"
    mig="$(reconcile both.env "")"
    [ "$mig" = "$(printf 'ENCRYPTION_KEY=new\nJWT_SECRET=old')" ] \
        && pass "rerun migration: a different JWT_SECRET is left alone" || fail "rerun migration: a different JWT_SECRET is left alone" "$mig"

    printf 'A=1\nENCRYPTION_KEY=same\n%s\nJWT_SECRET=same\nB=2\n' "$compat_comment" > "$mig_tmp/equal.env"
    mig="$(reconcile equal.env "")"
    [ "$mig" = "$(printf 'A=1\nENCRYPTION_KEY=same\nB=2')" ] \
        && pass "rerun migration: unpinned drops an equal JWT_SECRET and its comment" || fail "rerun migration: unpinned drops an equal JWT_SECRET and its comment" "$mig"

    printf 'ENCRYPTION_KEY=kept\n' > "$mig_tmp/new.env"
    mig="$(reconcile new.env "")"
    [ "$mig" = "ENCRYPTION_KEY=kept" ] && pass "rerun migration: a current file is unchanged" || fail "rerun migration: a current file is unchanged" "$mig"

    printf 'A=1\nJWT_SECRET=abc123\nB=2\n' > "$mig_tmp/pinned.env"
    mig="$(reconcile pinned.env v260823.1)"
    want="$(printf 'A=1\nENCRYPTION_KEY=abc123\n%s\nJWT_SECRET=abc123\nB=2' "$compat_comment")"
    [ "$mig" = "$want" ] && pass "rerun pinned: key renamed and the compat line written" || fail "rerun pinned: key renamed and the compat line written" "$mig"
    [ "$(reconcile pinned.env v260823.1)" = "$want" ] && pass "rerun pinned: idempotent" || fail "rerun pinned: idempotent" "$(cat "$mig_tmp/pinned.env")"
    mig="$(reconcile pinned.env "")"
    [ "$mig" = "$(printf 'A=1\nENCRYPTION_KEY=abc123\nB=2')" ] \
        && pass "rerun after unpinning: compat line removed" || fail "rerun after unpinning: compat line removed" "$mig"

    printf 'ENCRYPTION_KEY=new\nJWT_SECRET=old\n' > "$mig_tmp/pin-differ.env"
    mig="$(reconcile pin-differ.env v260823.1)"
    [ "$mig" = "$(printf 'ENCRYPTION_KEY=new\n%s\nJWT_SECRET=new' "$compat_comment")" ] \
        && pass "rerun pinned: compat line follows ENCRYPTION_KEY" || fail "rerun pinned: compat line follows ENCRYPTION_KEY" "$mig"

    printf 'A=1\n' > "$mig_tmp/none.env"
    mig="$(reconcile none.env v260823.1)"
    [ "$mig" = "A=1" ] && pass "rerun: no key at all is left alone" || fail "rerun: no key at all is left alone" "$mig"
else
    fail "rerun migration: reconcile_encryption_key found" "not defined in $INSTALL_SH"
fi
rm -rf "$mig_tmp"
assert_contains "rerun reconciles a kept env file" "$(cat "$INSTALL_SH")" 'reconcile_encryption_key "$ENV_FILE"'

# --- Web port and address -----------------------------------------------------

assert_contains "--help documents --listen" "$help_out" "--listen ADDR"
assert_contains "--help: --listen defaults to all interfaces" "$help_out" "all interfaces"

for a in 127.0.0.1 0.0.0.0 192.168.1.10 255.255.255.255 :: ::1 fe80::1 2001:DB8::a:1 1:2:3:4:5:6:7:8 1:2:3:4:5:6:7:: ::ffff:10.0.0.1; do
    o="$(dry --listen "$a" 2>&1)" || fail "--listen $a accepted" "exit $?: $o"
    [ "$(grep -xF "WEB_LISTEN_ADDR=$a" <<<"$o")" ] && pass "--listen $a written" || fail "--listen $a written" "$(grep LISTEN <<<"$o")"
    assert_not_contains "--listen $a: no old name" "$o" "API_LISTEN_ADDR"
done
for a in "" localhost example.com 256.1.1.1 999.9.9.9 1.2.3 1.2.3.4.5 01.2.3.4 1.2.3.4:80 '[::1]' 127.0.0.1/8 ' 127.0.0.1' '127.0.0.1 ' \
    : ::: 1::2::3 :1:2:3:4:5:6:7 1:2:3:4:5:6:7: 1:2:3:4:5:6:7 1:2:3:4:5:6:7:8:9 1:2:3:4:5:6:7::8 12345::1 fe80::1%eth0 ::1.2.3 1.2.3.4::1 \
    ::g $'127.0.0.1\nLD_PRELOAD=/x' $'::1\nLD_PRELOAD=/x' '$(id)' '*'; do
    o="$(dry --listen "$a" 2>&1)" && fail "--listen $(printf %q "$a") refused" "exit 0" || pass "--listen $(printf %q "$a") refused"
    assert_contains "--listen $(printf %q "$a"): says why" "$o" "--listen needs"
    assert_not_contains "--listen $(printf %q "$a"): nothing rendered" "$o" "###"
done

# The names follow the program that is installed, not --version: one without
# the string WEB_PORT in it (an older release) reads only the old names and
# gets both. A dry run without a program shows the new ones.
port_comment="# read only by releases before the WEB_PORT rename; safe to remove after upgrading"
listen_comment="# read only by releases before the WEB_LISTEN_ADDR rename; safe to remove after upgrading"
o="$(dry --version v0.1.0 --listen 127.0.0.1 2>&1)"
assert_not_contains "dry run, pinned: no old port name" "$o" "API_PORT"
assert_not_contains "dry run, pinned: no old address name" "$o" "API_LISTEN_ADDR"

web_tmp="$(mktemp -d)"
printf '#!/bin/sh\n# API_PORT API_LISTEN_ADDR\n\0\377\n' > "$web_tmp/old-bin"
printf '#!/bin/sh\n# API_PORT\n\0\377\n' > "$web_tmp/deaf-bin"
printf '#!/bin/sh\n\0\377xWEB_PORTx API_PORT WEB_LISTEN_ADDR\n' > "$web_tmp/new-bin"
chmod +x "$web_tmp"/*-bin
o="$(dry --binary "$web_tmp/old-bin" --port 9090 --listen 127.0.0.1 2>&1)"
[[ "$o" == *$'\nWEB_PORT=9090\n'"$port_comment"$'\nAPI_PORT=9090\nWEB_LISTEN_ADDR=127.0.0.1\n'"$listen_comment"$'\nAPI_LISTEN_ADDR=127.0.0.1\n'* ]] \
    && pass "dry run, old program: both names, same values" || fail "dry run, old program: both names, same values" "$o"
assert_not_contains "dry run, old program: no address line without --listen" "$(dry --binary "$web_tmp/old-bin" 2>&1)" "LISTEN_ADDR"
assert_not_contains "dry run, new program: no old name" "$(dry --binary "$web_tmp/new-bin" 2>&1)" "API_PORT"

# A rerun renames the lines of a kept file. On its own, as above; real
# reruns are further down.
eval "$(awk '$0 == "# --- shared: web-port-names ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
eval "$(awk '$0 == "# --- shared: env-file ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
eval "$(awk '$0 == "# --- shared: connected ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
eval "$(awk '$0 == "# --- shared: server ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
for fn in plain_number reconcile_encryption_key web_env_bare web_env_port rename_env_line reconcile_web_names render_first_run warn_kept_flags; do
    eval "$(sed -n "/^${fn}() {\$/,/^}\$/p" "$INSTALL_SH")"
done
if declare -F web_env_value render_web_env rename_env_line reconcile_web_names render_first_run warn_kept_flags >/dev/null; then
    log() { :; }; warn() { echo "warning: $*" >&2; }; die() { echo "die: $*" >&2; return 1; }
    # renamed NAME OLD_PROGRAM(0|1) CONTENT WANT: the file after a run, and after another.
    renamed() {
        local f="$web_tmp/web.env" got
        printf '%s\n' "$3" > "$f"
        WEB_OLD_NAMES="$2" reconcile_web_names "$f" 2>"$web_tmp/warn"
        got="$(cat "$f")"
        [ "$got" = "$4" ] && pass "web names: $1" || fail "web names: $1" "$got"
        WEB_OLD_NAMES="$2" reconcile_web_names "$f" 2>"$web_tmp/warn2"
        [ "$(cat "$f")" = "$4" ] && [ ! -s "$web_tmp/warn2" ] && pass "web names: $1, again" \
            || fail "web names: $1, again" "$(cat "$f" "$web_tmp/warn2")"
    }
    old=$'# mine: API_PORT stays\nLOG_LEVEL=info\nAPI_PORT=9000\nWEB_URL=http://localhost:9000\nAPI_LISTEN_ADDR=127.0.0.1\nX=a\\b $c'
    new="$(sed 's/^API_PORT=/WEB_PORT=/; s/^API_LISTEN_ADDR=/WEB_LISTEN_ADDR=/' <<<"$old")"
    both="$(awk -v p="$port_comment" -v l="$listen_comment" '{ print }
        /^WEB_PORT=/ { print p; print "API_PORT=9000" }
        /^WEB_LISTEN_ADDR=/ { print l; print "API_LISTEN_ADDR=127.0.0.1" }' <<<"$new")"
    renamed "old names renamed in place, the rest kept" 0 "$old" "$new"
    renamed "a current file is unchanged" 0 "$new" "$new"
    renamed "blanks before =" 0 $'API_PORT =0\nAPI_LISTEN_ADDR\t= ::1' $'WEB_PORT=0\nWEB_LISTEN_ADDR=::1'
    renamed "a new name with a blank before =" 0 $'WEB_PORT =0\nAPI_PORT=9000' 'WEB_PORT=0'
    renamed "old program writes both" 1 "$old" "$both"
    renamed "old program over new names only adds the old" 1 "$new" "$both"
    renamed "new program drops the old" 0 "$both" "$new"
    renamed "new program, neither name adds nothing" 0 "A=1" "A=1"
    renamed "an empty new name takes the old" 0 $'WEB_PORT=\nAPI_PORT=9000' "WEB_PORT=9000"
    renamed "a quoted empty new name takes the old" 0 $'WEB_PORT=""\nAPI_PORT=9000' "WEB_PORT=9000"
    renamed "an empty address stays empty" 0 "API_LISTEN_ADDR=" "WEB_LISTEN_ADDR="
    [ ! -s "$web_tmp/warn" ] && pass "web names: nothing to warn about" || fail "web names: nothing to warn about" "$(cat "$web_tmp/warn")"
    renamed "different values, the new one wins" 0 $'API_PORT=9000\nWEB_PORT=9001' "WEB_PORT=9001"
    assert_contains "web names: different values are said" "$(cat "$web_tmp/warn")" "WEB_PORT is kept"
    renamed "old program, different values, both get the new one" 1 $'WEB_PORT=9001\nAPI_PORT=9000' \
        "$(printf 'WEB_PORT=9001\n%s\nAPI_PORT=9001' "$port_comment")"
    assert_contains "web names: old program, different values are said" "$(cat "$web_tmp/warn")" "WEB_PORT is kept"

    renamed "values that differ only in quotes and blanks are equal" 0 $'WEB_PORT="9000"\nAPI_PORT= 9000 ' 'WEB_PORT="9000"'
    [ ! -s "$web_tmp/warn" ] && pass "web names: quotes and blanks are no difference" || fail "web names: quotes and blanks are no difference" "$(cat "$web_tmp/warn")"
    # systemd accepts blanks before a name.
    renamed "leading blanks" 0 $' API_PORT=9000\n\t API_LISTEN_ADDR=127.0.0.1\n X=1' $'WEB_PORT=9000\nWEB_LISTEN_ADDR=127.0.0.1\n X=1'
    renamed "leading blanks, new name wins" 0 $'API_PORT=9000\n  WEB_PORT=9001' "WEB_PORT=9001"
    # systemd drops blanks around a name and its value.
    renamed "blanks before =" 0 $'API_PORT = 9000\n API_LISTEN_ADDR\t= 127.0.0.1\nX = 1' $'WEB_PORT=9000\nWEB_LISTEN_ADDR=127.0.0.1\nX = 1'
    renamed "blanks before =, new name wins" 0 $'API_PORT = 9000\nWEB_PORT = 9001' "WEB_PORT=9001"
    printf 'ENCRYPTION_KEY = abc\n JWT_SECRET =abc\nX=1\n' > "$web_tmp/key.env"
    RELEASE_VERSION="" reconcile_encryption_key "$web_tmp/key.env" 2>"$web_tmp/warn"
    [ "$(cat "$web_tmp/key.env")" = $'ENCRYPTION_KEY=abc\nX=1' ] && pass "encryption key: blanks before =" \
        || fail "encryption key: blanks before =" "$(cat "$web_tmp/key.env" "$web_tmp/warn")"
    # Without a port an older program would listen on a random one.
    renamed "old program, no port line" 1 "A=1" "$(printf 'A=1\nWEB_PORT=8080\n%s\nAPI_PORT=8080' "$port_comment")"
    renamed "old program, empty port" 1 $'API_PORT=""\nA=1' "$(printf 'WEB_PORT=8080\n%s\nAPI_PORT=8080\nA=1' "$port_comment")"
    renamed "new program, empty port" 0 "WEB_PORT=" "WEB_PORT="

    printf 'API_PORT=9000\n' > "$web_tmp/mode.env"; chmod 640 "$web_tmp/mode.env"
    before="$(stat -c '%a %u %g %i' "$web_tmp/mode.env")"
    WEB_OLD_NAMES=0 reconcile_web_names "$web_tmp/mode.env"
    [ "$(stat -c '%a %u %g %i' "$web_tmp/mode.env")" = "$before" ] && pass "web names: mode and owner kept" \
        || fail "web names: mode and owner kept" "$(stat -c '%a %u %g %i' "$web_tmp/mode.env")"
    [ -z "$(ls "$web_tmp" | grep 'env\.')" ] && pass "web names: no temp file left" || fail "web names: no temp file left" "$(ls "$web_tmp")"

    # The final address is the file's: a kept file ignores --port.
    # first CONTENT [LAN_IP] -> what the installer says last.
    first() { printf '%s\n' "$1" > "$web_tmp/first.env"; INSTALL_ROOT="$web_tmp/root" WEB_PORT=7777 render_first_run "$web_tmp/first.env" "${2-192.168.1.5}"; }
    assert_contains "first run: old names only" "$(first API_PORT=9000)" "http://192.168.1.5:9000/register"
    assert_contains "first run: old names only, this machine" "$(first API_PORT=9000)" "http://localhost:9000/register"
    assert_contains "first run: new name wins" "$(first $'WEB_PORT=9001\nAPI_PORT=9000')" "http://192.168.1.5:9001/register"
    assert_contains "first run: quoted value" "$(first 'WEB_PORT="9001"')" "http://192.168.1.5:9001/register"
    assert_contains "first run: no port line" "$(first A=1)" "http://192.168.1.5:8080/register"
    assert_contains "first run: unusable port" "$(first WEB_PORT=abc)" "http://192.168.1.5:8080/register"
    assert_contains "first run: no LAN address" "$(first WEB_PORT=9000 "")" "http://localhost:9000/register"
    assert_contains "first run: wildcard address" "$(first $'WEB_PORT=9000\nWEB_LISTEN_ADDR=0.0.0.0')" "http://192.168.1.5:9000/register"
    o="$(first $'API_PORT=9000\nAPI_LISTEN_ADDR=127.0.0.1')"
    assert_contains "first run: loopback" "$o" "http://127.0.0.1:9000/register"
    assert_contains "first run: loopback, only from here" "$o" "on this machine"
    assert_not_contains "first run: loopback, no LAN address" "$o" "192.168.1.5"
    assert_not_contains "first run: loopback after blanks" "$(first '  WEB_LISTEN_ADDR=127.0.0.1')" "192.168.1.5"
    assert_contains "first run: IPv6 loopback" "$(first WEB_LISTEN_ADDR=::1)" "http://[::1]:8080/register"
    o="$(first WEB_LISTEN_ADDR=10.0.0.9)"
    assert_contains "first run: one address" "$o" "http://10.0.0.9:8080/register"
    assert_not_contains "first run: one address, not localhost" "$o" "localhost"
    assert_contains "first run: blanks before =" "$(first 'WEB_PORT = 9002')" "http://192.168.1.5:9002/register"
    # The service reads the port with strconv.Atoi.
    for p in 009001 +9001 +009001 000000009001; do
        assert_contains "first run: port $p" "$(first "WEB_PORT=$p")" "http://192.168.1.5:9001/register"
    done
    for p in 99999999999999999999 070000; do
        assert_contains "first run: port $p is unusable" "$(first "WEB_PORT=$p")" "http://192.168.1.5:8080/register"
    done
    o="$(first WEB_PORT=0)"
    assert_contains "first run: switched off" "$o" "WEB_PORT=0"
    assert_not_contains "first run: switched off, no address" "$o" "http://"

    # A connected server has no page to register on.
    mkdir -p "$web_tmp/conn/data"; echo '{}' > "$web_tmp/conn/data/hub.json"
    for l in CLOUD_CONNECTED=true CLOUD_CONNECTED=1 'CLOUD_CONNECTED="True"' "AGENT_DATA_DIR=$web_tmp/conn/data" "AGENT_DATA_DIR='$web_tmp/conn/data'"; do
        o="$(first "$l")"
        assert_contains "first run: connected, ${l%%=*}" "$o" "managed in Winterflow cloud"
        assert_not_contains "first run: connected, ${l%%=*}, no address" "$o" "/register"
    done
    assert_contains "first run: connected, relative data folder" "$(mkdir -p "$web_tmp/root/var/lib"; cp -r "$web_tmp/conn" "$web_tmp/root/var/lib/winterflow"; first AGENT_DATA_DIR=data)" "managed in Winterflow cloud"
    rm -rf "$web_tmp/root"
    assert_contains "first run: not connected" "$(first CLOUD_CONNECTED=false)" "/register"

    # --port and --listen don't change a kept file; the run says so.
    o="$(WEB_PORT=9090 PORT_EXPLICIT=1 WEB_LISTEN_ADDR=127.0.0.1 warn_kept_flags /etc/x.env 2>&1)"
    assert_contains "kept file: --port is not applied" "$o" "--port 9090 is not applied"
    assert_contains "kept file: --listen is not applied" "$o" "--listen 127.0.0.1 is not applied"
    o="$(WEB_PORT=8080 PORT_EXPLICIT=0 WEB_LISTEN_ADDR="" warn_kept_flags /etc/x.env 2>&1)"
    [ -z "$o" ] && pass "kept file: nothing said without the flags" || fail "kept file: nothing said without the flags" "$o"
else
    fail "web names: helpers found" "not defined in $INSTALL_SH"
fi

# Real runs against a scratch root, with everything that would touch this
# machine stubbed. Not as root: a missed stub must not be able to.
if [ "$(id -u)" -eq 0 ]; then
    echo "skip real-run tests (running as root)"
else
    real_id="$(command -v id)"; real_install="$(command -v install)"
    root="$web_tmp/root"; bin="$web_tmp/stubs"; envf="$root/etc/winterflow/winterflow.env"
    mkdir -p "$bin" "$web_tmp/release" "$web_tmp/tmp" "$root/etc/systemd/system" "$root/usr/local/bin" "$root/var/lib"
    echo '{}' > "$web_tmp/daemon.json"
    cat > "$bin/id" <<STUB
#!/bin/sh
[ "\$1" = "-u" ] && [ \$# -eq 1 ] && { echo 0; exit 0; }
case "\$1 \$2" in "-gn winterflow"|"-nG winterflow") echo winterflow; exit 0 ;; "winterflow "|"-u winterflow") echo 999; exit 0 ;; esac
exec "$real_id" "\$@"
STUB
    cat > "$bin/install" <<STUB
#!/bin/bash
args=()
while [ \$# -gt 0 ]; do case "\$1" in -o|-g) shift 2 ;; *) args+=("\$1"); shift ;; esac; done
exec "$real_install" "\${args[@]}"
STUB
    # curl serves release/<name>; a missing one fails like a 404.
    cat > "$bin/curl" <<STUB
#!/bin/sh
out=""; url=""
while [ \$# -gt 0 ]; do case "\$1" in -o) out="\$2"; shift 2 ;; *) url="\$1"; shift ;; esac; done
cp "$web_tmp/release/\${url##*/}" "\$out" 2>/dev/null
STUB
    # At a restart the env file is what the program would read.
    printf '#!/bin/sh\n[ "$1" != --version ] || echo "systemd 255"\n[ "$1" != restart ] || cp "%s" "%s"\necho "systemctl $*" >> "%s"\nexit 0\n' "$envf" "$web_tmp/at-start.env" "$web_tmp/calls" > "$bin/systemctl"
    printf '#!/bin/sh\ncase "$1" in -s) echo Linux;; -m) echo x86_64;; esac\n' > "$bin/uname"
    printf '#!/bin/sh\necho 192.168.1.5\n' > "$bin/hostname"
    printf '#!/bin/sh\nexit 2\n' > "$bin/getent"
    # These log; rm also refuses anything outside this test's folder.
    for c in docker userdel; do printf '#!/bin/sh\necho "%s $*" >> "%s"\n[ "$1 $2" != "container inspect" ] || echo %s\nexit 0\n' "$c" "$web_tmp/calls" "'abc123 {\"dev.winterflow.tunnel\":\"t\"}'" > "$bin/$c"; done
    cat > "$bin/rm" <<STUB
#!/bin/bash
for a in "\$@"; do case "\$a" in -*|"$web_tmp"/*) ;; *) echo "rm outside: \$a" >> "$web_tmp/calls"; exit 0 ;; esac; done
exec /bin/rm "\$@"
STUB
    for c in chown useradd usermod sleep; do printf '#!/bin/sh\nexit 0\n' > "$bin/$c"; done
    chmod +x "$bin"/*
    # release old|new|none: what the download gives.
    release() {
        rm -f "$web_tmp/release"/*
        [ "$1" != none ] || return 0
        cp "$web_tmp/$1-bin" "$web_tmp/release/winterflow-linux-amd64"
        (cd "$web_tmp/release" && sha256sum winterflow-linux-amd64 > checksums.txt)
    }
    # real [args] -> piped install into the scratch root: R_OUT, R_STATUS
    real() {
        R_STATUS=0; rm -f "$web_tmp/at-start.env"
        R_OUT="$(PATH="$bin:$PATH" WF_INSTALL_ROOT="$root" DOCKER_DAEMON_JSON="$web_tmp/daemon.json" TMPDIR="$web_tmp/tmp" \
            bash -s -- "$@" < "$INSTALL_SH" 2>&1)" || R_STATUS=$?
    }
    names() { grep -E '^(WEB|API)_(PORT|LISTEN_ADDR)=' "$web_tmp/at-start.env" | tr '\n' ' '; }
    # started NAME WANT: the run succeeded and the service started with WANT.
    started() {
        [ "$R_STATUS" -eq 0 ] && [ "$(names)" = "$2" ] && pass "real: $1" || fail "real: $1" "status $R_STATUS, $(names): $R_OUT"
    }
    fresh() { rm -rf "$root/etc/winterflow"; }
    new_names="WEB_PORT=9000 WEB_LISTEN_ADDR=127.0.0.1 "
    both_names="WEB_PORT=9000 API_PORT=9000 WEB_LISTEN_ADDR=127.0.0.1 API_LISTEN_ADDR=127.0.0.1 "

    release new; fresh; real --port 009000 --listen 127.0.0.1
    started "--port with leading zeros" "$new_names"
    assert_contains "real: --port with leading zeros, WEB_URL" "$(cat "$envf")" "WEB_URL=http://localhost:9000"
    assert_contains "real: --port with leading zeros, address" "$R_OUT" "http://127.0.0.1:9000/register"
    release new; fresh; real --port 9000 --listen 127.0.0.1
    started "fresh, new latest" "$new_names"
    assert_contains "real: final address" "$R_OUT" "http://127.0.0.1:9000/register"
    release old; fresh; real --port 9000 --listen 127.0.0.1
    started "fresh, old latest" "$both_names"
    real; started "rerun, old latest" "$both_names"
    assert_contains "real: rerun, final address from the file" "$R_OUT" "http://127.0.0.1:9000/register"
    release new; real; started "upgrade from old to new: the old lines go" "$new_names"
    assert_not_contains "real: upgrade drops the comments too" "$(grep -E 'WEB_(PORT|LISTEN_ADDR) rename' "$envf")" "rename"
    release old; real --version v0.1.0; started "downgrade to an old release" "$both_names"
    release new; real --version v9.0.0; started "pinned new release" "$new_names"
    real --binary "$web_tmp/old-bin"; started "--binary, old" "$both_names"
    real --binary "$web_tmp/new-bin"; started "--binary, new" "$new_names"
    printf 'API_PORT=9000\nAPI_LISTEN_ADDR=127.0.0.1\nENCRYPTION_KEY=abc\n' > "$envf"
    real; started "rerun over the old names, new program" "$new_names"
    printf 'API_PORT=9000\nAPI_LISTEN_ADDR=127.0.0.1\nENCRYPTION_KEY=abc\n' > "$envf"
    before="$(cat "$envf")"
    release none; real
    [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
        && pass "real: a failed download leaves the config alone" || fail "real: a failed download leaves the config alone" "status $R_STATUS: $(cat "$envf")"
    release new; echo x >> "$web_tmp/release/winterflow-linux-amd64"; real
    [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] \
        && pass "real: a bad checksum leaves the config alone" || fail "real: a bad checksum leaves the config alone" "status $R_STATUS: $(cat "$envf")"
    release old; real; started "rerun over the old names, old program" "$both_names"
    printf 'ENCRYPTION_KEY=abc\n' > "$envf"
    real; started "kept file without a port, old program" "WEB_PORT=8080 API_PORT=8080 "

    # An older program takes port 0 as any free port, on every interface: a
    # UI that was switched off would come on. Refused before anything changes.
    for line in WEB_PORT=0 'WEB_PORT="0"' ' WEB_PORT=00' WEB_PORT=000000 WEB_PORT=+0 API_PORT=0; do
        printf '%s\nENCRYPTION_KEY=abc\n' "$line" > "$envf"; before="$(cat "$envf")"
        echo installed-before > "$root/usr/local/bin/winterflow"
        real
        [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
            && [ "$(cat "$root/usr/local/bin/winterflow")" = installed-before ] \
            && pass "real: UI off ('$line'), old program refused, nothing changed" \
            || fail "real: UI off ('$line'), old program refused, nothing changed" "status $R_STATUS: $(cat "$envf") $R_OUT"
        assert_contains "real: UI off ('$line'): says why" "$R_OUT" "cannot switch the web UI off"
    done
    release new; real; started "UI off, new program" "WEB_PORT=0 "
    assert_contains "real: UI off, new program: says so" "$R_OUT" "switched off"
    printf 'WEB_PORT = 0\nENCRYPTION_KEY=abc\n' > "$envf"; before="$(cat "$envf")"
    release old; real
    [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
        && pass "real: UI off with blanks before =, old program refused" || fail "real: UI off with blanks before =, old program refused" "status $R_STATUS: $(cat "$envf")"

    # A program that knows no listen address name would listen everywhere.
    # refused_deaf NAME ENV_LINES ARGS...: nothing changed.
    refused_deaf() {
        local name="$1"; printf '%s\n' "$2" ENCRYPTION_KEY=abc > "$envf"; before="$(cat "$envf")"; shift 2
        echo installed-before > "$root/usr/local/bin/winterflow"
        real --binary "$web_tmp/deaf-bin" "$@"
        [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
            && [ "$(cat "$root/usr/local/bin/winterflow")" = installed-before ] \
            && pass "real: no listen address, $name: refused" || fail "real: no listen address, $name: refused" "status $R_STATUS: $R_OUT"
        assert_contains "real: no listen address, $name: says why" "$R_OUT" "listen on every address"
    }
    refused_deaf "kept new name" "WEB_LISTEN_ADDR=127.0.0.1"
    refused_deaf "kept old name" "API_LISTEN_ADDR = 127.0.0.1"
    refused_deaf "asked for" "WEB_PORT=9000" --listen 127.0.0.1
    fresh; mkdir -p "$root/etc/winterflow"; rm -f "$web_tmp/at-start.env"
    real --binary "$web_tmp/deaf-bin" --listen 127.0.0.1
    [ "$R_STATUS" -ne 0 ] && [ ! -e "$envf" ] && pass "real: no listen address, fresh --listen: refused" || fail "real: no listen address, fresh --listen: refused" "status $R_STATUS: $R_OUT"
    real --binary "$web_tmp/deaf-bin"; started "no listen address, none asked for" "WEB_PORT=8080 API_PORT=8080 "

    # A downgrade writes the names both versions read before the binary is
    # replaced: a failed or interrupted run leaves no program without them.
    cp "$bin/install" "$web_tmp/install.stub"
    sed -i "2i case \"\\\$*\" in */usr/local/bin/.winterflow.*) cp '$envf' '$web_tmp/at-install.env' ;; esac" "$bin/install"
    printf 'WEB_PORT=9000\nWEB_LISTEN_ADDR=127.0.0.1\nENCRYPTION_KEY=abc\n' > "$envf"
    release old; real
    [ "$(grep -cE '^(WEB|API)_(PORT|LISTEN_ADDR)=' "$web_tmp/at-install.env")" = 4 ] \
        && pass "real: downgrade writes both names before the binary" || fail "real: downgrade writes both names before the binary" "$(cat "$web_tmp/at-install.env")"
    printf 'API_PORT=9000\nENCRYPTION_KEY=abc\n' > "$envf"
    release new; real
    [ "$(grep -c '^API_PORT=' "$web_tmp/at-install.env")" = 1 ] \
        && pass "real: upgrade keeps the old name until the binary is replaced" || fail "real: upgrade keeps the old name until the binary is replaced" "$(cat "$web_tmp/at-install.env")"
    cp "$web_tmp/install.stub" "$bin/install"

    # The program is replaced in one step: when the new one can't be written
    # whole, the old one is still there.
    printf 'WEB_PORT=9000\nENCRYPTION_KEY=abc\n' > "$envf"
    echo installed-before > "$root/usr/local/bin/winterflow"
    sed -i '2i case "$*" in */usr/local/bin/*) f="${@: -1}"; echo half > "$f"; exit 1 ;; esac' "$bin/install"
    release new; real
    [ "$R_STATUS" -ne 0 ] && [ "$(ls -A "$root/usr/local/bin")" = winterflow ] && [ "$(cat "$root/usr/local/bin/winterflow")" = installed-before ] \
        && pass "real: disk full, the program stays whole" || fail "real: disk full, the program stays whole" "status $R_STATUS: $(ls -A "$root/usr/local/bin") $R_OUT"
    cp "$web_tmp/install.stub" "$bin/install"

    # A rerun runs the service as the user it has.
    unitf="$root/etc/systemd/system/winterflow.service"
    me="$("$real_id" -un)"
    real --user "$me"; real
    assert_contains "real: a rerun keeps the service user" "$(cat "$unitf")" "User=${me}"
    rm -f "$unitf"

    # A server connected to Winterflow cloud is install-agent.sh's, under its
    # old name or the new one. Nothing is written beside or over it.
    tree() { (cd "$root" && find . -type f -exec sha256sum {} + -o -type l -printf '%p -> %l\n' | sort); }
    refused_agent() {
        local before; before="$(tree)"; rm -f "$web_tmp/calls"
        real
        [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
            && pass "real: $1: refused, nothing changed" || fail "real: $1: refused, nothing changed" "status $R_STATUS: $R_OUT"
        assert_contains "real: $1: names winterflow" "$R_OUT" "winterflow "
        assert_contains "real: $1: names winterflow-agent" "$R_OUT" "winterflow-agent"
        assert_contains "real: $1: names install-agent.sh" "$R_OUT" "install-agent.sh"
    }
    agentu="$root/etc/systemd/system/winterflow-agent.service"
    printf '[Service]\nExecStart=%s/usr/local/bin/winterflow-agent\n' "$root" > "$agentu"
    refused_agent "beside an agent's service"
    real --yes --purge
    [ "$R_STATUS" -eq 1 ] && [ -f "$envf" ] && pass "real: no purge beside an agent" || fail "real: no purge beside an agent" "status $R_STATUS: $R_OUT"
    rm -f "$agentu"; echo program > "$root/usr/local/bin/winterflow-agent"
    refused_agent "beside an agent's program"
    rm -f "$root/usr/local/bin/winterflow-agent"
    printf 'CLOUD_CONNECTED=true\nENCRYPTION_KEY=abc\n' > "$envf"
    refused_agent "on a connected server"
    printf 'ENCRYPTION_KEY=abc\nAGENT_DATA_DIR=%s/var/lib/winterflow/data\n' "$root" > "$envf"
    mkdir -p "$root/var/lib/winterflow/data"; echo '{}' > "$root/var/lib/winterflow/data/hub.json"
    refused_agent "on a server with a hub.json"
    rm -f "$root/var/lib/winterflow/data/hub.json"

    # A server that was disconnected from Winterflow cloud is a standalone: only
    # its program is updated, and nobody is sent to a registration.
    sed 's/WEB_PORTx/& disconnected.json/' "$web_tmp/new-bin" > "$web_tmp/left-bin"; chmod +x "$web_tmp/left-bin"
    ld="$root/var/lib/winterflow"
    # left_server ENV_LINE...
    left_server() {
        printf '%s\n' "AGENT_DATA_DIR=$ld/data" "HUB_CERT_DIR=$ld/certs" API_PORT=9000 JWT_SECRET=abc "$@" > "$envf"
        printf '[Service]\nUser=%s\nExecStart=%s/usr/local/bin/winterflow serve\n' "$me" "$root" > "$unitf"
        echo installed-before > "$root/usr/local/bin/winterflow"
        mkdir -p "$ld/certs" "$ld/data"; put_certs self "$ld/certs"
        echo '{"finished":true}' > "$ld/data/disconnected.json"
        before="$(tree)"; : > "$web_tmp/calls"
    }
    for l in CLOUD_CONNECTED=true LOG_LEVEL=info; do
        left_server "$l"; real --binary "$web_tmp/left-bin" --port 8081
        [ "$R_STATUS" -eq 0 ] && cmp -s "$web_tmp/left-bin" "$root/usr/local/bin/winterflow" \
            && [ "$(tree | grep -v ' \./usr/local/bin/winterflow$')" = "$(grep -v ' \./usr/local/bin/winterflow$' <<<"$before")" ] \
            && pass "real: disconnected server ($l): only the program changes" || fail "real: disconnected server ($l): only the program changes" "status $R_STATUS: $(diff <(echo "$before") <(tree)) $R_OUT"
        assert_contains "real: disconnected server ($l): restarted" "$(cat "$web_tmp/calls")" "systemctl restart winterflow"
        assert_not_contains "real: disconnected server ($l): no registration" "$R_OUT" "/register"
        assert_contains "real: disconnected server ($l): how to sign in" "$R_OUT" "sign in with your email address and password"
        assert_contains "real: disconnected server ($l): --port is not applied" "$R_OUT" "--port 8081 is not applied"
    done
    left_server CLOUD_CONNECTED=true; real --binary "$web_tmp/new-bin"
    [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && ! grep -q "systemctl restart" "$web_tmp/calls" \
        && pass "real: disconnected server, an older program: refused" || fail "real: disconnected server, an older program: refused" "status $R_STATUS: $R_OUT"
    assert_contains "real: disconnected server, an older program: says why" "$R_OUT" "doesn't know servers that were disconnected"
    left_server CLOUD_CONNECTED=true; real --dry-run
    [ "$R_STATUS" -eq 0 ] && [ "$(tree)" = "$before" ] && pass "real: disconnected server, --dry-run" || fail "real: disconnected server, --dry-run" "status $R_STATUS: $R_OUT"
    assert_contains "real: disconnected server, --dry-run: the plan" "$R_OUT" "would replace $root/usr/local/bin/winterflow and restart winterflow"
    left_server CLOUD_CONNECTED=true; mv "$envf" "$web_tmp/away.env"; before="$(tree)"; real --binary "$web_tmp/left-bin"
    [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && pass "real: disconnected server without its settings: refused" || fail "real: disconnected server without its settings: refused" "status $R_STATUS: $R_OUT"
    assert_contains "real: disconnected server without its settings: says why" "$R_OUT" "winterflow.env is missing"
    printf '[Service]\nExecStart=%s/usr/local/bin/winterflow-agent\n' "$root" > "$agentu"; cp "$web_tmp/away.env" "$root/etc/winterflow/agent.env"; rm -f "$unitf"
    before="$(tree)"; real --binary "$web_tmp/left-bin"
    [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && pass "real: disconnected winterflow-agent: refused" || fail "real: disconnected winterflow-agent: refused" "status $R_STATUS: $R_OUT"
    assert_contains "real: disconnected winterflow-agent: install-agent.sh updates it" "$R_OUT" "Update the agent with install-agent.sh"
    rm -f "$agentu" "$root/etc/winterflow/agent.env"; mv "$web_tmp/away.env" "$envf"
    # Its settings have no key, but its data says whose it is. Emptied settings
    # don't: then nothing is removed, nor installed over it.
    for was in whole emptied; do
        left_server CLOUD_CONNECTED=true; cp -a "$root" "$web_tmp/kept"; [ "$was" = whole ] || { : > "$envf"; before="$(tree)"; }
        real --yes --purge
        if [ "$was" = whole ]; then
            [ "$R_STATUS" -eq 0 ] && [ ! -e "$ld" ] && [ ! -e "$envf" ] && pass "real: --purge of a disconnected server" || fail "real: --purge of a disconnected server" "status $R_STATUS: $R_OUT"
        else
            [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && pass "real: --purge of a disconnected server, emptied settings: refused" || fail "real: --purge of a disconnected server, emptied settings: refused" "status $R_STATUS: $R_OUT"
            real --binary "$web_tmp/left-bin"
            [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && pass "real: update of a disconnected server, emptied settings: refused" || fail "real: update of a disconnected server, emptied settings: refused" "status $R_STATUS: $R_OUT"
        fi
        rm -rf "$root"; mv "$web_tmp/kept" "$root"
    done

    # Removing it with install.sh takes the agent's old name, a link, along,
    # and with another root nothing is asked of this machine's systemd.
    ln -sfn winterflow "$root/usr/local/bin/winterflow-agent"
    : > "$web_tmp/calls"; real --yes --uninstall; rm -f "$ld/data/disconnected.json"
    [ "$R_STATUS" -eq 0 ] && [ -z "$(ls -A "$root/usr/local/bin")" ] && pass "real: --uninstall removes the link too" || fail "real: --uninstall removes the link too" "status $R_STATUS: $(ls -A "$root/usr/local/bin")"
    assert_not_contains "real: --uninstall in another root leaves systemd alone" "$(cat "$web_tmp/calls")" "systemctl"
    cp "$web_tmp/install.stub" "$bin/install"

    # Operators keep their own settings in drop-ins of the unit. Which setting
    # would win is never worked out: the run stops.
    dd="$root/etc/systemd/system/winterflow.service.d"; own="$root/etc/winterflow-own.env"
    mkdir -p "$dd"
    loads=$'[Service]\nEnvironmentFile=-/etc/winterflow-own.env'
    # dropin NAME PROGRAM MAIN DROPIN OWN: a run with these files: R_OUT, R_STATUS.
    dropin() {
        printf '%s\nENCRYPTION_KEY=abc\n' "$3" > "$envf"; before="$(cat "$envf")"
        printf '%s\n' "$4" > "$dd/override.conf"; printf '%s\n' "$5" > "$own"
        echo installed-before > "$root/usr/local/bin/winterflow"
        real --binary "$web_tmp/$2-bin"
    }
    # stops NAME PROGRAM MAIN DROPIN OWN WANT: nothing changed, output says WANT.
    stops() {
        local name="$1" want="$6"; dropin "$@"
        [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
            && [ "$(cat "$root/usr/local/bin/winterflow")" = installed-before ] \
            && pass "drop-in: $name: stops" || fail "drop-in: $name: stops" "status $R_STATUS: $R_OUT"
        assert_contains "drop-in: $name: says" "$R_OUT" "$want"
    }
    conf="${dd}/override.conf"
    stops "old name in a file" new "API_PORT=9000" "$loads" $'# API_PORT=1\n; API_PORT=1\n API_PORT = 9001' "${own} line 3 sets API_PORT"
    assert_contains "drop-in: old name in a file: what to do" "$R_OUT" "Rename it to WEB_PORT"
    stops "old address in a file" new "WEB_PORT=9000" "$loads" "API_LISTEN_ADDR=10.0.0.2" "${own} line 1 sets API_LISTEN_ADDR"
    stops "both names in a file" new "WEB_PORT=9000" "$loads" $'WEB_PORT=9001\nAPI_PORT=9001' "${own} line 2 sets API_PORT"
    stops "Environment= off switch over a file with the old name" new "API_PORT=8080" $'[Service]\nEnvironment=WEB_PORT=0' "" "${conf} line 2 sets WEB_PORT"
    assert_contains "drop-in: Environment=: what to do" "$R_OUT" "EnvironmentFile="
    stops "Environment= old name" new "WEB_PORT=9000" $'[Service]\nEnvironment="LOG_LEVEL=debug" "API_PORT=9001"' "" "${conf} line 2 sets API_PORT"
    stops "older: new name in a file" old "WEB_PORT=9000" "$loads" "WEB_PORT=9001" "${own} line 1 sets WEB_PORT"
    assert_contains "drop-in: older: what to do" "$R_OUT" "Comment the line out"
    stops "older: old name in a file" old "WEB_PORT=9000" "$loads" "API_PORT=0" "${own} line 1 sets API_PORT"
    stops "older: a wider address over a loopback one" old "WEB_LISTEN_ADDR=127.0.0.1" "$loads" "API_LISTEN_ADDR=0.0.0.0" "${own} line 1 sets API_LISTEN_ADDR"
    stops "older: Environment= off switch, no port in the file" old "A=1" $'[Service]\nEnvironment=WEB_PORT=0' "" "${conf} line 2 sets WEB_PORT"
    stops "older: Environment= old port, no port in the file" old "A=1" $'[Service]\nEnvironment=API_PORT=9001' "" "${conf} line 2 sets API_PORT"
    stops "older: a reset, then Environment=" old "WEB_PORT=9000" $'[Service]\nEnvironmentFile=\nEnvironment=WEB_PORT=0' "" "${conf} line 3 sets WEB_PORT"
    stops "no address name" deaf "WEB_PORT=9000" "$loads" "WEB_LISTEN_ADDR=0.0.0.0" "${own} line 1 sets WEB_LISTEN_ADDR"

    # goes NAME PROGRAM MAIN DROPIN OWN: the run goes through.
    goes() {
        local name="$1"; dropin "$@"
        [ "$R_STATUS" -eq 0 ] && pass "drop-in: $name: installs" || fail "drop-in: $name: installs" "status $R_STATUS: $R_OUT"
    }
    goes "nothing of the web in it" old "WEB_PORT=9000" "$loads" $'# WEB_PORT=1\nLOG_LEVEL=debug'
    assert_contains "drop-in: nothing of the web: address from the main file" "$R_OUT" "http://192.168.1.5:9000/register"
    # The address at the end is never taken from the main file when a drop-in decides.
    for set in WEB_PORT=9001 WEB_PORT=0 WEB_LISTEN_ADDR=127.0.0.1; do
        goes "new name in a file, $set" new "WEB_PORT=9000" "$loads" "$set"
        assert_not_contains "drop-in: $set: no address from the main file" "$R_OUT" "/register on"
        assert_not_contains "drop-in: $set: no URL" "$R_OUT" "http://"
        assert_contains "drop-in: $set: says which file decides" "$R_OUT" "set in ${own}"
    done
    # What cannot be read is said, and the run goes on.
    printf '%s\n' "$loads" > "$dd/override.conf"; printf 'API_PORT=9001\n' > "$own"; chmod 000 "$own"
    printf 'WEB_PORT=9000\nENCRYPTION_KEY=abc\n' > "$envf"
    release new; real; started "unreadable drop-in env file" "WEB_PORT=9000 "
    assert_contains "real: unreadable drop-in env file is said" "$R_OUT" "cannot read ${own}"
    assert_not_contains "real: unreadable drop-in env file: no URL" "$R_OUT" "http://"
    rm -f "$own"; chmod 000 "$dd/override.conf"
    real; started "unreadable drop-in" "WEB_PORT=9000 "
    assert_contains "real: unreadable drop-in is said" "$R_OUT" "cannot read ${dd}/override.conf"
    chmod 600 "$dd/override.conf"

    # A new name set to nothing would clear what the env file keeps.
    for set in 'WEB_LISTEN_ADDR=' ' WEB_LISTEN_ADDR = ""' "WEB_PORT=''"; do
        stops "empty in a file, '$set'" new "API_LISTEN_ADDR=127.0.0.1" "$loads" "$set" "${own} line 1 sets WEB_"
        assert_contains "drop-in: empty in a file, '$set': says" "$R_OUT" "to nothing"
    done
    # What cannot be checked stops an older program only.
    spec=$'[Service]\nEnvironmentFile=/etc/%N-extra.env'
    gone=$'[Service]\nEnvironmentFile=/etc/winterflow-gone.env'
    stops "older: a specifier" old "WEB_PORT=9000" "$spec" "" "/etc/%N-extra.env"
    stops "older: a required file that is not there" old "WEB_PORT=9000" "$gone" "" "/etc/winterflow-gone.env"
    stops "no address name: a specifier" deaf "WEB_PORT=9000" "$spec" "" "/etc/%N-extra.env"
    goes "a specifier, current program" new "WEB_PORT=9000" "$spec" ""
    assert_contains "drop-in: a specifier, current program: warns" "$R_OUT" "cannot follow /etc/%N-extra.env"
    printf '%s\n' "$loads" > "$dd/override.conf"; echo LOG_LEVEL=debug > "$own"; chmod 000 "$own"
    printf 'WEB_PORT=9000\nENCRYPTION_KEY=abc\n' > "$envf"; before="$(cat "$envf")"
    release old; real
    [ "$R_STATUS" -ne 0 ] && [ "$(cat "$envf")" = "$before" ] && [ ! -e "$web_tmp/at-start.env" ] \
        && pass "drop-in: older: unreadable file: stops" || fail "drop-in: older: unreadable file: stops" "status $R_STATUS: $R_OUT"
    rm -f "$own"; rm -rf "$dd"

    # Every folder systemd takes drop-ins from, for this unit and all services.
    for d in etc run usr/local/lib usr/lib; do
        for u in winterflow.service.d service.d; do
            [ "$d/$u" != etc/winterflow.service.d ] || continue
            dd="$root/$d/systemd/system/$u"; mkdir -p "$dd"
            stops "$d/$u" new "API_PORT=8080" $'[Service]\nEnvironment=WEB_PORT=0' "" "${dd}/override.conf line 2"
            rm -rf "$dd"
        done
    done

    # A downgrade writes the port in use, not the text of the file.
    for p in 70000:8080 abc:8080 009001:9001 '"+9001":9001'; do
        printf 'WEB_PORT=%s\nENCRYPTION_KEY=abc\n' "${p%:*}" > "$envf"
        release old; real; started "downgrade, WEB_PORT=${p%:*}" "WEB_PORT=${p#*:} API_PORT=${p#*:} "
    done

    # A fresh --listen address is where the UI is reached.
    for a in 10.0.0.9:10.0.0.9 'fd00::9:[fd00::9]' 127.0.0.1:localhost ::1:localhost 0.0.0.0:localhost ::/localhost; do
        case "$a" in ::/*) addr="::"; want=localhost ;; 'fd00::9:'*) addr=fd00::9; want='[fd00::9]' ;; ::1:*) addr=::1; want=localhost ;; *) addr="${a%%:*}"; want="${a#*:}" ;; esac
        release new; fresh; real --port 9000 --listen "$addr"
        grep -qxF "WEB_URL=http://${want}:9000" "$envf" && pass "fresh --listen $addr: WEB_URL" || fail "fresh --listen $addr: WEB_URL" "$(grep WEB_URL "$envf"; echo "$R_OUT")"
    done
    printf 'WEB_PORT=9000\nWEB_URL=https://flow.example.com\nENCRYPTION_KEY=abc\n' > "$envf"
    real --listen 10.0.0.9
    grep -qxF "WEB_URL=https://flow.example.com" "$envf" && pass "kept WEB_URL stays" || fail "kept WEB_URL stays" "$(cat "$envf")"

    # --purge takes the whole settings and data folders, so nobody else may
    # have anything there; and a service this script didn't write is not its own.
    kept() {
        # kept NAME TEXT [args]: refused, nothing changed.
        local name="$1" text="$2" before; shift 2
        before="$(tree)"; : > "$web_tmp/calls"; real --yes "$@"
        [ "$R_STATUS" -eq 1 ] && [ "$(tree)" = "$before" ] && pass "real: $name: refused, nothing changed" || fail "real: $name: refused, nothing changed" "status $R_STATUS: $R_OUT"
        assert_contains "real: $name: says why" "$R_OUT" "$text"
    }
    for f in control-plane.env hub.env agent.env; do
        echo SECRET=1 > "$root/etc/winterflow/$f"; kept "--purge beside $f" "$f" --purge; rm "$root/etc/winterflow/$f"
    done
    for l in "WorkingDirectory=$root/var/lib/winterflow" "EnvironmentFile=$root/etc/winterflow/mine.env" User=winterflow LogNamespace=winterflow; do
        printf '[Service]\n%s\nExecStart=/opt/x/x\n' "$l" > "$root/etc/systemd/system/apps.service"; kept "--purge beside a service with ${l%%=*}" "apps.service" --purge
    done
    rm "$root/etc/systemd/system/apps.service"
    # A login account is never deleted, so others may run as it too.
    echo "alice 1000 alice" >> "$FAKE_USERS/db"; printf '[Service]\nUser=alice\nExecStart=/opt/x/x\n' > "$root/etc/systemd/system/apps.service"
    real --purge --dry-run --user alice
    [ "$R_STATUS" -eq 0 ] && pass "real: --purge beside a service of the same login user" || fail "real: --purge beside a service of the same login user" "$R_OUT"
    rm "$root/etc/systemd/system/apps.service"
    cp "$unitf" "$web_tmp/unit.was"; printf '[Service]\nWorkingDirectory=%s/var/lib/winterflow\nExecStart=/opt/winterflow/winterflow serve\n' "$root" > "$unitf"
    for a in --purge --uninstall --port=; do [ "$a" != --port= ] || a="--cpu-quota 100"
        # shellcheck disable=SC2086 # a word list
        kept "winterflow of another installer, $a" "not written by this installer" $a
    done
    cp "$web_tmp/unit.was" "$unitf"

    # A connected server is install-agent.sh's, whatever its unit and settings
    # file are called: the agent that moved to winterflow.service has only a
    # link under its old name, and here it may be all that is left of the apps.
    cp "$envf" "$web_tmp/env.was"; d="$root/var/lib/winterflow"; ln -s winterflow "$root/usr/local/bin/winterflow-agent"
    mkdir -p "$d/certs" "$d/data/apps-data/app"; echo theirs > "$d/data/apps-data/app/compose.yml"
    for how in line hub.json env-gone-cert env-gone-hub env-gone-hub-top; do
        cp "$web_tmp/env.was" "$envf"; rm -f "$d/data/hub.json" "$d/hub.json" "$d/certs/agent.crt"
        case "$how" in
            line)             echo CLOUD_CONNECTED=true >> "$envf" ;;
            hub.json)         echo '{}' > "$d/data/hub.json" ;;
            env-gone-cert)    rm "$envf"; echo crt > "$d/certs/agent.crt" ;;
            env-gone-hub)     rm "$envf"; echo '{}' > "$d/data/hub.json" ;;
            env-gone-hub-top) rm "$envf"; echo '{}' > "$d/hub.json" ;;
        esac
        for a in --uninstall --purge "--uninstall --dry-run" "--purge --dry-run"; do
            # shellcheck disable=SC2086 # a word list
            kept "$a of a connected server ($how)" "install-agent.sh --uninstall" $a
        done
        kept "an update of a connected server ($how)" "install-agent.sh"
    done
    # With the agent of an earlier release beside it, the certificate is that one's.
    rm -f "$envf" "$d/data/hub.json" "$d/hub.json"; echo crt > "$d/certs/agent.crt"; echo HUB_HOST=h > "$root/etc/winterflow/agent.env"
    real --uninstall --dry-run
    [ "$R_STATUS" -eq 0 ] && pass "real: --uninstall without settings, the certificate is winterflow-agent's" || fail "real: --uninstall without settings, the certificate is winterflow-agent's" "$R_OUT"
    rm -rf "$root/etc/winterflow/agent.env" "$d/certs" "$d/data/apps-data/app" "$root/usr/local/bin/winterflow-agent"; cp "$web_tmp/env.was" "$envf"

    # --purge deletes only what reads as a standalone's in everything there is:
    # every combination of settings, certificate and hub.json, in the folders
    # of both installers. --uninstall keeps the data, but stops no server with
    # a trace of a connection.
    # empty_data: the scratch data folder, and only that, starts over.
    empty_data() { rm -rf -- "${web_tmp:?}/root/var/lib/winterflow"; }
    bad=""; n=0
    for settings in standalone empty missing no-key line api-url; do
        case "$settings" in
            standalone) cp "$web_tmp/env.was" "$envf" ;;
            empty)      : > "$envf" ;;
            missing)    rm -f "$envf" ;;
            no-key)     printf 'WEB_PORT=9000\n' > "$envf" ;;
            line)       { cat "$web_tmp/env.was"; echo CLOUD_CONNECTED=true; } > "$envf" ;;
            api-url)    { cat "$web_tmp/env.was"; echo WINTERFLOW_API_URL=https://api.example.com; } > "$envf" ;;
        esac
        for certs in none self own key-only signed ca-only cloud own-connected; do for folder in data/hub-certs certs; do for hub in "" data/hub.json hub.json; do
            [ "$certs" != none ] || [ "$folder" = certs ] || continue
            n=$((n + 1)); empty_data; mkdir -p "$d/data/apps-data/app"; echo theirs > "$d/data/apps-data/app/hub.json"
            put_certs "$certs" "$d/$folder"; [ -z "$hub" ] || echo '{}' > "$d/$hub"
            purge=1; uninstall=1
            case "$settings,$certs,$hub" in
                line,*|api-url,*|*,key-only,*|*,signed,*|*,ca-only,*|*,cloud,*|*,own-connected,*|*,*hub.json) ;;
                standalone,*) purge=0; uninstall=0 ;;
                *) uninstall=0 ;;
            esac
            real --purge --dry-run; o="$R_OUT"
            [ "$R_STATUS" = "$purge" ] || bad="$bad; --purge $settings/$certs/$folder/$hub: $R_STATUS"
            [ "$purge" = 0 ] || { grep -qF "$root/etc/winterflow" <<<"$o" && grep -qF "$d" <<<"$o" && grep -qF "Nothing was removed" <<<"$o"; } || bad="$bad; --purge $settings/$certs/$folder/$hub: folders not named"
            real --uninstall --dry-run
            [ "$R_STATUS" = "$uninstall" ] || bad="$bad; --uninstall $settings/$certs/$folder/$hub: $R_STATUS"
        done; done; done
    done
    [ -z "$bad" ] && pass "real: --purge and --uninstall over $n kinds of server" || fail "real: --purge and --uninstall over $n kinds of server" "$(tr ';' '\n' <<<"$bad" | wc -l) wrong$(cut -c1-1500 <<<"$bad")"
    # Further traces, each alone beside a whole standalone.
    for f in etc/winterflow/winterflow.env.old-20270101T000000Z var/lib/winterflow/data/recovery-keys.json var/lib/winterflow/data/console.sqlite var/lib/winterflow/data/console.sqlite.adopted var/lib/winterflow/data/hub-certs/enroll.env var/lib/winterflow/data/hub-certs/agent.crt.old-20270101T000000Z etc/systemd/system/winterflow.service.d/x.conf; do
        empty_data; mkdir -p "$d/data" "$unitf.d"; put_certs self "$d/data/hub-certs"; cp "$web_tmp/env.was" "$envf"
        printf '[Service]\nEnvironment=CLOUD_CONNECTED=true\n' > "$root/$f"
        kept "--purge with ${f##*/}" "${f##*/}" --purge; rm -f "${root:?}/${f:?}"; rmdir "$unitf.d"
    done
    # No trace: the database with its copies, locks and mark, there or not.
    for how in standalone no-database; do
        empty_data; put_certs self "$d/data/hub-certs"; cp "$web_tmp/env.was" "$envf"; echo '{}' > "$d/data/hub-certs/database.mark"
        for f in .copy-1 .copy-2 .copied .restore .restore-by-hand .rehearsal .before-connect .broken-20270101T000000Z; do echo x > "$d/winterflow.sqlite$f"; done
        for f in serve.lock disconnect.lock database-copy.request database-copy.answer; do echo x > "$d/data/$f"; done
        [ "$how" = no-database ] || echo x > "$d/winterflow.sqlite"
        for args in --purge --uninstall; do
            real $args --dry-run
            [ "$R_STATUS" -eq 0 ] && pass "real: $args, $how with copies and marks" || fail "real: $args, $how with copies and marks" "$R_OUT"
        done
    done
    # A folder that the settings name somewhere else.
    { cat "$web_tmp/env.was"; echo "AGENT_DATA_DIR=$root/srv"; } > "$envf"; mkdir "$root/srv"; echo '{}' > "$root/srv/hub.json"; kept "--purge with hub.json in another folder" "$root/srv/hub.json" --purge; rm "$root/srv/hub.json"; rmdir "$root/srv"
    # Somebody who may not read the data is told so, not that it is the cloud's.
    if [ "$(id -u)" -ne 0 ]; then
        cp "$web_tmp/env.was" "$envf"; chmod 000 "$d"
        for args in --dry-run "--uninstall --dry-run"; do
            # shellcheck disable=SC2086 # two words
            real $args
            [ "$R_STATUS" -ne 0 ] && grep -qF "Run this as root" <<<"$R_OUT" && ! grep -qiF "connected to Winterflow cloud" <<<"$R_OUT" \
                && pass "real: $args without the right to read" || fail "real: $args without the right to read" "status $R_STATUS: $R_OUT"
        done
        chmod 755 "$d"
    fi
    # Removed first, purged later; and again when nothing is left.
    cp "$web_tmp/env.was" "$envf"; real --uninstall --yes; real --purge --yes
    [ "$R_STATUS" -eq 0 ] && [ ! -e "$d" ] && pass "real: --uninstall, then --purge" || fail "real: --uninstall, then --purge" "$R_OUT"
    real --purge --yes; [ "$R_STATUS" -eq 0 ] && pass "real: --purge with nothing left" || fail "real: --purge with nothing left" "$R_OUT"
    mkdir -p "$root/etc/winterflow" "$d" "$root/usr/local/bin"; cp "$web_tmp/env.was" "$envf"; cp "$web_tmp/unit.was" "$unitf"; echo x > "$root/usr/local/bin/winterflow"

    # A scratch root never costs this machine anything.
    mkdir -p "$root/var/log/journal/m.winterflow" "$root/run/log/journal/m.winterflow"
    : > "$web_tmp/calls"; real --purge --yes
    [ "$R_STATUS" -eq 0 ] && [ ! -e "$root/etc/winterflow" ] && [ ! -e "$root/var/lib/winterflow" ] && [ ! -e "$root/usr/local/bin/winterflow" ] \
        && [ ! -e "$root/var/log/journal/m.winterflow" ] && [ ! -e "$root/run/log/journal/m.winterflow" ] \
        && pass "real --purge: the scratch root is emptied" || fail "real --purge: the scratch root is emptied" "status $R_STATUS: $R_OUT $(find "$root")"
    o="$(grep -E '^(rm outside|docker rm|userdel|systemctl (disable|stop))' "$web_tmp/calls")"
    [ -z "$o" ] && pass "real --purge: nothing outside the root removed" || fail "real --purge: nothing outside the root removed" "$o"
fi
rm -rf "$web_tmp"

# --- the Cloudflare tunnel connector ------------------------------------------

# Stub docker (CONNECTOR says what has the connector's name), systemctl and rm,
# so no run here reaches this machine's daemon, services or files.
ct="$(mktemp -d)"
mkdir -p "$ct/bin"
cat > "$ct/bin/docker" <<'STUB'
#!/bin/sh
echo "docker $*" >> "$CALLS"
[ "$1 $2" = "container inspect" ] || exit 0
case "${CONNECTOR:-}" in
    ours)    echo 'abc123 {"dev.winterflow.tunnel":"tunnel-1"}' ;;
    foreign) echo 'def456 {"com.example":"dev.winterflow.tunnel"}' ;;
    warned)  echo 'abc123 {"dev.winterflow.tunnel":"tunnel-1"}'; echo 'WARNING: Error loading config file: {permission denied}' >&2 ;;
    garbled) echo 'WARNING: nothing else was said' >&2 ;;
    down)    echo 'Cannot connect to the Docker daemon at unix:///var/run/docker.sock.' >&2; exit 1 ;;
    *)       echo 'Error response from daemon: No such container: winterflow-cloudflared' >&2; exit 1 ;;
esac
STUB
printf '#!/bin/sh\necho "systemctl $*" >> "$CALLS"\n' > "$ct/bin/systemctl"
printf '#!/bin/sh\necho "rm $*" >> "$CALLS"\n' > "$ct/bin/rm"
chmod +x "$ct/bin"/*

# ct_run CONNECTOR SCRIPT [args] -> CT_OUT, CT_CALLS, CT_STATUS
ct_run() {
    # CT_ROOT: the machine's files, an empty folder but for what a test puts there.
    local connector="$1"; shift
    : > "$ct/calls"
    CT_STATUS=0
    CT_OUT="$(PATH="$ct/bin:$PATH" CALLS="$ct/calls" CONNECTOR="$connector" WF_INSTALL_ROOT="${CT_ROOT-$empty}" bash "$@" </dev/null 2>&1)" || CT_STATUS=$?
    CT_CALLS="$(cat "$ct/calls")"
}

# The helper on its own (install-agent.sh carries the same block).
helper="$(awk '$0 == "# --- shared: connector ---" {on=1} on {print} on && $0 == "# --- end shared ---" {on=0}' "$INSTALL_SH")"
printf '%s\n' 'set -euo pipefail' 'log() { echo "log: $*"; }' 'warn() { echo "warn: $*" >&2; }' 'DRY_RUN=${DRY:-0}' \
    "$helper" 'if remove_connector; then echo "returned gone"; else echo "returned kept"; fi' > "$ct/helper.sh"

ct_run ours "$ct/helper.sh"
assert_contains "connector ours: removed by id" "$CT_CALLS" "docker rm -f abc123"
assert_contains "connector ours: says so" "$CT_OUT" "Removed the Cloudflare Tunnel connector"
assert_contains "connector ours: reports it gone" "$CT_OUT" "returned gone"
ct_run warned "$ct/helper.sh"
assert_contains "a docker warning after the answer: still ours" "$CT_CALLS" "docker rm -f abc123"
ct_run garbled "$ct/helper.sh"
assert_contains "no container line in the answer: says it could not ask" "$CT_OUT" "could not ask Docker"
assert_contains "no container line in the answer: reports it kept" "$CT_OUT" "returned kept"
assert_not_contains "no container line in the answer: nothing removed" "$CT_CALLS" "docker rm"
DRY=1 ct_run ours "$ct/helper.sh"
assert_contains "connector ours, dry run: says so" "$CT_OUT" "Would remove the Cloudflare Tunnel connector"
assert_not_contains "connector ours, dry run: not removed" "$CT_CALLS" "docker rm"
ct_run foreign "$ct/helper.sh"
assert_contains "connector without the label: one line says why it stays" "$CT_OUT" "keeping the container winterflow-cloudflared"
assert_not_contains "connector without the label: never removed" "$CT_CALLS" "docker rm"
assert_contains "connector without the label: none of ours is left" "$CT_OUT" "returned gone"
ct_run "" "$ct/helper.sh"
[ "$CT_OUT" = "returned gone" ] && pass "no connector: nothing said" || fail "no connector: nothing said" "$CT_OUT"
assert_not_contains "no connector: nothing removed" "$CT_CALLS" "docker rm"
ct_run down "$ct/helper.sh"
assert_contains "docker down: says it could not ask" "$CT_OUT" "could not ask Docker"
assert_contains "docker down: goes on, reports it kept" "$CT_OUT" "returned kept"
assert_not_contains "docker down: nothing removed" "$CT_CALLS" "docker rm"
printf '#!/bin/sh\nexit 124\n' > "$ct/bin/timeout"; chmod +x "$ct/bin/timeout"
ct_run ours "$ct/helper.sh"
assert_contains "docker hangs: says it could not ask" "$CT_OUT" "could not ask Docker"
assert_contains "docker hangs: goes on, reports it kept" "$CT_OUT" "returned kept"
command rm -f "$ct/bin/timeout"
assert_contains "docker calls are bounded" "$helper" "timeout -k"
mkdir -p "$ct/empty"
no_docker="$(PATH="$ct/empty" "$BASH" "$ct/helper.sh" 2>&1)" || fail "no docker: succeeds" "exit $?"
[ "$no_docker" = "returned gone" ] && pass "no docker: nothing to do" || fail "no docker: nothing to do" "$no_docker"

# --uninstall and --purge, dry: nothing but the question to Docker. With a
# scratch root the script leaves Docker and systemd alone, so these runs have
# none; this copy of it has the scratch folder in its paths instead.
sed -E "s#\\\$\\{INSTALL_ROOT\\}/#$empty/#g" "$INSTALL_SH" > "$ct/install.sh"
grep -qF "$empty/etc/systemd/system/" "$ct/install.sh" && ! grep -qF '{INSTALL_ROOT}/' "$ct/install.sh" \
    && pass "connector runs read no file of this machine" || fail "connector runs read no file of this machine" "$(grep -n 'INSTALL_ROOT' "$ct/install.sh")"
for flag in --uninstall --purge; do
    CT_ROOT="" ct_run ours "$ct/install.sh" --dry-run "$flag"
    [ "$CT_STATUS" -eq 0 ] && pass "dry $flag exits 0" || fail "dry $flag exits 0" "$CT_STATUS: $CT_OUT"
    assert_contains "dry $flag: connector would be removed" "$CT_OUT" "Would remove the Cloudflare Tunnel connector"
    assert_not_contains "dry $flag: no service touched" "$CT_CALLS" "systemctl"
    assert_not_contains "dry $flag: nothing deleted" "$CT_CALLS" "rm "
    CT_ROOT="" ct_run foreign "$ct/install.sh" --dry-run "$flag"
    assert_contains "dry $flag: a foreign container stays" "$CT_OUT" "keeping the container winterflow-cloudflared"
done

# A real --uninstall with the stubs: the service stops first (a running one
# would make the container again). Not as root: rm above is only a stub.
if [ "$(id -u)" -ne 0 ]; then
    real_id="$(command -v id)"
    printf '#!/bin/sh\n[ "$1" = "-u" ] && [ $# -eq 1 ] && { echo 0; exit 0; }\nexec "%s" "$@"\n' "$real_id" > "$ct/bin/id"
    chmod +x "$ct/bin/id"
    CT_ROOT="" ct_run ours "$ct/install.sh" --uninstall
    [ "$CT_STATUS" -eq 0 ] && pass "--uninstall exits 0" || fail "--uninstall exits 0" "$CT_STATUS: $CT_OUT"
    order="$(grep -oE '^(systemctl disable|docker rm)' <<<"$CT_CALLS" | tr '\n' ',')"
    [ "$order" = "systemctl disable,docker rm," ] && pass "--uninstall: connector removed after the service stopped" \
        || fail "--uninstall: connector removed after the service stopped" "$CT_CALLS"
    CT_ROOT="" ct_run down "$ct/install.sh" --uninstall
    [ "$CT_STATUS" -eq 0 ] && pass "--uninstall with Docker down exits 0" || fail "--uninstall with Docker down exits 0" "$CT_STATUS: $CT_OUT"
    command rm -f "$ct/bin/id"
fi
command rm -rf "$ct"

# Dry run must not require root and must not write anything.
if [ "$(id -u)" -ne 0 ]; then
    pass "dry-run ran without root"
fi

echo
if [ "$FAILURES" -eq 0 ]; then
    echo "ALL TESTS PASSED"
else
    echo "${FAILURES} TEST(S) FAILED"
    exit 1
fi
