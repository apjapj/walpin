#!/usr/bin/env bash
# Chaos tests: a whole migration under load with replication stalls, and proxies
# that disagree about the ramp.
#   dev/run.sh test/chaos/run.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh" >&2; exit 2; }
. test/lib/cluster.sh
for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
done
for c in blue green; do psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null; done
replicate_both_ways customers
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go build -o "$tmp/walpin" ./cmd/walpin
WALPIN_BIN="$tmp/walpin" go test -tags proxy -count=1 -v -run "${WALPIN_RUN:-TestChaos}" -timeout 10m ./test/proxy
