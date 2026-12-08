#!/usr/bin/env bash
# Inside the dev container: set up both clusters, start a proxy and a runner,
# then move the ramp between 0 and 100 until /tmp/stop exists.
set -euo pipefail
cd "$(dirname "$0")/../.."
. test/lib/cluster.sh
for c in blue green; do
  sql $c "CREATE TABLE items (id bigserial, tenant text NOT NULL, k text NOT NULL, v int NOT NULL, PRIMARY KEY (tenant, k))"
  psql -h $c -U postgres -XqtA -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql >/dev/null
done
# Distinct sequence values on each side.
sql blue "ALTER SEQUENCE items_id_seq INCREMENT 2 RESTART 1"
sql green "ALTER SEQUENCE items_id_seq INCREMENT 2 RESTART 2"
replicate_both_ways items

go build -o /tmp/walpin ./cmd/walpin
export WALPIN_BLUE="host=blue user=postgres dbname=postgres"
export WALPIN_GREEN="host=green user=postgres dbname=postgres"
/tmp/walpin init -store /tmp/pins.db
echo 0 >/tmp/ramp
nohup /tmp/walpin proxy -store /tmp/pins.db -tenants acme -percent-file /tmp/ramp >/tmp/proxy.log 2>&1 &
proxy=$!
nohup /tmp/walpin run -store /tmp/pins.db -interval 200ms >/tmp/runner.log 2>&1 &
nohup bash -c "p=0; while [ ! -e /tmp/stop ]; do sleep 3; p=\$((100-p)); echo \$p >/tmp/ramp.new; mv /tmp/ramp.new /tmp/ramp; kill -HUP $proxy; done" >/tmp/ramp.log 2>&1 &
for _ in $(seq 50); do pg_isready -q -h 127.0.0.1 -p 6432 -U postgres -d acme && exit 0; sleep 0.2; done
cat /tmp/proxy.log >&2
fail "proxy did not start"
