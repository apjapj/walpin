# What walpin supports, and what it does not

walpin is early software (version 0.x, no compatibility promise before 1.0). It
has been tested on test hardware with generated load, by its author. It has no
known production deployment. Read this page before relying on it, and
[production readiness](production-readiness.md) for what is still missing.

## Where it fits
- **Planned, supervised moves** of tenants between two PostgreSQL clusters that
  replicate to each other: a major-version upgrade, a region or provider move, a
  canary share on a new version. Someone watches the move and can roll it back.
- **Staging first.** Run it on a copy of real traffic before trusting it with
  real data.

It does not fit unattended, business-critical traffic yet, a sharding tool or a
general pooler.

## What it relies on you for
walpin controls *when* a tenant moves. It does not change what logical
replication can carry. These stay your job:

The last column is what walpin can tell you. All of these helpers only read.

| Area | What applies | Helper |
|---|---|---|
| **DDL** | Not replicated. Apply every schema change to both clusters yourself, in an order that works with old and new application versions | `walpin drift` lists differences in tables, columns, indexes, constraints, sequences, enums and, since 0.43.0, views, functions (by a digest of the body), triggers, extensions (by version) and row-level security with its policies; not roles, grants or settings. Two major versions can print the same view differently; such a difference is reported for a person to judge |
| **Sequences** | Not replicated. Give each cluster a range that cannot collide, or use UUIDs, before any tenant moves | `walpin sequences` prints the SQL for an odd/even split; `walpin check` shows each range and fails on overlap or warns when one is nearly used; it does not change them |
| **Large objects** | Not replicated by logical replication. Do not use them for data that must move | `walpin check` warns on any large object and on `oid` columns (a hint only: an `oid` column need not hold one) |
| **Tables without a key** | Need a primary key or a replica identity, or updates and deletes fail | `walpin check` fails on published tables without either |
| **Replication slots** | A stalled or slow subscriber makes its slot keep WAL on the publisher until the disk fills. Alert on slot lag and WAL size; walpin shows pins waiting but does not manage slots. A subscriber that only falls behind also holds a migration up: a tenant is released when the other cluster has confirmed its last write, so drains wait and `walpin finish` says "not yet" (seen with 512 clients on PostgreSQL 18 and 19, [runbook](runbook-migration.md#6-ending-the-migration)) | `walpin check` reports the WAL each slot retains against `-wal-warn` and `-wal-fail`; one look, not an alert |
| **Constraints across tenants** | A foreign key, unique constraint or transaction that spans tenants cannot be protected | None |
| **Writers that bypass the proxy** | Jobs, admin sessions and migrations tools that connect straight to a cluster are not pinned and can cause conflicts | `walpin check` warns about open connections from roles other than the proxy, runner and replication roles; a job that is not connected at that moment is missed |
| **Conflicting writes** | Active-active writes to one tenant are not supported. walpin keeps each tenant on one side at a time | None |
| **Losing a cluster** | Writes not yet replicated when a cluster dies are lost to the other side | None |
| **Idempotency** | A pin keeps a retry on the same cluster; it does not make a charge or an email idempotent | None |
| **Restarting the proxy** | A proxy that misses its lease (`-lease-ttl`), for example while the pin store is unreachable, is fenced and shuts down. Run it under something that starts it again ([samples](operating.md#running-it-as-a-service)). A restart writes to the pin store and both clusters before it listens, so it is slow when their commits are | None |

## Supported and tested
"Tested" means a repeatable test in this repository or in the `loadlab` test
tooling, run by the author. Version numbers are the ones tested, not a promise.

| Area | Status |
|---|---|
| PostgreSQL 16, 17, 18, 19.0 as blue or green | Migrations under load tested 16→17, 16→18, 17→17, 17→18, 17→19.0, 18→18, 18→19.0, 19.0→19.0 and 19.0→18 (a downgrade): no stale read, with pins. Without pins the same tests see stale reads. PostgreSQL 16 or newer is needed (`origin = none`). Read detection needs 18; older servers count every transaction as a write, which is safe but pins last longer |
| Pin store | In memory (tests), SQLite (one host), PostgreSQL (several hosts). Each tested; see [pin stores](pin-store.md) for what is and is not tested, including one scripted failover |
| Wire protocol | Simple and extended protocol, prepared statements, transactions, rollback, savepoints, errors, eight parallel connections |
| Drivers | pgx, pgJDBC 42.7.15, psycopg 3.3.10, node-postgres 8.23.1, lib/pq 1.12.3, asyncpg 0.30.0, Go `database/sql` with pgx's stdlib driver (`test/drivers/run.sh`). COPY, cancel and pipeline mode where that driver has them |
| Logins and TLS | SCRAM-SHA-256 only; server-side TLS 1.2 or later; a client certificate can be required as well (`-tls-client-ca-file`, since 0.43.0) but does not replace the password; no LDAP or `auth_query` |
| Proxy crash | A dead proxy's in-flight transactions are cleared by the reaper |
| Throughput | About 2,700 transactions a second through the proxy on 4 CPUs in the author's setup, with the PostgreSQL store. Pushed past what two proxies carry, the PostgreSQL store gives slow drains and some sessions closed on a pin store timeout; the SQLite store did not ([production readiness](production-readiness.md#5-performance-and-scale)). Measure your own workload ([proxy](proxy.md#what-limits-the-postgresql-store)) |

**The pin store under load.** Every transaction writes to it. Sharing a busy
disk with the clusters, it has caused client errors (store timeouts, never a
stale read). Give a PostgreSQL pin store its own host or fast disk, and watch its
write latency. Through the proxy, throughput in the tests here was well under
that of the clusters used directly; measure with your own load. Figures are in
the [test plan](test-plan.md).

## Not supported
- Session state: `SET`, temporary tables, SQL `PREPARE`, session advisory locks,
  `WITH HOLD` cursors, sequence state and `LISTEN` do not outlive a transaction
  (the applied settings above excepted).
  See [session state](proxy.md#session-state-is-not-kept).
- Client settings: `search_path` (`currentSchema=`), the timeouts,
  `default_transaction_*` and `application_name` are applied to each of the
  client's transactions, from login and after changes (a change takes effect
  from the next transaction). Other settings at login are refused unless they
  match the server's; other changes after login are reset and reported. See
  [client settings](proxy.md#client-settings).
- Two-phase commit (`PREPARE TRANSACTION`): `walpin check` requires
  `max_prepared_transactions = 0`.
- Read replicas, dynamic routing, more than two clusters.
- Authorisation between tenants: a user can be [limited to listed tenants](proxy.md#limiting-a-user-to-some-tenants)
  at login (`;walpin:` line in the auth file), which stops the wrong tenant
  name being used. It is not row isolation: every statement runs as the proxy's
  role, so a client can still read other tenants' rows.
- Cancel across clusters: open.
- A transaction that cannot start (pin store or cluster unreachable for longer
  than `-begin-wait`, 5s by default) ends the client's session; the client must
  reconnect. Drains hold new transactions instead of refusing them. See
  [Limits](proxy.md#limits).
- `-tenants` (or `WALPIN_TENANTS`) is one string, which Linux limits to
  128 KiB, about 18,000 six-character names; use `-tenants-file` beyond that.
  With `-tenants-file`, SIGHUP rereads the list; with `-tenants`, a new tenant
  needs a proxy restart.
- Client connections are capped per proxy: 1,000 by default
  (`-max-client-conns`), with 100 logging in at once (`-max-pending-logins`).
  A login beyond that is refused with an error message, logged and counted
  (`walpin_proxy_pending_refused_logins_total`): raise the limit to the size of the
  largest pool that may reconnect at once ([proxy](proxy.md#limits)).
- Library use: the Go packages are under `internal/` and cannot be imported.

## Not tested yet
Absence of a test means unknown, not broken. The
[test plan](test-plan.md) lists how each gap would be tested.

- Any real production traffic
- Drivers and frameworks not listed above (Ruby `pg`, Npgsql, Rails, Django, Hibernate, ORMs that use session settings)
- PgBouncer in front of the proxy under heavy load (16 clients behind it, in transaction and in session mode,
  were tested while a migration was ended: [runbook](runbook-migration.md#6-ending-the-migration)); unusual pooler
  settings
- A runner stopped for longer than 10 minutes; long outages of the pin store or the replication link; a network
  partition; a cluster lost during a move
- Thousands of busy tenants (10,000 mostly idle tenants and up to 4,000 open
  connections passed, T5.1 and T5.6), large transactions, large `COPY`, long-running
  transactions during a drain
- Schema changes while tenants move
- Managed services (RDS, Cloud SQL and similar) and their replication limits
- High availability of the proxy itself

## Reading this page
A claim here is either backed by a test named in the repository or marked as
not tested. If you find one that is neither, treat it as a bug in this page and
report it.
