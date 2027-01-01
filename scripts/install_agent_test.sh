#!/usr/bin/env bash
#
# Tests for scripts/install-agent.sh. Uses --dry-run so nothing on the host is
# touched and root is not required. Run: bash scripts/install_agent_test.sh
set -uo pipefail

SCRIPT="$(cd "$(dirname "$0")" && pwd)/install-agent.sh"
STANDALONE="$(cd "$(dirname "$0")" && pwd)/install.sh"
FAILURES=0

pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n     %s\n' "$1" "$2"; FAILURES=$((FAILURES + 1)); }
assert_contains() { if grep -qF -- "$3" <<<"$2"; then pass "$1"; else fail "$1" "missing: $3"; fi; }
assert_not_contains() { if grep -qF -- "$3" <<<"$2"; then fail "$1" "unexpected: $3"; else pass "$1"; fi; }

bash -n "$SCRIPT" && pass "syntax check" || fail "syntax check" "bash -n failed"

src="$(cat "$SCRIPT")"
assert_contains "script body runs via a main wrapper" "$src" 'main "$@"'
assert_not_contains "never reads /dev/tty (hangs under sudo use_pty)" "$src" "</dev/tty"

# --- help / validation --------------------------------------------------------

help_out="$(bash "$SCRIPT" --help)" || fail "--help exits 0" "exit $?"
for opt in --url --version --binary --user --cpu-quota --memory-max --yes --dry-run --uninstall --purge --reenroll --new-key; do
    assert_contains "--help documents ${opt}" "$help_out" "$opt"
done
bash "$SCRIPT" --nonsense >/dev/null 2>&1 && fail "unknown option rejected" "exit 0" || pass "unknown option rejected"
bash "$SCRIPT" --dry-run --url http://example.com >/dev/null 2>&1 && fail "plain http url to a remote host rejected" "exit 0" || pass "plain http url to a remote host rejected"
bash "$SCRIPT" --dry-run --url 'not a url' >/dev/null 2>&1 && fail "garbage url rejected" "exit 0" || pass "garbage url rejected"
bash "$SCRIPT" --dry-run --user root >/dev/null 2>&1 && fail "--user root rejected" "exit 0" || pass "--user root rejected"
bash "$SCRIPT" --dry-run --cpu-quota abc >/dev/null 2>&1 && fail "non-numeric cpu quota rejected" "exit 0" || pass "non-numeric cpu quota rejected"
bash "$SCRIPT" --dry-run --url http://localhost:8080 >/dev/null 2>&1 && pass "http url to localhost accepted" || fail "http url to localhost accepted" "exit $?"

# --- unit ---------------------------------------------------------------------

out="$(bash "$SCRIPT" --dry-run --cpu-quota 250 --memory-max 1G 2>&1)" || fail "dry-run exits 0" "exit $?"

assert_contains "agent_unit_has_restart_prevent_78" "$out" "RestartPreventExitStatus=78"
assert_contains "unit: runs the agent binary" "$out" "ExecStart=/usr/local/bin/winterflow-agent"
assert_contains "unit: env file is agent.env" "$out" "EnvironmentFile=/etc/winterflow/agent.env"
assert_contains "unit: runs as service user" "$out" "User=winterflow"
assert_not_contains "unit: never runs as root" "$out" "User=root"
assert_contains "unit: cpu quota applied" "$out" "CPUQuota=250%"
assert_contains "unit: memory cap applied" "$out" "MemoryMax=1G"
assert_contains "unit: task cap" "$out" "TasksMax="
assert_contains "unit: dedicated journal namespace" "$out" "LogNamespace=winterflow"
assert_contains "unit: strict protect system" "$out" "ProtectSystem=strict"
assert_contains "unit: no new privileges" "$out" "NoNewPrivileges=true"
assert_contains "unit: data dir writable" "$out" "ReadWritePaths=/var/lib/winterflow"
assert_contains "unit: docker socket writable" "$out" "ReadWritePaths=-/run/docker.sock"
assert_not_contains "unit: no CAP_SYS_PTRACE" "$out" "CAP_SYS_PTRACE"
assert_contains "env: data dir" "$out" "AGENT_DATA_DIR=/var/lib/winterflow"
assert_contains "env: connected to the cloud" "$out" "CLOUD_CONNECTED=true"
assert_contains "env: cert dir" "$out" "HUB_CERT_DIR=/var/lib/winterflow/certs"

# --- enrollment URL -----------------------------------------------------------

out_piped="$(cat "$SCRIPT" | bash -s -- --dry-run 2>&1)" || fail "piped dry-run exits 0" "exit $?"
assert_contains "agent_default_url_piped" "$out_piped" "enroll --url https://api.winterflow.dev"

out_url="$(bash "$SCRIPT" --dry-run --url https://api.example.com/ 2>&1)" || fail "--url dry-run exits 0" "exit $?"
assert_contains "agent_url_flag" "$out_url" "enroll --url https://api.example.com --cert-dir /var/lib/winterflow/certs"
assert_not_contains "agent_url_flag: default not used" "$out_url" "api.winterflow.dev"
assert_contains "enroll runs as the service user" "$out_url" "run as 'winterflow'"
assert_contains "enroll gets the agent data dir" "$out_url" "--data-dir /var/lib/winterflow"

# --- rerun --------------------------------------------------------------------

root="$(mktemp -d)"
trap 'rm -rf "$root"' EXIT
mkdir -p "$root/var/lib/winterflow/certs"
: > "$root/var/lib/winterflow/certs/agent.crt"
out_rerun="$(WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run 2>&1)" || fail "rerun dry-run exits 0" "exit $?"
assert_contains "agent_rerun_keeps_enrollment: skip is announced" "$out_rerun" "already enrolled"
assert_not_contains "agent_rerun_keeps_enrollment: no enroll call" "$out_rerun" "winterflow-agent enroll"
assert_contains "agent_rerun_keeps_enrollment: unit is refreshed" "$out_rerun" "RestartPreventExitStatus=78"
assert_contains "fresh machine does enroll" "$out_url" "winterflow-agent enroll"
assert_contains "rerun: points at --reenroll" "$out_rerun" "--reenroll"
# A dry --reenroll asks Docker about the connector: a stub answers, not this machine.
mkdir -p "$root/stubs"
printf '#!/bin/sh\necho "Error: No such container: $5" >&2\nexit 1\n' > "$root/stubs/docker"
chmod +x "$root/stubs/docker"
out_reenroll="$(PATH="$root/stubs:$PATH" WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run --reenroll 2>&1)" || fail "--reenroll dry-run exits 0" "exit $?"
assert_contains "reenroll dry-run: old enrollment set aside" "$out_reenroll" "set aside as *.old-<timestamp>"
assert_contains "reenroll dry-run: the key stays" "$out_reenroll" "agent.key stays"
assert_contains "reenroll dry-run: says the recovery keys go" "$out_reenroll" "recovery keys"
assert_contains "reenroll dry-run: says the local UI's database goes" "$out_reenroll" "console.sqlite"
assert_not_contains "reenroll dry-run: no new key" "$out_reenroll" "--data-dir ${root}/var/lib/winterflow --new-key"
out_newkey="$(PATH="$root/stubs:$PATH" WF_INSTALL_ROOT="$root" bash "$SCRIPT" --dry-run --reenroll --new-key 2>&1)" || fail "--reenroll --new-key dry-run exits 0" "exit $?"
assert_contains "new-key dry-run: passed on" "$out_newkey" "--data-dir ${root}/var/lib/winterflow --new-key --yes"
bash "$SCRIPT" --dry-run --new-key >/dev/null 2>&1 && fail "--new-key without --reenroll rejected" "exit 0" || pass "--new-key without --reenroll rejected"
assert_contains "reenroll dry-run: enrolls again" "$out_reenroll" "winterflow-agent enroll --url"
assert_not_contains "reenroll dry-run: no skip" "$out_reenroll" "already enrolled"

# --- release download ---------------------------------------------------------

assert_contains "agent_downloads_new_asset_name" "$out" "asset: agent-linux-"
assert_contains "asset template" "$src" "agent-%s-%s"
assert_not_contains "no old asset name" "$src" "winterflow-agent-%s"
assert_contains "downloads are checksum-verified" "$src" "sha256sum -c"
assert_contains "release download is HTTPS from the project repo" "$src" 'GITHUB_REPO="dmtrkzntsv/winterflow"'
assert_contains "enroll output is not captured" "$src" '--cert-dir "$CERT_DIR" --env-out "$ENROLL_ENV"'
assert_contains "enroll writes hub.json into AGENT_DATA_DIR" "$src" '--data-dir "$DATA_DIR"'
assert_contains "unit is not enabled before enrollment" "$src" "written, not enabled until enrollment succeeded"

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
    { echo "Usage of enroll:"; echo "  -cert-dir string"; [ -f "$r/old-release" ] || echo "  -new-key"; } >&2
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
    [ "$left" = winterflow.sqlite ] && pass "reenroll: the old recovery keys and local UI index are gone" || fail "reenroll: the old recovery keys and local UI index are gone" "$left"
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
    [ "$left" = winterflow.sqlite ] && pass "no certificate: the old recovery keys and local UI index are gone" || fail "no certificate: the old recovery keys and local UI index are gone" "$left"
    first="$(grep -m1 -E 'disable --now winterflow|agent enroll --url' "$r/calls")"
    [ "$first" = "systemctl disable --now winterflow-agent" ] && pass "no certificate: unit stopped before enrolling" || fail "no certificate: unit stopped before enrolling" "$(cat "$r/calls")"
    rm -rf "$r"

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

echo
if [ "$FAILURES" -eq 0 ]; then echo "ALL TESTS PASSED"; else echo "${FAILURES} TEST(S) FAILED"; exit 1; fi
