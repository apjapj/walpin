#!/usr/bin/env bash
# The proxy against two real clusters, through the PostgreSQL wire protocol.
#   dev/run.sh test/proxy/run.sh
#   dev/run.sh env WALPIN_RUN=TestClientSettings test/proxy/run.sh   # only matching tests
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
go build ${WALPIN_TAGS:+-tags "$WALPIN_TAGS"} -o "$tmp/walpin" ./cmd/walpin
WALPIN_BIN="$tmp/walpin" go test -tags "proxy${WALPIN_TAGS:+ $WALPIN_TAGS}" -count=1 -v -skip 'TestChaos' ${WALPIN_RUN:+-run "$WALPIN_RUN"} ./test/proxy
