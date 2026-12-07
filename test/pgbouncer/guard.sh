#!/usr/bin/env bash
# Shows why a transaction-mode pooler must not sit between the walpin proxy and
# a cluster: the proxy's guard (walpin.enter / walpin.leave) is a session-level
# lock, and a pooler may run leave on a different server connection than enter,
# which leaves the lock held for good.
#   dev/run.sh --pgbouncer test/pgbouncer/guard.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh --pgbouncer" >&2; exit 2; }
fail() { echo "FAIL: $*" >&2; exit 1; }
direct() { psql -h blue -U postgres -XqtA -v ON_ERROR_STOP=1 -c "$1"; }
via() { psql -h pooler-blue -p 6432 -U postgres -d postgres -XqtA -v ON_ERROR_STOP=1 -c "$1"; }
locks="SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = 2002873456 AND granted"

psql -h blue -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null
direct "SELECT walpin.register('POOLED')"
for _ in $(seq 30); do via "SELECT 1" >/dev/null 2>&1 && break; sleep 0.5; done

via "SELECT walpin.enter('POOLED')" >/dev/null                      # takes the pooler's only server connection
via "BEGIN; SELECT pg_sleep(4); COMMIT" >/dev/null 2>&1 &           # keeps that connection busy
sleep 1
via "SELECT walpin.leave('POOLED')" >/dev/null 2>&1 || true         # lands on a second server connection
wait
held=$(direct "$locks")
[ "$held" = 1 ] || fail "expected the lock to be left behind through a transaction-mode pooler, found $held"
echo "ok: through a transaction-mode pooler leave missed its lock, so the guard stayed held"
