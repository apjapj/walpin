#!/usr/bin/env bash
# Client drivers other than pgx through the proxy, while the tenant moves:
# pgJDBC, psycopg, node-postgres, lib/pq, asyncpg and database/sql with pgx.
#   test/drivers/run.sh
# Needs Docker with Compose and curl. Downloads the drivers on first use
# (into .cache/drivers, and lib/pq into the Go module cache).
set -euo pipefail
cd "$(dirname "$0")/../.."
jar=.cache/drivers/postgresql-42.7.15.jar
sha1=b914f940d45e3a661e9faab38b0091f432b65c27
mkdir -p .cache/drivers .cache/home
[ -f $jar ] || curl -fsS -o $jar https://repo1.maven.org/maven2/org/postgresql/postgresql/42.7.15/postgresql-42.7.15.jar
echo "$sha1  $jar" | sha1sum -c --quiet
export WALPIN_UID="$(id -u)" WALPIN_GID="$(id -g)"
dc() { docker compose -p "walpin-drivers-$$" -f deploy/compose/compose.yaml -f deploy/compose/compose.dev.yaml -f test/drivers/compose.yaml "$@"; }
# Relative paths in the overlay are resolved from the first file's directory.
trap 'dc down -v >/dev/null 2>&1' EXIT
dc up -d --wait
dc exec -T dev test/drivers/start.sh
status=0
echo "--- pgJDBC"
dc exec -T jdbc java -cp "$jar" test/drivers/jdbc/DriverTest.java || status=$?
echo "--- psycopg"
py=.cache/drivers/psycopg-3.3.10
[ -d $py ] || dc exec -T python pip install -q --disable-pip-version-check --target $py "psycopg[binary]==3.3.10"
dc exec -T -e PYTHONPATH=/src/$py python python test/drivers/psycopg/driver_test.py || status=$?
echo "--- node-postgres"
js=.cache/drivers/node
dc exec -T node sh -c "mkdir -p $js && cp test/drivers/node/package.json test/drivers/node/package-lock.json $js/ && cd $js && npm ci --silent --no-audit --no-fund" >/dev/null
dc exec -T -e NODE_PATH=/src/$js/node_modules node node test/drivers/node/driver_test.js || status=$?
echo "--- lib/pq"
dc exec -T -w /src/test/drivers/libpq dev go run . || status=$?
echo "--- asyncpg"
ap=.cache/drivers/asyncpg-0.30.0
[ -d $ap ] || dc exec -T python pip install -q --disable-pip-version-check --target $ap "asyncpg==0.30.0"
dc exec -T -e PYTHONPATH=/src/$ap python python test/drivers/asyncpg/driver_test.py || status=$?
echo "--- Go database/sql with pgx stdlib"
dc exec -T dev go run ./test/drivers/pgxstd || status=$?
for name in TimeZone; do
  dc exec -T dev grep -q "setting \"$name\"" /tmp/proxy.log || { echo "FAIL  no warning in the proxy log for $name"; status=1; }
done
echo "--- proxy log (last lines, ramp changes left out)"
dc exec -T dev sh -c 'grep -v " ramp " /tmp/proxy.log | tail -25'
exit $status
