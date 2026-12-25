# walpin

<img src="docs/mascot/mascot.svg" alt="Walt the walrus, holding two safety pins between a blue and a green iceberg" width="240">

LSN-released database pins for gradual PostgreSQL migrations and blue/green splits.

<img src="docs/animation/walpin.gif" alt="An animation: walpin sits between an app and two databases, moves tenants from blue to green a few at a time, pins a tenant to blue after a write, and lifts the pin once green has caught up" width="720">

**Version 0.47.0. Working proxy with the dead-proxy guard, SCRAM login and TLS. Early software, not yet for production use: see the [limits](docs/limits.md).**

## The problem
With two writable clusters replicating to each other, moving a tenant before its
latest writes have arrived causes stale reads and conflicting writes. walpin
pins a tenant to one cluster until the other has confirmed those writes.

The idea follows LinkedIn Engineering's
["The Database Pin"](https://www.linkedin.com/blog/engineering/infrastructure/the-database-pin-zero-downtime-database-migrations-with-strong-read-after-write-consistency),
with release based on replication position instead of a time-to-live.

The proxy is built on Datadog's open-source [pg-proxy](https://github.com/DataDog/pg-proxy)
(Apache-2.0). walpin is an independent project, not affiliated with or endorsed by Datadog.

## What it is for
- A saved change that seems to vanish because its tenant moved before replication did
- A lag spike that outlasts a time-based pin
- App hosts that disagree about a migration ramp and write one tenant on both sides
- Moving to a new Postgres version, region or provider a few tenants at a time

Try the first two with `test/demo/run.sh` ([walkthrough](docs/demo.md)).
[Use cases](docs/use-cases.md) lists what is demonstrated, what is not yet,
and when you do not need walpin.

**Busy tenants** may never reach a quiet moment for an ordinary release.
A drain briefly holds their new transactions so they can move, and gives
up after a timeout. `walpin run -drain-after 30s` drains busy tenants
automatically ([runner](docs/runner.md)).

## Going back
A move is not one way. Set the ramp back to 0 (or give a tenant an override) and
each tenant returns to the other cluster once that cluster has its writes: the
same pin and release rules apply in both directions. Use it to roll back a bad
upgrade, or to keep the old cluster as the way out while a new PostgreSQL major
version proves itself. Tested under load with no stale read: ramp 0, 100, 0, and
upgrades from PostgreSQL 16, 17, 18 and 19 and a **downgrade** (19 to 18); the
[limits](docs/limits.md) list the pairs. See the [limits](docs/limits.md): replication
carries data, not features that exist only in the newer version, so keep both
clusters' schemas compatible while you may still go back.

## Before you rely on it
On one 24-core test host, 100,000 mostly idle tenants passed, and a multi-table
application workload passed with up to 4,000 client connections
([results](docs/test-plan.md#results)). That is generated load, not production.

walpin has no known production deployment. [Limits](docs/limits.md) says what is
supported, tested and not, and what stays your job (DDL, sequences, slot
growth). [Production readiness](docs/production-readiness.md) lists what is
missing, and the [test plan](docs/test-plan.md) how to close each gap.

**Set `-begin-wait`.** When the pin store or a cluster fails for a moment (a
failover), the proxy retries a transaction for `-begin-wait` (default 5s, enough
for about 3s in the tests); past it the client's session ends. Set it above your
longest failover and below `-lease-ttl`, and measure it on your setup: see
[choosing `-begin-wait`](docs/proxy.md#choosing--begin-wait) and the
[failover runbook](docs/runbook-failover.md).

## When to use something else
walpin is not a sharding tool or a general pooler, and it does not support
session state ([limits](docs/proxy.md#session-state-is-not-kept)). For
sharding, look at [PgDog](https://github.com/pgdogdev/pgdog) (AGPL-3.0). Its
documented cutover moves a whole database at once, pausing queries while the
destination catches up, and was marked experimental when read in December 2026.
walpin instead moves tenants a few at a time between two clusters that both take
writes. The two have not been tested against each other.

## Status

| Component | State |
|---|---|
| Ramp assignment | Working |
| Pin store | In memory, SQLite (one host), or PostgreSQL (several hosts) |
| LSN parsing | Working |
| Single release pass | Working |
| Tenant drain | Working, across processes and hosts with a shared store |
| Reaper for dead proxies | Working |
| Runner (`walpin run`): release and reap on a timer | Working |
| Stale-read and lag demo | Working |
| Replication assumption test | Working |
| Automatic draining of busy tenants (`walpin run -drain-after`) | Working |
| Multi-host pin store (PostgreSQL) | New; run across hosts, one synchronous failover tested; out-of-date server refusal tried under load, on one host. Since 0.44.0 a transaction no longer updates a shared row, and a long transaction on the store server no longer slows it ([measurements](docs/design-inflight-records.md)) |
| Watching a migration (`walpin progress`, `walpin top`) | Working; see [operating](docs/operating.md) |
| Ending a migration (`walpin finish`) | Working; see the [migration runbook](docs/runbook-migration.md#6-ending-the-migration) |
| Draining a proxy (`SIGUSR1`: no new logins, stops when the last client has left) | New in 0.46.0; see [proxy](docs/proxy.md#draining-stop-when-the-last-client-has-left) |
| A token for `/metrics` (`-metrics-token-file`) | New in 0.46.0; plain HTTP, see [operating](docs/operating.md#metrics) |
| Preflight check (keys, large objects, sequences, slot WAL, bypassing writers), schema drift, status command, Prometheus metrics (including pin store timings and replication slot backlog) | Working; see [operating](docs/operating.md) |
| Adding or removing tenants without a restart (`-tenants-file`, `SIGHUP`) | Working |
| Sample systemd units and Compose file that restart a fenced proxy | Samples to adapt, not a full deployment |
| Chaos tests: a full migration under load with stalls | Working |
| Routing proxy (`walpin proxy`) | Pins, routes per transaction, guarded against dying, SCRAM login and TLS; see [proxy](docs/proxy.md) |

## Quick start
With Docker and Compose, and nothing else installed:

```bash
dev/run.sh examples/quickstart.sh
```

It starts two PostgreSQL clusters that replicate to each other and a third for the pin store, then
walks through a migration of one tenant, printing each command and what it returned
([the script](examples/quickstart.sh)):

1. An application table on both clusters, replicated both ways.
2. The guard, `walpin init`, `walpin store version`, `walpin sequences` and `walpin check`.
3. A ramp at 0 %, a runner and a proxy.
4. A write through the proxy, which lands on blue and pins the tenant there.
5. The ramp to 100 %: the tenant stays on blue until green has its write, then its next write
   goes to green, the application reads it back, and blue receives it by replication.
6. The ramp back to 0 %, and the history of the three changes.

It takes about a minute after the images are there (`postgres:18` and the dev image, which is
built on first use), removes everything afterwards, and fails if any step does not do what it
says; it runs with the other checks in `dev/test-all.sh`. It is a superuser on throwaway
servers: [Running it](#running-it) below is the real setup.

To work on walpin itself you need the Go version named in `go.mod`, or the dev container:

```bash
go test ./...
go run ./cmd/walpin -version
test/integration/replication.sh
test/demo/run.sh
```

## Running it
You need two PostgreSQL clusters replicating to each other
([how](docs/examples.md)). Below, the database is `app`; the examples use
`postgres`, so put your database's name in their connection strings.

**1. On both clusters**, as a superuser, install the guard and create walpin's two
roles:
```bash
psql -d app -v ON_ERROR_STOP=1 -f deploy/sql/guard.sql -f deploy/sql/roles.sql
```
Add `-h` for each cluster. Set a password for `walpin_proxy` and `walpin_runner`,
and grant `walpin_proxy` what your application needs, for example:
```sql
GRANT SELECT, INSERT, UPDATE, DELETE ON orders TO walpin_proxy;
```

**2. Create the pin store and check the setup:**
```bash
export WALPIN_STORE=/var/lib/walpin/pins.db
export WALPIN_BLUE='host=blue user=walpin_runner dbname=app'
export WALPIN_GREEN='host=green user=walpin_runner dbname=app'
walpin init
walpin check -proxy-role walpin_proxy -runner-role walpin_runner
```

**3. Start the runner**, with those settings:
```bash
walpin run
```

**4. Start the proxy** in another shell, with its own role:
```bash
export WALPIN_STORE=/var/lib/walpin/pins.db
export WALPIN_BLUE='host=blue user=walpin_proxy dbname=app'
export WALPIN_GREEN='host=green user=walpin_proxy dbname=app'
walpin proxy -tenants acme,globex -percent 10
```
Give passwords in a `.pgpass` file or `PGPASSWORD`, not on a command line.
Applications connect to `127.0.0.1:6432` as `walpin_proxy`, with the tenant as the
database name: `psql 'host=127.0.0.1 port=6432 user=walpin_proxy dbname=acme'`.
Anything beyond loopback needs logins and TLS. See [proxy](docs/proxy.md) and
[runner](docs/runner.md).

walpin is a command-line tool. Its Go packages are under `internal/` and cannot
be imported by other modules.

Building needs CGO and a C compiler, because the proxy's SQL parser is C:

```bash
CGO_ENABLED=1 go build ./cmd/walpin
```

Or build a container image; no image is published yet:

```bash
docker build -f deploy/walpin/Dockerfile -t walpin .
docker run --rm walpin -version
```
The image runs as user 10001 with `walpin` as its entry point. Keep a SQLite pin
store on a volume at `/var/lib/walpin`. The proxy listens on the container's own
loopback unless you give `-listen 0.0.0.0:6432` with logins and TLS, see
[proxy](docs/proxy.md). Mounted certificate and auth files must be readable by
that user.

## Development in a container
To keep Go and PostgreSQL tools off the host, use
`dev/run.sh go test ./...`. It needs only Docker with Compose. See
[development](docs/development.md).

`test/drivers/run.sh` runs pgJDBC, psycopg, node-postgres and lib/pq through the
proxy; it also needs curl, and downloads the drivers on first use.

## Optional: PgBouncer
walpin works without it. With `walpin proxy`, PgBouncer may sit **in front of**
the proxy (applications, PgBouncer, walpin, clusters), never between the proxy and
a cluster. The repository also has an overlay with a pooler in front of each
cluster, with a smoke test for queries and `PAUSE`/`RESUME`; it is not for use
behind `walpin proxy`. See [PgBouncer](docs/pgbouncer.md).

## Upgrading from 0.43

With the SQLite store, replace the binaries. With the PostgreSQL store, 0.44 changes the store's schema:

1. `walpin store upgrade -store-dsn ...` with the 0.44 binary (`-dry-run` shows the steps first).
2. Replace the runners at once: a 0.43 runner is refused by the upgraded store, and tenants stay pinned until a 0.44 runner runs.
3. Replace the proxies one by one. Proxies of 0.43 and 0.44 can share the store meanwhile.

There is no way back to 0.43 once the store is upgraded. Details and what was tested: [pin stores](docs/pin-store.md#upgrading).

## Documentation
- [Design](docs/design.md)
- [Use cases](docs/use-cases.md)
- [Limits: what is and is not supported](docs/limits.md)
- [Next steps and ideas](docs/next-steps.md)
- [Production readiness checklist](docs/production-readiness.md)
- [Test plan](docs/test-plan.md)
- [Examples](docs/examples.md)
- [Demo](docs/demo.md)
- [Pin stores](docs/pin-store.md)
- [Reaper](docs/reaper.md)
- [Runner](docs/runner.md)
- [Proxy](docs/proxy.md)
- [What "no downtime" does and does not mean](docs/downtime.md)
- [The pin store under Patroni](docs/patroni.md)
- [The pin store under CloudNativePG](docs/cloudnativepg.md)
- [The pin store under repmgr](docs/repmgr.md)
- [The pin store under pg_auto_failover](docs/pg-auto-failover.md)
- [Migration runbook](docs/runbook-migration.md): the order of work from first check to the end
- [Upgrade runbook](docs/runbook-upgrade.md): a new walpin version under a running migration, and 0.43 to 0.44
- [Failover runbook](docs/runbook-failover.md): choosing and rehearsing `-begin-wait`
- [Alert runbook](docs/runbook-alerts.md): what to do when each alert fires, and what was tried
- [Releasing](docs/releasing.md): how a release and the container image are published
- [Operating: check, status, metrics](docs/operating.md)
- [Development](docs/development.md)
- [PgBouncer (optional)](docs/pgbouncer.md)
- [Security](SECURITY.md)
- [Changelog](CHANGELOG.md)

## Licence
[Apache License 2.0](LICENSE). [NOTICE](NOTICE) credits the pg-proxy library
that the proxy is built on.

## Versioning
[Semantic versioning](https://semver.org/), with no compatibility promise before
1.0. The `VERSION` file is the source of truth; every change to behaviour bumps
it and updates the changelog and README. A test checks that both mention it.
