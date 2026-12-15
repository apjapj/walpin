#!/usr/bin/env bash
# Profile one busy tenant: direct, SQLite store on disk, SQLite store in memory.
#   ./run.sh postgres:18 postgres:18 test/proxy/profile.sh
# Env: PROFILE_CLIENTS_LIST (default "4 16"), PROFILE_SECS (default 15).
set -euo pipefail
cd "$(dirname "$0")/../.."
[ -n "${WALPIN_DIRECT:-}" ] || { echo "run this through dev/run.sh or run.sh" >&2; exit 2; }
. test/lib/cluster.sh
for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
done
for c in blue green; do psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null; done
replicate_both_ways customers
out=$(mktemp -d); shm=$(mktemp -d /dev/shm/pins.XXXXXX)
trap 'rm -rf "$out" "$shm"' EXIT
go test -tags proxy -c -o "$out/proxy.test" ./test/proxy
for n in ${PROFILE_CLIENTS_LIST:-4 16 64}; do
  for m in ${PROFILE_MODES:-direct sqlite shm pg}; do
    mkdir -p "$out/$n-$m"
    echo "PHASE start $n $m $(date +%s.%N)"
    PROFILE_DIR="$out/$n-$m" PROFILE_MODE=$m PROFILE_CLIENTS=$n PROFILE_SECS=${PROFILE_SECS:-15} PROFILE_SHM=$shm \
      "$out/proxy.test" -test.run TestProfileBusyTenant -test.v -test.timeout 5m 2>&1 | grep -E "RESULT|FAIL|panic" || true
    echo "PHASE end $n $m $(date +%s.%N)"
  done
done
for n in ${PROFILE_CLIENTS_LIST:-4 16 64}; do
  for m in ${PROFILE_MODES_PROF:-sqlite shm pg}; do
    for p in cpu mutex block; do
      echo "=== PROFILE clients=$n mode=$m $p"
      go tool pprof -top -nodecount=22 "$out/proxy.test" "$out/$n-$m/$m.$p" 2>/dev/null | head -34
    done
  done
done
