#!/usr/bin/env bash
# Client drivers other than pgx through the proxy, while the tenant moves.
#   test/drivers/run.sh
# Needs Docker with Compose and curl.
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
dc exec -T jdbc java -cp "$jar" test/drivers/jdbc/DriverTest.java || status=$?
for name in TimeZone default_transaction_isolation search_path; do
  dc exec -T dev grep -q "setting \"$name\"" /tmp/proxy.log || { echo "FAIL  no warning in the proxy log for $name"; status=1; }
done
echo "--- proxy log (last lines, ramp changes left out)"
dc exec -T dev sh -c 'grep -v " ramp " /tmp/proxy.log | tail -25'
exit $status
