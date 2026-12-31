#!/usr/bin/env bash
# Checks the assumption walpin relies on: once a slot's confirmed_flush_lsn
# reaches a commit's WAL position, the row is visible on the other cluster.
set -euo pipefail
cd "$(dirname "$0")/../.."
PROJECT=walpin-it
. test/lib/cluster.sh
trap 'dc down -v >/dev/null 2>&1' EXIT

dc up -d --wait

for c in blue green; do
  sql $c "CREATE TABLE orders (id text PRIMARY KEY, tenant text NOT NULL)"
done
sql blue "INSERT INTO orders VALUES ('seed', 'acme')"
replicate_both_ways orders

confirmed() { # publisher slot lsn
  [ "$(sql "$1" "SELECT confirmed_flush_lsn >= '$3'::pg_lsn FROM pg_replication_slots WHERE slot_name = '$2'")" = t ]
}
wait_confirmed() {
  for _ in $(seq 120); do confirmed "$@" && return; sleep 0.25; done
  fail "$2 never reached $3"
}
count() { sql "$1" "SELECT count(*) FROM orders WHERE id = '$2'"; }

check() { # source target slot prefix
  for i in $(seq 25); do
    sql "$1" "INSERT INTO orders VALUES ('$4-$i', 'acme')"
    lsn=$(sql "$1" "SELECT pg_current_wal_lsn()")
    wait_confirmed "$1" "$3" "$lsn"
    [ "$(count "$2" "$4-$i")" = 1 ] || fail "$4-$i confirmed but not visible on $2"
  done
  echo "ok: $1 -> $2, 25 writes visible once confirmed"
}
check blue green from_blue b
check green blue from_green g

sql green "ALTER SUBSCRIPTION from_blue DISABLE"
for _ in $(seq 60); do
  [ "$(sql blue "SELECT active FROM pg_replication_slots WHERE slot_name = 'from_blue'")" = f ] && break
  sleep 0.5
done
sql blue "INSERT INTO orders VALUES ('stalled', 'acme')"
lsn=$(sql blue "SELECT pg_current_wal_lsn()")
sleep 3
confirmed blue from_blue "$lsn" && fail "slot confirmed a write while apply was stopped"
sql green "ALTER SUBSCRIPTION from_blue ENABLE"
wait_confirmed blue from_blue "$lsn"
[ "$(count green stalled)" = 1 ] || fail "stalled write missing after resume"
echo "ok: stalled apply holds the position until resumed"

[ "$(sql blue "SELECT count(*) FROM orders")" = 52 ] || fail "blue row count"
[ "$(sql green "SELECT count(*) FROM orders")" = 52 ] || fail "green row count"
for c in blue green; do
  # The sync error counter is one column up to PostgreSQL 18 and more than one from 19: add up whatever is there.
  errs=$(sql $c "SELECT coalesce(sum(e.value::bigint), 0) FROM pg_stat_subscription_stats s, jsonb_each_text(to_jsonb(s)) e WHERE e.key LIKE '%error_count'")
  [ "$errs" = 0 ] || fail "$c has $errs replication errors"
done
echo "ok: both clusters converged with no replication errors"
