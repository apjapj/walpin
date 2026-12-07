# Sourced helpers: two disposable clusters with bidirectional replication.
# The caller sets PROJECT and runs from the repository root.
# With WALPIN_DIRECT set (the dev container), dev/run.sh owns the clusters and
# they are reached over the network.
if [ -n "${WALPIN_DIRECT:-}" ]; then
  dc() { :; }
  sql() { psql -h "$1" -U postgres -XqtA -v ON_ERROR_STOP=1 -c "$2"; }
else
  dc() { docker compose -p "$PROJECT" -f deploy/compose/compose.yaml "$@"; }
  sql() { dc exec -T "$1" psql -U postgres -XqtA -v ON_ERROR_STOP=1 -c "$2"; }
fi
fail() { echo "FAIL: $*" >&2; exit 1; }
ready() { # subscriber
  for _ in $(seq 60); do
    [ "$(sql "$1" "SELECT count(*) FROM pg_subscription_rel WHERE srsubstate <> 'r'")" = 0 ] && return
    sleep 0.5
  done
  fail "initial sync on $1"
}
replicate_both_ways() { # table, already created on both clusters
  for c in blue green; do sql $c "CREATE PUBLICATION walpin FOR TABLE $1"; done
  sql green "CREATE SUBSCRIPTION from_blue CONNECTION 'host=blue user=postgres dbname=postgres' PUBLICATION walpin WITH (origin = none, copy_data = true)"
  ready green
  sql blue "CREATE SUBSCRIPTION from_green CONNECTION 'host=green user=postgres dbname=postgres' PUBLICATION walpin WITH (origin = none, copy_data = false)"
  ready blue
}
