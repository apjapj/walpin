# Proxy

`walpin proxy` speaks the PostgreSQL protocol, so an application connects to it
like to a database. For each transaction it picks the cluster that owns the
tenant's pin, runs the transaction there, and records where the transaction
ended. The [runner](runner.md) releases the pin once the other cluster has caught
up, so a tenant moved from blue to green reads its own writes at every step.

It is built on [DataDog/pg-proxy](https://github.com/DataDog/pg-proxy)
(Apache-2.0), pinned to a commit because the library has no releases.

## Use
```bash
walpin init -store /var/lib/walpin/pins.db
WALPIN_BLUE='host=blue user=app dbname=app' \
WALPIN_GREEN='host=green user=app dbname=app' \
  walpin proxy -store /var/lib/walpin/pins.db -tenants acme,globex -percent 10
```
Clients connect with the **tenant as the database name**:
`postgres://app@127.0.0.1:6432/acme`. Both clusters hold the same database; the
tenant name only selects the pin.

Without `-auth-file` the proxy is in trust mode: loopback only, and a client must
connect as the role in the connection strings. For anything else, add users and
TLS:

```bash
walpin proxy -store /var/lib/walpin/pins.db -tenants acme,globex \
  -listen 0.0.0.0:6432 -auth-file /etc/walpin/users.txt \
  -tls-cert-file /etc/walpin/cert.pem -tls-key-file /etc/walpin/key.pem
```

| Flag | Default | Meaning |
|---|---|---|
| `-store` | `$WALPIN_STORE` | SQLite pin store file; run the runner on the same one |
| `-store-dsn` | `$WALPIN_STORE_DSN` | [PostgreSQL pin store](pin-store.md), instead of `-store` |
| `-store-timeout` | 5s | Longest one call to the PostgreSQL store may take |
| `-blue`, `-green` | `$WALPIN_BLUE`, `$WALPIN_GREEN` | Connection strings |
| `-tenants` | `$WALPIN_TENANTS` | Names clients may connect to. Others are refused |
| `-percent` | 0 | Share of unpinned tenants sent to green |
| `-percent-file` | none | A file holding the percentage, and optionally tenants fixed to a cluster, instead of `-percent`; reread on `SIGHUP`, see below |
| `-shutdown-timeout` | 30s | On `SIGTERM`, how long transactions in flight may finish before the proxy exits anyway |
| `-migration-id` | `default` | Seed that spreads tenants over the ramp |
| `-min-hold` | 0 | Minimum pin time. The runner must use the same value |
| `-listen` | `127.0.0.1:6432` | `host:port`. Anything but loopback needs `-auth-file` and TLS |
| `-auth-file` | `$WALPIN_AUTH_FILE` | Client logins, see below |
| `-tls-cert-file`, `-tls-key-file` | none | Server certificate and key (PEM). Setting them makes TLS mandatory |
| `-lease-ttl` | 10s | How long a heartbeat keeps the proxy alive |
| `-allow-ignored-settings` | off | Warn instead of refusing, see [settings](#settings-the-proxy-cannot-apply) |

## What it does per transaction
1. When a transaction starts, `Begin` in the pin store: an unpinned tenant goes
   where the ramp says, a pinned one stays where its pin is.
2. It borrows a connection from that cluster's pool.
3. When the transaction ends and the connection is returned, it reads the
   cluster's WAL position and stores it with the pin. Replication has to confirm
   that position before the pin goes. A read-only transaction stores nothing new
   (see [Reads and writes](#reads-and-writes)).
4. If the position cannot be read or stored, the record stays, the tenant stays
   pinned, and the proxy retries until it succeeds. When stopping, it tries once
   more; what is left is cleared by the reaper.

Autocommit statements are transactions of one statement. Prepared statements,
cancel and the extended protocol are handled by the library; the tests cover
both the simple and extended protocols, with pgx and with pgJDBC
(`test/drivers/run.sh`).

## Logins and TLS
`-auth-file` uses [PgBouncer's auth_file format](https://www.pgbouncer.org/config.html#authentication-file-format),
so one file can serve both:

```text
"app"    "plain-text password"
"report" "SCRAM-SHA-256$4096:salt$storedkey:serverkey"
```
Fields are in double quotes (write a quote inside as two), lines starting with `;`
are comments, and anything after the second field is ignored. Plain-text
passwords are turned into SCRAM verifiers at start; a SCRAM secret copied from
`pg_authid` is used as it is. **MD5 hashes are refused.** Clients log in with
SCRAM-SHA-256, which every current driver supports.

These are logins to the proxy and have nothing to do with the roles on the
clusters: the proxy always connects to them as the role in `-blue` and `-green`.
Every user may connect to every tenant, so the tenant name selects a pin and is
not an access boundary; rows are not isolated by it.

TLS is server-side only: no client certificates. It needs TLS 1.2 or later.
Traffic from the proxy to the clusters is set by the connection strings, for
example `sslmode=verify-full` and `sslrootcert=...`.

**Changing users:** edit the file and send the proxy `SIGHUP`; the log says
`users reloaded: 2`. New logins follow the new file. Connections already open
stay, including those of a removed user: restart the proxy to cut them off. A
file that is missing, empty or invalid changes nothing, and the log says so.
Replace the file whole (write a temporary file, then rename it).

A bad configuration stops the proxy at start: a non-loopback address without
logins or without TLS, an MD5 hash, an unreadable certificate.

## Dying safely
At start the proxy registers its holder on both clusters and sends a heartbeat
every third of `-lease-ttl` (default 10s). While it has a connection checked out
it holds `walpin.enter` on that cluster, which covers autocommit statements
too, and it calls `walpin.leave` when the connection goes back.

If the proxy dies, its lease runs out and the [runner](runner.md) condemns it,
fences it on both clusters, and clears its records. The fence waits for every
connection that still holds the guard, so a transaction that is running or
committing is finished first, and the pin is recorded at a position after it.
Nothing from the dead proxy can start afterwards: the store and the clusters
both refuse it. If the store condemns a proxy that is still alive, for example
after a long pause, it reports that and exits. It does the same if a cluster
refuses it as fenced or not registered.

Give the proxy and the runner separate roles ([reaper](reaper.md#roles)).
Install [guard.sql](../deploy/sql/guard.sql) on both clusters first, and run the
runner next to the proxy, or no one reaps it. The guard costs two small
statements per checkout, one at each end. Their cost has not been measured on
its own (it is part of the figures under [Cost](#cost)); measure your own
workload before relying on the proxy for latency-sensitive work.

## With PgBouncer
- **In front of the proxy** works and is tested (`test/pgbouncer/front.sh`):
  apps connect to PgBouncer, which holds many client connections on a few proxy
  sessions. Point the database entry at the proxy, give PgBouncer
  and the proxy the same user in their auth files, and set
  `server_tls_sslmode = require`; PgBouncer then logs in with SCRAM over TLS. The proxy already pools per transaction, so this only
  helps with very many client connections. See [PgBouncer](pgbouncer.md).
- **Between the proxy and a cluster does not work in transaction mode.** The
  guard is a session-level lock, and the pooler can run the release on another
  server connection and leave the lock held for good
  (`test/pgbouncer/guard.sh` shows it). Session pooling keeps server connections
  open after a proxy dies, which holds up reaping. Use no pooler there: the proxy
  already pools.

## Stopping
`SIGTERM` or `SIGINT` stops the listener at once. Each open connection finishes
its transaction, if it is in one, and is then told to reconnect (SQLSTATE 57P01,
"session has been terminated"); idle connections get that at once. The proxy
exits when the last one is gone. `-shutdown-timeout` bounds the wait: after it the
proxy exits with status 1 and the records of transactions still running stay in
the store, for the [reaper](reaper.md) to clear once the lease runs out. Clients
that retry on 57P01 and connect to another proxy lose nothing.

## Changing the ramp
Start with `-percent-file /etc/walpin/ramp` instead of `-percent`. The file holds
one whole number from 0 to 100, for example `25`. To move the ramp, edit the file
and send the proxy `SIGHUP` (`kill -HUP <pid>`); the log says `ramp 25% -> 50%`.
The next transaction of an unpinned tenant uses the new value.

The file can also fix named tenants to a cluster, whatever the percentage says:
```
25
acme = green      # a canary
globex = blue     # a holdout, even at 100%
```
One line is the percentage; every `name = blue` or `name = green` line fixes one
tenant; blank lines and `#` lines are ignored. An override decides only where an
unpinned tenant goes: a pinned tenant still follows its pin, and the runner's
drains follow the same file. A name that is not in `-tenants` is logged as a
probable typo. Removing a line removes the override. Open connections
stay open and pinned tenants stay where they are. A file that is empty, missing
or not a number from 0 to 100 changes nothing, and the log says so. Write the file
as a whole (write a temporary file, then rename it) so a signal never meets half
of it. Giving both `-percent` and `-percent-file` is refused.

## Reads and writes
A transaction counts as a read, and leaves its pin as it was, only if the
cluster's count of WAL records written by that connection did not move while the
proxy had it checked out. The proxy reads the count at checkout and at release
(after `pg_stat_force_next_flush()`), which adds one round trip at each end.
This does not depend on parsing the SQL, so a write hidden in a function or a
`WITH` clause still counts as a write. Anything uncertain counts as a write. A
read that happens to write WAL (for example a page cleanup) is counted as a
write. Work that writes no WAL (temporary tables) is invisible; it is not
replicated either.

## Cost
**The overhead depends mainly on how fast the pin store's disk can sync.** Each
transaction waits for durable writes to the store when it starts and ends.

Each transaction costs the proxy the guard and WAL-count statements at both ends,
the clean-up of the connection, two durable writes to the pin store (shared
between concurrent transactions by group commit), and one extra network hop.

### On one machine
Measured on 0.28.1: an idle 4-core machine with a consumer SATA SSD (about 6 ms
for a synced 4 KB write), with the clusters, the store server and the proxy in
containers on it. One tenant, the same insert transaction, runs of 10 seconds,
two rounds that agreed closely (the second is shown). Mean latency:

| Load | Direct | SQLite store | PostgreSQL store |
|---|---|---|---|
| 1 client, unthrottled | 3.1 ms | 20.3 ms | 12.2 ms |
| 4 clients, unthrottled | 4.1 ms | 31.4 ms | 16.5 ms |
| 4 clients, 50 tps | 3.5 ms | 25.2 ms | 14.0 ms |
| 1 client, 10 tps | 3.7 ms | 24.4 ms | 14.8 ms |
| Throughput, 4 clients unthrottled | 982 tps | 127 tps | 243 tps |

With the SQLite file held in memory instead, in a separate run, the proxy took
6.4 ms with 1 client and 5.6 ms with 4, at 712 tps. That shows where the time
goes. **Do not run it that way:** a crash would lose pins.

The PostgreSQL store had no standby and no network delay, so expect more from it
in a real deployment, above all if commits wait for a synchronous standby. Disks
that sync quickly should help either store; none was tried.

### Across two machines
Measured on 0.28.1 with the SQLite store. The proxy and the load ran on one
machine and blue, limited to one CPU, on another (0.3 ms ping). The insert
transaction was sent straight to blue and through the proxy for one tenant at
50 tps each, while another 48 tps went through the proxy, spread over four
tenants, and blue took 200 tps of background load. Medians over 40 runs of 6
seconds: **2.7 ms direct, 45.9 ms through the proxy.** One run averaged almost 3
seconds, which has not been explained. 0.20.1, measured alternately, gave the
same median (46.0 ms).

Figures published here before 0.28.2 are withdrawn. The benchmark's table grew
from run to run, and its query scanned all of it, which distorted the results.
That includes the claim that 0.28.0 added more than 0.20.1.

Measure your own workload, on the disk that will hold the store.

## Session state is not kept
Transactions from different clients, and different tenants, share server
connections. When a connection is returned, the proxy removes what the
transaction left behind (tested in `test/proxy/session_test.go`):

| A client uses | What happens |
|---|---|
| `SET` | Gone after the transaction. Use `SET LOCAL` |
| Temporary tables | Dropped after the transaction |
| SQL `PREPARE` | Deallocated after the transaction. Use the wire protocol's prepared statements |
| Session advisory locks | Released after the transaction |
| `WITH HOLD` cursors, sequence state (`currval`) | Discarded after the transaction |
| `LISTEN` | Dropped after the transaction: notifications do not arrive. A notification delivered during one ends the session |

An autocommit statement is a transaction of its own.

### Settings the proxy cannot apply
A client's settings do not reach the server. Seen with pgJDBC 42.7.15
(`test/drivers/run.sh`):

**Sent at login: refused** (SQLSTATE `0A000`, naming the setting), for example
`currentSchema=` or `options=-c ...`. `-allow-ignored-settings` lets such
clients in with a warning, and the setting is still not applied.

| Sent at login | |
|---|---|
| `user`, `database`, PG Proxy's own `pg_proxy.*` options | Accepted |
| `client_encoding`, `DateStyle`, `IntervalStyle`, `standard_conforming_strings` | Accepted if they match blue's (`SQL_ASCII` too), else refused. Configure green the same |
| `DateStyle` of `ISO` with another day and month order | **Accepted and not applied**, with a warning: lib/pq always sends `ISO, MDY` |
| `extra_float_digits` of 1 or more | Accepted |
| `application_name` | Accepted and not applied |
| `TimeZone` | **Accepted and not applied**, with a warning if it differs: the server's zone is used in SQL |
| Anything else | Refused |

**Made after login: reset, and only reported.** The proxy cannot block the
statement. This includes `setTransactionIsolation(...)`, after which
transactions run at **the server's default level**, not for example
serializable, and `setSchema(...)`. The log names each setting once per tenant,
and `walpin_proxy_ignored_settings_total` counts it each time a connection is
cleaned. A connection that is closed instead, for example after a failed
cleanup, is not counted. Watch both.

Only these are reported, as reading every setting cost too much: the three
`default_transaction_*`, `search_path`, `TimeZone`, `DateStyle`,
`IntervalStyle`, `client_encoding`, `bytea_output`, `statement_timeout`,
`lock_timeout`, `transaction_timeout`, `idle_in_transaction_session_timeout`,
`synchronous_commit` and `work_mem`. Others are reset without a word.

Set what you need inside each transaction instead: `SET TRANSACTION ISOLATION
LEVEL SERIALIZABLE` as its first statement, and `SET LOCAL` for the rest.
`setReadOnly(true)` works with autocommit off.

**What is still shared:** the wire protocol's prepared statements stay on the
server connection, and another client can read their SQL text in
`pg_prepared_statements`, or run them. Do not put secrets or tenant data as
literals in statement text; send them as parameters. Anything else a client can
do with the proxy's database role, it can also do: the tenant name is not an
access boundary.

The clean-up is one more round trip per transaction; see [Cost](#cost).

## Limits
Early software. Do not put it in front of production data yet.
- Logins are SCRAM-SHA-256 only, from a file read at start and on `SIGHUP`. No
  client certificates, no LDAP or `auth_query`.
- Every user may reach every tenant.
- **Read detection needs PostgreSQL 18** (per-backend WAL counters). On an older
  server every transaction counts as a write: safe, but pins last longer.
- **Reads still cost the pin store two writes.** The in-flight record is made
  before the proxy knows whether the transaction will write. Telling reads apart
  shortens pins; it does not reduce store traffic.
- **A refused `Begin` ends the session.** The library closes the client
  connection when a connection cannot be acquired, for example while a tenant is
  draining.
- With SQLite, one host: the file is local to it. Several hosts need the
  [PostgreSQL store](pin-store.md).
- No read replicas, no dynamic routing.
