#!/usr/bin/env bash
# walpin in five minutes, on throwaway clusters: two PostgreSQL servers that
# replicate to each other, a third for the pin store, one runner and one proxy.
# It moves one tenant from blue to green and shows what walpin does on the way.
#
#   dev/run.sh examples/quickstart.sh
#
# Needs only Docker with Compose. Every command below is one you would run on a
# real setup too; the output is checked, so this file is also a test.
set -euo pipefail
cd "$(dirname "$0")/.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh: dev/run.sh examples/quickstart.sh" >&2; exit 2; }
. test/lib/cluster.sh
tmp=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$tmp"' EXIT
say() { printf '\n== %s\n' "$*"; }
run() { printf '$ %s\n' "$*"; "$@"; }
show() { # lines, command...: the first lines of its output
  local n=$1; shift; printf '$ %s\n' "$*"; "$@" >"$tmp/out.txt"; head -n "$n" "$tmp/out.txt"
}
want() { # description, command...: retried for 20 s, since moving a tenant takes a moment
  local what=$1; shift
  for _ in $(seq 100); do if "$@" >/dev/null 2>&1; then echo "ok: $what"; return; fi; sleep 0.2; done
  fail "$what"
}
go build -o "$tmp/walpin" ./cmd/walpin
walpin() { "$tmp/walpin" "$@"; }

say "1. An application table on both clusters, replicated both ways"
for c in blue green; do sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"; done
replicate_both_ways customers
echo "blue and green replicate customers to each other"

say "2. walpin's guard on both clusters"
for c in blue green; do run psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null; done

say "3. The pin store, and the checks"
export WALPIN_STORE_DSN="$WALPIN_TEST_STORE_DSN"
export WALPIN_BLUE="host=blue user=postgres dbname=postgres" WALPIN_GREEN="host=green user=postgres dbname=postgres"
run walpin init
run walpin store version
run walpin sequences
# The demo clusters run as a superuser and have no monitoring: warnings are expected, failures are not.
walpin check >"$tmp/check.txt" 2>&1 || true
grep -c . "$tmp/check.txt" | sed 's/$/ lines of checks; the failures, if any:/'
if grep -E '^(blue|green|both) +FAIL' "$tmp/check.txt"; then fail "walpin check found a failure"; fi
echo "(none)"

say "4. The ramp starts at 0%: every tenant on blue"
run walpin ramp set -note "quick start" 0

say "5. The runner and the proxy"
walpin run -ramp-store -interval 200ms >"$tmp/runner.log" 2>&1 &
walpin proxy -ramp-store -tenants acme,globex -listen 127.0.0.1:6432 >"$tmp/proxy.log" 2>&1 &
app() { psql "host=127.0.0.1 port=6432 user=postgres dbname=$1" -XqtA -v ON_ERROR_STOP=1 -c "$2"; }
want "the proxy answers" app acme "SELECT 1"

say "6. The application writes through the proxy; the tenant is the database name"
run app acme "INSERT INTO customers VALUES ('acme', '1 Blue Street')"
[ "$(sql blue "SELECT address FROM customers WHERE tenant = 'acme'")" = "1 Blue Street" ] || fail "the write did not go to blue"
echo "ok: the row was written on blue"
show 12 walpin status

say "7. Move everything to green"
run walpin ramp set -note "cut over" 100
echo "acme wrote on blue a moment ago, so it stays pinned to blue until green has that write."
want "the proxy follows the new ramp (within a second)" grep -q "ramp now 100%" "$tmp/proxy.log"
want "acme's pin on blue is released once green has caught up" sh -c "! '$tmp/walpin' status | grep -q '^acme'"
run app acme "UPDATE customers SET address = '2 Green Road' WHERE tenant = 'acme'"
show 12 walpin status
grep -Eq '^acme +green' "$tmp/out.txt" || fail "acme's write did not go to green"
echo "ok: acme now writes on green"
[ "$(app acme "SELECT address FROM customers WHERE tenant = 'acme'")" = "2 Green Road" ] || fail "the application did not read its own write"
echo "ok: the application read its own write"
want "blue received the row by replication" \
  sh -c "[ \"\$(psql -h blue -U postgres -XqtAc \"SELECT address FROM customers WHERE tenant = 'acme'\")\" = '2 Green Road' ]"

say "8. Going back is the same step"
run walpin ramp set -note "back to blue" 0
show 5 walpin ramp history
echo
echo "quick start: passed"
