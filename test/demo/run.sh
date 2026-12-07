#!/usr/bin/env bash
# Demonstrates use cases 1 and 4: a stale read during a tenant move, and a lag
# spike outlasting a time-based pin. Needs Docker and Go.
set -euo pipefail
cd "$(dirname "$0")/../.."
PROJECT=walpin-demo
. test/lib/cluster.sh
trap 'dc down -v >/dev/null 2>&1' EXIT

dc up -d --wait
for c in blue green; do
  sql $c "CREATE TABLE customers (tenant text PRIMARY KEY, address text NOT NULL)"
done
sql blue "INSERT INTO customers VALUES ('acme', '1 Old Street')"
replicate_both_ways customers

WALPIN_PROJECT=$PROJECT go test -tags demo -count=1 -v ./test/demo
