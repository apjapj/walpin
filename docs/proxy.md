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
| `-max-conns` | 20 | Most connections to each cluster, shared by all clients. Each cluster must allow this many, plus what else connects |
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
both the simple and extended protocols, with pgx, and with pgJDBC 42.7.15,
psycopg 3.3.10, node-postgres 8.23.1 and lib/pq 1.12.3 (`test/drivers/run.sh`).
While the tenant moves between blue and green, each driver runs prepared
statements, transactions with rollback and savepoints, an error followed by more
work, and eight connections at once; COPY (pgJDBC, psycopg, lib/pq), cancel
(pgJDBC, psycopg, lib/pq) and pipeline mode (psycopg) where the driver has them.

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
**The overhead depends mainly on the disk that holds the pin store.** Each
transaction waits for durable writes to the store when it starts and ends. A
quick test of a disk's synced writes did not predict how it would do (see below),
so measure the proxy on the disk you will use.

Each transaction costs the proxy the guard and WAL-count statements at both ends,
the clean-up of the connection, two durable writes to the pin store (shared
between concurrent transactions by group commit), and one extra network hop.

### On one machine
Measured on 0.28.1: an idle 4-core machine with a consumer SATA SSD (about 6 ms
for a synced 4 KB write by `dd`), with the clusters, the store server and the
proxy in containers on it. One tenant, the same insert transaction, runs of 10 seconds,
two rounds that agreed closely (the second is shown). Mean latency:

| Load | Direct | SQLite store | PostgreSQL store |
|---|---|---|---|
| 1 client, unthrottled | 3.1 ms | 20.3 ms | 12.2 ms |
| 4 clients, unthrottled | 4.1 ms | 31.4 ms | 16.5 ms |
| 4 clients, 50 tps | 3.5 ms | 25.2 ms | 14.0 ms |
| 1 client, 10 tps | 3.7 ms | 24.4 ms | 14.8 ms |
| Throughput, 4 clients unthrottled | 982 tps | 127 tps | 243 tps |

### Which disk
The same machine has a second SATA SSD of another make. `dd` measured a synced
4 KB write at 7.0 ms on it, against 6.0 ms on the first, yet with the SQLite
store on it the proxy did much better. Two rounds agreed closely (the second is
shown). Four clients, the same transaction, runs of 8 seconds:

| Pin store (SQLite) on | 1 client | 4 clients, one tenant | 4 clients, four tenants |
|---|---|---|---|
| First SSD (6.0 ms per synced write) | 53 tps, 19 ms | 120 tps, 33 ms | 119 tps, 34 ms |
| Second SSD (7.0 ms per synced write) | 102 tps, 9.8 ms | 330 tps, 12 ms | 333 tps, 12 ms |
| Held in memory | 167 tps, 6.0 ms | 716 tps, 5.6 ms | 714 tps, 5.6 ms |
| Direct to the database | | 1041 tps, 3.8 ms | |

The number of tenants made no difference: nothing is serialised per tenant. The
in-memory row shows where the time goes. **Do not run it that way:** a crash
would lose pins.

**Check the disk's write cache.** Both SSDs had it switched off (`hdparm -W
/dev/sdX` showed 0), so every write went straight to flash. The SQLite store
made about 6 separate writes, some 65 KB, per transaction on either disk, and a
write took about 3 ms on the first SSD and 1.5 ms on the second, which accounts
for the difference between them. With the cache switched on for the first SSD,
the kernel flushes it when the store syncs, and results were about twice as good:

| First SSD | Cache off | Cache on |
|---|---|---|
| Synced 4 KB write by `dd` | 6.0 ms | 2.0 ms |
| Direct to the database, 4 clients | 1041 tps, 3.8 ms | 2475 tps, 1.6 ms |
| Proxy, 1 client | 53 tps, 19 ms | 114 tps, 8.8 ms |
| Proxy, 4 clients, one tenant | 120 tps, 33 ms | 324 tps, 12.3 ms |

The database itself was 2.4 times faster too. Writing to flash with the cache on
and honouring flushes is the normal way to run a drive, but a drive without
power-loss protection may still lose what it acknowledged if the cache is not
flushed; a power cut was not tested.

With the cache on for both SSDs, the two disks gave about the same results with
either store. Two rounds agreed closely (the second is shown). Runs of 8 seconds;
the 16 clients were spread over four tenants:

| Pin store on | 1 client | 4 clients | 16 clients |
|---|---|---|---|
| SQLite, first SSD | 115 tps, 8.7 ms | 328 tps, 12.2 ms | 948 tps, 16.9 ms |
| SQLite, second SSD | 119 tps, 8.4 ms | 370 tps, 10.8 ms | 1028 tps, 15.6 ms |
| PostgreSQL, first SSD | 121 tps, 8.2 ms | 479 tps, 8.3 ms | 716 tps, 22.3 ms |
| PostgreSQL, second SSD | 113 tps, 8.9 ms | 576 tps, 6.9 ms | 805 tps, 19.9 ms |

Neither store was better throughout: PostgreSQL did better with 4 clients and
SQLite with 16.

### With a standby
The PostgreSQL store with a streaming standby, the primary on the first SSD and
the standby on the second, both containers on the same machine, so with no
network delay. The standby was asynchronous or synchronous
(`synchronous_standby_names`), checked before each run. Three rounds each, in
alternating order, SSD write caches on, 8-second runs, 16 clients spread over
four tenants:

| Clients | Standby asynchronous | Standby synchronous |
|---|---|---|
| 1 | 121 to 122 tps, 8.2 to 8.3 ms | 77 to 98 tps, 10.2 to 13.0 ms |
| 4 | 456 to 460 tps, 8.7 to 8.8 ms | 363 to 365 tps, 10.9 to 11.0 ms |
| 16 | 644 to 671 tps, 23.8 to 24.9 ms | 428 to 553 tps, 28.9 to 37.4 ms |

A synchronous standby cost about 20% of the throughput with 1 and 4 clients,
and 15% to 35% with 16, where the results varied widely. For a standby on
another machine, see [Across two machines](#across-two-machines). With
4 clients the synchronous PostgreSQL store was about as fast as the SQLite store
(363 against 328 to 370 tps); with 16, SQLite was ahead (about 950 to 1030 tps).
No proxy errors were logged.

### Load ceiling
Measured on 0.28.3 on one machine, SSD write caches on, 8-second runs, the
clients spread over four tenants. The PostgreSQL store had an asynchronous
standby; the SQLite store was kept in memory, so it shows the proxy without a
slow disk. Each level started with an emptied table:

| Clients | Direct | PostgreSQL store | SQLite store in memory |
|---|---|---|---|
| 4 | 2452 tps, 1.6 ms | 526 tps, 7.6 ms | 975 tps, 4.1 ms |
| 16 | 7437 tps, 2.2 ms | 665 tps, 24.1 ms | 1474 tps, 10.9 ms |
| 64 | 9748 tps, 6.6 ms | 614 tps, 104 ms | 1625 tps, 39.4 ms |
| 128 | 8948 tps, 14.3 ms | 596 tps, 215 ms | 1606 tps, 79.7 ms |
| 200 | 8769 tps, 22.8 ms | 536 tps, 373 ms | 1598 tps, 125 ms |

Throughput through the proxy stopped rising at about 16 clients, at about 600
to 660 tps with the PostgreSQL store and about 1600 tps with the store in
memory. Above that, more clients only wait longer. No transaction failed and the
proxy logged no errors, even with 200 clients. During a run with 64 clients the
proxy used about 90% of one CPU core.

The limit is not the number of connections to each cluster. With `-max-conns`
at 20, 50, 100 and 200, throughput stayed the same within a few percent at 16,
64 and 200 clients, for both stores. Nor, on that machine, was it the number of
tenants: 64 clients over 1, 4, 16 or 64 tenants gave 496 to 662 tps with the
PostgreSQL store and 1545 to 1583 tps with the store in memory. That machine's
CPUs were the limit; on separate machines, with the store pool raised, the
number of tenants matters a lot (see [What limits the PostgreSQL
store](#what-limits-the-postgresql-store)).

Profiling 0.29.1 showed two things:

- With the PostgreSQL store, the proxy spent most of its waiting time for a
  connection to the store. Its pool had pgx's default size, the larger of 4 and
  the number of CPUs; 8 connections gave about 750 tps against 640 with 4, and
  16, 32 and 64 gave no more.
- About half the proxy's CPU time went to system calls, mostly network writes:
  each client transaction made two store transactions of 10 round trips in all.

0.30.0 changes both. The store pool has at least 8 connections (32 since 0.31.0), unless
`pool_max_conns` in the store's connection string says otherwise, and each store
write is one statement, so a client transaction makes 2 round trips to the store
instead of 10. Same machine, PostgreSQL store, three rounds each in alternating
order, the range shown:

| Clients | 0.29.1 | 0.30.0, store pool 4 | 0.30.0 |
|---|---|---|---|
| 1 | 118 to 120 tps, 8.3 to 8.5 ms | 135 to 138 tps, 7.3 to 7.4 ms | 135 to 137 tps, 7.3 to 7.4 ms |
| 4 | 509 to 515 tps, 7.8 to 7.9 ms | 564 tps, 7.1 ms | 556 to 569 tps, 7.0 to 7.2 ms |
| 16 | 618 to 650 tps, 24.6 to 25.9 ms | 744 to 767 tps, 20.9 to 21.5 ms | 826 to 870 tps, 18.4 to 19.4 ms |
| 64 | 597 to 621 tps, 103 to 107 ms | 728 to 742 tps, 86 to 88 ms | 833 to 862 tps, 74 to 77 ms |

No transaction failed. The proxy also used less CPU for more transactions: with
64 clients, 68% to 72% of a core against 81% to 86%. The middle column shows
what the fewer round trips gave alone; the larger pool adds the rest from 16
clients on.

With 0.29.1 and the larger store pool the machine itself was the limit: its four
cores were about 94% busy, shared by blue, the store server, the proxy and the
load. Through the proxy, each transaction costs much more database work than
direct, since blue runs the guard's statements and the store commits twice. Test
on the machines you will use.

### Failover under load
Measured on 0.28.3. The PostgreSQL store had a synchronous standby, and the
proxy's store DSN named both servers with `target_session_attrs=read-write`.
Sixteen clients over four tenants ran the insert transaction in 1-second
pgbench runs. The primary was killed and the standby promoted 1.2 seconds later.

- No transactions completed for about 3 seconds; clients saw connection errors.
- The proxy kept running and recovered without a restart, logging "end of
  transaction recorded after retrying" for transactions caught by the failover.
- The clients counted 24,495 committed transactions, and blue held exactly
  24,495 rows: none lost, none added.
- Throughput afterwards was higher (about 800 against 530 a second), as the
  promoted server had no synchronous standby of its own.

### Across two machines
Measured on 0.30.0. blue and green, each limited to one CPU unless said
otherwise, ran on one machine and the proxy, its store and the load on another
(0.3 ms ping, both quiet). The insert transaction was sent straight to blue and
through the proxy for one tenant at 50 tps each, while another 48 tps went
through the proxy, spread over four tenants, and blue took 200 tps of background
load. blue's table was emptied before every 6-second run.

An earlier version of this section was measured while the proxy's machine ran a
Linux kernel with a SATA write fault (about 1,700 failed and retried disk
writes per 4 GB) and, in part, while the clusters' machine was busy with other
jobs. Its disk-bound figures were too low and are replaced by those below.

**Latency at 50 tps,** medians through the proxy for one tenant:

| Pin store | direct | through the proxy | four tenants |
|---|---|---|---|
| SQLite (40 runs) | 2.8 ms | 12.6 ms | 13.6 ms |
| PostgreSQL, standby asynchronous (2 x 15 runs) | 2.9 ms | 10.7 ms | 11.4 ms |
| PostgreSQL, standby synchronous (2 x 15 runs) | 2.9 ms | 13.9 ms | 15.0 ms |

The PostgreSQL store's primary ran next to the proxy and its streaming standby
on the clusters' machine. A synchronous standby across the network added about
3.2 ms per transaction. The slowest of the 40 SQLite runs averaged 22 ms; none
failed, and the rounds agreed within about 3%.

**A busy store disk.** With the proxy on a machine whose disk was busy with other
work, the median through the proxy rose to 159 ms and one run averaged 3.0
seconds, while direct stayed at 6.2 ms. Each transaction waits for two synced
store writes; when those are slow, one tenant's transactions queue behind each
other, and in that run the proxy served about 10 of the 50 tps offered. With
the store in memory on the same machine the median was 17.5 ms. This explains a
3-second run seen on 0.28.1. Freezing blue for 1 second raised a run's mean by a
few hundred milliseconds at most, for direct and the proxy alike.

**Full load.** No rate limit, 8-second runs, the clients spread over four
tenants, the store pool at 0.30's default of 8, blue limited to 6 CPUs, four rounds (two with NCQ off and two on, which
made no difference):

| Clients | PostgreSQL, standby synchronous | PostgreSQL, standby asynchronous | SQLite store |
|---|---|---|---|
| 1 | 83 to 84 tps | 109 to 110 tps | 90 to 94 tps |
| 4 | 340 to 342 tps | 416 to 418 tps | 306 to 309 tps |
| 16 | 828 to 843 tps | 1,151 to 1,296 tps | 987 to 1,006 tps |
| 64 | 787 to 832 tps | 1,281 to 1,347 tps | 2,271 to 2,495 tps |

- With a PostgreSQL store, throughput levels off at about 830 tps (synchronous
  standby) and 1,300 tps (asynchronous) whatever blue's CPUs. This was the
  store pool of 8 connections, not the store's disk (next section). With the
  SQLite store, 64 clients were limited by blue: 1,590 tps with
  4 CPUs, 2,460 with 6.
- A synchronous standby on another machine cost 18% to 24% of the throughput
  with 1 and 4 clients, and 34% to 39% with 16 and 64.
- With blue limited to one CPU, every setup stopped at about 340 tps from 4
  clients.

**Failover of that store.** The store DSN listed both hosts with
`target_session_attrs=read-write`. Sixteen clients over four tenants ran the
insert transaction; the store primary was killed and the standby promoted 2.1
seconds later. (This and the next test ran on the faulty kernel above. Their
results concern correctness, not speed, and a repeat on a sound kernel agreed.)

- No transactions completed until the promotion; they resumed within the next
  second. The proxy logged "pin stays, retrying", then "end of transaction
  recorded after retrying", and followed the DSN to the promoted server without
  a restart.
- The clients counted 12,232 committed transactions, and blue held exactly
  12,232 rows: none lost, none added.

**A slow promotion.** Three more failovers, each with a fresh store, promoted
the standby after a random delay: 72, 8 and 110 seconds.

- Nothing committed while the store was down. Clients were refused quickly
  rather than left waiting: each 1-second client run ended in about 0.17
  seconds.
- Twice the outage outlasted the proxy's 60-second lease. Its heartbeat failed
  every 20 seconds, and after the promotion it carried on without a restart.
- Commits resumed within a second of each promotion (0.8, 1.0 and 0.8 s).
  Committed transactions matched blue's rows exactly every time (10,079, 10,882
  and 9,278).

**What clients see while the store is down.** In a repeat with a 20-second wait
before the promotion, each new connection was refused at once with this error,
after which pgbench dropped the client:

```
FATAL:  closing pg-proxy session with err: error linking session to a postgres
conn: tenant "t1": pin store: failed to connect to `user=postgres database=postgres`: ...
```

The proxy's log showed the connection refused by the dead primary, then the
standby refusing TLS and, once reachable, still read-only. After the promotion
transactions resumed; the clients counted 10,711 commits and blue held 10,711
rows.

### What limits the PostgreSQL store
Measured on 0.30.0 with the store primary, blue, green and the proxy and load on
one machine (store 6 CPUs, blue and green 4, proxy and load 4; 16 threads) and
the store's standby on another, 0.3 ms away. 8-second runs, no failed
transaction. The first measurement above blamed the store's disk; these show it
was not.

**The store alone,** with `pgbench` straight at its primary and each iteration
two single-statement commits (the pattern of a proxy transaction's two store
writes). Commits per second at 64 clients: **16,400 to 16,650** with a
synchronous standby and **42,500** with an asynchronous one. That is ten times
what walpin used at its earlier ceilings (830 tps is 1,660 commits a second).

**The store pool.** A proxy transaction holds a store connection for two
commits, so the pool bounds how many are in flight. 4 tenants, 64 clients:

| Store pool | Standby synchronous | Standby asynchronous |
|---|---|---|
| 8 | 809 to 823 tps | 1,150 to 1,241 tps |
| 32 | 1,020 to 1,159 tps | 1,642 to 1,793 tps |
| 64 | 923 tps | 1,190 tps |

Giving the proxy and load 8 CPUs instead of 4 changed nothing.

**Tenants.** Each transaction holds its tenant's pin row through its two
commits, so one tenant's transactions queue behind each other. Pool 32, 64
clients:

| Tenants | Standby synchronous | Standby asynchronous |
|---|---|---|
| 1 | 294 tps (362 at 16 clients) | 461 tps (607 at 16 clients) |
| 4 | 864 tps | 1,556 tps |
| 16 | 2,709 tps | 2,728 tps |
| 64 | 2,478 tps | 2,739 tps |

A single tenant reaches about 360 tps with a synchronous standby (about 610
with an asynchronous one) at best, and falls when more clients pile on. Spread
over 16 or more tenants, the throughput is the same with either standby, about
2,700 tps: the synchronous standby's cost vanishes into the other tenants'
waiting.

**The default pool.** With 16 tenants and 64 clients, a pool of 8 gave 989 tps
(synchronous standby) and 1,609 (asynchronous); a pool of 32 gave 2,709 and
2,728. Sweeping the pool with 64 tenants (64 clients, synchronous): 16 gave
2,155, 32 gave 2,478, 64 gave 2,734 and 128 gave 2,738 to 2,505, so about 32 is
where the plateau begins. With 4 tenants a pool of 64 was worse than 32. 0.31.0
therefore makes 32 the default.

Figures published here before 0.28.2 are withdrawn. The benchmark's table grew
from run to run, and its query scanned all of it, which distorted the results.
That includes the claim that 0.28.0 added more than 0.20.1.

Measure your own workload, on the disk that will hold the store, and keep that
disk free of other heavy work.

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
