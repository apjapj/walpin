#!/usr/bin/env bash
# The runner against two real clusters: pins are released only once replication
# has confirmed the write, and a dead proxy is reaped. Run it through
#   dev/run.sh test/runner/run.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh" >&2; exit 2; }
. test/lib/cluster.sh

for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
  psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null
done
replicate_both_ways customers

# The command line: init, then one pass over an empty store.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/walpin" ./cmd/walpin
"$tmp/walpin" init -store "$tmp/pins.db"
"$tmp/walpin" run -once -store "$tmp/pins.db" \
  -blue "host=blue user=postgres dbname=postgres" -green "host=green user=postgres dbname=postgres"
! "$tmp/walpin" init -store "$tmp/pins.db" 2>/dev/null || fail "init overwrote an existing store"
echo "ok: command line"

go test -tags runner -count=1 -v ./test/runner
