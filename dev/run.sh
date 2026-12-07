#!/usr/bin/env bash
# Run a command in the dev container against two fresh clusters, then remove
# them. The host needs only Docker with Compose.
#   dev/run.sh go test -race ./...
#   dev/run.sh test/integration/replication.sh
#   dev/run.sh --pgbouncer test/pgbouncer/smoke.sh
set -euo pipefail
cd "$(dirname "$0")/.."
files=(-f deploy/compose/compose.yaml -f deploy/compose/compose.dev.yaml)
if [ "${1:-}" = --pgbouncer ]; then
  files+=(-f deploy/compose/compose.pgbouncer.yaml)
  shift
fi
[ $# -gt 0 ] || { echo "usage: dev/run.sh [--pgbouncer] command..." >&2; exit 2; }
export WALPIN_UID="$(id -u)" WALPIN_GID="$(id -g)"
dc() { docker compose -p "walpin-dev-$$" "${files[@]}" "$@"; }
mkdir -p .cache/home
trap 'dc down -v >/dev/null 2>&1' EXIT
dc up -d --wait
dc exec -T dev "$@"
