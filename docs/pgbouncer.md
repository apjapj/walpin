# PgBouncer (optional)

walpin does not require PgBouncer. Add it if you want connection pooling in
front of each cluster, or a pause for a single-writer switchover.

**Verification status:** the smoke test below passes. It does not run pinning or
replication traffic through the poolers. The proxy combinations are tested as
described under "With the walpin proxy".

## Where it sits

The first picture is for an application that does its own routing. With
`walpin proxy`, do not put a pooler between the proxy and a cluster; see
"With the walpin proxy".

```text
app + pin logic ──┬─► pooler-blue  ─► blue
                  └─► pooler-green ─► green

blue ◄── logical replication (direct, not pooled) ──► green
```

The application decides the cluster, then connects to that cluster's pooler.

| Job | Done by |
|---|---|
| Choosing a tenant's cluster, pinning, release | walpin |
| Sharing server connections | PgBouncer |
| Holding new queries for a switchover | PgBouncer `PAUSE` / `RESUME` |
| Replication | PostgreSQL, over direct connections |

PgBouncer does not pin tenants or compare WAL positions.

## With the walpin proxy
The [proxy](proxy.md) does its own pooling per transaction. Two ways to combine it
with PgBouncer, one that works and one that does not:

```text
apps ─► PgBouncer ─► walpin proxy ─► blue / green        works, tested
walpin proxy ─► PgBouncer (transaction mode) ─► cluster   does not work
```

- **In front:** `test/pgbouncer/front.sh` runs it end to end, with clients logging
  in to PgBouncer with SCRAM and PgBouncer logging in to the proxy over TLS as the
  same user, 20 client connections using prepared
  statements, and no guard locks left behind. The database entry looks like
  [walpin.ini](../deploy/pgbouncer/walpin.ini). Use it when you have far more
  client connections than the proxy should hold.
- **Behind, in transaction mode:** the proxy's guard takes a session-level
  advisory lock and releases it when it returns the connection. PgBouncer may run
  the release on another server connection, so the lock stays held and a later
  fence waits on it until the connection ends. `test/pgbouncer/guard.sh` shows the
  leak. Session pooling avoids that but keeps server connections open after a
  proxy dies, which holds up reaping. Use no pooler between the proxy and a
  cluster.

PgBouncer's [auth_file format](https://www.pgbouncer.org/config.html#authentication-file-format)
is also the proxy's `-auth-file` format, so one file can serve both, except that
the proxy refuses MD5 hashes.

## Ending a migration behind PgBouncer
When the migration ends ([runbook](runbook-migration.md#6-ending-the-migration)), PgBouncer is what gets repointed
from the proxies to the cluster. Tested with 16 clients on PostgreSQL 16, 18 and 19, both stores:

- **Transaction pooling:** after the database entries were changed and PgBouncer reloaded, every client was on the
  cluster and none on the proxies. 18 runs, 775,405 writes, none failed, no stale read.
- **Session pooling:** the reload moved nobody, because a client keeps its server connection. The proxies' client
  gauge showed all 16 clients until the proxies were stopped. The stop ended their sessions (17 writes and 79 reads
  failed in 6 runs); the clients then reconnected through PgBouncer to the cluster. No stale read.

In both modes, stop the proxies only when `walpin_proxy_client_connections` reads 0 on each of them.

### Session pooling without errors
Since 0.46.0 a proxy can [drain](proxy.md#draining-stop-when-the-last-client-has-left), and that gives a
procedure with no failed statement, if the applications reopen their connections from time to time (a connection
pool with a maximum lifetime does):

1. `walpin finish` says yes.
2. Change PgBouncer's database entries to the cluster and `RELOAD`. New server connections now go to the cluster;
   the old ones stay on the proxies.
3. Send `SIGUSR1` to each proxy. It refuses new logins and keeps its clients.
4. Wait. Each client connection that the application closes and reopens lands on the cluster. A proxy stops by
   itself when its last client has left.

Tested with 16 clients whose connections lived about 10 seconds each, PostgreSQL 16, 18 and 19, both stores:
18 runs, 758,184 writes, 2,508 connections reopened, no write or read failed, no stale read, and both proxies
stopped by themselves 7 to 10 seconds after the signal.

An application that never closes its connections stays on the proxy, and the proxy waits for it without limit.
Restart that application, or stop the proxy and accept that its sessions end with an error. Not tested: a
client that closes its connection in the middle of a transaction.

## Try it

```bash
test/pgbouncer/smoke.sh
```

Needs Docker with Compose and network access: it builds an image from
`postgres:18` and installs the `pgbouncer` package. It checks that both poolers
return a WAL position and that `PAUSE` holds new queries until `RESUME`.

Files: [compose overlay](../deploy/compose/compose.pgbouncer.yaml),
[Dockerfile](../deploy/pgbouncer/Dockerfile),
[blue.ini](../deploy/pgbouncer/blue.ini),
[green.ini](../deploy/pgbouncer/green.ini).

**The test configuration is insecure.** `auth_type = any` lets any client
connect and administer the pooler. In real use configure authentication (for
example SCRAM), TLS and `admin_users`.

## Transaction pooling rules
- Run a transaction and the following `SELECT pg_current_wal_lsn()` against the
  same cluster. They may use different server connections: the position is
  cluster-wide, and reading it after commit is at or beyond the commit.
- Session `SET`, `LISTEN`, session advisory locks and temporary tables kept
  across transactions do not work reliably. Use `SET LOCAL` where possible.
- Protocol-level prepared statements need PgBouncer 1.21 or later with
  `max_prepared_statements` above zero.
- Keep subscription connections pointed at PostgreSQL itself.

## PAUSE and busy tenants
`PAUSE <database>` waits for running transactions to finish in transaction mode
and holds new ones. That helps a switchover of a whole database.

It is **not** the missing per-tenant drain step. Held clients are already
connected to one cluster's pooler, so on `RESUME` they still run there. Draining
a tenant needs new transactions held before the cluster is chosen. A pooler
database per tenant would narrow a pause to one tenant, but not change that.

## Single-writer switchover without walpin
If a short pause is acceptable and there is one pooler in front of the writer:
`PAUSE`, wait for the new cluster to catch up, copy sequence values, point the
database entry at the new cluster, `RELOAD`, then `RESUME`.
