#!/usr/bin/env bash
# PgBouncer in front of the walpin proxy: apps -> PgBouncer -> proxy -> clusters.
# The proxy runs here, with SCRAM login and TLS on a non-loopback address.
#   dev/run.sh --pgbouncer test/pgbouncer/front.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh --pgbouncer" >&2; exit 2; }
. test/lib/cluster.sh
tmp=$(mktemp -d)
trap 'kill $proxy 2>/dev/null || true; rm -rf "$tmp"' EXIT

for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
  psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null
done
go build -o "$tmp/walpin" ./cmd/walpin
"$tmp/walpin" init -store "$tmp/pins.db"
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=walpin -keyout "$tmp/key.pem" -out "$tmp/cert.pem" 2>/dev/null
printf '"app" "correct-horse"\n' >"$tmp/auth.txt"
"$tmp/walpin" proxy -store "$tmp/pins.db" -tenants acme -listen 0.0.0.0:6432 \
  -blue "host=blue user=postgres dbname=postgres" -green "host=green user=postgres dbname=postgres" \
  -auth-file "$tmp/auth.txt" -tls-cert-file "$tmp/cert.pem" -tls-key-file "$tmp/key.pem" &
proxy=$!

export PGPASSWORD=correct-horse # the test user, see deploy/pgbouncer/walpin-users.txt
via() { psql -h pooler-walpin -p 6432 -U app -d acme -XqtA -v ON_ERROR_STOP=1 "$@"; }
for _ in $(seq 20); do timeout 5 psql -h pooler-walpin -p 6432 -U app -d acme -XqtAc "SELECT 1" >/dev/null 2>&1 && break; sleep 0.5; done
timeout 10 psql -h pooler-walpin -p 6432 -U app -d acme -XqtAc "SELECT 1" >/dev/null || fail "no answer through PgBouncer and the proxy"
echo "ok: PgBouncer logs in to the proxy with SCRAM over TLS"

via -c "INSERT INTO customers VALUES ('acme', 'via pooler')"
[ "$(via -c "BEGIN; UPDATE customers SET address = 'in tx' WHERE tenant = 'acme'; SELECT address FROM customers; COMMIT" | head -1)" = "in tx" ] || fail "transaction"
[ "$(sql blue "SELECT address FROM customers WHERE tenant = 'acme'")" = "in tx" ] || fail "write did not land on blue"
echo "ok: autocommit and transactions reach the pinned cluster"

# Many app connections, prepared statements, few proxy sessions.
pgbench -h pooler-walpin -p 6432 -U app -n -M prepared -c 20 -j 2 -T 3 -f <(echo "SELECT address FROM customers WHERE tenant = 'acme';") acme >"$tmp/bench" 2>&1 \
  || { cat "$tmp/bench"; fail "pgbench through the pooler"; }
grep -q "number of failed transactions: 0" "$tmp/bench" || { cat "$tmp/bench"; fail "pgbench had failures"; }
echo "ok: 20 app connections with prepared statements, no failures"

locks=$(sql blue "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = 2002873456 AND granted")
[ "$locks" = 0 ] || fail "$locks guard locks left behind"
echo "ok: no guard locks left behind"
