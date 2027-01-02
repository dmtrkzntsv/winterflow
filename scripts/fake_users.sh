# shellcheck shell=bash
# Sourced by the installers' tests: users and groups that exist only for the
# test. id, getent, useradd, usermod, groupadd and the deletions on PATH read
# and write a file, so no test depends on this machine's accounts or can ever
# change them. Known at first: whoever runs the tests, root, nobody and the
# group docker. What was asked for is logged in $FAKE_USERS/log.

FAKE_USERS="$(mktemp -d)"
export FAKE_USERS

# fake_users_reset: back to the accounts known at first.
fake_users_reset() {
    cp "$FAKE_USERS/first" "$FAKE_USERS/db"
    : > "$FAKE_USERS/log"
}
# fake_users_remove: for the test's own exit trap.
fake_users_remove() { rm -rf -- "${FAKE_USERS:?}"; }

mkdir "$FAKE_USERS/bin"
# Lines: name uid group; @group; and, for a user's further group, +name group.
printf '%s\n' "$(id -un) $(id -u) $(id -gn)" "root 0 root" "nobody 65534 nogroup" "@docker" > "$FAKE_USERS/first"
fake_users_reset

cat > "$FAKE_USERS/bin/id" <<EOF2
#!/bin/bash
what="\${1:-}"; name="\${2:-}"
case "\$what" in
    ''|-*) [ -n "\$name" ] || exec "$(command -v id)" "\$@" ;;
    *) name="\$what"; what="" ;;
esac
EOF2
cat >> "$FAKE_USERS/bin/id" <<'EOF2'
read -r _ uid group < <(grep -m1 -- "^$name " "$FAKE_USERS/db") || { echo "id: '$name': no such user" >&2; exit 1; }
case "$what" in
    -u|-g) echo "$uid" ;;
    -un) echo "$name" ;;
    -gn) echo "$group" ;;
    -nG) echo "$group$(sed -n "s/^+$name / /p" "$FAKE_USERS/db" | tr -d '\n')" ;;
    '') echo "uid=$uid($name) gid=$uid($group)" ;;
    *) echo "fake id: $*" >&2; exit 1 ;;
esac
EOF2
cat > "$FAKE_USERS/bin/getent" <<'EOF2'
#!/bin/bash
case "$1" in
    passwd) grep -q -- "^$2 " "$FAKE_USERS/db" && echo "$2:x:" ;;
    group) grep -qE -- "^@$2\$|^[^@+ ]+ [0-9]+ $2\$" "$FAKE_USERS/db" && echo "$2:x:" ;;
    *) false ;;
esac || exit 2
EOF2
cat > "$FAKE_USERS/bin/useradd" <<'EOF2'
#!/bin/bash
echo "${0##*/} $*" >> "$FAKE_USERS/log"
name="${@: -1}"
case "${0##*/}" in
    useradd)
        ! grep -q -- "^$name " "$FAKE_USERS/db" || { echo "useradd: user '$name' already exists" >&2; exit 9; }
        echo "$name 999 $name" >> "$FAKE_USERS/db" ;;
    usermod) [ "$1" != -aG ] || echo "+$name $2" >> "$FAKE_USERS/db" ;;
    groupadd) echo "@$name" >> "$FAKE_USERS/db" ;;
    userdel) sed -i "/^+\{0,1\}$name /d" "$FAKE_USERS/db" ;;
    groupdel) sed -i "/^@$name\$/d" "$FAKE_USERS/db" ;;
esac
EOF2
for c in usermod groupadd userdel groupdel; do cp "$FAKE_USERS/bin/useradd" "$FAKE_USERS/bin/$c"; done
chmod +x "$FAKE_USERS/bin"/*
PATH="$FAKE_USERS/bin:$PATH"
export PATH
