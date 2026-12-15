#!/usr/bin/env bash
# The read-only helpers that cover docs/limits.md, end to end through the
# binary: `walpin check` (keys, large objects, sequences, slot WAL, other
# writers) and `walpin drift`. Run through dev/run.sh.
set -euo pipefail
cd "$(dirname "$0")/../.."
PROJECT=walpin-pf
. test/lib/cluster.sh
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh" >&2; exit 2; }

go build -o /tmp/walpin-pf ./cmd/walpin
W=/tmp/walpin-pf
export WALPIN_BLUE="host=blue user=postgres dbname=postgres" WALPIN_GREEN="host=green user=postgres dbname=postgres"

for c in blue green; do
  sql $c "CREATE TABLE orders (id text PRIMARY KEY, tenant text NOT NULL); CREATE TABLE nokey (a int);
          CREATE SEQUENCE order_no"
done
replicate_both_ways "orders, nokey"
sql blue "SELECT lo_create(0)"
sql blue "CREATE ROLE job LOGIN"

out=$($W check -wal-warn 0 2>&1 || true)
echo "$out"
expect() { grep -Eq "$1" <<<"$out" || fail "check output lacks: $1"; }
expect 'FAIL +published table public.nokey has no primary key'
expect '^blue +warning +1 large objects present'
expect 'FAIL +sequence public.order_no: ranges overlap|warning +sequence public.order_no: declared ranges overlap'
expect 'slot "from_blue" retains'

# A session from a role that is not the proxy.
PGAPPNAME=rogue-job psql -h blue -U job postgres -XqtA -c "SELECT pg_sleep(8)" >/dev/null 2>&1 &
sleep 1
out=$($W check -proxy-role postgres 2>&1 || true)
expect 'warning +role "job" has 1 connections'
out=$($W check -allow-role job 2>&1 || true)
grep -q 'role "job"' <<<"$out" && fail "allowed role still reported"

# Drift: identical, then not.
$W drift >/dev/null || fail "drift reported on identical schemas"
sql green "ALTER TABLE orders ADD COLUMN note text"
set +e
out=$($W drift); rc=$?
set -e
echo "$out"
[ $rc = 1 ] || fail "drift exit code $rc, want 1"
grep -q 'column public.orders.note: only on green' <<<"$out" || fail "drift output lacks the new column"
($W drift -json || true) | grep -q "\"drift\": true" || fail "drift -json"
wait
echo "preflight helpers: passed"
