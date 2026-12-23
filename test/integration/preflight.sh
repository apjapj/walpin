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

# The roles of deploy/sql/roles.sql pass; a runner that is a superuser fails; a proxy role that owns a table warns.
for c in blue green; do psql -h $c -U postgres postgres -Xq -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql -f deploy/sql/roles.sql >/dev/null; done
out=$($W check -proxy-role walpin_proxy -runner-role walpin_runner 2>&1 || true)
echo "$out" | grep -i 'role'
expect 'runner role "walpin_runner" has the grants it needs and no more'
grep -Eq 'role "walpin_(proxy|runner)" (owns|has [A-Z])' <<<"$out" && fail "clean roles reported as owning or having extras"
sql blue "ALTER ROLE walpin_runner SUPERUSER; REVOKE UPDATE ON walpin.store FROM walpin_runner; CREATE TABLE owned_by_proxy (a int PRIMARY KEY); ALTER TABLE owned_by_proxy OWNER TO walpin_proxy; ALTER ROLE walpin_proxy CREATEDB"
out=$($W check -proxy-role walpin_proxy -runner-role walpin_runner 2>&1 || true)
echo "$out" | grep -i 'role'
expect '^blue +FAIL +runner role "walpin_runner" is or can become a superuser'
expect '^blue +warning +proxy role "walpin_proxy" owns 1 objects in this database \(owned_by_proxy\)'
expect '^blue +warning +proxy role "walpin_proxy" has CREATEDB'
sql blue "ALTER ROLE walpin_runner NOSUPERUSER"
out=$($W check -runner-role walpin_runner 2>&1 || true)
expect '^blue +FAIL +runner role "walpin_runner" lacks UPDATE on walpin.store'
out=$($W check -runner-role no_such_role 2>&1 || true)
expect 'FAIL +runner role "no_such_role" does not exist'
# cleanup.sql refuses while the proxy role owns a table, and works once it does not.
psql -h blue -U postgres postgres -Xq -v ON_ERROR_STOP=1 -f deploy/sql/cleanup.sql >/dev/null 2>/tmp/cleanup.err && fail "cleanup.sql dropped a role that owns a table"
grep -q 'owns 1 objects' /tmp/cleanup.err || fail "cleanup.sql did not say why: $(cat /tmp/cleanup.err)"
[ "$(sql blue "SELECT count(*) FROM pg_namespace WHERE nspname = 'walpin'")" = 1 ] || fail "cleanup.sql dropped the schema although it refused"
sql blue "DROP TABLE owned_by_proxy"
sql blue "CREATE TABLE granted (a int PRIMARY KEY); GRANT SELECT ON granted TO walpin_proxy"
psql -h blue -U postgres postgres -Xq -v ON_ERROR_STOP=1 -f deploy/sql/cleanup.sql >/dev/null 2>&1 || fail "cleanup.sql failed on a role with grants only"
[ "$(sql blue "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'walpin%'")$(sql blue "SELECT count(*) FROM pg_namespace WHERE nspname = 'walpin'")" = 00 ] || fail "cleanup.sql left a role or the schema"
psql -h blue -U postgres postgres -Xq -v ON_ERROR_STOP=1 -f deploy/sql/cleanup.sql >/dev/null 2>&1 || fail "cleanup.sql failed the second time"
sql blue "DROP TABLE granted"
for c in blue green; do psql -h $c -U postgres postgres -Xq -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql -f deploy/sql/roles.sql >/dev/null; done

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
