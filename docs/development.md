# Development

## In a container
The host needs Docker with Compose and a checkout. Go, the C compiler and the
PostgreSQL clients live in the image.

```bash
dev/run.sh go test -race ./...
dev/run.sh test/integration/replication.sh
dev/run.sh test/demo/run.sh
dev/run.sh --pgbouncer test/pgbouncer/smoke.sh
```

`dev/test-all.sh` runs every check.

Each run starts two fresh clusters and a third server for the pin store tests and removes them afterwards. The dev
container gets no Docker socket and publishes no ports. Go caches are kept in
`.cache/` in the checkout. The first run builds images, which downloads
`golang:1.26`, `postgres:18` and apt packages.

## On a shared development host
Nothing needs installing beyond Docker. Containers use their own network, so a
PostgreSQL server already on the host is not touched. Run from a checkout owned
by your user. The clusters use trust authentication and are for tests only.

## Directly on a workstation
With the Go version named in `go.mod` installed, the same scripts run without `dev/run.sh`.

## CI
`.github/workflows/test.yml` runs `dev/test-all.sh` and builds the image on
GitHub. It is skipped on other forges.
