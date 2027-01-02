#!/usr/bin/env bash
#
# Tests for scripts/install-agent.sh. Uses --dry-run so nothing on the host is
# touched and root is not required. Run: bash scripts/install_agent_test.sh
set -uo pipefail

SCRIPT="$(cd "$(dirname "$0")" && pwd)/install-agent.sh"
STANDALONE="$(cd "$(dirname "$0")" && pwd)/install.sh"
FAILURES=0
# No test sees or changes the accounts of this machine.
. "$(dirname "$0")/fake_users.sh"
# shellcheck source=scripts/fake_certs.sh
. "$(dirname "$0")/fake_certs.sh"

pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n     %s\n' "$1" "$2"; FAILURES=$((FAILURES + 1)); }
assert_contains() { if grep -qF -- "$3" <<<"$2"; then pass "$1"; else fail "$1" "missing: $3"; fi; }
assert_not_contains() { if grep -qF -- "$3" <<<"$2"; then fail "$1" "unexpected: $3"; else pass "$1"; fi; }

bash -n "$SCRIPT" && pass "syntax check" || fail "syntax check" "bash -n failed"

src="$(cat "$SCRIPT")"
assert_contains "script body runs via a main wrapper" "$src" 'main "$@"'
assert_not_contains "never reads /dev/tty (hangs under sudo use_pty)" "$src" "</dev/tty"

# An empty root, so what this machine has installed doesn't matter.
empty="$(mktemp -d)"
dry() { WF_INSTALL_ROOT="$empty" bash "$SCRIPT" --dry-run "$@"; }

# --- help / validation --------------------------------------------------------

help_out="$(bash "$SCRIPT" --help)" || fail "--help exits 0" "exit $?"
for opt in --url --port --listen --version --binary --user --cpu-quota --memory-max --yes --dry-run --uninstall --purge --reenroll --new-key; do
    assert_contains "--help documents ${opt}" "$help_out" "$opt"
done
bash "$SCRIPT" --nonsense >/dev/null 2>&1 && fail "unknown option rejected" "exit 0" || pass "unknown option rejected"
dry --url http://example.com >/dev/null 2>&1 && fail "plain http url to a remote host rejected" "exit 0" || pass "plain http url to a remote host rejected"
dry --url 'not a url' >/dev/null 2>&1 && fail "garbage url rejected" "exit 0" || pass "garbage url rejected"
dry --user root >/dev/null 2>&1 && fail "--user root rejected" "exit 0" || pass "--user root rejected"
dry --cpu-quota abc >/dev/null 2>&1 && fail "non-numeric cpu quota rejected" "exit 0" || pass "non-numeric cpu quota rejected"
dry --url http://localhost:8080 >/dev/null 2>&1 && pass "http url to localhost accepted" || fail "http url to localhost accepted" "exit $?"

# --- unit ---------------------------------------------------------------------

out="$(dry --cpu-quota 250 --memory-max 1G 2>&1)" || fail "dry-run exits 0" "exit $?"

assert_contains "agent_unit_has_restart_prevent_78" "$out" "RestartPreventExitStatus=78"
assert_contains "unit: runs the program winterflow" "$out" "ExecStart=${empty}/usr/local/bin/winterflow serve"
assert_contains "unit: env file is winterflow.env" "$out" "EnvironmentFile=${empty}/etc/winterflow/winterflow.env"
assert_contains "unit: is winterflow.service" "$out" "### ${empty}/etc/systemd/system/winterflow.service"
assert_contains "unit: never beside the old one" "$out" "Conflicts=winterflow-agent.service"
assert_contains "unit: runs as service user" "$out" "User=winterflow"
assert_not_contains "unit: never runs as root" "$out" "User=root"
assert_contains "unit: cpu quota applied" "$out" "CPUQuota=250%"
assert_contains "unit: memory cap applied" "$out" "MemoryMax=1G"
assert_contains "unit: task cap" "$out" "TasksMax="
assert_contains "unit: dedicated journal namespace" "$out" "LogNamespace=winterflow"
assert_contains "unit: strict protect system" "$out" "ProtectSystem=strict"
assert_contains "unit: no new privileges" "$out" "NoNewPrivileges=true"
assert_contains "unit: data dir writable" "$out" "ReadWritePaths=${empty}/var/lib/winterflow"
assert_contains "unit: docker socket writable" "$out" "ReadWritePaths=-/run/docker.sock"
assert_not_contains "unit: no CAP_SYS_PTRACE" "$out" "CAP_SYS_PTRACE"
assert_contains "env: data dir" "$out" "AGENT_DATA_DIR=${empty}/var/lib/winterflow"
assert_contains "env: connected to the cloud" "$out" "CLOUD_CONNECTED=true"
assert_contains "env: cert dir" "$out" "HUB_CERT_DIR=${empty}/var/lib/winterflow/certs"

# --- enrollment URL -----------------------------------------------------------

out_piped="$(cat "$SCRIPT" | WF_INSTALL_ROOT="$empty" bash -s -- --dry-run 2>&1)" || fail "piped dry-run exits 0" "exit $?"
assert_contains "agent_default_url_piped" "$out_piped" "connect --env-file ${empty}/etc/winterflow/winterflow.env --url https://api.winterflow.dev"

out_url="$(dry --url https://api.example.com/ 2>&1)" || fail "--url dry-run exits 0" "exit $?"
assert_contains "agent_url_flag" "$out_url" "winterflow.env --url https://api.example.com"
assert_not_contains "agent_url_flag: default not used" "$out_url" "api.winterflow.dev"
assert_contains "the service runs as the service user" "$out_url" "started as 'winterflow'"

# --- rerun --------------------------------------------------------------------

root="$(mktemp -d)"
trap 'rm -rf "$root" "$empty"; fake_users_remove; fake_certs_remove' EXIT
mkdir -p "$root/var/lib/winterflow/certs"
: > "$root/var/lib/winterflow/certs/agent.crt"
out_rerun="$(WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run 2>&1)" || fail "rerun dry-run exits 0" "exit $?"
assert_contains "agent_rerun_keeps_enrollment: skip is announced" "$out_rerun" "already enrolled"
assert_not_contains "agent_rerun_keeps_enrollment: no enroll call" "$out_rerun" "winterflow connect --env-file"
assert_contains "agent_rerun_keeps_enrollment: unit is refreshed" "$out_rerun" "RestartPreventExitStatus=78"
assert_contains "fresh machine does enroll" "$out_url" "winterflow connect --env-file"
assert_contains "rerun: points at --reenroll" "$out_rerun" "--reenroll"
# A dry --reenroll asks Docker about the connector: a stub answers, not this machine.
mkdir -p "$root/stubs"
printf '#!/bin/sh\necho "Error: No such container: $5" >&2\nexit 1\n' > "$root/stubs/docker"
chmod +x "$root/stubs/docker"
out_reenroll="$(PATH="$root/stubs:$PATH" WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run --reenroll 2>&1)" || fail "--reenroll dry-run exits 0" "exit $?"
assert_contains "reenroll dry-run: the certificate stays until there is a new one" "$out_reenroll" "until then the earlier one stays"
assert_contains "reenroll dry-run: the key stays" "$out_reenroll" "agent.key stays"
assert_contains "reenroll dry-run: says the recovery keys go" "$out_reenroll" "recovery keys"
assert_contains "reenroll dry-run: says the history stays" "$out_reenroll" "agent.key stays, and the history"
assert_not_contains "reenroll dry-run: no new owner" "$out_reenroll" "--new-owner"
out_owner="$(PATH="$root/stubs:$PATH" WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run --reenroll --new-owner 2>&1)" || fail "--reenroll --new-owner dry-run exits 0" "exit $?"
assert_contains "new-owner dry-run: passed on" "$out_owner" "--reenroll --new-owner"
assert_contains "new-owner dry-run: says that the history goes" "$out_owner" "the history of the earlier owner"
dry --new-owner >/dev/null 2>&1 && fail "--new-owner without --reenroll rejected" "exit 0" || pass "--new-owner without --reenroll rejected"
assert_not_contains "reenroll dry-run: no new key" "$out_reenroll" "--new-key"
out_newkey="$(PATH="$root/stubs:$PATH" WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run --reenroll --new-key 2>&1)" || fail "--reenroll --new-key dry-run exits 0" "exit $?"
assert_contains "new-key dry-run: passed on" "$out_newkey" "--reenroll --new-key --yes"
dry --new-key >/dev/null 2>&1 && fail "--new-key without --reenroll rejected" "exit 0" || pass "--new-key without --reenroll rejected"
assert_contains "reenroll dry-run: enrolls again" "$out_reenroll" "winterflow connect --env-file"
assert_not_contains "reenroll dry-run: no skip" "$out_reenroll" "already enrolled"

# --- release download ---------------------------------------------------------

assert_contains "agent_downloads_new_asset_name" "$out" "asset: winterflow-linux-"
assert_contains "asset template" "$src" "agent-%s-%s"
assert_not_contains "no old asset name" "$src" "winterflow-agent-%s"
assert_contains "downloads are checksum-verified" "$src" "sha256sum -c"
assert_contains "release download is HTTPS from the project repo" "$src" 'GITHUB_REPO="dmtrkzntsv/winterflow"'
assert_contains "enroll output is not captured" "$src" '--cert-dir "$CERT_DIR" --env-out "$ENROLL_ENV"'
assert_contains "enroll writes hub.json into AGENT_DATA_DIR" "$src" '--data-dir "$AGENT_DIR"'
assert_contains "unit is not enabled before enrollment" "$src" "Written, not enabled until enrollment succeeded"

# --- standalone asset name ----------------------------------------------------

assert_contains "standalone_uses_new_asset_name" "$(bash "$STANDALONE" --dry-run 2>&1; cat "$STANDALONE")" "winterflow-%s-%s"
assert_not_contains "standalone: no old asset name" "$(cat "$STANDALONE")" "winterflow-standalone-"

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
    local connector="$1"; shift
    : > "$ct/calls"
    CT_STATUS=0
    CT_OUT="$(PATH="$ct/bin:$PATH" CALLS="$ct/calls" CONNECTOR="$connector" bash "$@" </dev/null 2>&1)" || CT_STATUS=$?
    CT_CALLS="$(cat "$ct/calls")"
}

ct_root="$ct/root"
mkdir -p "$ct_root/var/lib/winterflow/certs"
for flag in --uninstall --purge; do
    WF_INSTALL_ROOT="$ct_root" ct_run ours "$SCRIPT" --dry-run "$flag"
    [ "$CT_STATUS" -eq 0 ] && pass "dry $flag exits 0" || fail "dry $flag exits 0" "$CT_STATUS: $CT_OUT"
    assert_contains "dry $flag: connector would be removed" "$CT_OUT" "Would remove the Cloudflare Tunnel connector"
    assert_not_contains "dry $flag: connector not removed" "$CT_CALLS" "docker rm"
    assert_not_contains "dry $flag: no service touched" "$CT_CALLS" "systemctl disable"
    assert_not_contains "dry $flag: nothing deleted" "$CT_CALLS" "rm -"
    WF_INSTALL_ROOT="$ct_root" ct_run foreign "$SCRIPT" --dry-run "$flag"
    assert_contains "dry $flag: a foreign container stays" "$CT_OUT" "keeping the container winterflow-cloudflared"
done
: > "$ct_root/var/lib/winterflow/certs/agent.crt"
WF_INSTALL_ROOT="$ct_root" ct_run ours "$SCRIPT" --dry-run --reenroll
assert_contains "dry --reenroll: connector would be removed" "$CT_OUT" "Would remove the Cloudflare Tunnel connector"
assert_not_contains "dry --reenroll: connector not removed" "$CT_CALLS" "docker rm"
assert_contains "dry --reenroll: says the old token goes" "$CT_OUT" "tunnel/token"
WF_INSTALL_ROOT="$ct_root" ct_run foreign "$SCRIPT" --dry-run --reenroll
assert_contains "dry --reenroll: a foreign container stays" "$CT_OUT" "keeping the container winterflow-cloudflared"
WF_INSTALL_ROOT="$ct_root" ct_run ours "$SCRIPT" --dry-run
assert_not_contains "dry rerun: the connector is left alone" "$CT_CALLS" "docker"
command rm -rf "$ct"

# --- real runs against a scratch root with stubbed system tools --------------

# Exercises the enrollment exit codes (0/2/3/1), the env merge and the
# rejection of injected lines. Stubs on PATH stand in for id -u (root check),
# systemctl, runuser, docker and the ownership commands; a fake agent binary
# plays `enroll`. Skipped when the tests already run as root.
if [ "$(id -u)" -eq 0 ]; then
    pass "stubbed install runs skipped (running as root)"
else
    me="$(id -un)"
    real_id="$(command -v id)"
    real_install="$(command -v install)"
    run_install() {
        # run_install ROOT EXITCODE ENVCONTENT [extra args] -> output, status in RUN_STATUS
        local r="$1" code="$2" content="$3"; shift 3
        local bin="$r/stubs"
        mkdir -p "$bin" "$r/fake"
        cat > "$bin/id" <<STUB
#!/bin/sh
if [ "\$1" = "-u" ] && [ \$# -eq 1 ]; then echo 0; exit 0; fi
exec "$real_id" "\$@"
STUB
        cat > "$bin/install" <<STUB
#!/bin/bash
args=()
while [ \$# -gt 0 ]; do case "\$1" in -o|-g) shift 2 ;; *) args+=("\$1"); shift ;; esac; done
exec "$real_install" "\${args[@]}"
STUB
        printf '#!/bin/sh\necho "systemctl $*" >> "%s/calls"\ncase "$1" in --version) echo "systemd 255";; is-active) exit 0;; esac\nexit 0\n' "$r" > "$bin/systemctl"
        printf '#!/bin/sh\nshift 3\nexec "$@"\n' > "$bin/runuser"
        cat > "$bin/docker" <<STUB
#!/bin/sh
echo "docker \$*" >> "$r/calls"
if [ "\$1" = rm ] && [ -f "$r/rm-fails" ]; then exit 1; fi
if [ "\$1 \$2" = "container inspect" ]; then
    [ -f "$r/docker-down" ] && { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
    [ -f "$r/connector" ] || { echo "Error: No such container: winterflow-cloudflared" >&2; exit 1; }
    cat "$r/connector"
fi
exit 0
STUB
        printf '#!/bin/sh\nexit 0\n' > "$bin/chown"
        printf '#!/bin/sh\nexit 0\n' > "$bin/usermod"
        printf '#!/bin/sh\nexit 0\n' > "$bin/sleep"
        printf '#!/bin/sh\nexit 0\n' > "$bin/userdel"
        cat > "$r/fake/agent" <<STUB
#!/bin/sh
# fake winterflow-agent: only the enroll subcommand. With the file old-release
# it is one from before --new-key, which makes a new key over the old one.
[ "\$1" = enroll ] || exit 9
echo "agent \$*" >> "$r/calls"
if [ "\$2" = --help ]; then
    { echo "Usage of enroll:"; echo "  -cert-dir string"; [ -f "$r/old-release" ] || echo "  -new-key"; [ -f "$r/no-owner" ] || echo "  -new-owner"; } >&2
    exit 1
fi
while [ \$# -gt 0 ]; do case "\$1" in --env-out) out="\$2"; shift 2 ;; --cert-dir) dir="\$2"; shift 2 ;; --data-dir) data="\$2"; shift 2 ;; *) shift ;; esac; done
echo "CODE: ABC123"
if [ -f "$r/old-release" ] || [ ! -f "\$dir/agent.key" ]; then echo "made-by-enroll \$\$" > "\$dir/agent.key"; fi
if [ "$code" = 0 ]; then printf '%s' '$content' > "\$out"; printf '{"host":"hub-01.winterflow.dev","port":"50051","fingerprints":[]}' > "\$data/hub.json"; : > "\$dir/agent.crt"; fi
exit $code
STUB
        chmod +x "$bin"/* "$r/fake/agent"
        mkdir -p "$r/etc/docker" "$r/usr/local/bin" "$r/etc/systemd/system"
        echo '"log-opts"' > "$r/etc/docker/daemon.json"
        : > "$r/calls"
        RUN_STATUS=0
        RUN_OUT="$(PATH="$bin:$PATH" WF_INSTALL_ROOT="$r" DOCKER_DAEMON_JSON="$r/etc/docker/daemon.json" \
            bash "$SCRIPT" --yes --user "$me" --binary "$r/fake/agent" "$@" </dev/null 2>&1)" || RUN_STATUS=$?
    }
    good=$'HUB_HOST=hub-01.winterflow.dev\nHUB_PORT=50051\nAGENT_ID=srv-1\nWINTERFLOW_API_URL=https://api.winterflow.dev\n'

    r1="$(mktemp -d)"
    run_install "$r1" 0 "$good"
    [ "$RUN_STATUS" -eq 0 ] && pass "enroll exit 0: installer succeeds" || fail "enroll exit 0: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    envf="$r1/etc/winterflow/agent.env"
    assert_contains "enroll exit 0: hub host merged" "$(cat "$envf" 2>/dev/null)" "HUB_HOST=hub-01.winterflow.dev"
    [ "$(grep -c '^CLOUD_CONNECTED=true$' "$envf")" = 1 ] && pass "install: agent.env says connected" || fail "install: agent.env says connected" "$(cat "$envf")"
    [ -f "$r1/var/lib/winterflow/hub.json" ] && pass "enroll exit 0: hub.json in the data dir" || fail "enroll exit 0: hub.json in the data dir" "missing"
    assert_contains "enroll exit 0: base settings kept" "$(cat "$envf" 2>/dev/null)" "HUB_CERT_DIR="
    assert_contains "enroll exit 0: code shown live" "$RUN_OUT" "CODE: ABC123"
    assert_contains "enroll exit 0: unit enabled" "$(cat "$r1/calls")" "systemctl enable winterflow-agent"
    assert_contains "enroll exit 0: unit restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-agent"
    [ ! -e "$r1/var/lib/winterflow/certs/enroll.env" ] && pass "enroll exit 0: temp enroll.env removed" || fail "enroll exit 0: temp enroll.env removed" "still there"
    [ "$(stat -c %a "$envf")" = 600 ] && pass "enroll exit 0: agent.env is 0600" || fail "enroll exit 0: agent.env is 0600" "$(stat -c %a "$envf")"

    # Rerun: agent.crt exists, enroll is not called again, env keeps HUB_HOST.
    # The file is one of an older installer, or one somebody changed.
    grep -v '^CLOUD_CONNECTED=' "$envf" > "$envf.new"; echo 'CLOUD_CONNECTED=false' >> "$envf.new"; echo 'MY_OWN=1' >> "$envf.new"
    mv "$envf.new" "$envf"
    : > "$r1/calls"
    RUN_STATUS=0
    RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" DOCKER_DAEMON_JSON="$r1/etc/docker/daemon.json" bash "$SCRIPT" --yes --user "$me" --binary "$r1/fake/agent" </dev/null 2>&1)" || RUN_STATUS=$?
    [ "$RUN_STATUS" -eq 0 ] && pass "enroll exit 3 (rerun): installer succeeds" || fail "enroll exit 3 (rerun): installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_not_contains "enroll exit 3 (rerun): no new code" "$RUN_OUT" "CODE: ABC123"
    assert_contains "enroll exit 3 (rerun): unit restarted" "$(cat "$r1/calls")" "systemctl restart winterflow-agent"
    env1="$(cat "$envf")"
    [ "$(grep '^CLOUD_CONNECTED=' <<<"$env1")" = "CLOUD_CONNECTED=true" ] && pass "rerun: agent.env says connected, once" || fail "rerun: agent.env says connected, once" "$env1"
    for l in HUB_HOST=hub-01.winterflow.dev HUB_PORT=50051 AGENT_ID=srv-1 WINTERFLOW_API_URL=https://api.winterflow.dev MY_OWN=1; do
        assert_contains "rerun: agent.env keeps ${l%%=*}" "$env1" "$l"
    done
    [ "$(stat -c %a "$envf")" = 600 ] && pass "rerun: agent.env is 0600" || fail "rerun: agent.env is 0600" "$(stat -c %a "$envf")"
    assert_contains "enroll exit 3 (rerun): --reenroll hint" "$RUN_OUT" "rerun with --reenroll"

    # --reenroll: the unit is stopped, the old cert, CA and the enrollment
    # lines are set aside, and a new enrollment is stored. The key stays: it
    # opens the secrets stored on the server.
    r2="$(mktemp -d)"
    run_install "$r2" 0 "$good"
    certs="$r2/var/lib/winterflow/certs"
    echo old-crt > "$certs/agent.crt"; echo old-key > "$certs/agent.key"; echo old-ca > "$certs/ca.crt"
    echo '{"host":"old-hub","port":"443"}' > "$r2/var/lib/winterflow/hub.json"
    for f in recovery-keys.json console.sqlite console.sqlite-wal winterflow.sqlite; do echo old > "$r2/var/lib/winterflow/$f"; done
    echo 'abc123 {"dev.winterflow.tunnel":"tunnel-1"}' > "$r2/connector"
    assert_not_contains "first install: the connector is left alone" "$(cat "$r2/calls")" "container inspect"
    run_install "$r2" 0 "${good/srv-1/srv-2}" --reenroll
    [ "$RUN_STATUS" -eq 0 ] && pass "reenroll: installer succeeds" || fail "reenroll: installer succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "reenroll: a new code is shown" "$RUN_OUT" "CODE: ABC123"
    left="$(cd "$r2/var/lib/winterflow" && ls -d recovery-keys.json console.sqlite* winterflow.sqlite 2>/dev/null)"
    [ "$(tr '\n' ' ' <<<"$left")" = "console.sqlite console.sqlite-wal winterflow.sqlite " ] && pass "reenroll: the recovery keys are gone, the history stays" || fail "reenroll: the recovery keys are gone, the history stays" "$left"
    calls2="$(cat "$r2/calls")"
    first="$(grep -m1 -E 'disable --now winterflow|restart winterflow' <<<"$calls2")"
    [ "$first" = "systemctl disable --now winterflow-agent" ] && pass "reenroll: unit stopped before enrolling" || fail "reenroll: unit stopped before enrolling" "$calls2"
    assert_contains "reenroll: unit restarted" "$calls2" "systemctl restart winterflow-agent"
    order="$(grep -oE '^(systemctl disable|docker rm -f abc123|systemctl restart)' <<<"$calls2" | tr '\n' ',')"
    [ "$order" = "systemctl disable,docker rm -f abc123,systemctl restart," ] \
        && pass "reenroll: old connector removed once the unit stopped" || fail "reenroll: old connector removed once the unit stopped" "$calls2"
    [ "$(cat "$certs/agent.key")" = old-key ] && pass "reenroll: agent.key stays" || fail "reenroll: agent.key stays" "$(cat "$certs/agent.key" 2>&1)"
    set -- "$certs/agent.key".old-*
    [ ! -e "$1" ] && pass "reenroll: agent.key not set aside" || fail "reenroll: agent.key not set aside" "$1"
    assert_not_contains "reenroll: no new key asked for" "$calls2" "--new-key"
    for f in agent.crt ca.crt; do
        set -- "$certs/$f".old-*
        [ -f "$1" ] && pass "reenroll: ${f} set aside" || fail "reenroll: ${f} set aside" "no ${f}.old-*"
        assert_contains "reenroll: ${f} backup holds the old file" "$(cat "$1" 2>/dev/null)" "old-"
    done
    # The old hub.json would override the new enrollment's HUB_HOST/HUB_PORT.
    # The new enrollment writes its own hub.json.
    assert_not_contains "reenroll: hub.json set aside" "$(cat "$r2/var/lib/winterflow/hub.json" 2>/dev/null)" "old-hub"
    assert_contains "reenroll: hub.json is the new enrollment's" "$(cat "$r2/var/lib/winterflow/hub.json" 2>/dev/null)" "hub-01.winterflow.dev"
    set -- "$r2/var/lib/winterflow/hub.json".old-*
    assert_contains "reenroll: hub.json backup holds the old hub" "$(cat "$1" 2>/dev/null)" "old-hub"
    env2="$(cat "$r2/etc/winterflow/agent.env")"
    assert_contains "reenroll: new server id stored" "$env2" "AGENT_ID=srv-2"
    [ "$(grep -c '^CLOUD_CONNECTED=true$' <<<"$env2")" = 1 ] && pass "reenroll: agent.env says connected" || fail "reenroll: agent.env says connected" "$env2"
    assert_not_contains "reenroll: old server id gone" "$env2" "AGENT_ID=srv-1"
    [ "$(grep -c '^HUB_HOST=' <<<"$env2")" = 1 ] && pass "reenroll: one HUB_HOST line" || fail "reenroll: one HUB_HOST line" "$env2"
    set -- "$r2/etc/winterflow/agent.env".old-*
    assert_contains "reenroll: old env lines kept aside" "$(cat "$1" 2>/dev/null)" "AGENT_ID=srv-1"
    [ "$(stat -c %a "$1" 2>/dev/null)" = 600 ] && pass "reenroll: env backup is 0600" || fail "reenroll: env backup is 0600" "$(stat -c %a "$1" 2>/dev/null)"

    assert_contains "reenroll: says the recovery keys go" "$RUN_OUT" "recovery keys"

    # The certificate is gone, so it enrolls without --reenroll. Whatever
    # release does it, the agent is stopped and the old keys go first.
    r="$(mktemp -d)"
    run_install "$r" 0 "$good"
    d="$r/var/lib/winterflow"
    rm "$d/certs/agent.crt"
    for f in recovery-keys.json console.sqlite console.sqlite-wal winterflow.sqlite; do echo old > "$d/$f"; done
    run_install "$r" 2 "$good"
    left="$(cd "$d" && ls -d recovery-keys.json console.sqlite* winterflow.sqlite 2>/dev/null)"
    [ "$(tr '\n' ' ' <<<"$left")" = "console.sqlite console.sqlite-wal winterflow.sqlite " ] && pass "no certificate: the recovery keys are gone, the history stays" || fail "no certificate: the recovery keys are gone, the history stays" "$left"
    assert_not_contains "no certificate: no new owner" "$(cat "$r/calls")" "--new-owner"
    first="$(grep -m1 -E 'disable --now winterflow|agent enroll --url' "$r/calls")"
    [ "$first" = "systemctl disable --now winterflow-agent" ] && pass "no certificate: unit stopped before enrolling" || fail "no certificate: unit stopped before enrolling" "$(cat "$r/calls")"
    rm -rf "$r"

    # --reenroll --new-owner: enroll deletes the history, in the file that the
    # settings name, and not the installer. A release that can't, or settings
    # that don't say which file it is, change nothing.
    run_install "$r2" 0 "$good" --reenroll --new-owner
    [ "$RUN_STATUS" -eq 0 ] && pass "reenroll --new-owner: succeeds" || fail "reenroll --new-owner: succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "reenroll --new-owner: passed on, with the database" "$(grep 'agent enroll --url' "$r2/calls")" " --reenroll --new-owner --database $r2/var/lib/winterflow/winterflow.sqlite"
    first="$(grep -m1 -E 'disable --now winterflow|agent enroll --url' "$r2/calls")"
    [ "$first" = "systemctl disable --now winterflow-agent" ] && pass "reenroll --new-owner: unit stopped first" || fail "reenroll --new-owner: unit stopped first" "$(cat "$r2/calls")"
    mkdir -p "$r2/srv"; for f in srv/wf.db var/lib/winterflow/own.db var/lib/winterflow/winterflow.sqlite; do echo db > "$r2/$f"; done
    for url in "sqlite://$r2/srv/wf.db $r2/srv/wf.db" "\"sqlite://own.db\" $r2/var/lib/winterflow/own.db" "postgres://x/y $r2/var/lib/winterflow/winterflow.sqlite"; do
        sed -i '/^DATABASE_URL=/d' "$r2/etc/winterflow/agent.env"; echo "DATABASE_URL=${url% *}" >> "$r2/etc/winterflow/agent.env"
        run_install "$r2" 0 "$good" --reenroll --new-owner
        assert_contains "reenroll --new-owner: DATABASE_URL=${url% *}" "$(grep 'agent enroll --url' "$r2/calls")" " --database ${url##* } "
        case "$url" in postgres*) ;; *) assert_contains "reenroll --new-owner, two databases: says which stays" "$RUN_OUT" "$r2/var/lib/winterflow/winterflow.sqlite stays" ;; esac
    done
    sed -i '/^DATABASE_URL=/d' "$r2/etc/winterflow/agent.env"
    rm -r "$r2/srv" "$r2/var/lib/winterflow/own.db"
    for why in no-owner gone unclear; do
        sed -i '/^DATABASE_URL=/d' "$r2/etc/winterflow/agent.env"
        if [ "$why" = gone ]; then echo "DATABASE_URL=sqlite://$r2/srv/wf.db" >> "$r2/etc/winterflow/agent.env"
        elif [ "$why" = unclear ]; then echo "DATABASE_URL=sqlite://$r2/var/lib/winterflow" >> "$r2/etc/winterflow/agent.env"; else : > "$r2/no-owner"; fi
        run_install "$r2" 0 "$good" --reenroll --new-owner
        [ "$RUN_STATUS" -eq 1 ] && ! grep -qE 'disable|enroll --url' "$r2/calls" && grep -q "Nothing was changed" <<<"$RUN_OUT" \
            && pass "reenroll --new-owner, ${why}: refused, nothing changed" || fail "reenroll --new-owner, ${why}: refused, nothing changed" "$RUN_STATUS $RUN_OUT"
        rm -f "$r2/no-owner"
    done
    sed -i '/^DATABASE_URL=/d' "$r2/etc/winterflow/agent.env"

    # --reenroll --new-key: enroll makes the new key and keeps the old one.
    # It has no terminal to ask on, so the installer asks, or needs --yes.
    run_install "$r2" 0 "$good" --reenroll --new-key
    [ "$RUN_STATUS" -eq 0 ] && pass "reenroll --new-key: succeeds" || fail "reenroll --new-key: succeeds" "status $RUN_STATUS: $RUN_OUT"
    assert_contains "reenroll --new-key: passed on" "$(grep 'agent enroll --url' "$r2/calls")" " --new-key --yes"
    [ "$(cat "$certs/agent.key")" = old-key ] && pass "reenroll --new-key: the installer leaves the key to enroll" || fail "reenroll --new-key: the installer leaves the key to enroll" "$(cat "$certs/agent.key" 2>&1)"
    : > "$r2/calls"
    for mode in file pipe; do
        RUN_STATUS=0
        if [ "$mode" = file ]; then
            RUN_OUT="$(PATH="$r2/stubs:$PATH" WF_INSTALL_ROOT="$r2" bash "$SCRIPT" --user "$me" --binary "$r2/fake/agent" --reenroll --new-key </dev/null 2>&1)" || RUN_STATUS=$?
        else
            RUN_OUT="$(PATH="$r2/stubs:$PATH" WF_INSTALL_ROOT="$r2" bash -s -- --user "$me" --binary "$r2/fake/agent" --reenroll --new-key <"$SCRIPT" 2>&1)" || RUN_STATUS=$?
        fi
        [ "$RUN_STATUS" -ne 0 ] && pass "--new-key without a terminal or --yes ($mode): refused" || fail "--new-key without a terminal or --yes ($mode): refused" "$RUN_OUT"
        assert_contains "--new-key without a terminal or --yes ($mode): says so" "$RUN_OUT" "rerun with --yes"
    done
    ! grep -qv '^systemctl --version$' "$r2/calls" && pass "--new-key refused: nothing stopped or enrolled" || fail "--new-key refused: nothing stopped or enrolled" "$(cat "$r2/calls")"
    rm -rf "$r2"

    # A release whose enroll has no --new-key replaces the key: it may not
    # enroll where a key or data is, and is not installed for it.
    for case in reenroll leftover-key app storage shared; do
        r="$(mktemp -d)"
        run_install "$r" 0 "$good"
        d="$r/var/lib/winterflow"
        rm -f "$d/certs/agent.key"
        args=()
        case "$case" in
            reenroll)     echo old-key > "$d/certs/agent.key"; args=(--reenroll) ;;
            leftover-key) echo old-key > "$d/certs/agent.key"; rm "$d/certs/agent.crt" ;;
            app)          mkdir -p "$d/apps-data/a1"; rm "$d/certs/agent.crt" ;;
            storage)      mkdir -p "$d/storages"; echo '{}' > "$d/storages/s3.json"; rm "$d/certs/agent.crt" ;;
            shared)       mkdir -p "$d/vars"; echo '{}' > "$d/vars/snapshot.json"; rm "$d/certs/agent.crt" ;;
        esac
        : > "$r/old-release"
        before="$(ls -lR --time-style=full-iso "$d" "$r/etc/winterflow" "$r/etc/systemd" "$r/usr")"
        run_install "$r" 0 "$good" ${args[@]+"${args[@]}"}
        [ "$RUN_STATUS" -ne 0 ] && pass "old release ($case): refused" || fail "old release ($case): refused" "status 0"
        assert_contains "old release ($case): says why" "$RUN_OUT" "replaces the key"
        assert_contains "old release ($case): says what it needs" "$RUN_OUT" "needs a newer release than this binary, ${r}/fake/agent"
        case "$case" in
            reenroll|leftover-key)
                [ "$(cat "$d/certs/agent.key")" = old-key ] && pass "old release ($case): the key is unchanged" || fail "old release ($case): the key is unchanged" "$(cat "$d/certs/agent.key" 2>&1)" ;;
        esac
        [ "$(ls -lR --time-style=full-iso "$d" "$r/etc/winterflow" "$r/etc/systemd" "$r/usr")" = "$before" ] && pass "old release ($case): nothing changed" || fail "old release ($case): nothing changed" "files differ"
        assert_not_contains "old release ($case): service not stopped" "$(cat "$r/calls")" "systemctl disable"
        rm -rf "$r"
    done
    # It may where there is nothing to lose, and where it does not enroll.
    r="$(mktemp -d)"
    : > "$r/old-release"
    run_install "$r" 0 "$good"
    [ "$RUN_STATUS" -eq 0 ] && pass "old release, new machine: enrolls" || fail "old release, new machine: enrolls" "status $RUN_STATUS: $RUN_OUT"
    echo old-key > "$r/var/lib/winterflow/certs/agent.key"
    run_install "$r" 0 "$good"
    [ "$RUN_STATUS" -eq 0 ] && pass "old release, enrolled machine: installs" || fail "old release, enrolled machine: installs" "status $RUN_STATUS: $RUN_OUT"
    [ "$(cat "$r/var/lib/winterflow/certs/agent.key")" = old-key ] && pass "old release, enrolled machine: the key is unchanged" || fail "old release, enrolled machine: the key is unchanged" "replaced"
    rm -rf "$r"

    # Nobody entered the code: the old release leaves the key it made. It may
    # run again, but not over a key that is not that one, or once data is there.
    for case in again other-key data; do
        r="$(mktemp -d)"
        : > "$r/old-release"
        run_install "$r" 2 "$good"
        d="$r/var/lib/winterflow"
        [ "$RUN_STATUS" -ne 0 ] && [ -f "$d/certs/agent.key" ] && pass "old release, no code entered ($case): leaves a key" || fail "old release, no code entered ($case): leaves a key" "status $RUN_STATUS"
        case "$case" in
            again)     run_install "$r" 2 "$good" ;; # and once more
            other-key) echo put-back > "$d/certs/agent.key" ;;
            data)      mkdir -p "$d/apps-data/a1" ;;
        esac
        run_install "$r" 0 "$good"
        if [ "$case" = again ]; then
            [ "$RUN_STATUS" -eq 0 ] && pass "old release, no code entered: may run again" || fail "old release, no code entered: may run again" "$RUN_OUT"
        else
            [ "$RUN_STATUS" -ne 0 ] && pass "old release, no code entered ($case): refused" || fail "old release, no code entered ($case): refused" "status 0"
        fi
        [ "$case" != other-key ] || { [ "$(cat "$d/certs/agent.key")" = put-back ] && pass "old release: a key put back is unchanged" || fail "old release: a key put back is unchanged" "replaced"; }
        rm -rf "$r"
    done

    # A release that keeps keys may have put one back: that is never noted as
    # one that opens nothing.
    r="$(mktemp -d)"
    run_install "$r" 2 "$good"
    [ "$RUN_STATUS" -ne 0 ] && [ -f "$r/var/lib/winterflow/certs/agent.key" ] && pass "new release, no code entered: a key is there" || fail "new release, no code entered: a key is there" "status $RUN_STATUS"
    : > "$r/old-release"
    run_install "$r" 0 "$good"
    [ "$RUN_STATUS" -ne 0 ] && pass "its key is not for an old release to replace" || fail "its key is not for an old release to replace" "status 0"
    rm -rf "$r"

    # Root writes the note where the service user can't put a link in its way.
    r="$(mktemp -d)"
    : > "$r/old-release"
    mkdir -p "$r/var/lib/winterflow/certs"
    echo untouched > "$r/victim"
    ln -s "$r/victim" "$r/var/lib/winterflow/certs/agent.key.unclaimed"
    run_install "$r" 2 "$good"
    [ "$(cat "$r/victim")" = untouched ] && pass "the note follows no link of the service user" || fail "the note follows no link of the service user" "$(cat "$r/victim")"
    [ -f "$r/etc/winterflow/agent.key.unclaimed" ] && pass "the note is in the config folder" || fail "the note is in the config folder" "missing"
    rm -rf "$r"

    # --binary with a bare name is the file in this folder, for the check too,
    # whatever program of that name is in PATH.
    for case in good-in-path none-in-path; do
        r="$(mktemp -d)"
        run_install "$r" 0 "$good"
        certs="$r/var/lib/winterflow/certs"
        echo old-key > "$certs/agent.key"
        mkdir "$r/here"
        cp "$r/fake/agent" "$r/here/agent-linux-amd64"
        want=0
        if [ "$case" = good-in-path ]; then
            cp "$r/fake/agent" "$r/stubs/agent-linux-amd64"
            # The one in the folder is the old release.
            sed -i 's/|| echo "  -new-key"/|| true/; s/\[ -f "[^"]*old-release" \]/true/g' "$r/here/agent-linux-amd64"
            want=1
        fi
        RUN_STATUS=0
        RUN_OUT="$(cd "$r/here" && PATH="$r/stubs:$PATH" WF_INSTALL_ROOT="$r" DOCKER_DAEMON_JSON="$r/etc/docker/daemon.json" bash "$SCRIPT" --yes --user "$me" --binary agent-linux-amd64 --reenroll </dev/null 2>&1)" || RUN_STATUS=$?
        [ "$RUN_STATUS" -eq "$want" ] && pass "bare --binary ($case): exit $want" || fail "bare --binary ($case): exit $want" "status $RUN_STATUS: $RUN_OUT"
        [ "$(cat "$certs/agent.key")" = old-key ] && pass "bare --binary ($case): the key is unchanged" || fail "bare --binary ($case): the key is unchanged" "$(cat "$certs/agent.key")"
        rm -rf "$r"
    done

    # systemd drops blanks around a name: a hand-edited line still counts.
    sed -i 's/^HUB_HOST=/ HUB_HOST = /' "$envf"
    RUN_STATUS=0
    RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" DOCKER_DAEMON_JSON="$r1/etc/docker/daemon.json" bash "$SCRIPT" --yes --user "$me" --binary "$r1/fake/agent" </dev/null 2>&1)" || RUN_STATUS=$?
    [ "$RUN_STATUS" -eq 0 ] && pass "blanks before =: HUB_HOST found" || fail "blanks before =: HUB_HOST found" "status $RUN_STATUS: $RUN_OUT"
    : > "$r1/var/lib/winterflow/certs/agent.crt"
    run_install "$r1" 0 "$good" --reenroll
    n="$(grep -cE '^[[:space:]]*HUB_HOST[[:space:]]*=' "$envf")"
    [ "$n" = 1 ] && pass "blanks before =: reenroll drops the old line" || fail "blanks before =: reenroll drops the old line" "$(cat "$envf")"

    # Rerun where agent.env lost its hub: an error, the unit stays off.
    grep -v '^HUB_HOST=' "$envf" > "$envf.new" && mv "$envf.new" "$envf"
    : > "$r1/calls"
    RUN_STATUS=0
    RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" DOCKER_DAEMON_JSON="$r1/etc/docker/daemon.json" bash "$SCRIPT" --yes --user "$me" --binary "$r1/fake/agent" </dev/null 2>&1)" || RUN_STATUS=$?
    [ "$RUN_STATUS" -ne 0 ] && pass "exit 3 without HUB_HOST: installer fails" || fail "exit 3 without HUB_HOST: installer fails" "status 0"
    assert_contains "exit 3 without HUB_HOST: explains re-enrollment" "$RUN_OUT" "rerun this installer with --reenroll"
    assert_not_contains "exit 3 without HUB_HOST: not restarted" "$(cat "$r1/calls")" "systemctl restart"

    for code in 2 1; do
        r="$(mktemp -d)"
        run_install "$r" "$code" ""
        [ "$RUN_STATUS" -ne 0 ] && pass "enroll exit ${code}: installer fails" || fail "enroll exit ${code}: installer fails" "status 0"
        assert_contains "enroll exit ${code}: unit disabled and stopped" "$(cat "$r/calls")" "systemctl disable --now winterflow-agent"
        assert_not_contains "enroll exit ${code}: never enabled" "$(cat "$r/calls")" "systemctl enable winterflow-agent"
        assert_not_contains "enroll exit ${code}: never started" "$(cat "$r/calls")" "systemctl restart"
        rm -rf "$r"
    done

    # Injected lines never reach agent.env; the installer refuses.
    for bad in $'HUB_HOST=hub.example.com\nHUB_PORT=50051\nAGENT_ID=srv-1\nWINTERFLOW_API_URL=https://api.winterflow.dev\nLD_PRELOAD=/tmp/x.so\n' \
               $'HUB_HOST=hub.example.com\nHUB_PORT=50051\nAGENT_ID=srv-1 x\nWINTERFLOW_API_URL=https://api.winterflow.dev\n' \
               $'HUB_HOST=hub.example.com\nHUB_PORT=99999\nAGENT_ID=srv-1\nWINTERFLOW_API_URL=https://api.winterflow.dev\n' \
               $'HUB_HOST=hub.example.com\nHUB_PORT=50051\nAGENT_ID=srv-1\n'; do
        r="$(mktemp -d)"
        run_install "$r" 0 "$bad"
        [ "$RUN_STATUS" -ne 0 ] && pass "rejected enrollment output: installer fails" || fail "rejected enrollment output: installer fails" "status 0"
        assert_not_contains "rejected enrollment output: nothing injected" "$(cat "$r/etc/winterflow/agent.env" 2>/dev/null)" "LD_PRELOAD"
        assert_not_contains "rejected enrollment output: no HUB_HOST written" "$(cat "$r/etc/winterflow/agent.env" 2>/dev/null)" "HUB_HOST="
        assert_not_contains "rejected enrollment output: never enabled" "$(cat "$r/calls")" "systemctl enable winterflow-agent"
        assert_contains "rejected enrollment output: unit stopped" "$(cat "$r/calls")" "systemctl disable --now winterflow-agent"
        rm -rf "$r"
    done

    # Missing runuser and setpriv: refused before enrolling, unit stays off.
    r="$(mktemp -d)"
    run_install "$r" 0 "$good" >/dev/null 2>&1; rm -f "$r/stubs/runuser" "$r/var/lib/winterflow/certs/agent.crt"; : > "$r/calls"
    if ! command -v setpriv >/dev/null 2>&1; then
        RUN_STATUS=0
        RUN_OUT="$(PATH="$r/stubs:$PATH" WF_INSTALL_ROOT="$r" DOCKER_DAEMON_JSON="$r/etc/docker/daemon.json" bash "$SCRIPT" --yes --user "$me" --binary "$r/fake/agent" </dev/null 2>&1)" || RUN_STATUS=$?
        [ "$RUN_STATUS" -ne 0 ] && pass "no runuser/setpriv: installer fails" || fail "no runuser/setpriv: installer fails" "status 0"
    fi
    rm -rf "$r"

    # --reenroll: the old tunnel token goes with its connector. While the
    # connector may still be there, the token stays; tunnel.json always does.
    ours='abc123 {"dev.winterflow.tunnel":"tunnel-1"}'
    for case in removed absent foreign down rm-fails; do
        r="$(mktemp -d)"
        run_install "$r" 0 "$good"
        tun="$r/var/lib/winterflow/tunnel"
        mkdir -p "$tun"
        echo secret > "$tun/token"; echo secret > "$tun/.token-123"; echo '{}' > "$tun/tunnel.json"
        case "$case" in
            removed)  echo "$ours" > "$r/connector" ;;
            foreign)  echo 'def456 {"com.example":"x"}' > "$r/connector" ;;
            down)     : > "$r/docker-down" ;;
            rm-fails) echo "$ours" > "$r/connector"; : > "$r/rm-fails" ;;
        esac
        run_install "$r" 0 "$good" --reenroll
        [ "$RUN_STATUS" -eq 0 ] && pass "reenroll ($case): succeeds" || fail "reenroll ($case): succeeds" "status $RUN_STATUS: $RUN_OUT"
        left="$(ls -A "$tun" | tr '\n' ' ')"
        case "$case" in
            down|rm-fails) want=".token-123 token tunnel.json " ;;
            *) want="tunnel.json " ;;
        esac
        [ "$left" = "$want" ] && pass "reenroll ($case): tunnel folder" || fail "reenroll ($case): tunnel folder" "want '$want' got '$left'"
        rm -rf "$r"
    done

    # Docker makes a folder of a bind source that is missing: an empty one goes,
    # and nothing that can't be removed stops the enrollment.
    for case in empty full; do
        r="$(mktemp -d)"
        run_install "$r" 0 "$good"
        tun="$r/var/lib/winterflow/tunnel"
        mkdir -p "$tun/token"
        echo secret > "$tun/.token-123"; echo '{}' > "$tun/tunnel.json"
        [ "$case" = empty ] || echo x > "$tun/token/file"
        run_install "$r" 0 "$good" --reenroll
        [ "$RUN_STATUS" -eq 0 ] && pass "reenroll (token is a folder, $case): succeeds" || fail "reenroll (token is a folder, $case): succeeds" "status $RUN_STATUS: $RUN_OUT"
        left="$(ls -A "$tun" | tr '\n' ' ')"
        if [ "$case" = empty ]; then
            want="tunnel.json "
            assert_not_contains "reenroll (token is a folder, $case): no warning" "$RUN_OUT" "could not remove"
        else
            want="token tunnel.json "
            assert_contains "reenroll (token is a folder, $case): warns" "$RUN_OUT" "could not remove $tun/token"
        fi
        [ "$left" = "$want" ] && pass "reenroll (token is a folder, $case): tunnel folder" || fail "reenroll (token is a folder, $case): tunnel folder" "want '$want' got '$left'"
        rm -rf "$r"
    done

    # --uninstall and --purge remove the connector after the unit stopped; a
    # container of that name that isn't ours stays.
    for flag in --uninstall --purge; do
        echo 'abc123 {"dev.winterflow.tunnel":"tunnel-1"}' > "$r1/connector"
        : > "$r1/calls"
        RUN_STATUS=0
        RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" bash "$SCRIPT" --yes --user "$me" "$flag" </dev/null 2>&1)" || RUN_STATUS=$?
        [ "$RUN_STATUS" -eq 0 ] && pass "$flag succeeds" || fail "$flag succeeds" "status $RUN_STATUS: $RUN_OUT"
        order="$(grep -oE '^(systemctl disable|docker rm -f abc123)' "$r1/calls" | tr '\n' ',')"
        [ "$order" = "systemctl disable,docker rm -f abc123," ] && pass "$flag: connector removed after the unit stopped" \
            || fail "$flag: connector removed after the unit stopped" "$(cat "$r1/calls")"
        echo 'def456 {"com.example":"x"}' > "$r1/connector"
        : > "$r1/calls"
        RUN_OUT="$(PATH="$r1/stubs:$PATH" WF_INSTALL_ROOT="$r1" bash "$SCRIPT" --yes --user "$me" "$flag" </dev/null 2>&1)" || fail "$flag with a foreign container succeeds" "$RUN_OUT"
        assert_not_contains "$flag: a foreign container is never removed" "$(cat "$r1/calls")" "docker rm"
        assert_contains "$flag: says why it stays" "$RUN_OUT" "keeping the container winterflow-cloudflared"
    done
    rm -rf "$r1"
fi

# --- winterflow-agent becomes winterflow ---------------------------------------

# Real runs with a systemctl that keeps state: which services are enabled and
# which run. Every stub counts as a step, and a run can be killed at any one.
if [ "$(id -u)" -eq 0 ]; then
    pass "stubbed moves skipped (running as root)"
else
    mv_tmp="$(mktemp -d)"
    bin="$mv_tmp/bin"; R="$mv_tmp/root"; sd="$mv_tmp/sd"
    etc="$R/etc/winterflow"; units="$R/etc/systemd/system"; prog="$R/usr/local/bin"; lib="$R/var/lib/winterflow"
    mkdir -p "$bin" "$mv_tmp/release" "$mv_tmp/tmp"
    me="$(id -un)"; grp="$(id -gn)"
    # zap NAME...: removes names under this test's folder, and only there.
    zap() (
        cd "${mv_tmp:?}" || exit 1
        for f in "$@"; do
            case "$f" in ''|/*|*..*) echo "zap refuses '$f'" >&2; exit 1 ;; esac
            rm -rf -- "./$f"
        done
    )
    rp=root/usr/local/bin; ru=root/etc/systemd/system; rl=root/var/lib/winterflow
    # step: the pid in the file gets KILL_SIG at the call numbered KILL_AT.
    cat > "$mv_tmp/step" <<'STUB'
n=$(( $(cat "$T/steps" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$T/steps"
if [ "$n" = "${KILL_AT:-0}" ]; then
    echo "$NAME $*" > "$T/killed-at"
    kill -"$KILL_SIG" "$(cat "$T/pid")"
    [ "$KILL_SIG" != KILL ] || exit 1
fi
STUB
    stub() { { echo '#!/bin/bash'; echo "NAME=$1; . \"\$T/step\""; cat; } > "$bin/$1"; }
    for c in mv cp ln mkdir; do stub "$c" <<<"exec $(command -v "$c") \"\$@\""; done
    real_rm="$(command -v rm)"
    stub rm <<STUB
for a in "\$@"; do case "\$a" in -*|"$mv_tmp"/*) continue ;; */*) ;; *) case "\$(pwd -P)/" in "$(realpath "$mv_tmp")"/*) continue ;; esac ;; esac; echo "rm outside: \$a" >> "$mv_tmp/calls"; exit 0; done
exec "$real_rm" "\$@"
STUB
    stub install <<STUB
[ ! -f "\$T/disk-full" ] || case "\$*" in *"$prog"/*) echo half > "\${@: -1}"; exit 1 ;; esac
args=()
while [ \$# -gt 0 ]; do case "\$1" in -o|-g) shift 2 ;; *) args+=("\$1"); shift ;; esac; done
exec $(command -v install) "\${args[@]}"
STUB
    stub systemctl <<'STUB'
# State: enabled/NAME, active/NAME (the MainPID), failed/NAME. A unit starts
# unless fail/NAME says it doesn't ("fail", "exit" soon after, or "loop").
echo "systemctl $*" >> "$T/calls"
q=0; now=0; args=()
for a in "$@"; do case "$a" in --quiet) q=1 ;; --now) now=1 ;; --version) echo "systemd 255"; exit 0 ;; --value|-p) ;; *) args+=("$a") ;; esac; done
set -- "${args[@]}"
cmd="$1"; shift
[ "$cmd" != show ] || { prop="$1"; shift; }
n="${1:-}"; n="${n%.service}"; u="$SYSTEMD_DIR/$n.service"
cd "${T:?}/sd" || exit 1
unset_state() { [ ! -f "./$1/$2" ] || unlink "./$1/$2"; }
start() {
    [ -f "$u" ] || { echo "no unit $n" >&2; exit 5; }
    for o in $(sed -n 's/^Conflicts=\(.*\)\.service$/\1/p' "$u"); do unset_state active "$o"; done
    for o in "$SYSTEMD_DIR"/*.service; do
        if grep -qx "Conflicts=$n.service" "$o"; then unset_state active "$(basename "$o" .service)"; fi
    done
    unset_state failed "$n"
    case "$(cat "../fail/$n" 2>/dev/null)" in
        fail) : > "failed/$n"; exit 1 ;;
        exit) : > "failed/$n"; exit 0 ;;
    esac
    echo "$RANDOM$RANDOM" > "active/$n"
    [ "$(ls active | wc -l)" -le 1 ] || echo "TWO SERVICES RUN" >> "$T/calls"
}
case "$cmd" in
    is-active)  if [ -f "active/$n" ]; then [ "$q" = 1 ] || echo active; exit 0; fi; [ "$q" = 1 ] || echo inactive; exit 3 ;;
    is-enabled) [ -f "enabled/$n" ]; exit ;;
    is-failed)  [ -f "failed/$n" ]; exit ;;
    show) case "$prop" in
            MainPID) [ "$(cat "../fail/$n" 2>/dev/null)" != loop ] || echo "$RANDOM$RANDOM" > "active/$n"; cat "active/$n" 2>/dev/null ;;
            User) cat "$u" "$u.d"/*.conf 2>/dev/null | sed -n 's/^User=//p' | tail -n 1 ;;
          esac ;;
    start) start ;;
    restart) unset_state active "$n"; start ;;
    stop) [ ! -f ../stop-fails ] || exit 1; unset_state active "$n"; unset_state failed "$n" ;;
    enable) [ -f "$u" ] || exit 1; [ ! -f ../enable-fails ] || [ "$n" != winterflow ] || exit 1; : > "enabled/$n"; [ "$now" = 0 ] || start ;;
    disable) [ -f "enabled/$n" ] || [ -f "$u" ] || exit 1; unset_state enabled "$n"; [ "$now" = 0 ] || unset_state active "$n" ;;
esac
exit 0
STUB
    # curl is both the web UI's check and the download (release/<name>).
    cat > "$bin/curl" <<'STUB'
#!/bin/bash
out=""; url="${@: -1}"
while [ $# -gt 0 ]; do [ "$1" != -o ] || out="$2"; shift; done
case "$url" in
    */api/v1/auth/state) echo "ui $url" >> "$T/calls"; [ -f "$T/sd/active/winterflow" ] && [ ! -f "$T/ui-dead" ] ;;
    *) echo "get $url" >> "$T/calls"; cp "$T/release/${url##*/}" "$out" 2>/dev/null ;;
esac
STUB
    cat > "$bin/id" <<STUB
#!/bin/sh
if [ "\$1" = "-u" ] && [ \$# -eq 1 ]; then echo 0; exit 0; fi
exec $(command -v id) "\$@"
STUB
    cat > "$bin/docker" <<'STUB'
#!/bin/sh
echo "docker $*" >> "$T/calls"
[ "$1 $2" != "container inspect" ] || { [ -f "$T/connector" ] && cat "$T/connector" || { echo "Error: No such container: x" >&2; exit 1; }; }
STUB
    printf '#!/bin/sh\necho "chown $*" >> "$T/calls"\n' > "$bin/chown"
    printf '#!/bin/sh\ncase "$1" in -s) echo Linux;; -m) echo x86_64;; esac\n' > "$bin/uname"
    printf '#!/bin/sh\n[ "$1" = -I ] && cat "$T/ips" 2>/dev/null || echo testhost\n' > "$bin/hostname"
    printf '#!/bin/sh\nshift 3\nexec "$@"\n' > "$bin/runuser"
    for c in sleep journalctl; do printf '#!/bin/sh\nexit 0\n' > "$bin/$c"; done
    # What was synced, and whether the old service was still there.
    printf '#!/bin/sh\nfor f in "$@"; do [ -e "$f" ] && [ -e "$SYSTEMD_DIR/winterflow-agent.service" ] && echo "$f" >> "$T/synced"; done\nexit 0\n' > "$bin/sync"
    chmod +x "$bin"/*
    # The programs: this release's winterflow, and the agent of an earlier one.
    cat > "$mv_tmp/new" <<'STUB'
#!/bin/bash
# CLOUD_CONNECTED WEB_PORT WEB_LISTEN_ADDR (names the installer looks for)
echo "new $*" >> "$T/calls"
case "$1" in
    help) echo "  winterflow <command> [flags]"; exit 0 ;;
    connect) [ "$2" != --help ] || { echo "  -new-owner" >&2; exit 1; } ;;
    *) exit 9 ;;
esac
owner=0
while [ $# -gt 0 ]; do [ "$1" != --env-file ] || env="$2"; [ "$1" != --new-owner ] || owner=1; shift; done
cp "$env" "$T/connect.env"
grep -q '^AGENT_ID=' "$env" && { echo "AGENT_ID in $env"; exit 1; }
for k in AGENT_DATA_DIR HUB_CERT_DIR DATABASE_URL; do grep -q "^$k=" "$env" || { echo "no $k in $env"; exit 1; }; done
echo "CODE: NEW123"
# hang: "SIGNAL before|after": the installer gets it while this one waits for
# the code, or once the certificate is there.
sig=""; when=""
[ ! -f "$T/hang" ] || read -r sig when < "$T/hang"
wait_for_signal() {
    unlink "$T/hang"; mkfifo "$T/never"; exec 9<>"$T/never"; unlink "$T/never"
    kill -"$sig" "$(cat "$T/pid")"
    read -r -t 20 -u 9
    echo "connect was left waiting" >> "$T/calls"
}
[ "$when" != before ] || wait_for_signal
code="$(cat "$T/enroll" 2>/dev/null || echo 0)"
if [ "$code" = 0 ]; then
    dir="$(sed -n 's/^HUB_CERT_DIR=//p' "$env")"; data="$(sed -n 's/^AGENT_DATA_DIR=//p' "$env")"
    db="$(sed -n 's#^DATABASE_URL=sqlite://##p' "$env")"; [ "$owner" = 0 ] || rm -f "$db" "$db"[-.]*
    [ ! -f "$T/no-cert" ] || exit 1
    [ -f "$dir/agent.key" ] || echo new-key > "$dir/agent.key"
    echo new-crt > "$dir/agent.crt"; echo '{"host":"new-hub"}' > "$data/hub.json"
fi
[ "$when" != after ] || wait_for_signal
exit "$code"
STUB
    cat > "$mv_tmp/old" <<'STUB'
#!/bin/bash
echo "old $*" >> "$T/calls"
[ "$1" = enroll ] || exit 9
if [ "$2" = --help ]; then echo "  -new-key" >&2; exit 1; fi
while [ $# -gt 0 ]; do case "$1" in --env-out) out="$2" ;; --cert-dir) dir="$2" ;; --data-dir) data="$2" ;; esac; shift; done
echo k > "$dir/agent.key"; echo c > "$dir/agent.crt"; echo '{}' > "$data/hub.json"
printf 'HUB_HOST=h\nHUB_PORT=1\nAGENT_ID=s\nWINTERFLOW_API_URL=https://api.winterflow.dev\n' > "$out"
STUB
    sed 's/winterflow <command>/winterflow-agent <command>/; s/^# CLOUD/# agent build: CLOUD/' "$mv_tmp/new" > "$mv_tmp/new-agent"
    printf '#!/bin/sh\necho "old-standalone $*" >> "$T/calls"\n# WinterFlow standalone: what its usage says\nexit 2\n' > "$mv_tmp/old-standalone"
    chmod +x "$mv_tmp"/{new,old,new-agent,old-standalone}

    # wf [args] -> a run of the installer: M_OUT, M_STATUS, M_CALLS.
    # A shell that was started in the background ignores Ctrl-C, and so would it.
    wf() {
        M_STATUS=0; : > "$mv_tmp/calls"; zap steps killed-at
        M_OUT="$(T="$mv_tmp" SYSTEMD_DIR="$units" PATH="$bin:$PATH" WF_INSTALL_ROOT="$R" DOCKER_DAEMON_JSON="$mv_tmp/daemon.json" TMPDIR="$mv_tmp/tmp" \
            env --default-signal=INT bash -c 'echo $$ > "$T/pid"; exec bash "$@"' - "$SCRIPT" --yes "$@" </dev/null 2>&1)" || M_STATUS=$?
        M_CALLS="$(cat "$mv_tmp/calls")"
    }
    move() { wf --binary "$mv_tmp/new" --port 1 "$@"; }
    clear_root() {
        zap root sd fail connect.env no-cert enroll ui-dead disk-full stop-fails enable-fails connector ips hang
        fake_users_reset
        mkdir -p "$sd"/{enabled,active,failed} "$mv_tmp/fail" "$units" "$prog" "$etc" "$lib/certs"
        echo '"log-opts"' > "$mv_tmp/daemon.json"
    }
    # seed: a winterflow-agent of an earlier release, enrolled and running.
    seed() {
        clear_root
        printf '# WinterFlow agent configuration.\n\nLOG_LEVEL=debug\nAGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\nHUB_HOST=hub.example.com\nHUB_PORT=50051\nAGENT_ID=srv-1\nWINTERFLOW_API_URL=https://api.example.com\nMY_OWN=a b $c' "$lib" "$lib/certs" > "$etc/agent.env"
        chmod 600 "$etc/agent.env"
        printf '[Service]\nUser=%s\nEnvironmentFile=%s\nExecStart=%s\n' "$me" "$etc/agent.env" "$prog/winterflow-agent" > "$units/winterflow-agent.service"
        cp "$mv_tmp/old" "$prog/winterflow-agent"
        echo key > "$lib/certs/agent.key"; echo crt > "$lib/certs/agent.crt"
        mkdir -p "$lib/apps-data/app1"; echo 'services: {}' > "$lib/apps-data/app1/compose.yml"
        : > "$sd/enabled/winterflow-agent"; echo 1 > "$sd/active/winterflow-agent"
    }
    # The journald settings are every installer's, so they don't count.
    tree() { (cd "$R" && find . -name 'journald@*' -prune -o \( -type f -exec sha256sum {} + \) -o \( -type l -printf '%p -> %l\n' \) | sort); }
    state() { echo "enabled: $(ls "$sd/enabled" | tr '\n' ' ')active: $(ls "$sd/active" | tr '\n' ' ')"; }
    data_sum() { (cd "$lib" && find apps-data certs -type f -exec sha256sum {} + 2>/dev/null | sort); }
    on_new="enabled: winterflow active: winterflow "; on_old="enabled: winterflow-agent active: winterflow-agent "
    check() { if [ "$2" = "$3" ]; then pass "$1"; else fail "$1" "want '$3', got '$2'"; fi; }
    # moved NAME: the server is the new service's, and nothing of the old is left.
    moved() {
        local left=""
        for f in "$units"/winterflow-agent.service "$units"/winterflow-agent.service.d "$etc/agent.env"; do [ ! -e "$f" ] || left="$left $f"; done
        if [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_new" ] && [ -z "$left" ] && [ "$(readlink "$prog/winterflow-agent")" = winterflow ] \
            && cmp -s "$mv_tmp/new" "$prog/winterflow" && [ "$(data_sum)" = "$DATA" ]; then pass "$1"
        else fail "$1" "status $M_STATUS, $(state), left:$left: $(tail -n 5 <<<"$M_OUT")"; fi
    }
    # back NAME: the old service runs as before, exit 1, nothing of the new left.
    back() {
        if [ "$M_STATUS" = 1 ] && [ "$(state)" = "$on_old" ] && [ "$(tree)" = "$BEFORE" ]; then pass "$1"
        else fail "$1" "status $M_STATUS, $(state): $(diff <(echo "$BEFORE") <(tree)) $(tail -n 5 <<<"$M_OUT")"; fi
    }
    # refused NAME TEXT: exit 1, no file written, no service touched.
    refused() {
        if [ "$M_STATUS" = 1 ] && [ "$(tree)" = "$BEFORE" ] && ! grep -qE '^(systemctl (stop|start|restart|enable|disable|daemon-reload)|docker (info|compose|rm))' <<<"$M_CALLS"; then pass "$1: refused, nothing changed"
        else fail "$1: refused, nothing changed" "status $M_STATUS: $(diff <(echo "$BEFORE") <(tree)) $(tail -n 3 <<<"$M_OUT")"; fi
        assert_contains "$1: says why" "$M_OUT" "$2"
    }
    # own_database FOLDER: a server's database and what lies around it.
    own_database() { local f; for f in winterflow.sqlite winterflow.sqlite-wal winterflow.sqlite.copy-1 winterflow.sqlite.copy-2 winterflow.sqlite.copied winterflow.sqlite.before-connect winterflow.sqlite.broken-1798761600 serve.lock disconnect.lock; do echo "$f" > "$1/$f"; done; }
    history_sum() { (cd "$lib" && find . \( -name 'winterflow.sqlite*' -o -name '*.lock' -o -name database.mark \) -exec sha256sum {} + | sort -k 2); }
    # standalone_unit, connected or not, is what install.sh writes.
    new_unit() { printf '[Service]\nExecStart=%s serve\n' "$prog/winterflow" > "$units/winterflow.service"; }

    # A new machine.
    clear_root; echo "192.168.1.5 172.17.0.1" > "$mv_tmp/ips"
    wf --binary "$mv_tmp/new" --user "$me"
    DATA="$(data_sum)"; moved "new machine: winterflow is installed, enabled and running"
    e="$(cat "$etc/winterflow.env")"
    for l in CLOUD_CONNECTED=true "AGENT_DATA_DIR=$lib" "HUB_CERT_DIR=$lib/certs" "DATABASE_URL=sqlite://$lib/winterflow.sqlite"; do assert_contains "new machine: env has ${l%%=*}" "$e" "$l"; done
    assert_not_contains "new machine: no WEB_PORT unless asked" "$(grep -v '^#' <<<"$e")" "WEB_PORT"
    check "new machine: the settings file is 0640" "$(stat -c %a "$etc/winterflow.env")" 640
    assert_contains "new machine: the service's group reads it" "$M_CALLS" "chown root:${grp} "
    assert_contains "new machine: unit runs serve" "$(cat "$units/winterflow.service")" "ExecStart=$prog/winterflow serve"
    assert_contains "new machine: unit has 78" "$(cat "$units/winterflow.service")" "RestartPreventExitStatus=78"
    assert_contains "new machine: the code is shown live" "$M_OUT" "CODE: NEW123"
    assert_contains "new machine: connect gets its settings file" "$M_CALLS" "new connect --no-restart-hint --env-file $etc/winterflow.env --url https://api.winterflow.dev"
    assert_contains "new machine: the address" "$M_OUT" "https://192.168.1.5:7443"
    assert_contains "new machine: the key command, with its full path" "$M_OUT" "sudo $prog/winterflow recovery-key"
    assert_not_contains "new machine: nothing about the internet" "$M_OUT" "internet"
    first="$(grep -m1 -nE 'systemctl (enable|restart|start) winterflow' <<<"$M_CALLS" | cut -d: -f1)"; conn="$(grep -n '^new connect' <<<"$M_CALLS" | cut -d: -f1)"
    [ "${conn:-99}" -lt "${first:-0}" ] && pass "new machine: not started before it is connected" || fail "new machine: not started before it is connected" "$M_CALLS"

    # A server that was disconnected from Winterflow cloud: a standalone, whose
    # settings still say that it is connected, with a certificate of its own.
    for p in new new-agent; do sed 's/^# .*CLOUD_CONNECTED/& disconnected.json/' "$mv_tmp/$p" > "$mv_tmp/left-${p#new}"; done
    chmod +x "$mv_tmp"/left-*
    # left_server NAME ENV_LINE...: it runs under NAME.
    left_server() {
        local n="$1" f="$etc/winterflow.env" serve=" serve"; shift
        [ "$n" = winterflow ] || { f="$etc/agent.env"; serve=""; }
        clear_root
        printf '%s\n' "AGENT_DATA_DIR=$lib" "HUB_CERT_DIR=$lib/certs" "WEB_PORT=7443" "$@" > "$f"
        printf '[Service]\nUser=%s\nEnvironmentFile=%s\nExecStart=%s%s\n' "$me" "$f" "$prog/$n" "$serve" > "$units/$n.service"
        echo installed-before > "$prog/$n"
        put_certs self "$lib/certs"
        echo '{"finished":true}' > "$lib/disconnected.json"
        mkdir -p "$lib/apps-data/app1"; echo 'services: {}' > "$lib/apps-data/app1/compose.yml"
        : > "$sd/enabled/$n"; echo 1 > "$sd/active/$n"
        BEFORE="$(tree)"
    }
    but_program() { grep -v " \./usr/local/bin/$1\$"; }
    # updated TEST NAME PROGRAM: only the program is another one, and it runs.
    updated() {
        local only=""
        only="$(grep -E '^systemctl (stop|start|restart|enable|disable|daemon-reload)' <<<"$M_CALLS")" || true
        if [ "$M_STATUS" = 0 ] && cmp -s "$3" "$prog/$2" && [ "$(tree | but_program "$2")" = "$(but_program "$2" <<<"$BEFORE")" ] \
            && [ "$only" = "systemctl restart $2" ] && [ "$(state)" = "enabled: $2 active: $2 " ] && ! grep -qE '^(new connect|docker)' <<<"$M_CALLS"; then pass "$1"
        else fail "$1" "status $M_STATUS, $(state), $only: $(diff <(echo "$BEFORE") <(tree)) $(tail -n 5 <<<"$M_OUT")"; fi
        assert_contains "$1: how to sign in" "$M_OUT" "sign in with your email address and password"
        assert_not_contains "$1: no recovery key" "$M_OUT" "recovery-key"
        assert_not_contains "$1: no hub" "$M_OUT" "connects to its hub"
    }
    left_server winterflow CLOUD_CONNECTED=true; wf --binary "$mv_tmp/left-"
    updated "disconnected server: only the program is updated" winterflow "$mv_tmp/left-"
    left_server winterflow; wf --binary "$mv_tmp/left-"
    updated "disconnected server without CLOUD_CONNECTED" winterflow "$mv_tmp/left-"
    left_server winterflow CLOUD_CONNECTED=true; zap "$rl/disconnected.json"; ln -s gone "$lib/disconnected.json"; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    updated "disconnected server, the file is a broken link" winterflow "$mv_tmp/left-"
    left_server winterflow CLOUD_CONNECTED=true; wf --binary "$mv_tmp/left-" --port 9000 --listen 127.0.0.1 --user nobody
    updated "disconnected server with options" winterflow "$mv_tmp/left-"
    for o in "--port 9000" "--listen 127.0.0.1" "--user nobody"; do assert_contains "disconnected server: says $o is not applied" "$M_OUT" "$o is not applied"; done
    left_server winterflow CLOUD_CONNECTED=true WEB_PORT=0; wf --binary "$mv_tmp/left-"
    assert_contains "disconnected server without a UI: says so" "$M_OUT" "WEB_PORT=0"
    # A download, under both names: an agent that updated itself keeps its own.
    mkdir -p "$mv_tmp/release"; cp "$mv_tmp/left-" "$mv_tmp/release/winterflow-linux-amd64"; cp "$mv_tmp/left--agent" "$mv_tmp/release/agent-linux-amd64"
    (cd "$mv_tmp/release" && sha256sum winterflow-linux-amd64 agent-linux-amd64 > checksums.txt)
    mkdir -p "$mv_tmp/alone"; cp "$SCRIPT" "$mv_tmp/alone/"
    SCRIPT_WAS="$SCRIPT"; SCRIPT="$mv_tmp/alone/${SCRIPT##*/}"
    left_server winterflow CLOUD_CONNECTED=true; wf; updated "disconnected server, a download" winterflow "$mv_tmp/left-"
    left_server winterflow-agent; wf; updated "disconnected winterflow-agent, a download" winterflow-agent "$mv_tmp/left--agent"
    SCRIPT="$SCRIPT_WAS"; zap release alone; mkdir -p "$mv_tmp/release"
    left_server winterflow-agent; wf --binary "$mv_tmp/left--agent"
    updated "disconnected winterflow-agent" winterflow-agent "$mv_tmp/left--agent"
    left_server winterflow-agent; wf --binary "$mv_tmp/left-"
    refused "disconnected winterflow-agent, the other program" "is not a winterflow-agent"

    for o in --reenroll "--reenroll --new-key" "--reenroll --new-owner"; do
        left_server winterflow CLOUD_CONNECTED=true
        # shellcheck disable=SC2086
        wf --binary "$mv_tmp/left-" $o
        refused "disconnected server, $o" "Connecting a server that is already in use is not available yet."
    done
    left_server winterflow CLOUD_CONNECTED=true; wf --binary "$mv_tmp/new"
    refused "disconnected server, an older program" "doesn't know servers that were disconnected"
    left_server winterflow CLOUD_CONNECTED=true; mkdir -p "$lib/backups"; echo '{}' > "$lib/backups/restoring.json"; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    refused "disconnected server, a restore runs" "is being restored"
    left_server winterflow CLOUD_CONNECTED=true; zap "$ru/winterflow.service"; printf '[Service]\nExecStart=/opt/winterflow/winterflow serve\n' > "$units/winterflow.service"; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    refused "disconnected server of another installer" "was not written by this installer"
    left_server winterflow CLOUD_CONNECTED=true; zap root/etc/winterflow/winterflow.env; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    refused "disconnected server without its settings" "winterflow.env is missing"
    zap "$ru/winterflow.service"; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    refused "disconnected server without its settings and unit" "winterflow.env is missing"
    assert_not_contains "disconnected server without its settings and unit: not taken for an enrolled one" "$M_OUT" "nrolled"
    left_server winterflow CLOUD_CONNECTED=true; : > "$mv_tmp/disk-full"; wf --binary "$mv_tmp/left-"
    refused "disconnected server, disk full" "still runs the program that was there"
    left_server winterflow CLOUD_CONNECTED=true; echo fail > "$mv_tmp/fail/winterflow"; wf --binary "$mv_tmp/left-"
    [ "$M_STATUS" = 1 ] && pass "disconnected server that doesn't start: fails" || fail "disconnected server that doesn't start: fails" "status $M_STATUS"
    assert_contains "disconnected server that doesn't start: says so" "$M_OUT" "did not come up"
    left_server winterflow CLOUD_CONNECTED=true; wf --dry-run --binary "$mv_tmp/left-"
    check "disconnected server, --dry-run: nothing changed" "$M_STATUS $(tree)" "0 $BEFORE"
    assert_contains "disconnected server, --dry-run: the plan" "$M_OUT" "would replace $prog/winterflow and restart winterflow"
    assert_not_contains "disconnected server, --dry-run: no enrollment" "$M_OUT" "enroll"

    # After --uninstall the data is still a disconnected server's.
    left_server winterflow CLOUD_CONNECTED=true; wf --uninstall; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    check "disconnected server, uninstalled and installed again" "$M_STATUS $(state)" "0 $on_new"
    check "disconnected server, installed again: nothing else is new" "$(tree | grep -vE ' \./(usr/local/bin/winterflow|etc/systemd/system/winterflow\.service)$')" "$BEFORE"
    assert_contains "disconnected server, installed again: runs as the files' owner" "$(cat "$units/winterflow.service")" "User=${me}"
    assert_contains "disconnected server, installed again: unit runs serve" "$(cat "$units/winterflow.service")" "ExecStart=$prog/winterflow serve"
    assert_not_contains "disconnected server, installed again: no word of a control plane" "$(cat "$units/winterflow.service")" "connected to a control plane"
    left_server winterflow CLOUD_CONNECTED=true; wf --purge
    assert_not_contains "disconnected server, --purge: not in the cloud" "$M_OUT" "stays listed"

    for ip in 8.8.4.4 2a01:4f8:1::2; do
        clear_root; echo "10.0.0.5 $ip" > "$mv_tmp/ips"; wf --binary "$mv_tmp/new" --user "$me"
        assert_contains "public address ($ip): says the internet reaches it" "$M_OUT" "This server has a public address ($ip)"
        assert_contains "public address ($ip): nobody without a key" "$M_OUT" "Nobody gets in without a"
        assert_contains "public address ($ip): how to limit it" "$M_OUT" "WEB_LISTEN_ADDR=127.0.0.1"
        clear_root; echo "10.0.0.5 $ip" > "$mv_tmp/ips"; wf --binary "$mv_tmp/new" --user "$me" --listen 10.0.0.5 --port 9443
        assert_not_contains "public address ($ip), --listen a private one: no word of it" "$M_OUT" "public address"
        assert_contains "--port and --listen: the address" "$M_OUT" "https://10.0.0.5:9443"
        e="$(cat "$etc/winterflow.env")"
        assert_contains "--port: written" "$e" $'\nWEB_PORT=9443'; assert_contains "--listen: written" "$e" $'\nWEB_LISTEN_ADDR=10.0.0.5'
    done
    for ip in 192.168.1.2 10.1.1.1 172.16.0.1 172.31.9.9 100.64.0.1 100.127.1.1 169.254.1.1 fd00::1 fe80::1 2001:db8::1; do
        clear_root; echo "$ip" > "$mv_tmp/ips"; wf --binary "$mv_tmp/new" --user "$me"
        assert_not_contains "$ip is not a public address" "$M_OUT" "public address"
    done
    clear_root; echo 8.8.4.4 > "$mv_tmp/ips"; wf --binary "$mv_tmp/new" --user "$me" --port 0
    assert_contains "--port 0: written" "$(cat "$etc/winterflow.env")" $'\nWEB_PORT=0'
    assert_contains "--port 0: says it is off" "$M_OUT" "switched off"
    assert_not_contains "--port 0: no notice" "$M_OUT" "public address"
    was="$(sort "$etc/winterflow.env")"; wf --binary "$mv_tmp/new" --port 9000 --listen 127.0.0.1
    check "rerun: --port and --listen don't change the file" "$(sort "$etc/winterflow.env")" "$was"
    assert_contains "rerun: says --port is not applied" "$M_OUT" "--port 9000 is not applied"
    assert_contains "rerun: says --listen is not applied" "$M_OUT" "--listen 127.0.0.1 is not applied"
    for bad in "--port 70000" "--port x" "--port -1" "--listen localhost" "--listen 1.2.3.4:5"; do
        # shellcheck disable=SC2086
        dry $bad >/dev/null 2>&1 && fail "$bad rejected" "exit 0" || pass "$bad rejected"
    done

    # The service user isn't there yet.
    clear_root; wf --binary "$mv_tmp/new"; DATA="$(data_sum)"; moved "no user winterflow: installed"
    assert_contains "no user winterflow: it is made" "$(cat "$FAKE_USERS/log")" "useradd --system --user-group --home-dir $lib --no-create-home --shell /usr/sbin/nologin winterflow"
    assert_contains "no user winterflow: says so" "$M_OUT" "Created system user 'winterflow'"
    assert_contains "no user winterflow: may use Docker" "$(cat "$FAKE_USERS/log")" "usermod -aG docker winterflow"
    assert_contains "no user winterflow: the service runs as it" "$(cat "$units/winterflow.service")" "User=winterflow"
    assert_contains "no user winterflow: its group reads the settings" "$M_CALLS" "chown root:winterflow "
    wf --binary "$mv_tmp/new"; moved "user winterflow is there: a rerun"
    check "user winterflow is there: made once" "$(grep -c '^useradd' "$FAKE_USERS/log")" 1
    wf --purge; assert_contains "--purge: its own user goes" "$(cat "$FAKE_USERS/log")" "userdel winterflow"

    # Nobody enters the code.
    clear_root; echo 2 > "$mv_tmp/enroll"; wf --binary "$mv_tmp/new" --user "$me"
    [ "$M_STATUS" = 1 ] && [ "$(state)" = "enabled: active: " ] && pass "new machine, no code: nothing enabled" || fail "new machine, no code: nothing enabled" "$M_STATUS $(state)"
    assert_contains "new machine, no code: says to rerun" "$M_OUT" "rerun this installer"
    zap enroll; wf --binary "$mv_tmp/new"; DATA="$(data_sum)"; moved "new machine, no code: a rerun connects it"

    # The move.
    seed; DATA="$(data_sum)"; move; moved "move: done"
    e="$(cat "$etc/winterflow.env")"
    for l in "AGENT_DATA_DIR=$lib" "HUB_CERT_DIR=$lib/certs" HUB_HOST=hub.example.com HUB_PORT=50051 AGENT_ID=srv-1 WINTERFLOW_API_URL=https://api.example.com LOG_LEVEL=debug 'MY_OWN=a b $c' CLOUD_CONNECTED=true WEB_PORT=1; do
        check "move: env has ${l%%=*} once" "$(grep -cxF -- "$l" <<<"$e")" 1
    done
    assert_contains "move: the service keeps its user" "$(cat "$units/winterflow.service")" "User=$me"
    assert_not_contains "move: no new code" "$M_OUT" "CODE:"
    assert_contains "move: says a port opens" "$M_OUT" "web UI of its own on port 1, which was not open before"
    assert_contains "move: the key command" "$M_OUT" "sudo $prog/winterflow recovery-key"
    assert_contains "move: asks the web UI" "$M_CALLS" "ui https://127.0.0.1:1/api/v1/auth/state"
    order="$(grep -E '^systemctl (stop|start|enable|disable|restart) ' <<<"$M_CALLS" | sed 's/systemctl //' | tr '\n' ',')"
    check "move: old stopped, new started, enabled, old disabled" "$order" "stop winterflow-agent,start winterflow,enable winterflow,disable winterflow-agent,"
    assert_not_contains "move: never two services" "$M_CALLS" "TWO SERVICES"
    wf --binary "$mv_tmp/new"; moved "rerun after a move"
    check "rerun after a move: the settings are the same" "$(sort "$etc/winterflow.env")" "$(sort <<<"$e")"

    # Settings files that are not plain.
    seed; sed -i "s|^AGENT_DATA_DIR=.*|AGENT_DATA_DIR=.|; s|^HUB_CERT_DIR=.*|HUB_CERT_DIR = certs|" "$etc/agent.env"; DATA="$(data_sum)"; move
    moved "relative folders: moved"
    assert_contains "relative folders: full path, data" "$(cat "$etc/winterflow.env")" "AGENT_DATA_DIR=$lib/."
    assert_contains "relative folders: full path, certificate" "$(cat "$etc/winterflow.env")" "HUB_CERT_DIR=$lib/certs"
    # The database is where the agent has it: in its data folder, wherever that is.
    for d in "$R/mnt/ssd/agent" "$R/mnt/my disk/agent"; do
        seed; mkdir -p "$d/apps-data"; sed -i "s|^AGENT_DATA_DIR=.*|AGENT_DATA_DIR=\"$d\"|" "$etc/agent.env"; DATA="$(data_sum)"; move; moved "data folder $(basename "$(dirname "$d")"): moved"
        check "data folder $(basename "$(dirname "$d")"): the database is in it" "$(sed -n 's/^DATABASE_URL=//p' "$etc/winterflow.env" | tr -d '"')" "sqlite://$d/winterflow.sqlite"
        case "$d" in *" "*) assert_contains "data folder with a blank: quoted" "$(cat "$etc/winterflow.env")" "DATABASE_URL=\"sqlite://$d/winterflow.sqlite\"" ;; esac
        sed -i '/^DATABASE_URL=/d' "$etc/winterflow.env"; move --reenroll --url https://api.example.com
        check "data folder $(basename "$(dirname "$d")"), reenroll: the database is in it" "$(sed -n 's/^DATABASE_URL=//p' "$etc/winterflow.env" | tr -d '"')" "sqlite://$d/winterflow.sqlite"
    done
    seed; mv "$etc/agent.env" "$R/mine.env"; ln -s "$R/mine.env" "$etc/agent.env"; was="$(cat "$R/mine.env")"; move; moved "settings file is a link: moved"
    [ -f "$etc/winterflow.env" ] && [ ! -L "$etc/winterflow.env" ] && [ "$(cat "$R/mine.env")" = "$was" ] && pass "settings file is a link: its content is copied, the file stays" || fail "settings file is a link: its content is copied, the file stays" "$(ls -l "$etc")"
    assert_contains "settings file is a link: says so" "$M_OUT" "is a link"
    seed; printf '\nWEB_PORT=9\nWEB_LISTEN_ADDR=127.0.0.2\n' >> "$etc/agent.env"; move --listen 127.0.0.1; moved "WEB_PORT set already: moved"
    check "WEB_PORT set already: kept" "$(grep -E '^WEB_' "$etc/winterflow.env" | tr '\n' ' ')" "WEB_PORT=9 WEB_LISTEN_ADDR=127.0.0.2 "
    assert_contains "WEB_PORT set already: --port is not applied" "$M_OUT" "--port 1 is not applied"

    # The address the web UI is asked at is the one the settings give it: a
    # wrong one would put the old service back on every server that limits it.
    asked() {
        moved "$1: moved"
        check "$1: the web UI is asked at its address" "$(grep '^ui ' <<<"$M_CALLS" | sort -u)" "${2:+ui $2/api/v1/auth/state}"
    }
    # Port 1 and 127.0.0.9, since the check for a taken port is a real one.
    upd() { wf --binary "$mv_tmp/new" "$@"; }
    seed; upd --port 0; asked "move --port 0" ""
    assert_contains "move --port 0: written" "$(cat "$etc/winterflow.env")" $'\nWEB_PORT=0'
    assert_not_contains "move --port 0: opens nothing" "$M_OUT" "not open before"
    seed; upd --port 1 --listen 127.0.0.1; asked "move --listen 127.0.0.1" "https://127.0.0.1:1"
    seed; upd --port 1 --listen 127.0.0.9; asked "move --listen 127.0.0.9" "https://127.0.0.9:1"
    seed; upd --port 1 --listen ::1; asked "move --listen ::1" "https://[::1]:1"
    while read -r lines url; do
        seed; printf '\nWEB_PORT=1\n%b\n' "$lines" >> "$etc/agent.env"; upd; asked "agent.env with $lines" "$url"
    done <<'CASES'
WEB_LISTEN_ADDR=127.0.0.9 https://127.0.0.9:1
WEB_LISTEN_ADDR=0.0.0.0 https://127.0.0.1:1
WEB_LISTEN_ADDR=:: https://[::1]:1
WEB_TLS=off http://127.0.0.1:1
WEB_TLS=off\nWEB_LISTEN_ADDR=127.0.0.9 http://127.0.0.9:1
WEB_PORT=0
CASES
    # A move is when a port newly opens, so the notice matters here most.
    seed; echo "10.0.0.5 8.8.4.4" > "$mv_tmp/ips"; upd
    assert_contains "move, public address: says the internet reaches it" "$M_OUT" "This server has a public address (8.8.4.4)"
    seed; echo "10.0.0.5 8.8.4.4" > "$mv_tmp/ips"; upd --listen 127.0.0.1
    assert_not_contains "move, public address, --listen 127.0.0.1: no word of it" "$M_OUT" "public address"
    # A run removes only the half-written files it made itself: another
    # installer may be writing one under such a name right now.
    seed; echo mine > "$etc/.env.backup"; for f in "$etc/.winterflow-settings.abcdef" "$etc/.winterflow-settings.1.abcdef" "$prog/.winterflow.abcdef" "$prog/.winterflow.1.abcdef" "$prog/.winterflow-agent.1" "$units/.winterflow.abcdef" "$units/.winterflow.1.abcdef"; do echo theirs > "$f"; done
    theirs="$(tree | grep -E '/\.(winterflow|env)')"
    for a in --help --bad-option "--dry-run --binary $mv_tmp/new" "--binary $mv_tmp/new --port 1" "--uninstall"; do
        # shellcheck disable=SC2086 # a word list
        wf $a; check "${a%% *}: temp files of another run stay, and none is left" "$(tree | grep -E '/\.(winterflow|env)')" "$theirs"
    done
    wf --purge; check "--purge: half-written settings go" "$(ls -A "$etc" | tr '\n' ' ')" ".env.backup .winterflow-settings.abcdef "

    # Drop-ins go along; those that can't stop the run.
    d="$units/winterflow-agent.service.d"
    seed; mkdir "$d"; printf '[Service]\nReadWritePaths=/srv\nUser=%s\n' "$me" > "$d/paths.conf"; was="$(cat "$d/paths.conf")"; move; moved "drop-in: moved"
    check "drop-in: carried over" "$(cat "$units/winterflow.service.d/paths.conf" 2>/dev/null)" "$was"
    for l in "ExecStart=$prog/winterflow-agent" "EnvironmentFile=-/etc/winterflow/agent.env"; do
        seed; mkdir "$d"; printf '[Service]\n# winterflow-agent\n%s\n' "$l" > "$d/x.conf"; BEFORE="$(tree)"; move; refused "drop-in with ${l%%=*}" "$d/x.conf"
    done
    seed; mkdir "$d"; echo swap > "$d/.override.conf.swp"; move; moved "drop-in folder with a hidden file only: moved"
    [ ! -e "$units/winterflow.service.d" ] && pass "drop-in folder with a hidden file only: none made" || fail "drop-in folder with a hidden file only: none made" "$(ls -A "$units/winterflow.service.d")"
    # A power cut: what is under a drop-in's name is whole, and on the disk
    # before the old one goes.
    zap synced; seed; mkdir "$d"; printf '[Service]\nReadWritePaths=/srv\n' > "$d/paths.conf"; was="$(cat "$d/paths.conf")"; move
    for f in "$units/winterflow.service.d/paths.conf" "$units/winterflow.service.d" "$units"; do
        grep -qxF "$f" "$mv_tmp/synced" && pass "drop-in: ${f##*/} synced before the old goes" || fail "drop-in: ${f##*/} synced before the old goes" "$(cat "$mv_tmp/synced")"
    done
    seed; mkdir "$d"; echo "$was" > "$d/paths.conf"
    cat > "$bin/cp" <<STUB
#!/bin/bash
case "\${@: -1}" in */winterflow.service.d/*) echo '[Serv' > "\${@: -1}"; kill -KILL "\$(cat "\$T/pid")"; exit 1 ;; esac
exec $(command -v cp) "\$@"
STUB
    chmod +x "$bin/cp"; move; zap bin/cp
    [ "$M_STATUS" = 137 ] && [ -e "$units/winterflow.service.d" ] && pass "drop-in: cut while it is copied" || fail "drop-in: cut while it is copied" "$M_STATUS $M_OUT"
    move; moved "drop-in: cut while it is copied, rerun"
    check "drop-in: cut while it is copied, rerun: whole and alone" "$(cd "$units/winterflow.service.d" 2>/dev/null && ls -A && cat paths.conf)" "paths.conf
$was"
    seed; mkdir "$d" "$units/winterflow.service.d"; echo '[Service]' > "$d/x.conf"; echo '[Unit]' > "$units/winterflow.service.d/x.conf"; BEFORE="$(tree)"; move; refused "another drop-in of that name" "differs"
    seed; mkdir "$units/winterflow.service.d"; echo '[Unit]' > "$units/winterflow.service.d/y.conf"; BEFORE="$(tree)"; move; refused "a drop-in of winterflow alone" "y.conf"
    seed; mkdir -p "$R/etc/systemd/system.control/winterflow-agent.service.d"; echo '[Service]' > "$R/etc/systemd/system.control/winterflow-agent.service.d/50-MemoryMax.conf"; BEFORE="$(tree)"; move; refused "a drop-in elsewhere" "system.control"

    # The service user.
    seed; BEFORE="$(tree)"; move --user nobody; refused "--user another one" "runs as $me"

    # A restore that runs is not cut short.
    seed; mkdir "$lib/backups"; echo '{}' > "$lib/backups/restoring.json"; BEFORE="$(tree)"; move; refused "a restore runs" "being restored"

    # Folders on a disk that isn't there.
    seed; sed -i "s|^HUB_CERT_DIR=.*|HUB_CERT_DIR=$R/disk/certs|" "$etc/agent.env"; BEFORE="$(tree)"; move; refused "certificate on a missing disk" "isn't there"
    mkdir -p "$R/disk"; mv "$lib/certs" "$R/disk/certs"; move
    [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_new" ] && [ "$(cat "$R/disk/certs/agent.crt")" = crt ] && pass "certificate elsewhere: moved, not enrolled again" || fail "certificate elsewhere: moved, not enrolled again" "$M_STATUS $(state) $M_OUT"

    # The new service doesn't come up: the old one is back.
    for how in fail exit loop ui; do
        seed; BEFORE="$(tree)"; if [ "$how" = ui ]; then : > "$mv_tmp/ui-dead"; else echo "$how" > "$mv_tmp/fail/winterflow"; fi
        move; back "new service $how: the old one is back"
        assert_contains "new service $how: says so" "$M_OUT" "winterflow-agent is enabled and running again"
    done
    seed; BEFORE="$(tree)"; : > "$mv_tmp/enable-fails"; move; back "new service can't be enabled: the old one is back"
    seed; BEFORE="$(tree)"; : > "$mv_tmp/disk-full"; move; back "disk full: the old one never stopped"
    assert_not_contains "disk full: nothing stopped" "$M_CALLS" "systemctl stop"
    seed; BEFORE="$(tree)"; : > "$mv_tmp/stop-fails"; move; back "the old service can't be stopped: it goes on"
    seed; zap sd/active/winterflow-agent; : > "$sd/failed/winterflow-agent"; BEFORE="$(tree)"; echo fail > "$mv_tmp/fail/winterflow"; move; back "the old one had failed: it is started again"
    seed; zap sd/active/winterflow-agent sd/enabled/winterflow-agent; BEFORE="$(tree)"; echo fail > "$mv_tmp/fail/winterflow"; move
    [ "$M_STATUS" = 1 ] && [ "$(state)" = "enabled: active: " ] && [ "$(tree)" = "$BEFORE" ] && pass "the old one was switched off: it stays so when the move fails" || fail "the old one was switched off: it stays so when the move fails" "$M_STATUS $(state)"
    seed; zap sd/active/winterflow-agent sd/enabled/winterflow-agent; DATA="$(data_sum)"; move; moved "the old one was switched off: the move switches the new one on, as a rerun always did"
    seed; BEFORE="$(tree)"; echo fail > "$mv_tmp/fail/winterflow"; echo fail > "$mv_tmp/fail/winterflow-agent"; move
    assert_contains "neither comes up: says how to start the old one" "$M_OUT" "sudo systemctl start winterflow-agent"
    check "neither comes up: the old files are in place" "$(tree)" "$BEFORE"

    # Cut short at every step, by a signal and by a power cut; then run again.
    for sig in TERM KILL; do
        bad=""; n=0; at=1; seen=" "
        while :; do
            seed; DATA="$(data_sum)"; BEFORE="$(tree)"
            KILL_AT=$at KILL_SIG=$sig move
            [ -f "$mv_tmp/killed-at" ] || break
            n=$((n + 1)); where="step $at ($(cat "$mv_tmp/killed-at"))"
            [ "$(data_sum)" = "$DATA" ] || bad="$bad; $where: data changed"
            if [ "$sig" = KILL ]; then
                # The machine starts again: systemd starts what is enabled, and
                # of two that conflict one.
                [ -n "$(ls "$sd/enabled")" ] || bad="$bad; $where: nothing enabled"
                zap sd/active; mkdir "$sd/active"
                s="$(ls "$sd/enabled" | head -n 1)"
                [ -f "$units/$s.service" ] && [ -x "$prog/$s" ] || bad="$bad; $where: $s can't start"
                echo 7 > "$sd/active/$s"
            else
                case "$(state)" in "$on_new"|"$on_old") ;; *) bad="$bad; $where: $(state)" ;; esac
                # Exit 0 only when the signal came after everything was done.
                if [ "$M_STATUS" = 0 ]; then left="$(moved x)"; [ "${left%% *}" = ok ] || bad="$bad; $where, exit 0: $left"; fi
                [ "$(state)" != "$on_old" ] || [ "$(tree)" = "$BEFORE" ] || bad="$bad; $where: leftovers $(diff <(echo "$BEFORE") <(tree) | head -3)"
            fi
            grep -q 'TWO SERVICES' "$mv_tmp/calls" && bad="$bad; $where: two services ran"
            # The rerun is the same for every cut that leaves the same files.
            sum="$({ state; tree | sed 's/\.\(winterflow\|winterflow-settings\)\.[0-9]*\.[A-Za-z0-9]\{6\}$/.tmp/; s/\.winterflow-agent\.[0-9]*$/.link/'; } | cksum | tr ' ' -)"
            at=$((at + 1))
            case "$seen" in *" $sum "*) continue ;; esac
            seen="$seen$sum "
            move
            left="$(moved x)"; [ "${left%% *}" = ok ] || bad="$bad; $where, rerun: $left"
            grep -q 'TWO SERVICES' "$mv_tmp/calls" && bad="$bad; $where, rerun: two services ran"
        done
        [ "$n" -gt 15 ] || bad="$bad; only $n steps"
        [ -z "$bad" ] && pass "cut short by $sig at each of $n steps: one service runs, and a rerun finishes" || fail "cut short by $sig at each of $n steps: one service runs, and a rerun finishes" "$bad"
    done

    # The old agent was never connected: no service to keep, no code, no change.
    seed; zap "$rl/certs/agent.crt" sd/active/winterflow-agent sd/enabled/winterflow-agent; sed -i '/^HUB_\(HOST\|PORT\)/d; /^AGENT_ID/d' "$etc/agent.env"; BEFORE="$(tree)"
    echo 2 > "$mv_tmp/enroll"; move
    [ "$M_STATUS" = 1 ] && [ "$(tree)" = "$BEFORE" ] && pass "not connected, no code: as before" || fail "not connected, no code: as before" "$(diff <(echo "$BEFORE") <(tree)) $M_OUT"
    zap enroll; move; DATA="$(data_sum)"; moved "not connected: moved and connected"
    check "not connected: the key stays" "$(cat "$lib/certs/agent.key")" key

    # Uninstalled before, its settings kept.
    seed; zap "$ru/winterflow-agent.service" "$rp/winterflow-agent" sd/enabled/winterflow-agent sd/active/winterflow-agent; DATA="$(data_sum)"; move; moved "only agent.env left: taken over"
    assert_contains "only agent.env left: its id" "$(cat "$etc/winterflow.env")" "AGENT_ID=srv-1"

    # Two servers, or another installer's.
    seed; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n' "$lib" > "$etc/winterflow.env"; new_unit; BEFORE="$(tree)"; move
    refused "a standalone beside the agent" "Both winterflow"; assert_contains "a standalone beside the agent: names the other" "$M_OUT" "winterflow-agent"
    seed; printf 'CLOUD_CONNECTED=true\nAGENT_DATA_DIR=%s/data\n' "$lib" > "$etc/winterflow.env"; new_unit; BEFORE="$(tree)"; move
    refused "two connected servers" "Both winterflow"
    clear_root; printf 'ENCRYPTION_KEY=x\n' > "$etc/winterflow.env"; new_unit; BEFORE="$(tree)"; move
    refused "over a standalone" "standalone"; assert_contains "over a standalone: names install.sh" "$M_OUT" "install.sh"; assert_contains "over a standalone: names winterflow-agent" "$M_OUT" "winterflow-agent"
    for n in winterflow winterflow-agent; do
        clear_root; printf '[Service]\nExecStart=/opt/%s/%s\n' "$n" "$n" > "$units/$n.service"; BEFORE="$(tree)"; move; refused "$n of another installer" "/opt/$n/$n"
        wf --uninstall; refused "$n of another installer, --uninstall" "not written by this installer"
    done

    # Releases: the program decides the names.
    release() {
        zap release; mkdir "$mv_tmp/release"
        cp "$mv_tmp/$1" "$mv_tmp/release/winterflow-linux-amd64"; cp "$mv_tmp/$2" "$mv_tmp/release/agent-linux-amd64"
        (cd "$mv_tmp/release" && sha256sum -- *-amd64 > checksums.txt)
    }
    # The checkout's own bin/ would be taken first, so the script is piped.
    piped() {
        M_STATUS=0; : > "$mv_tmp/calls"
        M_OUT="$(T="$mv_tmp" SYSTEMD_DIR="$units" PATH="$bin:$PATH" WF_INSTALL_ROOT="$R" DOCKER_DAEMON_JSON="$mv_tmp/daemon.json" TMPDIR="$mv_tmp/tmp" bash -s -- "$@" < "$SCRIPT" 2>&1)" || M_STATUS=$?
        M_CALLS="$(cat "$mv_tmp/calls")"
    }
    release new new-agent; clear_root; piped --user "$me"; DATA="$(data_sum)"; moved "this release: installed as winterflow"
    assert_not_contains "this release: one program downloaded" "$M_CALLS" "agent-linux-amd64"
    release old-standalone old; clear_root; piped --user "$me" --version v0.1.0
    [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_old" ] && [ -f "$etc/agent.env" ] && [ ! -e "$etc/winterflow.env" ] && cmp -s "$mv_tmp/old" "$prog/winterflow-agent" && pass "earlier release: installed as winterflow-agent" || fail "earlier release: installed as winterflow-agent" "$M_STATUS $(state): $M_OUT"
    assert_contains "earlier release: the one asked for" "$M_CALLS" "download/v0.1.0/agent-linux-amd64"
    check "earlier release: agent.env is 0600" "$(stat -c %a "$etc/agent.env")" 600
    piped --user "$me" --version v0.1.0 --port 9000
    [ "$M_STATUS" = 1 ] && pass "earlier release: no --port" || fail "earlier release: no --port" "$M_OUT"
    seed; piped; check "earlier release over an agent: stays winterflow-agent" "$(state)" "$on_old"
    clear_root; wf --user "$me" --binary "$mv_tmp/new-agent"
    [ ! -e "$etc/winterflow.env" ] && pass "this release's winterflow-agent, by --binary: keeps its name" || fail "this release's winterflow-agent, by --binary: keeps its name" "$M_OUT"

    # Back to an earlier release after the move.
    seed; DATA="$(data_sum)"; move; release old-standalone old; piped --version v0.1.0
    [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_old" ] && [ ! -e "$prog/winterflow" ] && [ ! -L "$prog/winterflow-agent" ] && [ ! -e "$etc/winterflow.env" ] && [ "$(data_sum)" = "$DATA" ] && grep -qx AGENT_ID=srv-1 "$etc/agent.env" \
        && pass "downgrade after a move: winterflow-agent again" || fail "downgrade after a move: winterflow-agent again" "$M_STATUS $(state) $M_OUT"
    move; moved "and back to this release"
    d2="$units/winterflow.service.d"; mkdir -p "$d2"
    for l in "ExecStart=$prog/winterflow serve" "ExecStartPre=-$prog/winterflow" "EnvironmentFile=-/etc/winterflow/winterflow.env"; do
        printf '[Service]\n%s\n' "$l" > "$d2/x.conf"; BEFORE="$(tree)"; piped --version v0.1.0; refused "downgrade, drop-in with ${l%%=*}" "$d2/x.conf"
    done
    printf '[Service]\nUser=%s\nReadWritePaths=/srv/winterflow\n' "$me" > "$d2/x.conf"; piped --version v0.1.0
    check "downgrade, drop-in that names none of them: goes along" "$M_STATUS $(state)$(ls "$units/winterflow-agent.service.d")" "0 ${on_old}x.conf"
    move; rm "$units/winterflow.service.d/x.conf"; rmdir "$units/winterflow.service.d"
    BEFORE="$(tree)"; echo fail > "$mv_tmp/fail/winterflow-agent"; piped --version v0.1.0
    [ "$M_STATUS" = 1 ] && [ "$(state)" = "$on_new" ] && [ "$(tree)" = "$BEFORE" ] && pass "downgrade fails: winterflow is back" || fail "downgrade fails: winterflow is back" "$M_STATUS $(state) $(diff <(echo "$BEFORE") <(tree))"
    clear_root; wf --binary "$mv_tmp/new" --user "$me"; BEFORE="$(tree)"; piped --version v0.1.0; refused "downgrade of a server an earlier release can't run" "older than the one installed"

    # --reenroll finds either name. The earlier connection stays until the new
    # one is there; the recovery keys go first, and the history stays.
    for from in new old; do
        seed; [ "$from" = old ] || move
        for f in recovery-keys.json console.sqlite console.sqlite-wal winterflow.sqlite; do echo x > "$lib/$f"; done
        mkdir "$lib/tunnel"; echo secret > "$lib/tunnel/token"; echo '{}' > "$lib/tunnel/tunnel.json"
        echo 'abc123 {"dev.winterflow.tunnel":"t"}' > "$mv_tmp/connector"
        move --reenroll --url https://api.example.com; DATA="$(data_sum)"; moved "reenroll from the $from name"
        assert_contains "reenroll from the $from name: asked again, with the same key" "$M_CALLS" "--url https://api.example.com --reenroll"
        check "reenroll from the $from name: new certificate, same key" "$(cat "$lib/certs/agent.crt" "$lib/certs/agent.key" | tr '\n' ' ')" "new-crt key "
        check "reenroll from the $from name: keys gone, history there" "$(cd "$lib" && ls -d recovery-keys.json console.sqlite* winterflow.sqlite tunnel/* 2>/dev/null | tr '\n' ' ')" "console.sqlite console.sqlite-wal tunnel/tunnel.json winterflow.sqlite "
        assert_contains "reenroll from the $from name: says the keys go" "$M_OUT" "recovery keys"
        assert_contains "reenroll from the $from name: connector removed" "$M_CALLS" "docker rm -f abc123"
        assert_not_contains "reenroll from the $from name: the old id is gone" "$(cat "$etc/winterflow.env")" "AGENT_ID"
        check "reenroll from the $from name: old settings beside it" "$(cat "$etc/winterflow.env".old-* | grep -c AGENT_ID=srv-1)" 1
    done
    seed; move; echo x > "$lib/recovery-keys.json"; was="$(cat "$etc/winterflow.env")"; echo 'abc123 {"dev.winterflow.tunnel":"t"}' > "$mv_tmp/connector"; echo 2 > "$mv_tmp/enroll"; wf --binary "$mv_tmp/new" --reenroll
    [ "$M_STATUS" = 1 ] && [ "$(state)" = "$on_new" ] && [ "$(cat "$lib/certs/agent.crt")" = crt ] && [ "$(sort "$etc/winterflow.env")" = "$(sort <<<"$was")" ] && [ ! -e "$lib/recovery-keys.json" ] \
        && pass "reenroll, no code: runs on with its earlier connection" || fail "reenroll, no code: runs on with its earlier connection" "$M_STATUS $(state) $M_OUT"
    assert_not_contains "reenroll, no code: the connector stays" "$M_CALLS" "docker rm"
    first="$(grep -m1 -nE 'disable --now winterflow' <<<"$M_CALLS" | cut -d: -f1)"; conn="$(grep -n '^new connect' <<<"$M_CALLS" | cut -d: -f1)"
    [ "${first:-99}" -lt "${conn:-0}" ] && pass "reenroll: stopped first" || fail "reenroll: stopped first" "$M_CALLS"
    seed; move; rm "$lib/certs/agent.crt"; echo x > "$lib/winterflow.sqlite"; move --url https://api.example.com
    [ "$M_STATUS" = 0 ] && [ -f "$lib/winterflow.sqlite" ] && ! grep -q -- "--new-owner" <<<"$M_CALLS" && pass "a missing certificate keeps the database" || fail "a missing certificate keeps the database" "$M_STATUS $M_OUT"
    for crt in there missing "there, under the old name"; do
        seed; case "$crt" in *old*) ;; *) move ;; esac
        [ "$crt" != missing ] || rm "$lib/certs/agent.crt"
        move --reenroll --new-owner --new-key; assert_contains "reenroll --new-owner, certificate ${crt}: passed on" "$M_CALLS" "--reenroll --new-owner --new-key --yes"
        first="$(grep -m1 -E 'disable --now winterflow$|^new connect --env-file' <<<"$M_CALLS")"
        assert_contains "reenroll --new-owner, certificate ${crt}: stopped first" "$first" "disable --now winterflow"
    done
    seed; move --reenroll --new-key; assert_contains "reenroll --new-key: passed on" "$M_CALLS" "--reenroll --new-key --yes"

    # Cut short while it connects again: the earlier connection goes on, or the
    # new one if its certificate is there. HUB_HOST is all that says where the
    # hub is for a server from an earlier release, so it has to come back.
    for sig in INT TERM HUP; do
        seed; move; BEFORE="$(tree)"; was="$(sort "$etc/winterflow.env")"; echo x > "$lib/recovery-keys.json"; echo 'abc123 {"dev.winterflow.tunnel":"t"}' > "$mv_tmp/connector"
        echo "$sig before" > "$mv_tmp/hang"; wf --binary "$mv_tmp/new" --reenroll
        [ "$M_STATUS" -gt 128 ] && [ "$(state)" = "$on_new" ] && [ "$(tree | grep -v winterflow.env)" = "$(grep -v winterflow.env <<<"$BEFORE")" ] && [ "$(sort "$etc/winterflow.env")" = "$was" ] && pass "reenroll, $sig before the code: runs on as it was" || fail "reenroll, $sig before the code: runs on as it was" "$M_STATUS $(state) $(diff <(echo "$BEFORE") <(tree)) $(tail -n 4 <<<"$M_OUT")"
        assert_contains "reenroll, $sig before the code: says so" "$M_OUT" "runs again with its earlier connection"
        assert_contains "reenroll, $sig before the code: a recovery key has to be made" "$M_OUT" "without recovery keys; make one with: sudo $prog/winterflow recovery-key"
        assert_not_contains "reenroll, $sig before the code: connect is ended too" "$M_CALLS" "left waiting"
        assert_not_contains "reenroll, $sig before the code: the connector stays" "$M_CALLS" "docker rm"
        DATA="$(data_sum)"; wf --binary "$mv_tmp/new"; moved "reenroll, $sig before the code: a plain rerun works"

        seed; move; echo 'abc123 {"dev.winterflow.tunnel":"t"}' > "$mv_tmp/connector"
        echo "$sig after" > "$mv_tmp/hang"; wf --binary "$mv_tmp/new" --reenroll --url https://api.example.com
        [ "$M_STATUS" -gt 128 ] && [ "$(state)" = "$on_new" ] && [ "$(cat "$lib/certs/agent.crt")" = new-crt ] && ! grep -qE '^(HUB_HOST|AGENT_ID)' "$etc/winterflow.env" && pass "reenroll, $sig after the code: goes on with the new connection" || fail "reenroll, $sig after the code: goes on with the new connection" "$M_STATUS $(state) $(cat "$lib/certs/agent.crt") $(tail -n 4 <<<"$M_OUT")"
        check "reenroll, $sig after the code: knows its API" "$(grep -c '^WINTERFLOW_API_URL=https://api.example.com$' "$etc/winterflow.env")" 1
        assert_contains "reenroll, $sig after the code: says so" "$M_OUT" "got its new certificate"
        assert_contains "reenroll, $sig after the code: the old connector goes" "$M_CALLS" "docker rm -f abc123"
        DATA="$(data_sum)"; wf --binary "$mv_tmp/new"; moved "reenroll, $sig after the code: a plain rerun works"

        clear_root; echo "$sig before" > "$mv_tmp/hang"; wf --binary "$mv_tmp/new" --user "$me"
        [ "$M_STATUS" -gt 128 ] && [ "$(state)" = "enabled: active: " ] && pass "new machine, $sig before the code: nothing enabled" || fail "new machine, $sig before the code: nothing enabled" "$M_STATUS $(state)"
        assert_contains "new machine, $sig before the code: says to rerun" "$M_OUT" "rerun this installer"
        wf --binary "$mv_tmp/new"; DATA="$(data_sum)"; moved "new machine, $sig before the code: a rerun connects it"
        clear_root; echo "$sig after" > "$mv_tmp/hang"; wf --binary "$mv_tmp/new" --user "$me"
        [ "$M_STATUS" -gt 128 ] && [ "$(state)" = "$on_new" ] && pass "new machine, $sig after the code: it runs" || fail "new machine, $sig after the code: it runs" "$M_STATUS $(state) $M_OUT"
    done
    # The history, with its copies and marks, through the same: what was not
    # connected again has all of it, and its settings still name it. With
    # --new-owner it is gone exactly when the new certificate is there.
    for owner in "" --new-owner; do for how in "no code" "TERM before" "TERM after"; do
        seed; move; own_database "$lib"; echo '{"server_id":"srv-1","state":"claiming"}' > "$lib/certs/database.mark"; was="$(history_sum)"
        if [ "$how" = "no code" ]; then echo 2 > "$mv_tmp/enroll"; else echo "$how" > "$mv_tmp/hang"; fi
        wf --binary "$mv_tmp/new" --reenroll $owner; want="$was"
        [ "$how,$owner" != "TERM after,--new-owner" ] || want="$(grep -v 'winterflow\.sqlite' <<<"$was")"
        what="reenroll $owner, $how"
        [ "$M_STATUS" != 0 ] && grep -q 'new connect .*--reenroll' <<<"$M_CALLS" && [ "$(state)" = "$on_new" ] && [ "$(history_sum)" = "$want" ] && [ "$(grep '^DATABASE_URL=' "$etc/winterflow.env")" = "DATABASE_URL=sqlite://$lib/winterflow.sqlite" ] \
            && pass "$what: the history is as it should be" || fail "$what: the history is as it should be" "$M_STATUS $(state) $(diff <(echo "$want") <(history_sum)) $(tail -n 4 <<<"$M_OUT")"
    done; done
    # The history is gone and the certificate not there: that is said.
    for first in reenroll move; do for had in 1 0; do
        seed; if [ "$first" = move ]; then sed -i '/^HUB_HOST/d' "$etc/agent.env"; else move; fi # no hub known: connected before the old service goes
        [ "$had" = 0 ] || echo db > "$lib/winterflow.sqlite"
        echo x > "$mv_tmp/no-cert"; move --reenroll --new-owner
        on="$on_new"; [ "$first" = reenroll ] || on="$on_old"
        [ "$M_STATUS" = 1 ] && [ "$(state)" = "$on" ] && [ "$(grep -c "has deleted this server's history already ($lib/winterflow.sqlite" <<<"$M_OUT")" = "$had" ] \
            && pass "$first --new-owner, no certificate, history $had: says what is gone" || fail "$first --new-owner, no certificate, history $had: says what is gone" "$M_STATUS $(state) $M_OUT"
    done; done
    assert_not_contains "reenroll --new-owner, no code: the history is not said to be gone" "$(seed; move; echo db > "$lib/winterflow.sqlite"; echo 2 > "$mv_tmp/enroll"; move --reenroll --new-owner; echo "$M_OUT")" "deleted this server's history already"
    # Between the start of connect and the note of its process id.
    seed; move; sed 's#^    CONNECT_PID=\$!$#    while [ -e "$T/hang" ]; do :; done; kill -TERM $$\n&#' "$SCRIPT" > "$mv_tmp/window.sh"; echo "0 before" > "$mv_tmp/hang"
    was="$SCRIPT"; SCRIPT="$mv_tmp/window.sh"; wf --binary "$mv_tmp/new" --reenroll; SCRIPT="$was"
    check "reenroll, TERM right after connect started: runs on as it was" "$M_STATUS $(state)$(cat "$lib/certs/agent.crt")" "143 ${on_new}crt"
    assert_not_contains "reenroll, TERM right after connect started: connect is ended" "$M_CALLS" "left waiting"
    # A server that lost its certificate: what its settings say about the
    # earlier connection stays until there is a new one.
    for how in no-code TERM; do
        seed; move; printf 'HUB_PORT=50051\nAGENT_ID=srv-1\n' >> "$etc/winterflow.env"; rm "$lib/certs/agent.crt"; was="$(sort "$etc/winterflow.env")"
        if [ "$how" = TERM ]; then echo "TERM before" > "$mv_tmp/hang"; else echo 2 > "$mv_tmp/enroll"; fi
        wf --binary "$mv_tmp/new"
        [ "$M_STATUS" != 0 ] && [ "$(sort "$etc/winterflow.env")" = "$was" ] && [ -z "$(ls "$etc" | grep old-)" ] && pass "certificate lost, $how: the settings are as before" || fail "certificate lost, $how: the settings are as before" "$M_STATUS $(ls "$etc") $(cat "$etc/winterflow.env")"
    done
    # The same while a server with no known hub is moved.
    for when in before after; do
        seed; sed -i '/^HUB_HOST/d' "$etc/agent.env"; BEFORE="$(tree)"; echo "TERM $when" > "$mv_tmp/hang"; move --reenroll
        if [ "$when" = before ]; then M_STATUS=$((M_STATUS - 142)); back "move and reenroll, TERM before the code: the old one is back"; move --reenroll
        else check "move and reenroll, TERM after the code: the new one runs" "$M_STATUS $(state)" "143 $on_new"; move; fi
        DATA="$(data_sum)"; moved "move and reenroll, TERM $when the code: a rerun finishes"
    done
    # And at every step of it, which has those between the stop and connect.
    # One signal: the traps are the same for all of them.
    for sig in TERM; do
        bad=""; n=0; at=1
        while :; do
            seed; move; was="$(sort "$etc/winterflow.env")"
            KILL_AT=$at KILL_SIG=$sig wf --binary "$mv_tmp/new" --reenroll
            [ -f "$mv_tmp/killed-at" ] || break
            n=$((n + 1)); where="step $at ($(cat "$mv_tmp/killed-at"))"; at=$((at + 1))
            [ "$(state)" = "$on_new" ] || bad="$bad; $where: $(state)"
            case "$(cat "$lib/certs/agent.crt")" in
                crt) [ "$(sort "$etc/winterflow.env")" = "$was" ] || bad="$bad; $where: settings $(diff <(echo "$was") <(sort "$etc/winterflow.env"))" ;;
                new-crt) ;;
                *) bad="$bad; $where: no certificate" ;;
            esac
            DATA="$(data_sum)"; wf --binary "$mv_tmp/new"; left="$(moved x)"; [ "${left%% *}" = ok ] || bad="$bad; $where, rerun: $left"
        done
        [ "$n" -gt 8 ] || bad="$bad; only $n steps"
        [ -z "$bad" ] && pass "reenroll cut short by $sig at each step: the server runs, and a plain rerun works" || fail "reenroll cut short by $sig at each of $n steps: the server runs, and a plain rerun works" "$bad"
    done

    # A standalone from before this work starts nothing on a connected server.
    for how in seed clear_root; do
        $how; BEFORE="$(tree)"; wf --binary "$mv_tmp/old-standalone"; refused "--binary with an old standalone ($how)" "can't run a connected server"
        assert_contains "--binary with an old standalone ($how): what to do" "$M_OUT" "Build it again"
        assert_not_contains "--binary with an old standalone ($how): not run" "$M_CALLS" "old-standalone"
    done
    seed; wf --binary "$mv_tmp/old-standalone" --dry-run; check "--binary with an old standalone: the dry run refuses it too" "$M_STATUS" 1

    # The wait for the service has a limit in time, however slow its web UI is.
    limit="$(bash -c '
        eval "$(sed -n "/^came_up() {/,/^}/p" "$1")"
        systemctl() { [ "$1" != show ] || echo 7; }; sleep() { SECONDS=$((SECONDS + 1)); }; ui_answers() { SECONDS=$((SECONDS + 5)); return 1; }
        SECONDS=0; came_up x env && echo up; echo "$SECONDS"' - "$SCRIPT")"
    [ "$limit" -ge 85 ] 2>/dev/null && [ "$limit" -le 96 ] && pass "a slow web UI: given up after about 90 s" || fail "a slow web UI: given up after about 90 s" "$limit"

    # A certificate and no word of a hub.
    seed; sed -i '/^HUB_HOST/d' "$etc/agent.env"; BEFORE="$(tree)"; move; refused "no hub known" "rerun this installer with --reenroll"
    move --reenroll; DATA="$(data_sum)"; moved "no hub known: --reenroll moves and connects it"

    # A disconnected server whose data disk isn't mounted reads as a connected
    # one. Only the mark of its database, beside the certificate, is there.
    for n in winterflow winterflow-agent; do
        for o in "" --reenroll --dry-run; do
            left_server "$n" CLOUD_CONNECTED=true; zap "$rl/disconnected.json"; echo '{"server_id":"srv-1","state":"owned"}' > "$lib/certs/database.mark"; BEFORE="$(tree)"
            # shellcheck disable=SC2086
            wf --binary "$mv_tmp/left-" $o
            refused "disconnected $n without its data ${o:-}" "Check that the disk with"
            assert_contains "disconnected $n without its data ${o:-}: the way out" "$M_OUT" "remove $lib/certs/database.mark and rerun with --reenroll"
        done
    done
    left_server winterflow CLOUD_CONNECTED=true; echo '{"server_id":"srv-1","state":"owned"}' > "$lib/certs/database.mark"; BEFORE="$(tree)"; wf --binary "$mv_tmp/left-"
    updated "disconnected server with its data and the mark" winterflow "$mv_tmp/left-"
    # An enrolled server has none, or one of a registration that never ended.
    seed; echo '{"server_id":"srv-1","state":"claiming"}' > "$lib/certs/database.mark"; DATA="$(data_sum)"; move; moved "connected server, a mark without an owner"

    # --uninstall and --purge, from either name.
    for from in old new; do
        seed; [ "$from" = old ] || move
        DATA="$(data_sum)"; wf --uninstall
        [ "$M_STATUS" = 0 ] && [ "$(state)" = "enabled: active: " ] && [ -z "$(ls -A "$prog")" ] && [ -z "$(ls "$units"/*.service 2>/dev/null)" ] && [ "$(data_sum)" = "$DATA" ] && [ -n "$(ls "$etc")" ] \
            && pass "--uninstall of the $from name: config and data stay" || fail "--uninstall of the $from name: config and data stay" "$M_STATUS $(state) $(tree)"
        move; moved "installed again after --uninstall of the $from name"
        seed; [ "$from" = old ] || move --reenroll
        wf --purge
        [ "$M_STATUS" = 0 ] && [ "$(state)" = "enabled: active: " ] && [ -z "$(tree)" ] && [ ! -d "$lib" ] && pass "--purge of the $from name: nothing left" || fail "--purge of the $from name: nothing left" "$M_STATUS $(state) $(tree)"
    done
    # Beside a standalone that has its own data folder and database, nothing of a
    # server that was disconnected stays.
    for db in sqlite:///var/lib/other/w.sqlite sqlite://data/winterflow.sqlite postgres://u@h/d; do
        left_server winterflow-agent DATABASE_URL=sqlite://agent.sqlite
        printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\nHUB_CERT_DIR=%s/data/hub-certs\nDATABASE_URL=%s\n' "$lib" "$lib" "$db" > "$etc/winterflow.env"
        mkdir -p "$lib/data"
        for f in disconnected.failed .disconnected-12.tmp encryption.key agent.sqlite agent.sqlite-wal agent.sqlite.copy-1 agent.sqlite.copied winterflow.sqlite winterflow.env.mine database-copy.request data/encryption.key data/winterflow.sqlite; do echo x > "$lib/$f"; done
        wf --purge
        check "--purge of a disconnected server beside a standalone ($db)" "$M_STATUS $(cd "$lib" && ls -dA ./* .[!.]* data/* 2>/dev/null | LC_ALL=C sort | tr '\n' ' ')" \
            "0 ./apps-data ./data ./winterflow.env.mine ./winterflow.sqlite data/encryption.key data/winterflow.sqlite "
        assert_contains "--purge of a disconnected server ($db): the account goes" "$M_OUT" "The owner's account"
    done
    # A database on another disk is named, and stays.
    left_server winterflow-agent "DATABASE_URL=sqlite://$R/mnt/w.sqlite"; mkdir -p "$R/mnt"; echo x > "$R/mnt/w.sqlite"; wf --purge
    [ "$M_STATUS" = 0 ] && [ -f "$R/mnt/w.sqlite" ] && pass "--purge of a disconnected server, database elsewhere: kept" || fail "--purge of a disconnected server, database elsewhere: kept" "$M_STATUS $M_OUT"
    assert_contains "--purge of a disconnected server, database elsewhere: says so" "$M_OUT" "$R/mnt/w.sqlite is outside"

    # Alone it goes with everything, when nothing there may be a standalone's:
    # its own certificate is self-made, and an early standalone's key may still
    # be in the settings.
    for from in winterflow "winterflow ENCRYPTION_KEY=x" winterflow-agent; do
        # shellcheck disable=SC2086
        left_server $from CLOUD_CONNECTED=true 'DATABASE_URL="sqlite://winterflow.sqlite"'; own_database "$lib"; echo '{"state":"owned"}' > "$lib/certs/database.mark"
        wf --purge
        [ "$M_STATUS" = 0 ] && [ -z "$(tree)" ] && [ ! -d "$lib" ] && pass "--purge of a disconnected server ($from): nothing left" || fail "--purge of a disconnected server ($from): nothing left" "$M_STATUS $(tree) $M_OUT"
        # shellcheck disable=SC2086
        left_server $from CLOUD_CONNECTED=true; put_certs self "$lib/data/hub-certs"; BEFORE="$(tree)"; wf --purge
        refused "--purge of a disconnected server ($from), a standalone's certificate elsewhere" "$lib/data/hub-certs/agent.crt is a standalone's"
    done
    # What goes beside a standalone is deleted through no link.
    left_server winterflow-agent "AGENT_DATA_DIR=$lib/agent"; zap "$rl/disconnected.json"
    mkdir -p "$R/mnt"; echo '{"finished":true}' > "$R/mnt/disconnected.json"; echo k > "$R/mnt/encryption.key"; ln -s "$R/mnt" "$lib/agent"
    sed -i '1d' "$etc/agent.env"; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n' "$lib" > "$etc/winterflow.env"; wf --purge
    [ "$M_STATUS" = 0 ] && [ -f "$R/mnt/encryption.key" ] && [ -f "$R/mnt/disconnected.json" ] && pass "--purge of a disconnected server, its folder is a link: nothing behind it goes" || fail "--purge of a disconnected server, its folder is a link: nothing behind it goes" "$M_STATUS $M_OUT"
    assert_contains "--purge of a disconnected server, its folder is a link: says so" "$M_OUT" "encryption key and locks in $lib/agent"
    # A settings file that was emptied doesn't hide that it was disconnected.
    for from in winterflow winterflow-agent; do
        left_server "$from" CLOUD_CONNECTED=true; : > "$etc/$([ "$from" = winterflow ] && echo winterflow || echo agent).env"; BEFORE="$(tree)"
        for o in "" --reenroll; do
            # shellcheck disable=SC2086
            wf --binary "$mv_tmp/new" $o; refused "disconnected $from, emptied settings $o" "Put that file back"
        done
    done

    # A connected server has a database, which goes with it when its settings name it.
    for from in old new; do
        seed; [ "$from" = old ] || move
        own_database "$lib"; echo '{}' > "$lib/certs/database.mark"; echo '{}' > "$lib/hub.json"
        if [ "$from" = old ]; then
            BEFORE="$(tree)"; wf --purge; refused "--purge, a database the settings don't name" "DATABASE_URL"
            printf '\nDATABASE_URL="sqlite://winterflow.sqlite"\n' >> "$etc/agent.env"
        fi
        cp "$etc"/*.env "$mv_tmp/"; echo theirs > "$lib/certs/winterflow.sqlite.copy-1"; BEFORE="$(tree)"; wf --purge; refused "--purge of the $from name, copies of another database" "$lib/certs/winterflow.sqlite.copy-1"
        rm "$lib/certs/winterflow.sqlite.copy-1"; mkdir -p "$lib/data/hub-certs"; echo '{}' > "$lib/data/hub-certs/database.mark"; BEFORE="$(tree)"; wf --purge; refused "--purge of the $from name, a standalone's mark" "$lib/data/hub-certs/database.mark"
        rm -r "$lib/data"; wf --purge
        [ "$M_STATUS" = 0 ] && [ -z "$(tree)" ] && [ ! -d "$lib" ] && pass "--purge of the $from name with its database: nothing left" || fail "--purge of the $from name with its database: nothing left" "$M_STATUS $(tree) $M_OUT"
    done
    seed; move; sed -i "s#^DATABASE_URL=.*#DATABASE_URL=sqlite://$R/srv/wf.db#" "$etc/winterflow.env"; mkdir "$R/srv"; echo db > "$R/srv/wf.db"; wf --purge
    [ "$M_STATUS" = 0 ] && [ -f "$R/srv/wf.db" ] && pass "--purge, a database elsewhere: kept" || fail "--purge, a database elsewhere: kept" "$M_STATUS $M_OUT"
    assert_contains "--purge, a database elsewhere: says so" "$M_OUT" "$R/srv/wf.db is outside"
    # A standalone beside it keeps its own.
    seed; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\nHUB_CERT_DIR=%s/data/hub-certs\n' "$lib" "$lib" > "$etc/winterflow.env"; new_unit; echo standalone > "$prog/winterflow"; : > "$sd/enabled/winterflow"
    mkdir -p "$lib/data"; for f in recovery-keys.json recovery-keys.lock console.sqlite console.sqlite-shm hub.json winterflow.sqlite data/mine; do echo x > "$lib/$f"; done
    wf --purge
    check "--purge beside a standalone: its files stay" "$(cd "$lib" && ls -d ./* data/* | LC_ALL=C sort | tr '\n' ' ')" "./apps-data ./data ./winterflow.sqlite data/mine "
    [ "$M_STATUS" = 0 ] && [ -f "$etc/winterflow.env" ] && [ ! -e "$etc/agent.env" ] && [ -f "$units/winterflow.service" ] && [ "$(cat "$prog/winterflow")" = standalone ] && [ "$(state)" = "enabled: winterflow active: " ] && pass "--purge beside a standalone: only the agent goes" || fail "--purge beside a standalone: only the agent goes" "$M_STATUS $(state) $(tree)"
    BEFORE="$(tree)"; wf --purge; refused "--purge with only a standalone" "install.sh --uninstall"
    # Nor do its database, copies, locks and mark make it a connected one; an
    # earlier release's console.sqlite does.
    clear_root; zap "$rl/certs"; new_unit; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\nHUB_CERT_DIR=%s/data/hub-certs\n' "$lib" "$lib" > "$etc/winterflow.env"
    put_certs self "$lib/data/hub-certs"; own_database "$lib"; own_database "$lib/data"; echo '{}' > "$lib/data/hub-certs/database.mark"
    for a in --uninstall --purge; do BEFORE="$(tree)"; wf $a; refused "$a of a standalone with its database and marks" "only a standalone winterflow is installed here"; done
    echo x > "$lib/data/console.sqlite.adopted"; BEFORE="$(tree)"; wf --purge; refused "--purge of a standalone with a console.sqlite" "console.sqlite.adopted"
    # What an agent's settings name beside a standalone: a cut name, a copy of
    # the standalone's and a link to it are not the agent's to delete.
    for own in winterflow.sqlite agent.sqlite winterflow winterflow.sqlite.copy-1 link agent; do
        seed; printf '\nDATABASE_URL=sqlite://%s\n' "$lib/$own" >> "$etc/agent.env"; printf 'ENCRYPTION_KEY=x\nDATABASE_URL=sqlite://%s/winterflow.sqlite\nAGENT_DATA_DIR=%s/data\n' "$lib" "$lib" > "$etc/winterflow.env"; new_unit
        own_database "$lib"; echo db > "$lib/.winterflow.sqlite-1.tmp"; for f in "" -wal .copy-1 .copy-2-journal .conf .sqlite.copy-of-mine; do echo db > "$lib/agent.sqlite$f"; done; echo db > "$lib/.agent.sqlite.copy-1-7.tmp"; ln -s winterflow.sqlite "$lib/link"; theirs="$(ls -A "$lib" | grep -E '^\.?winterflow|^link')"
        [ "$own" != winterflow ] || echo db > "$lib/winterflow"
        wf --purge; left="$(ls -A "$lib" | grep -E 'agent\.sqlite' | tr '\n' ' ')"; want=".agent.sqlite.copy-1-7.tmp agent.sqlite agent.sqlite-wal agent.sqlite.conf agent.sqlite.copy-1 agent.sqlite.copy-2-journal agent.sqlite.sqlite.copy-of-mine "
        [ "$own" != agent.sqlite ] || want="agent.sqlite.conf agent.sqlite.sqlite.copy-of-mine "
        check "--purge beside a standalone, the agent's database is $own: the agent's files" "$M_STATUS $(LC_ALL=C; echo $left | tr ' ' '\n' | sort | tr '\n' ' ')" "0 $(LC_ALL=C; echo $want | tr ' ' '\n' | sort | tr '\n' ' ')"
        check "--purge beside a standalone, the agent's database is $own: the standalone's files" "$(ls -A "$lib" | grep -E '^\.?winterflow|^link')" "$theirs"
        check "--purge beside a standalone, the agent's database is $own: its locks" "$(ls "$lib" | grep -c 'lock$')" 0
    done
    # The service's user can write in the data folder: no link there leads
    # root's rm anywhere else, whatever its target is called.
    for how in file folder newline newline-end side; do
        for at in "$lib/agent.sqlite" "$lib/sub/agent.sqlite"; do
            seed; o="$R/outside"; rm -rf "$o"; mkdir -p "$o/dir" "$lib/sub"; for f in agent.sqlite agent.sqlite.copy-1 victim dir/x; do echo theirs > "$o/$f"; done; rm -f "$lib/sub/agent.sqlite"*
            case "$how" in
                file)    ln -s "$o/victim" "$at" ;;
                folder)  if [ "${at%/*}" = "$lib" ]; then ln -s "$o/dir" "$at"; else rmdir "$lib/sub"; ln -s "$o" "$lib/sub"; fi ;;
                newline) mkdir -p "$o/a"$'\n'"$o"; cp "$o/agent.sqlite" "$o/a"$'\n'"$o/agent.sqlite"; echo theirs > "$o/a"$'\n'"$o/victim"
                         if [ "${at%/*}" = "$lib" ]; then ln -s "$o/a"$'\n'"$o/victim" "$at"; else rmdir "$lib/sub"; ln -s "$o/a"$'\n'"$o" "$lib/sub"; fi ;;
                newline-end) [ "${at%/*}" != "$lib" ] || continue; mkdir "$lib/sub"$'\n'; echo theirs > "$lib/sub"$'\n'"/agent.sqlite"; rmdir "$lib/sub"; ln -s "sub"$'\n' "$lib/sub" ;;
                side)    echo db > "$at"; ln -s "$o/victim" "$at-wal"; ln -s "$o/dir" "$at.copy-1"; ln -s "$o/dir" "${at%/*}/.agent.sqlite-7.tmp"; ln -s "$o/none" "$at.copied"; mkdir "${at%/*}/.agent.sqlite-8.tmp"; echo db > "${at%/*}/.agent.sqlite-8.tmp/db" ;;
            esac
            printf '\nDATABASE_URL=sqlite://%s\n' "$at" >> "$etc/agent.env"; printf 'ENCRYPTION_KEY=x\nDATABASE_URL=sqlite://%s/winterflow.sqlite\nAGENT_DATA_DIR=%s/data\n' "$lib" "$lib" > "$etc/winterflow.env"; new_unit
            own_database "$lib"; was="$(find "$o" "$lib"/sub*/ -type f -path '*' ! -path "$lib/sub/*" -print0 | sort -z | xargs -0 sha256sum)"; what="--purge beside a standalone, $how, ${at#"$lib"/}"
            wf --purge
            check "$what: nothing outside goes" "$(find "$o" "$lib"/sub*/ -type f ! -path "$lib/sub/*" -print0 2>/dev/null | sort -z | xargs -0 sha256sum)" "$was"
            if [ "$how" = side ]; then check "$what: its own files and links go" "$M_STATUS $(ls -A "${at%/*}" | grep -c 'agent\.sqlite')" "0 0"
            else check "$what: the link stays" "$M_STATUS $([ -L "$at" ] || [ -L "$lib/sub" ] && echo link)" "0 link"; assert_contains "$what: says so" "$M_OUT" "$at, which the agent's settings named as its database, is a link or in a folder behind one"; fi
        done
    done
    # The agent's folder itself.
    seed; o="$R/outside"; rm -rf "$o"; mkdir "$o"; for f in hub.json serve.lock console.sqlite recovery-keys.json; do echo theirs > "$o/$f"; done; ln -s "$o" "$lib/agent"
    sed -i "s#^AGENT_DATA_DIR=.*#AGENT_DATA_DIR=$lib/agent#" "$etc/agent.env"; grep -q ^AGENT_DATA_DIR "$etc/agent.env" || printf '\nAGENT_DATA_DIR=%s/agent\n' "$lib" >> "$etc/agent.env"
    printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n' "$lib" > "$etc/winterflow.env"; new_unit; wf --purge
    check "--purge beside a standalone, the agent's folder is a link: nothing behind it goes" "$M_STATUS $(ls "$o" | tr '\n' ' ')" "0 console.sqlite hub.json recovery-keys.json serve.lock "
    assert_contains "--purge beside a standalone, the agent's folder is a link: says so" "$M_OUT" "$lib/agent, or it is a link"
    # A standalone on Postgres has no file, and one without the line has its
    # default: the agent's own is not that one. The default file of one on
    # Postgres may be from its time on SQLite, and stays.
    for url in "DATABASE_URL=postgres://u:p@db/wf" "DATABASE_URL='postgresql://db/wf'" "DATABASE_URL=" LOG_LEVEL=info; do
        seed; mkdir -p "$lib/agent"; own_database "$lib/agent"; own_database "$lib"; sed -i "s#^AGENT_DATA_DIR=.*#AGENT_DATA_DIR=$lib/agent#" "$etc/agent.env"; printf '\nDATABASE_URL=sqlite://%s/agent/winterflow.sqlite\n' "$lib" >> "$etc/agent.env"
        printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n%s\n' "$lib" "$url" > "$etc/winterflow.env"; new_unit; was="$(cd "$lib" && ls winterflow.sqlite*)"; wf --purge
        check "--purge beside a standalone with $url: the agent's database goes" "$M_STATUS $(ls -A "$lib/agent" | tr '\n' ' ')" "0 "
        check "--purge beside a standalone with $url: its own files stay" "$(cd "$lib" && ls winterflow.sqlite*)" "$was"
        seed; own_database "$lib"; printf '\nDATABASE_URL=sqlite://%s/winterflow.sqlite\n' "$lib" >> "$etc/agent.env"; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n%s\n' "$lib" "$url" > "$etc/winterflow.env"; new_unit; wf --purge
        check "--purge beside a standalone with $url: the file both could have stays" "$M_STATUS $(cd "$lib" && ls winterflow.sqlite* | tr '\n' ' ')" "0 $(echo $was) "
    done
    seed; sed -i "s#^AGENT_DATA_DIR=.*#AGENT_DATA_DIR=$lib/gone#" "$etc/agent.env"; printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s/data\n' "$lib" > "$etc/winterflow.env"; new_unit; wf --purge
    check "--purge beside a standalone, the agent's folder isn't there" "$M_STATUS" 0; assert_not_contains "--purge beside a standalone, the agent's folder isn't there: no warning" "$M_OUT" "could not delete"
    # The list of a database's files is the program's own.
    gofile="$(dirname "$SCRIPT")/../internal/infra/db/localdb/files.go"
    check "a database's files: the same list as localdb's" "$(sed -n "s/^DB_BESIDE='\(.*\)'\$/\1/p" "$SCRIPT")" "$(grep '^var besideKinds' "$gofile" | grep -o '`[^`]*`' | tr -d '`' | paste -sd '|')"

    # A connected server whose settings file is gone is this script's to remove
    # (install.sh says so), and no standalone.
    seed; move; rm "$etc/winterflow.env"; wf --uninstall
    [ "$M_STATUS" = 0 ] && [ "$(state)" = "enabled: active: " ] && [ -f "$lib/certs/agent.key" ] && pass "--uninstall, settings file gone: removed, its files kept" || fail "--uninstall, settings file gone: removed, its files kept" "$M_STATUS $(state) $M_OUT"

    # Somebody else's service that uses the same folders or user, whatever its
    # name: a purge would take its database, keys and apps.
    other() { mkdir -p "$lib/data/apps-data/theirs"; for f in winterflow.sqlite data/agent.key data/apps-data/theirs/compose.yml; do echo theirs > "$lib/$f"; done; }
    for from in old none; do
        seed; [ "$from" = old ] || { zap sd root/etc root/usr; mkdir -p "$sd"/{enabled,active,failed} "$units" "$prog" "$etc"; }
        other; printf '[Service]\nUser=winterflow\nWorkingDirectory=%s\nEnvironmentFile=%s/winterflow.env\nExecStart=/opt/winterflow/winterflow serve\n' "$lib" "$etc" > "$units/winterflow.service"
        echo 'ENCRYPTION_KEY=theirs' > "$etc/winterflow.env"; : > "$sd/enabled/winterflow"
        for dry in "" --dry-run; do BEFORE="$(tree)"; wf --purge $dry; refused "--purge beside winterflow of another installer ($from $dry)" "not written by this installer"; done
        [ "$from" = old ] || continue
        assert_contains "--purge beside winterflow of another installer: what to do" "$M_OUT" "--uninstall"
        was="$(cd "$R" && sha256sum var/lib/winterflow/winterflow.sqlite var/lib/winterflow/data/agent.key etc/winterflow/winterflow.env etc/systemd/system/winterflow.service)"
        DATA="$(data_sum)"; echo 'abc123 {"dev.winterflow.tunnel":"t"}' > "$mv_tmp/connector"; wf --uninstall
        [ "$M_STATUS" = 0 ] && [ "$(state)" = "enabled: winterflow active: " ] && [ "$(cd "$R" && sha256sum var/lib/winterflow/winterflow.sqlite var/lib/winterflow/data/agent.key etc/winterflow/winterflow.env etc/systemd/system/winterflow.service)" = "$was" ] && [ "$(data_sum)" = "$DATA" ] && [ ! -e "$units/winterflow-agent.service" ] \
            && pass "--uninstall beside winterflow of another installer: only the agent goes" || fail "--uninstall beside winterflow of another installer: only the agent goes" "$M_STATUS $(state) $M_OUT"
        assert_not_contains "--uninstall beside winterflow of another installer: a connector that may be its own stays" "$M_CALLS" "docker rm"
        assert_contains "--uninstall beside winterflow of another installer: says so" "$M_OUT" "winterflow-cloudflared"
    done
    n=0
    while read -r line; do
        n=$((n + 1)); seed; other; echo "AGENT_DATA_DIR=$lib/data" > "$R/other.env"
        printf '[Service]\n%b\nExecStart=/opt/x/x\n' "$line" > "$units/apps.service"
        BEFORE="$(tree)"; wf --purge; refused "--purge beside a service with ${line%%=*} ($n)" "apps.service"
    done <<CASES
WorkingDirectory=$lib
ReadWritePaths=-$lib/data /srv
EnvironmentFile=-$R/other.env
CASES
    # The user goes only when it is a service account; a login account stays,
    # so others may run as it too.
    seed; printf '[Service]\nUser=%s\nExecStart=/opt/x/x\n' "$me" > "$units/apps.service"; echo "$me 1000 $grp" > "$FAKE_USERS/db"; wf --purge
    [ "$M_STATUS" = 0 ] && [ ! -d "$lib" ] && [ -f "$units/apps.service" ] && pass "--purge beside a service of the same login user" || fail "--purge beside a service of the same login user" "$M_OUT"
    seed; sed -i "s/^User=.*/User=winterflow/" "$units/winterflow-agent.service"; echo "winterflow 999 winterflow" >> "$FAKE_USERS/db"
    printf '[Service]\nUser=winterflow\nExecStart=/opt/x/x\n' > "$units/apps.service"; BEFORE="$(tree)"; wf --purge; refused "--purge beside a service of the same service user" "apps.service"

    # --purge over every combination of settings, certificate and hub.json: it
    # deletes only what reads as a connected server's in everything there is,
    # and sends nobody to install.sh who has a trace of a connection.
    bad=""; n=0
    for settings in standalone empty missing agent agent-db line-and-key; do
        for certs in none self key-only signed cloud; do for folder in data/hub-certs certs; do for hub in "" data/hub.json hub.json; do
            [ "$certs" != none ] || [ "$folder" = certs ] || continue
            n=$((n + 1)); clear_root; zap "$rl/certs"; new_unit; echo p > "$prog/winterflow"
            dir="$lib"; [ "$folder" = certs ] || dir="$lib/data"
            case "$settings" in
                standalone)   printf 'ENCRYPTION_KEY=x\nAGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\n' "$lib/data" "$lib/data/hub-certs" > "$etc/winterflow.env" ;;
                empty)        : > "$etc/winterflow.env" ;;
                missing)      ;;
                agent)        printf 'CLOUD_CONNECTED=true\nAGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\n' "$dir" "$lib/$folder" > "$etc/winterflow.env" ;;
                agent-db)     printf 'CLOUD_CONNECTED=true\nAGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\nDATABASE_URL=sqlite://%s\n' "$dir" "$lib/$folder" "$dir/winterflow.sqlite" > "$etc/winterflow.env"; mkdir -p "$dir"; own_database "$dir" ;;
                line-and-key) printf 'ENCRYPTION_KEY=x\nCLOUD_CONNECTED=true\nAGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s\n' "$lib/data" "$lib/$folder" > "$etc/winterflow.env"; mkdir -p "$lib"; echo db > "$lib/winterflow.sqlite" ;;
            esac
            put_certs "$certs" "$lib/$folder"; mkdir -p "$lib/data/apps-data/app"; echo x > "$lib/data/apps-data/app/compose.yml"; [ -z "$hub" ] || echo '{}' > "$lib/$hub"
            trace=1; case "$settings,$certs,$hub" in standalone,none,|standalone,self,|empty,none,|empty,self,|missing,none,|missing,self,) trace=0 ;; esac
            want=1
            case "$settings,$certs,$hub" in
                *,self,*) ;;
                agent,*|agent-db,signed,*|agent-db,cloud,*|agent-db,*hub.json|line-and-key,signed,*|line-and-key,cloud,*|line-and-key,*hub.json|standalone,signed,data/hub.json|standalone,cloud,data/hub.json) want=0 ;;
            esac
            wf --purge --dry-run; what="$settings/$certs/$folder/$hub"
            [ "$M_STATUS" = "$want" ] || bad="$bad; --purge $what: $M_STATUS"
            [ "$M_STATUS" = 0 ] || [ "$trace" = 0 ] || ! grep -qF "install.sh" <<<"$M_OUT" || bad="$bad; --purge $what: names install.sh"
            [ "$M_STATUS" = 0 ] || [ "$trace" = 0 ] || { grep -qF "$etc" <<<"$M_OUT" && grep -qF "$lib" <<<"$M_OUT"; } || bad="$bad; --purge $what: folders not named"
            [ "$trace" = 0 ] || { wf --uninstall --dry-run; [ "$M_STATUS" = 0 ] || bad="$bad; --uninstall $what: $M_STATUS"; }
        done; done; done
    done
    [ -z "$bad" ] && pass "--purge and --uninstall over $n kinds of server" || fail "--purge and --uninstall over $n kinds of server" "$(tr ';' '\n' <<<"$bad" | wc -l) wrong$(cut -c1-1500 <<<"$bad")"
    # The agent of an earlier release, and a standalone's database without its settings.
    seed; echo db > "$lib/winterflow.sqlite"; BEFORE="$(tree)"; wf --purge; refused "--purge with a standalone's database" "$lib/winterflow.sqlite"
    seed; rm "$etc/agent.env"; zap sd/enabled/winterflow-agent "$ru/winterflow-agent.service"; BEFORE="$(tree)"; wf --purge; refused "--purge with no settings at all" "$lib"

    # The settings file is gone: the server is found by where its certificate
    # and hub.json are, in the folders of either installer, or not touched.
    for dirs in "data data/hub-certs" ". certs"; do
        read -r a c <<<"$dirs"; clear_root; zap "$rl/certs"; new_unit; echo 1 > "$sd/active/winterflow"; : > "$sd/enabled/winterflow"
        put_certs cloud "$lib/$c"; echo '{}' > "$lib/$a/hub.json"; mkdir -p "$lib/$a/apps-data/app"; echo x > "$lib/$a/apps-data/app/compose.yml"; was="$(cat "$lib/$c/agent.crt")"
        wf --binary "$mv_tmp/new"
        [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_new" ] && [ "$(cat "$lib/$c/agent.crt")" = "$was" ] && ! grep -q "new connect" <<<"$M_CALLS" \
            && [ "$(realpath -m "$(sed -n 's/^AGENT_DATA_DIR=//p' "$etc/winterflow.env")") $(sed -n 's/^HUB_CERT_DIR=//p' "$etc/winterflow.env")" = "$(realpath -m "$lib/$a") $lib/$c" ] \
            && pass "settings file gone, server in $c: keeps its folders and connection" || fail "settings file gone, server in $c: keeps its folders and connection" "$M_STATUS $(state) $(cat "$etc/winterflow.env") $M_OUT"
    done
    # lost_seed NAME DATA CERTS: a server, connected and running.
    lost_seed() {
        clear_root; zap "$rl/certs"; f="$etc/winterflow.env"; [ "$1" = winterflow ] || f="$etc/agent.env"
        printf '[Service]\nUser=%s\nEnvironmentFile=%s\nExecStart=%s serve\n' "$me" "$f" "$prog/$1" > "$units/$1.service"; echo 1 > "$sd/active/$1"; : > "$sd/enabled/$1"
        put_certs cloud "$lib/$3"; mkdir -p "$lib/$2"; echo '{}' > "$lib/$2/hub.json"; echo keys > "$lib/$2/recovery-keys.json"; was="$(cat "$lib/$3/agent.crt")"
    }
    # So does its history: a standalone that was connected has it in the folder
    # above. A cut line doesn't name another file.
    for dirs in "data data/hub-certs ." "data data/hub-certs data" ". certs ."; do for how in gone cut; do
        read -r a c h <<<"$dirs"; lost_seed winterflow "$a" "$c"; own_database "$lib/$h"
        if [ "$how" = gone ]; then rm -f "$f"; else printf 'LOG_LEVEL=debug\nDATABASE_URL=sqlite://%s/winterfl' "$lib" > "$f"; fi
        wf --binary "$mv_tmp/new"; got="$(sed -n 's#^DATABASE_URL=sqlite://##p' "$etc/winterflow.env")"
        check "settings $how, database in $h of $c: it is found" "$M_STATUS $(realpath -m "$got")" "0 $(realpath -m "$lib/$h/winterflow.sqlite")"
        [ "$how" = gone ] || check "settings cut, database in $h of $c: an update, then a purge" "$(wf --purge --dry-run; echo "$M_STATUS")" 0
    done; done
    # Cut in that line alone, with both folders named before it: repaired when
    # it was the installer's line and its file is there, else refused.
    own_line="DATABASE_URL=sqlite://$lib/winterflow.sqlite"
    for from in new old; do
        for piece in D DATABASE_U DATABASE_URL DATABASE_URL= DATABASE_URL=sql "DATABASE_URL=sqlite://$lib/winterfl" "DATABASE_URL=\"sqlite://$lib/winterfl" "DATABASE_URL=\"sqlite://$lib/winterflow.sqlite" "$own_line"; do
            seed; f="$etc/agent.env"; if [ "$from" = new ]; then move; f="$etc/winterflow.env"; fi
            own_database "$lib"; was="$(history_sum)"; grep -v -e '^DATABASE_URL' -e "^# This server's database" "$f" > "$mv_tmp/whole.env"; cat "$mv_tmp/whole.env" > "$f"
            printf "# This server's database, with its history.\n%s" "$piece" >> "$f"
            wf --binary "$mv_tmp/new"; e="$etc/winterflow.env"
            [ "$M_STATUS" = 0 ] && [ "$(grep -c "DATABASE_U" "$e")" = 1 ] && grep -qxF "$own_line" "$e" && [ "$(grep -cxF "# This server's database, with its history." "$e")" = 1 ] && ! grep -qx D "$e" && [ "$(history_sum)" = "$was" ] \
                && pass "$from settings cut at ${piece//"$lib"/LIB}: its database is named again" || fail "$from settings cut at ${piece//"$lib"/LIB}: its database is named again" "$M_STATUS $(cat "$e") $M_OUT"
        done
        for piece in "DATABASE_URL=sqlite:///srv/wf" "DATABASE_URL='sqlite:///srv/wf.db" "DATABASE_URL=sqlite://$lib/mine" nothing-there; do
            seed; f="$etc/agent.env"; if [ "$from" = new ]; then move; f="$etc/winterflow.env"; fi
            sed -i '/^DATABASE_URL/d' "$f"; own_database "$lib"
            if [ "$piece" = nothing-there ]; then rm "$lib"/winterflow.sqlite*; piece="DATABASE_URL=sqlite://$lib/winterfl"; fi
            [ -z "$(tail -c 1 "$f")" ] || echo >> "$f"
            printf '%s' "$piece" >> "$f"; BEFORE="$(tree)"
            for a in "" "--reenroll --new-owner" --dry-run; do wf --binary "$mv_tmp/new" $a; refused "$from settings cut at ${piece//"$lib"/LIB}, $a" "DATABASE_URL"; done
        done
    done
    seed; move; sed -i '/^DATABASE_URL/d' "$etc/winterflow.env"; printf 'DATABASE_URL=postgres://x/y' >> "$etc/winterflow.env"; wf --binary "$mv_tmp/new"; check "a last line with another database: as it was" "$M_STATUS $(grep ^DATABASE_URL "$etc/winterflow.env")" "0 DATABASE_URL=postgres://x/y"
    # A piece that fits more than one file, or may have named one that is
    # somewhere else, says nothing.
    for what in "custom|DATABASE_URL=sqlite://$lib/|#" "custom|DATABASE_URL=sqlite://$lib/|" "longer|DATABASE_URL=sqlite://$lib/winterfl|#" "two|DATABASE_URL=sqlite://$lib/|#" "two|D|#" "one|DATABASE_URL=sqlite://$lib/|" "one|DATABASE_URL=sql|" "one|DATABASE_URL=sqlite://$lib/|#"; do
        IFS='|' read -r which piece note <<<"$what"; seed; move; f="$etc/winterflow.env"; own_database "$lib"
        case "$which" in
            custom) printf 'SQLite format 3\0' > "$lib/history.db" ;;
            longer) printf 'SQLite format 3\0' > "$lib/winterflow-2.db" ;;
            two)    mkdir -p "$lib/data"; echo db > "$lib/data/winterflow.sqlite" ;;
        esac
        printf 'SQLite format 3\0' > "$lib/history.db.copy-1"; printf 'SQLite format 3\0' > "$lib/console.sqlite"; printf 'SQLite format 3\0' > "$lib/apps-data/app1/app.db"
        sed -i -e '/^DATABASE_URL/d' -e "/^# This server's database/d" "$f"; [ -z "$note" ] || echo "# This server's database, with its history." >> "$f"; printf '%s' "$piece" >> "$f"; BEFORE="$(tree)"; wf --binary "$mv_tmp/new"; name="settings cut at ${piece//"$lib"/LIB}, $which file${note:+, under our comment}"
        case "$what" in
            "one|DATABASE_URL=sqlite"*) check "$name: repaired" "$M_STATUS $(grep ^DATABASE_URL "$f")" "0 $own_line" ;;
            *) refused "$name" "DATABASE_URL" ;;
        esac
    done
    # --new-owner with a name that is whole, and no file of that name.
    seed; move; own_database "$lib"; sed -i "s#^DATABASE_URL=.*#DATABASE_URL=sqlite://$lib/winterfl#" "$etc/winterflow.env"; BEFORE="$(tree)"; wf --binary "$mv_tmp/new" --reenroll --new-owner; refused "--new-owner, the named database isn't there" "can't tell which history"
    # What the installer wrote above the line before is no longer true. What a
    # person wrote stays.
    for from in new old; do
        seed; f="$etc/agent.env"; if [ "$from" = new ]; then move; f="$etc/winterflow.env"; fi
        sed -i -e '/^DATABASE_URL/d' -e "/^# This server's database/d" "$f"
        printf "\n# Not used while the server is connected. 'winterflow connect' needs the line.\n%s\n# Not used while the server is connected. Mine.\n" "$own_line" >> "$f"; wf --binary "$mv_tmp/new"; e="$etc/winterflow.env"
        check "$from settings with the earlier comment: it is right now" "$M_STATUS $(grep -B1 -A1 '^DATABASE_URL' "$e" | tr '\n' '|')" "0 # This server's database, with its history.|$own_line|# Not used while the server is connected. Mine.|"
    done
    for what in hub-only two-certs elsewhere; do
        clear_root; zap "$rl/certs"; new_unit; mkdir -p "$lib/data"; echo '{}' > "$lib/data/hub.json"
        case "$what" in
            two-certs) put_certs cloud "$lib/certs"; put_certs cloud "$lib/data/hub-certs"; echo '{}' > "$lib/hub.json" ;;
            elsewhere) put_certs cloud "$lib/own" ;;
        esac
        for a in "" --reenroll; do BEFORE="$(tree)"; wf --binary "$mv_tmp/new" $a; refused "settings file gone, $what $a" "winterflow.env"; done
    done
    # An empty or cut settings file is as good as none, whatever hub.json says.
    # kept_it NAME DATA CERTS: it runs on with its folders and connection.
    kept_it() {
        [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_new" ] && [ "$(cat "$lib/$3/agent.crt")" = "$was" ] && [ -f "$lib/$2/recovery-keys.json" ] && ! grep -q "new connect" <<<"$M_CALLS" \
            && [ "$(realpath -m "$(sed -n 's/^AGENT_DATA_DIR=//p' "$etc/winterflow.env" | tail -n 1)") $(realpath -m "$(sed -n 's/^HUB_CERT_DIR=//p' "$etc/winterflow.env" | tail -n 1)")" = "$(realpath -m "$lib/$2") $lib/$3" ] \
            && pass "$1" || fail "$1" "$M_STATUS $(state) $(cat "$etc/winterflow.env") $(tail -n 5 <<<"$M_OUT")"
    }
    for name in winterflow winterflow-agent; do for dirs in "data data/hub-certs" ". certs"; do
        read -r a c <<<"$dirs"; d="$lib/$a"; [ "$a" != . ] || d="$lib"
        for how in empty comment no-certs cut-data cut-certs data-last; do
            lost_seed "$name" "$a" "$c"
            case "$how" in
                empty)     : > "$f" ;;
                comment)   printf '# WinterFlow conf' > "$f" ;;
                no-certs)  printf 'LOG_LEVEL=debug\nAGENT_DATA_DIR=%s\nHUB_CERT_' "$d" > "$f" ;;
                cut-data)  printf 'LOG_LEVEL=debug\nAGENT_DATA_DIR=%s' "${d%??}" > "$f" ;;
                cut-certs) printf 'AGENT_DATA_DIR=%s\nHUB_CERT_DIR=%s' "$d" "$lib/${c%??}" > "$f" ;;
                data-last) printf 'CLOUD_CONNECTED=true\nHUB_CERT_DIR=%s\nAGENT_DATA_DIR=%s' "$lib/$c" "${d%??}" > "$f" ;;
            esac
            wf --binary "$mv_tmp/new"; kept_it "settings $how, $name in $c: keeps its folders and connection" "$a" "$c"
        done
        lost_seed "$name" "$a" "$c"; : > "$f"; put_certs cloud "$lib/own"
        BEFORE="$(tree)"; wf --binary "$mv_tmp/new"; refused "settings empty, $name in $c and a second certificate" "${f##*/}"
        rm -r "${lib:?}/own"; BEFORE="$(tree)"; wf --binary "$mv_tmp/old" --version v0.1.1; refused "settings empty, $name in $c, an older release" "${f##*/}"
    done; done
    # A disk that isn't mounted is not a cut file, whatever else is there.
    for lines in "AGENT_DATA_DIR=$R/disk/data" "AGENT_DATA_DIR=$lib/data|HUB_CERT_DIR=$R/disk/certs"; do
        lost_seed winterflow data data/hub-certs; { tr '|' '\n' <<<"$lines"; echo CLOUD_CONNECTED=true; } > "$f"
        BEFORE="$(tree)"; wf --binary "$mv_tmp/new"; refused "settings name a missing disk: ${lines##*/}" "isn't there"
    done
    # Not lost: every release's own settings, and folders left to their default.
    for lines in "AGENT_DATA_DIR=$lib/data|HUB_CERT_DIR=$lib/data/hub-certs" "AGENT_DATA_DIR=data|HUB_CERT_DIR=data/hub-certs" "HUB_CERT_DIR=$lib/data/hub-certs" \
        "AGENT_DATA_DIR=$lib|HUB_CERT_DIR=$lib/certs" "AGENT_DATA_DIR=$lib" "AGENT_DATA_DIR=$lib/data" "LOG_LEVEL=info"; do
        a=data; c=certs; case "$lines" in *hub-certs*) c=data/hub-certs ;; "AGENT_DATA_DIR=$lib|"*|"AGENT_DATA_DIR=$lib") a=. ;; esac
        what="${lines//"$lib"/LIB}"
        for stray in 0 1; do
            # Settings an earlier connection left behind say nothing about it.
            lost_seed winterflow "$a" "$c"
            { tr '|' '\n' <<<"$lines"; echo CLOUD_CONNECTED=true; } > "$f"; cp "$f" "$mv_tmp/was.env"
            [ "$stray" = 0 ] || cp "$f" "$f.old-20270101T000000Z"
            wf --binary "$mv_tmp/new"
            if grep -q "is empty or cut" <<<"$M_OUT" || grep -vxFf "$f" "$mv_tmp/was.env" | grep -q .; then fail "not lost: $what ($stray)" "$(cat "$f") $M_OUT"; fi
            case "$what" in *'=data|'*) [ "$M_STATUS" = 0 ] && [ "$(state)" = "$on_new" ] && pass "not lost: $what ($stray)" || fail "not lost: $what ($stray)" "$M_STATUS $M_OUT" ;; *) kept_it "not lost: $what ($stray)" "$a" "$c" ;; esac
        done
    done
    seed; mkdir "$units/apps.service.d"; printf '[Service]\nExecStart=/opt/x/x\n' > "$units/apps.service"; printf '[Service]\nWorkingDirectory=%s\n' "$lib" > "$units/apps.service.d/x.conf"; BEFORE="$(tree)"; wf --purge; refused "--purge beside a service with a drop-in" "apps.service"
    # A control plane has folders and users of its own, with similar names.
    seed; printf '[Service]\nUser=winterflow-api\nEnvironmentFile=%s/control-plane-api.env\nWorkingDirectory=%s-control/api\nExecStart=%s/winterflow-api\n# %s\n' "$etc" "$lib" "$prog" "$lib" > "$units/winterflow-api.service"; echo S=1 > "$etc/control-plane-api.env"; wf --purge
    [ "$M_STATUS" = 0 ] && [ ! -d "$lib" ] && [ -f "$etc/control-plane-api.env" ] && [ -f "$units/winterflow-api.service" ] && pass "--purge beside a control plane: only the agent goes" || fail "--purge beside a control plane: only the agent goes" "$M_STATUS $M_OUT"
    # One certificate folder for both.
    seed; printf 'ENCRYPTION_KEY=x\nHUB_CERT_DIR=%s/certs\n' "$lib" > "$etc/winterflow.env"; new_unit; wf --purge
    check "--purge beside a standalone with the same certificate folder: it stays" "$(cat "$lib/certs/agent.key")" key

    # The dry run says what a move does, and hides secrets.
    seed; printf '\nX_API_KEY=hush\n' >> "$etc/agent.env"; BEFORE="$(tree)"; wf --dry-run
    [ "$M_STATUS" = 0 ] && [ "$(tree)" = "$BEFORE" ] && pass "dry run of a move: nothing changed" || fail "dry run of a move: nothing changed" "$M_OUT"
    assert_contains "dry run of a move: the steps" "$M_OUT" "### move from winterflow-agent to winterflow"
    assert_not_contains "dry run of a move: no secret shown" "$M_OUT" "hush"

    rm -rf "$mv_tmp"
fi

echo
if [ "$FAILURES" -eq 0 ]; then echo "ALL TESTS PASSED"; else echo "${FAILURES} TEST(S) FAILED"; exit 1; fi
