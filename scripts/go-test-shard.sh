#!/usr/bin/env bash
# Pick one shard of the Go packages read from stdin:
#   go list ./... | bash scripts/go-test-shard.sh 1 3
# Every package lands in exactly one shard, whatever its name, so a new one is
# tested without touching this file. The slow packages below are spread by
# weight (about their seconds in CI) and printed first: go test starts packages
# in the order given, so none of them runs alone at the end.
set -euo pipefail

shard="${1:-}" shards="${2:-}"
if ! [[ "$shard" =~ ^[1-9][0-9]*$ && "$shards" =~ ^[1-9][0-9]*$ ]] || ((shard > shards)); then
	echo "usage: go list ./... | go-test-shard.sh <shard> <shards>" >&2
	exit 2
fi

weights='
70 winterflow/internal/infra/orchestrator/docker_compose
44 winterflow/internal/app/web/mcp/tools
23 winterflow/internal/app/web/contract
14 winterflow/internal/infra/db/migrate
13 winterflow/internal/domain/usecase/rollouts
12 winterflow/internal/infra/db/repository/user
12 winterflow/internal/infra/transport/grpc/hub
11 winterflow/internal/infra/bootstrap
9 winterflow/internal/app/backup/cli
9 winterflow/internal/app/web/handler/oauthlogin
9 winterflow/internal/domain/usecase/cmdresult
9 winterflow/internal/infra/execrun
9 winterflow/internal/infra/notify
'

# Heaviest first, each to the lightest shard so far.
out="$(awk -v weights="$weights" '
	BEGIN { n = split(weights, w, /[ \n]+/); for (i = 1; i < n; i++) if (w[i] ~ /^[0-9]+$/) weight[w[i + 1]] = w[i] }
	NF { print ($1 in weight ? weight[$1] : 2), $1 }
' | sort -k1,1nr -k2,2 | awk -v shard="$shard" -v shards="$shards" '
	{ best = 1; for (i = 2; i <= shards; i++) if (load[i] + 0 < load[best] + 0) best = i; load[best] += $1; if (best == shard) print $2 }
')"
if [ -z "$out" ]; then
	echo "go-test-shard.sh: shard $shard of $shards is empty" >&2
	exit 1
fi
printf '%s\n' "$out"
