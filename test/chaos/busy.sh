#!/usr/bin/env bash
# Repeat one chaos test several times (default: the busy-tenant drain).
# Runs inside the dev container via run.sh; copy to walpin's test/chaos/ first:
#   CHAOS_COUNT=8 ./run.sh postgres:16-bookworm postgres:18 test/chaos/busy.sh
# Env: CHAOS_RUN (go test -run regexp), CHAOS_COUNT (repeats), CHAOS_TMPDIR.
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh or run.sh" >&2; exit 2; }
. test/lib/cluster.sh
for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
done
for c in blue green; do psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null; done
replicate_both_ways customers
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/walpin" ./cmd/walpin
# CHAOS_TMPDIR=/dev/shm puts the SQLite pin store (a test temp dir) in memory.
[ -z "${CHAOS_TMPDIR:-}" ] || { export GOTMPDIR=/tmp TMPDIR=$CHAOS_TMPDIR; }   # the build keeps /tmp: /dev/shm is small
WALPIN_BIN="$tmp/walpin" go test -tags proxy -count="${CHAOS_COUNT:-1}" -v -run "${CHAOS_RUN:-TestChaosBusyTenantsMove/with_draining}" -timeout 30m ./test/proxy
