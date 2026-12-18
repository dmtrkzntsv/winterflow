#!/usr/bin/env bash
# go-test-shard.sh must put every package in exactly one shard: a lost one
# would silently go untested.
set -euo pipefail
cd "$(dirname "$0")/.."

fails=0
check() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got $2, want $3"; fails=1; fi; }

# The repository's Go packages, without needing Go.
packages="$(git ls-files '*.go' | xargs -n1 dirname | sort -u | sed 's|^|winterflow/|')"
for shards in 1 2 3 4; do
	all=""
	for i in $(seq "$shards"); do
		all+="$(printf '%s\n' "$packages" | bash scripts/go-test-shard.sh "$i" "$shards")"$'\n'
	done
	check "$shards shards hold every package once" "$(printf '%s' "$all" | sort | sha256sum)" "$(printf '%s\n' "$packages" | sort | sha256sum)"
done

# A renamed package would silently lose its weight.
for p in $(sed -n "/^weights='/,/^'/p" scripts/go-test-shard.sh | awk 'NF == 2 { print $2 }'); do
	check "weighted package $p exists" "$(printf '%s\n' "$packages" | grep -cxF "$p")" 1
done

for args in "" "0 3" "4 3" "1" "a 3"; do
	# shellcheck disable=SC2086 # the words are the arguments
	if printf 'a\n' | bash scripts/go-test-shard.sh $args >/dev/null 2>&1; then rc=0; else rc=$?; fi
	check "arguments '$args' are refused" "$rc" 2
done
if bash scripts/go-test-shard.sh 1 3 </dev/null >/dev/null 2>&1; then rc=0; else rc=$?; fi
check "an empty package list is refused" "$rc" 1

exit "$fails"
