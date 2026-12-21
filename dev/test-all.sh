#!/usr/bin/env bash
# Every check, each against fresh clusters in the dev container.
set -euo pipefail
cd "$(dirname "$0")/.."
dev/check-pgproxy.sh || true # a newer pg-proxy is a notice, never a failure
dev/run.sh sh -c 'test -z "$(gofmt -l *.go cmd internal test)" && go vet ./... && go vet -tags demo ./... && go vet -tags runner ./... && go vet -tags proxy ./...'
dev/run.sh go test -race -count=1 ./...
dev/run.sh test/integration/replication.sh
dev/run.sh test/integration/preflight.sh
dev/run.sh test/demo/run.sh
dev/run.sh examples/quickstart.sh
dev/run.sh test/runner/run.sh
dev/run.sh test/proxy/run.sh
dev/run.sh test/chaos/run.sh
dev/run.sh --pgbouncer test/pgbouncer/smoke.sh
dev/run.sh --pgbouncer test/pgbouncer/guard.sh
dev/run.sh --pgbouncer test/pgbouncer/front.sh
echo "all checks passed"
