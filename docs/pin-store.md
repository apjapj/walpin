# Pin stores

| Store | Survives restart | Shared | Use |
|---|---|---|---|
| `pin.Memory` | No | One process | Tests |
| `pin/sqlite` | Yes | Processes on one host | A single proxy host |
| `pin/postgres` | Yes | Several hosts | More than one proxy host |

Every backend must pass `internal/pin/pintest`.

## Which store?

Use **PostgreSQL** if you run more than one proxy host, or if the proxy host must
be replaceable without losing the pins. Use **SQLite** for one proxy host.

- Speed is not the reason to choose. With the 0.30 store pool, the SQLite store
  was as fast as a synchronous PostgreSQL store at 1 to 16 clients and faster at
  64 (see [cost](proxy.md#cost)). The PostgreSQL store pays for its network hop
  and its standby; SQLite pays for sharing one file.
- Where they differ is reach. A SQLite file serves the processes on one host
  only, so the proxy is a single point of failure for the pins. PostgreSQL
  serves several proxies and survives the loss of a host.
- On one host the proxy, runner and heartbeat take turns on the file. Since
  0.31.1 they queue fairly, but a process still waits for the others' commits.
  A write that waits 500 ms is logged (at most every 10 seconds); one that waits
  5 seconds fails. If you see that message, the file is too busy for SQLite.


## SQLite

```go
// Once, by an operator:
err := sqlite.Init(ctx, "/var/lib/walpin/pins.db")
// On every start:
store, err := sqlite.Open(ctx, "/var/lib/walpin/pins.db", time.Second, nil)
```

- `Open` never creates a file. A missing or empty file is an error, because an
  empty store would claim that no tenant is pinned.
- Before `Init`, including after losing a pin file: stop all writers, confirm
  that replication has caught up both ways, and only then initialise.
- Do not restore an old copy of the file. Its pins are out of date.
- Keep it on a local disk. WAL mode does not work on network filesystems.
- Commits use `synchronous=FULL`. Every transaction writes twice, at begin and
  at completion. Writes within one process that arrive while a commit is in
  progress are grouped into one SQLite transaction and share its sync to disk;
  a write returns only once it is durable, and a write that fails is undone
  alone. Other processes still take turns on the file. On a 4-core host (8 clients,
  proxy, one tenant, unthrottled) grouping raised throughput from 476 to 1008
  tps; with the store on tmpfs it was 1075 tps. A single client is unchanged.
- If the store returns an error, do not run the transaction.

## PostgreSQL
Use a server that is neither blue nor green, so that losing or retiring a side
does not take the pins with it. Create a database and a role that owns it, then:

```bash
export WALPIN_STORE_DSN='host=pins.example user=walpin dbname=walpin'
walpin init                 # once; creates the schema walpin_store
walpin proxy -tenants acme -percent 10
```
`-store-dsn` does the same as the variable; keep passwords in the variable, or in
a `.pgpass` file. Give exactly one of a file and a connection string.

- `Open` never creates the schema, for the same reason as with a file. The rules
  for `Init`, restores and schema versions are those of SQLite.
- It refuses to start if `synchronous_commit` or `fsync` is off.
- The pool of store connections has at least 32, or pgx's default (the number of
  CPUs) if that is larger. `pool_max_conns` in the connection string sets it
  exactly. A proxy also keeps one connection for its heartbeat, so that traffic
  cannot delay it. Each proxy holds up to that many connections plus one, so
  check its `max_connections` if you run several proxies. Since 0.48.0 a proxy
  opens all of them at start and keeps them (`-store-min-conns`, default -1:
  as many as the pool allows; 0 opens them when first needed, as before), so
  count the full pool for every proxy from the moment it starts. A connection
  is opened inside the call that needs it and that call waits for it alone, so
  one that is slow to open at the first burst of transactions cost a client
  its whole `-begin-wait`. For the same reason opening one connection, name
  look-up included, is limited to 2 seconds unless the connection string sets
  `connect_timeout`. Each proxy
  transaction makes two store writes, each a single statement; see
  [cost](proxy.md#cost) for what the pool size changes.
- Connect to the server directly or through a pooler, to a primary.
- Times come from the proxies and the runner, so their clocks must be
  synchronised (NTP). Skew changes how long holds, drains and leases last.
  Since 0.43.0 each proxy and runner compares its clock with the store server's: at start it refuses a difference
  beyond `-store-max-clock-skew` (2s), and at every heartbeat it measures again, logs a larger difference once a minute
  and shows it as `walpin_store_clock_skew_seconds`. It does not stop a running proxy for it. Two hosts that each
  pass can still differ from each other by twice the limit. The check compares with the server it reaches, so after a
  store failover it compares with the new server.
- **Give the store WAL files to reuse: `min_wal_size` of 1GB or more** (the default is 80MB). When PostgreSQL has no old WAL
  file to reuse it makes a new one, 16 MB written and synced, and commits wait meanwhile. In the stall rig (800 writes a
  second, one test host) that was one or more transactions of 25 to 37 ms about every 20 s, and 55 to 78 ms with a
  synchronous standby, which does the same on its side. With files kept for reuse the slowest transaction with a standby was
  34 to 46 ms instead of 68 to 79, and without a standby p99.9 fell from about 26 ms to 9 to 16. `walpin check` adds a note
  when the store's value is below 1GB. Do not turn `wal_init_zero` off instead: with a synchronous standby that made every
  commit slower and the proxy fell behind (p99 200 to 250 ms).
- **Keep long transactions off the store server.** A dump, a report or a session left open in a transaction holds a
  snapshot (so does an unread replication slot, or a long query on the store's standby with `hot_standby_feedback`), and while it does vacuum cannot remove the dead versions of the pin rows: the store gets slower for as long as it
  lasts. Each proxy looks for this every 10 seconds, logs it once a minute when a snapshot is older than a minute and shows
  `walpin_store_oldest_snapshot_seconds` and `walpin_store_pins_dead_rows`; `walpin check` prints it; the alert is
  [WalpinStoreSnapshotHeld](runbook-alerts.md#walpinstoresnapshotheld). To see other users' sessions the store's role needs
  `pg_monitor`; without it the figure is 0.
- Transactions of one tenant that end together take turns on its pin row.

**Availability.** If the store cannot be reached, no transaction starts: the
proxies' availability is now the store's. Also:
- A transaction that ends during an outage cannot be recorded at once. The
  proxy retries, waiting up to 5s between attempts, and the tenant stays pinned
  until one succeeds. `walpin_proxy_pending_completions` counts them.
- After an outage longer than `-lease-ttl`, the runner may condemn live proxies
  before they renew. A condemned proxy exits, so run proxies under a supervisor
  that restarts them; the runner then clears its records.
- Every store call is bounded by `-store-timeout` (default 5s), including when a
  network silently drops packets. A new transaction waits that long before it
  is refused.
- A `Begin` that times out may still have been committed by the server. Its
  record then keeps the tenant pinned until that proxy restarts and is reaped.
  This is safe but not retried; `walpin status` shows it as a transaction in
  flight.

**Standby.** A failover to an asynchronous standby can forget recent pins, which
is the stale read walpin exists to prevent. Use synchronous replication, and know
that commits then wait while the only synchronous standby is down. If pins may
have been lost, stop all writers and let replication catch up both ways before
continuing.

walpin does not promote a standby; your tooling does. Stop the old primary before
promoting, or two servers accept pins. Name both servers in the connection string
so that proxies and the runner find the new primary without a restart:

```
host=pins-a,pins-b port=5432,5432 user=walpin dbname=walpin target_session_attrs=read-write connect_timeout=2
```
Keep `connect_timeout` well below `-store-timeout`, so that a dead first server
leaves time to try the second. Without one in the connection string walpin uses
2 seconds (since 0.48.0; before, none).

**Tested so far:** a failover under load with synchronous replication, three
runs on 0.37.1 with the proxy and the store's primary on one host and the
databases and the standby on another. Sixteen clients wrote and read for 45
seconds. The primary was killed and the standby promoted 7 seconds later. No
commit completed for about 8 seconds, then work resumed within a second and the
proxy followed the store to the new primary. In each run 1 to 4 writes and 12 to
15 reads failed, all about 5 seconds after the kill, when the proxy stopped
retrying (it retries for up to 5 seconds, then closes the session). No read was
stale, no proxy restarted, and the primary's rows matched the clients'
acknowledged writes exactly. That was a clean kill.

**A store that stops answering.** Frozen, or with its packets dropped, for 25s:
a few transactions were refused after the store timeout, no read was stale, no
proxy restarted and work resumed. One run of each; longer outages were not tested.

**A returned old primary.**
> **Never let the old primary of the store accept writes again** until it has been
> rebuilt as a standby. Fence it first: stop it, and keep it from starting.

Since 0.26.0 walpin refuses an old primary in the common case, but not in all.
See below. Before 0.26.0, an old primary that came back and accepted writes gave
29 stale reads in one test.

## An out-of-date PostgreSQL store
A promoted standby has a higher PostgreSQL **timeline** than the server it
replaced. The runner records the store's system identifier and timeline in
`walpin.store` on both clusters, and the proxy's guard checks them:

| The transaction was recorded by | Result |
|---|---|
| The newest server recorded | Runs |
| An older one, or another system | Refused; the proxy exits |
| A newer one, not recorded yet | Refused until the runner has recorded it |

A runner that reaches an out-of-date store does nothing.

**After a failover** nothing runs until the runner has recorded the new timeline
on **both** clusters. So:

- The runner must be running, and able to reach both clusters.
- A transaction still open from before the failover delays everything until it
  ends. The runner logs that it is waiting.
- With one cluster down, the other does not serve either.

**After a failover, replication must catch up first.** Before the new timeline
is let run, once no older transaction is left, the runner waits until each
cluster has confirmed everything the other held. Writes that the old server's
proxies made after the promotion are then on both sides, whether or not the new
store knows of them. Until then no transaction starts and no pin is released or
drained. So a broken replication link, or a cluster that is down, keeps the
migration stopped after a store failover until it is repaired. The runner logs
`waiting for replication`. Before 0.40.5, an old server that had not been stopped
gave stale reads this way in a test on PostgreSQL 16, 18 and 19.

How long that takes depends on how far replication is behind, and on whether the
writers stop. In a test with six writers adding about 100 MB a minute to blue,
once the writers stopped at the failover the runner was done in 16 to 19 seconds.
With the writers still running it was still waiting after 6 minutes (PostgreSQL
18 and 19) and after 16 minutes (PostgreSQL 16): green could not apply what blue
produced. No read was stale, but while the runner waits, the proxies on the new
store refuse every session with `pin store failover is not recorded yet`. Before
promoting the store, check that replication is not far behind
(`walpin_release_wait_bytes`) and, if it is, stop or slow the writers. The runner
logs `holding every pin and drain` and then, every minute, `still holding ... how far
behind`, and `walpin_runner_held_seconds` is the time so far (the
`WalpinMigrationHeld` alert). A runner that is killed and started again waits the
same way.

**Not covered:**

- Two standbys promoted from the same point, which can share a timeline.
- A restore from backup: recovery raises the timeline, so old data looks new.
- Pins lost by asynchronous replication.
- A client that releases its own advisory locks: the runner then does not wait
  for that client's transaction.
- The runner checks the server once per pass, and its work may use another
  connection.
- SQLite, which has no timeline.

**Using another store on purpose**, including after `pg_upgrade` or a dump and
restore of the store: it has another system identifier and is refused. Stop all
writers, let replication catch up both ways, then run on both clusters, as a
superuser:

```sql
DELETE FROM walpin.store;
```

**Upgrading to 0.26.0:** stop the proxies and the runner, run
[guard.sql](../deploy/sql/guard.sql) and its grants
([roles.sql](../deploy/sql/roles.sql)) again on both clusters, then start them.
Protection starts when the runner first records the store. A proxy still on an
older version is not checked.

**Tested:** on PostgreSQL 18, one run with a streaming standby promoted by
`pg_promote()`. The proxy kept running across the failover. When the old primary
came back, a new proxy that reached it was refused and exited, a new runner did
nothing, and no refused write reached either cluster.

**Under load:** 12 tenants on two proxies, about 130 writes a second, moving
between the clusters while replication stalled at intervals, with a synchronous
store standby. The primary was killed, the standby promoted 3 seconds later, and
later the old primary came back accepting writes and one proxy was restarted.
Two runs of each version:

| Version | Stale reads | Time without a successful write |
|---|---|---|
| 0.25.1 | 4 and 10 | About 2 to 4 seconds, during the failover |
| 0.26.0 or later | 0 and 0 | About 3 seconds, during the failover |

The restarted proxy that reached the old primary was refused and exited each time
it was restarted, so its clients failed until they used the other proxy. All
servers were containers on one host. Long
transactions across a failover were not part of those runs, and neither managed
services, failover tools nor heavier load were tried.

**A long transaction across a failover** holds up everyone. In the same setup,
without the returning old primary, one transaction of 25 seconds began 8 seconds
before the standby was promoted. In two runs no write succeeded for about 19
seconds, until it had ended, against about 3 seconds without it. No read was
stale and the transaction committed. `walpin status` showed one cluster `waiting
for older connections (1)`. If your applications run long transactions, expect a
store failover to take as long as the longest of them.

**Cost.** `BenchmarkBeginComplete` with the server in a container on the same
host took 1.6 to 1.7 ms per begin and completion pair, against 2.0 ms for
SQLite in two of three runs (3.3 ms in the first). This includes no network
between hosts, so expect more in a real deployment. The proxy has had only light
load with this store. For the proxy with each store, see
[Cost](proxy.md#cost).

## Upgrading

**From 0.43 to 0.44 with a PostgreSQL store** the store's schema changes, for the first time: follow
[the three steps below](#postgresql-versions-2-and-3-walpin-0440-advisory-locks-and-no-update-of-the-pin-per-transaction)
(the store, then the runners at once, then the proxies one by one). **There is no way back**: once the store is
upgraded a runner of 0.43 is refused, so try it on a copy first. Tested under load on PostgreSQL 16, 18 and 19: no
stale read, and failed statements only in the second in which each proxy was replaced, as with any restart of a proxy.

The SQLite store's schema has not changed since v0.22.2 (version 2), and the PostgreSQL store's did not until 0.44, so
a store from any of those versions opens in 0.43. From older versions the only other step is the guard: from a version before
0.26.0, run [guard.sql](../deploy/sql/guard.sql) and its grants on both clusters first.
Without it the new proxies refuse to serve, the new runner holds every pin, and `walpin check`
reports "the guard is out of date"; nothing is read stale, but clients get errors.

**Tested:** rolling replacement under load, runner 1, runner 2, proxy a, proxy b, from each of
v0.22.2, v0.25.1, v0.28.0, v0.30.0, v0.30.3, 0.37.0 (patched), v0.38.0 and v0.40.1 to 0.41.1,
with both stores, on PostgreSQL 18 clusters: no stale read in 18 runs and about two seconds of
client errors. The guard SQL was applied while the old processes were running. Not tested:
downgrade, the grants, PostgreSQL 16 and 19.

## Unfinished transactions
A proxy that dies leaves its in-flight records. The [reaper](reaper.md) clears
them after fencing the dead proxy.

## Schema versions
Each store carries a schema version (SQLite 2, unchanged since v0.22.2; PostgreSQL 2 since
walpin 0.44.0). `Open` refuses a store that is older than the binary, and names the command to
run; it refuses a store that is newer with "upgrade walpin".

```sh
walpin store version -store-dsn "$DSN"           # exit 0 current, 3 needs an upgrade, 4 newer than this walpin
walpin store upgrade -dry-run -store-dsn "$DSN"  # list the steps, change nothing
walpin store upgrade -store-dsn "$DSN"
```

The rules for a step:

- The proxies of the walpin version before keep working on the upgraded store. The order of a
  rolling upgrade is: upgrade the store, replace the runner, replace the proxies one by one.
- PostgreSQL: one transaction per step, so a step that fails leaves the store as it was; two
  upgrades started at once run one after the other (advisory lock); a second run does nothing.
- SQLite: all steps in one transaction. Stop the proxy and the runner first, since they share
  the file.
- No downgrade. An older walpin on an upgraded store is refused at start.

### PostgreSQL versions 2 and 3 (walpin 0.44.0): advisory locks, and no update of the pin per transaction

Up to version 1 every transaction took a row lock on its tenant's pin and on its proxy's record
while it began, and the in-flight table had a foreign key to the pins, which takes the same
lock. With many transactions of one tenant at once PostgreSQL keeps the lockers of that one row
in a multixact, and the store spent its time there. From version 2 a `Begin` takes two shared
advisory locks instead, in a statement of its own sent in the same message, and `Release`,
drains and the reaper take the exclusive ones. Nothing is written to the rows.

Upgrading from 0.43:

1. `walpin store upgrade` with the 0.44 binary. It runs two steps: it drops the foreign key and adds two guard
   triggers, then adds the rotating tables and views. The first needs both tables for an instant and gives up after 5 s rather than queue
   behind a long transaction (a dump of the store, say) with every `Begin` behind it; run it
   again then.
2. Replace the runner at once. **A runner of 0.43 on the upgraded store releases nothing and
   reaps nothing**: the guard refuses it with "Upgrade the runner", because it does not wait
   for the new locks. Tenants stay pinned meanwhile, which is safe.
3. Replace the proxies one by one. Proxies of 0.43 and 0.44 may share the store for as long as
   that takes: the old ones still lock the rows, and the new runner honours both kinds.

The store server's lock table holds these locks: a proxy at most about 1,000 at once (8 batches
of up to 128 tenants) and a runner 256. PostgreSQL's default table has room for 6,400
(`max_locks_per_transaction` 64 times `max_connections` 100). Two tenants whose names hash alike
share a lock, which only makes a release skip one of them for a pass.

<img src="animation/rotation.gif" alt="An animation: up to 0.43 every write left an old version of its tenant's row, which pile up while a transaction is left open on the store server; from 0.44 three tables take turns, one written while the next is emptied whole" width="720">

**Version 3** takes the transaction off the pin row altogether. Its in-flight record goes into one of three tables
(`txns_0` to `txns_2`), written for 30 seconds in turn; its end deletes the record and inserts the position reached into one
of `prog_0` to `prog_2`. The runner empties the table that comes next: it folds the positions into the pins and truncates.
Before, every transaction left a dead version of its pin row and a dead record, and while any session on the store server held
an old snapshot (a dump, a client left in a transaction, an abandoned replication slot) vacuum could remove none of them: the
store fell from about 17,000 transactions a second to under 1,000 in the model. A `TRUNCATE` needs no vacuum.

- What a pin waits for is now its own `lsn` and every position recorded since. `walpin status`, `Release` and drains read
  both; to look by hand use the view `walpin_store.pins_now`, not the table `pins`, and `walpin_store.inflight` for the
  records.
- The step only adds tables, views and a column. Proxies of 0.43 keep their records in the table `txns` and update the pin
  themselves, as before; both are still read.
- The runner's role must be able to truncate the new tables (it does if it owns the schema, as after `walpin init`).
- `walpin_store_rotation_age_seconds` and the alert `WalpinStoreNotRotating` say when the tables are not being emptied.
- Under heavy load the runner often does not get a table's lock within its 100 ms and leaves the table for the next
  round (`walpin_store_rotation_failures_total`). That is expected and costs nothing since 0.48.0. Before 0.48.0 a
  table missed for a whole turn could make recording the ends of transactions slow, up to the store timeout
  ([design](design-inflight-records.md#what-e-would-need-and-d-too)).
- `walpin status` shows each proxy's walpin version, so you can see when the last 0.43 proxy has gone.

- `walpin store upgrade` waits at most 5 seconds for a table's lock, so that it never queues in front of the proxies, and
  tries up to 12 times, a second apart. If it still fails, a session is holding a lock on the store's tables (a dump, a
  client left in a transaction): end it and run the command again; it carries on from the step that failed.
- Give the store a database of its own. A dump of a database locks every table in it, and while it runs the runner cannot
  truncate the rotating tables (`WalpinStoreNotRotating`); other applications' sessions left in a transaction in the same
  database hold back vacuum on `pins` and `holders`. Neither can happen from another database on the same server.

**Backup and restore with version 3**, tried on 22 December 2026:

- An older base backup put back under load (loadlab `walpin-store-backup`, nine cases on PostgreSQL 16, 18 and 19: store
  stopped, store replaced while the proxies run, replication held): no stale read, as before version 3.
- `pg_dump -Fc` of a store holding pins, positions and in-flight records in the rotating tables, restored into an empty
  database (PostgreSQL 19, by hand, once): the views read the same, the sequence of record ids carries on where it was, the
  guard triggers are there, and `walpin store version` and `walpin status` work on the copy. A copy made this way is another
  store to walpin (see "Using another store on purpose").
- A dump while the store is in use: the runner cannot empty a table the dump has locked. It counts the failure, loses no
  position, goes on releasing, and empties the table once the dump has ended (unit test).
- Not tried: recovery to a point in time, a dump taken under load, a restore on 16 or 18 by `pg_dump`.

**Tested:** unit tests with made-up steps (dry run, apply, second run, failing step rolled back,
newer store refused), SQLite and PostgreSQL 19. The step to version 2 on a store with a pin and
a record of 0.43: the old proxy's `Begin` still holds its pin, an old runner's release and
condemnation are refused, the new proxy works beside it (unit test, PostgreSQL 19).
**Not tested yet:** a rolling upgrade from 0.43 to 0.44 with real proxies under load.

Replacing a pin file follows the same rule as losing one: stop all writers and
confirm replication has caught up both ways before `Init`.

## Drains
A drain has a lease. If its process dies, the hold ends when the lease expires
and the tenant stays where it was. Waiting processes poll the file.

Hosts sharing a store must have a sane clock: stepping it changes how long holds
and leases last.

## Cost
`BenchmarkBeginComplete` (one begin and one completion, one caller) took
1.8 to 2.2 ms per pair in three runs on a 4-core development host,
inside the dev container. That suggests a ceiling of a few hundred transactions
per second per pin file on similar hardware. Concurrency and other disks were
not measured here. Through the proxy, on another machine, one tenant reached
127 transactions per second with 4 clients: see [Cost](proxy.md#cost).
