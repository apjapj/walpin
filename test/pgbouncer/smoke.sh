#!/usr/bin/env bash
# Optional: queries through both poolers, then PAUSE and RESUME.
# Builds a local image, which downloads the PgBouncer package.
set -euo pipefail
cd "$(dirname "$0")/../.."
if [ -n "${WALPIN_DIRECT:-}" ]; then
  dc() { :; }
  client() { "$@"; }
else
  dc() { docker compose -p walpin-pgb -f deploy/compose/compose.yaml -f deploy/compose/compose.pgbouncer.yaml "$@"; }
  client() { dc exec -T blue "$@"; }
fi
via() { # pooler database statement
  client psql -h "$1" -p 6432 -U postgres -d "$2" -XqtA -v ON_ERROR_STOP=1 -c "$3"
}
fail() { echo "FAIL: $*" >&2; exit 1; }
trap 'dc down -v >/dev/null 2>&1' EXIT

dc up -d --build --wait

for c in blue green; do
  for _ in $(seq 30); do via pooler-$c postgres "SELECT 1" >/dev/null 2>&1 && break; sleep 0.5; done
  lsn=$(via pooler-$c postgres "SELECT pg_current_wal_lsn()")
  [ -n "$lsn" ] || fail "no WAL position through pooler-$c"
  echo "ok: pooler-$c returns WAL position $lsn"
done

via pooler-blue pgbouncer "PAUSE postgres"
rc=0
client timeout 3 psql -h pooler-blue -p 6432 -U postgres -d postgres -XqtAc "SELECT 1" >/dev/null 2>&1 || rc=$?
[ "$rc" = 124 ] || fail "query was not held while paused (exit $rc)"
via pooler-blue pgbouncer "RESUME postgres"
[ "$(via pooler-blue postgres "SELECT 1")" = 1 ] || fail "no service after RESUME"
echo "ok: PAUSE holds new queries and RESUME restores service"
