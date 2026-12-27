# Operating

## Is it set up right? `walpin check`
```bash
walpin check -blue 'host=blue user=postgres' -green 'host=green user=postgres'
```
Reads both clusters and prints one line per finding, then exits 1 if any is a
FAIL. It checks:

- PostgreSQL 16 or newer (subscriptions that filter by origin). Below 18 it warns
  that the proxy cannot tell reads from writes.
- `wal_level = logical`.
- The guard is installed and current (`deploy/sql/guard.sql`).
- `max_prepared_transactions` is 0.
- With `-proxy-role NAME`, that the proxy's role has the grants it needs and no
  more ([roles](reaper.md#roles)). Without it, check warns.
- With `-runner-role NAME`, the same for the runner's role: FAIL if it does not
  exist, is or can become a superuser or `CREATEROLE` role, owns the `walpin`
  schema, or lacks a grant of `roles.sql`.
- For both roles, WARN if the role owns anything outside the `walpin` schema
  (clients can change what the proxy's role owns, and `cleanup.sql` will not
  drop such a role) or has `REPLICATION`, `BYPASSRLS` or `CREATEDB`.
- A publication exists and **does not include the `walpin` schema**.
- A subscription exists on each side, with `origin = none`, and is enabled.
- The replication slot that the other side uses (`from_blue` on blue and
  `from_green` on green; `-blue-slot` and `-green-slot` rename them) exists and
  is active.

- **Published tables have a primary key or a replica identity** (FAIL for a
  table without one, or with `REPLICA IDENTITY NOTHING`: updates and deletes
  would fail).
- **Large objects**: WARN if `pg_largeobject_metadata` has rows, and for each
  `oid` column, as a hint that it may point to one.
- **Sequences**: each cluster's start, increment, last value and maximum, then
  a comparison by name. FAIL if the ranges overlap and numbers have already been
  used inside the other's range; WARN if they overlap but nothing has collided
  yet, if a side has used 80% or more of its range, if a sequence cycles or
  exists on one side only. Sequences that step by the same N from different
  offsets are accepted as interleaved. `walpin sequences` prints the SQL that
  makes them so, see [below](#sequences-walpin-sequences).
- **WAL held by replication slots**, every slot: WARN above `-wal-warn`
  (default `1GiB`; `0` turns it off), FAIL above `-wal-fail` (default off) or if
  the slot has lost WAL; WARN if the retained amount cannot be read.
- **Connections from other roles** (`pg_stat_activity`, this database): WARN per
  role that is not the proxy role, `-runner-role`, a role with `REPLICATION` or
  one of `-allow-role a,b`. Those are writers that bypass the proxy. It needs a
  role that can see them (superuser or `pg_read_all_stats`), and warns if not.
  A moment-in-time view: a job that is not connected during the check is not
  seen.
- **Failover slots**, when a cluster has a physical standby. A promoted standby
  has the slot the other cluster subscribes through only if it is a PostgreSQL 17
  *failover slot*; otherwise the subscription is lost with the old primary and
  pins on the promoted cluster cannot be released until it is rebuilt.
  WARN if the cluster is older than 17, if the slot is not a failover slot, or if
  `synchronized_standby_slots` is empty (the subscriber could then be ahead of
  the standby's copy). Give `-blue-standby DSN` and `-green-standby DSN` (or
  `WALPIN_BLUE_STANDBY`, `WALPIN_GREEN_STANDBY`) and check also asks the standby:
  `sync_replication_slots`, `hot_standby_feedback`, `wal_level = logical`, a
  `primary_slot_name`, a `dbname` in `primary_conninfo`, and that the slot has
  been copied and is synchronised. A cluster with no standby says nothing. See
  [failover slots](https://www.postgresql.org/docs/17/logical-replication-failover.html).
- **The pin store**, with `-store PATH` or `-store-dsn DSN` (or `WALPIN_STORE`,
  `WALPIN_STORE_DSN`), so one command covers the whole set-up. It must open and
  be readable. For a PostgreSQL store: FAIL if the address reaches a standby;
  which server it is (system identifier and timeline); what each cluster has
  recorded about it (FAIL if one refuses it as older than a store it has seen,
  WARN while one is still catching up); and its standbys: WARN if there is none
  or it is asynchronous (the last pins can be lost in a failover), FAIL if
  `synchronous_standby_names` is set but no standby is synchronous, since every
  commit would wait. Seeing standbys needs `pg_monitor` or a superuser. A SQLite
  store only has to open: it has one host and no standby.

It never changes anything. The connection error is not printed, since it can
echo parts of a connection string.

## What will move, and when? `walpin plan`
```bash
walpin plan -tenants-file tenants.txt -migration-id spring -steps 1,5,25,50,100
walpin plan -tenants-file tenants.txt -steps 1,5,25,100 -ramp-file ramp \
  -blue 'host=blue user=postgres' -green 'host=green user=postgres'
```
Before a migration starts: which tenants each ramp step sends to green, how many
that is, and how many are on green after it. It asks the same function the proxy
asks, so with the same tenant list, `-migration-id` and ramp file the answer is
what the proxies will do. `-ramp-file` contributes only its `tenant = blue|green`
lines: tenants fixed to green are there before step 1, tenants fixed to blue
never move. `-list N` names N tenants per step (`-1` all, `0` none); `-json`
names every one. Notes flag a first step above 25%, a last step below 100%, ramp
file names that are not tenants, and lists too short for the percentages to be
even.

With `-blue` and `-green` it then runs every check of `walpin check` (same
flags) and exits 1 on a FAIL, so one command is the go/no-go before the first
step. Everything above reads only.

**Where things stand now.** Give `-store PATH` or `-store-dsn DSN` and `plan`
reads the pins (it changes nothing in the store): tenants already pinned start
from the cluster their pin is on, so a half-finished migration plans from where
it is. It also says how many tenants wait for the other cluster to confirm a
write and how many have a transaction in flight, and names pins for tenants that
are not in the list. Tenants with no pin sit where the ramp puts them: `-from
PCT` says what it is now (or the percentage line of `-ramp-file`).

**Going back.** `-back` plans the way back to blue: the steps fall (default
`75,50,25,0`), each tenant that comes back at a step is one that the router sends
to blue at that percentage, and nobody moves twice. Going back needs green's
changes to reach blue, so check replication from green to blue first
(`walpin check` and `walpin status -blue .. -green ..`).

## Same schema on both? `walpin drift`
```bash
walpin drift -blue 'host=blue user=postgres' -green 'host=green user=postgres'
walpin drift -json
```
DDL is not replicated. `drift` compares the two clusters' tables, columns (type,
`NOT NULL`, default, identity, generated), indexes, constraints, sequences (type,
increment, cycle) and enums (labels in order), and prints each difference. It
exits 1 if there is any, 2 if it could not look. It only reads.

Left out on purpose: the order of columns (replication matches by name), a
sequence's start, range and position (they should differ, see `check`), views,
functions, triggers, privileges and extensions. A tenant-level constraint that
spans tenants is not looked for. Run it after every schema change and before
every move.

## Sequences: `walpin sequences`

Logical replication does not carry sequences, so two clusters that both take writes hand out
the same numbers unless each has its own. `walpin sequences -blue DSN -green DSN` prints SQL
that splits them; it changes nothing itself.

```
-- fine as it is: public.inter_id
-- NOT planned, decide by hand: public.by_ten: steps by 10 on blue and 10 on green; only sequences that step by 1 are planned

-- On blue:
ALTER SEQUENCE public.orders_id INCREMENT BY 2 START WITH 108003 RESTART;

-- On green:
ALTER SEQUENCE public.orders_id INCREMENT BY 2 START WITH 108004 RESTART;
```

- Both clusters step by 2, blue takes odd numbers and green even ones, starting `-gap`
  (default 100000) above the highest number either has handed out. The gap must cover what is
  handed out between running the command and applying its SQL, and what sessions hold in a
  sequence cache.
- Run it **before any tenant moves**, while only blue takes writes, then run `walpin check`.
- Numbers jump by the gap and then go up twice as fast: a sequence uses its range twice as
  quickly. `integer` keys near two thousand million are the ones to look at.
- It covers sequences behind `serial` and identity columns. It leaves alone, and lists,
  sequences that exist on one side only, do not step by 1, cycle, or have no room.
- A sequence created later needs the same treatment: run it again after schema changes.

**Tested** on the dev clusters (`TestPlanSequences`): the SQL applies, `walpin check` then
accepts the sequences, 50 values from each side do not collide, and a second run proposes
nothing. Not tested: applying it while both clusters take writes.

## What is pinned? `walpin status`
```bash
walpin status -store /var/lib/walpin/pins.db -blue ... -green ...
walpin status -store /var/lib/walpin/pins.db -json
```
With the PostgreSQL store, use `-store-dsn` or `WALPIN_STORE_DSN` instead of
`-store`.

Lists every pinned tenant with its owner, last write, transactions in flight and,
when given the connection strings, how many bytes of WAL the other cluster still
has to confirm, and what each pin is waiting for. It also lists the proxies that
registered, whether each is live, expired or condemned, and when the oldest
transaction each still has in flight began. It reads the store and
never changes it, so it is safe to run while the proxy and runner are up.

With the PostgreSQL store it also names the store server's system identifier and
timeline and, given the connection strings, says how each cluster treats it:

| State | Meaning |
|---|---|
| `current` | Its transactions run |
| `not recorded yet` | No runner has recorded a store; anything runs |
| `waiting for the runner` | A failover that is not recorded; nothing runs |
| `waiting for older connections (N)` | The same, held up by transactions from before it |
| `out of date, refused` | This is an [old or another server](pin-store.md#an-out-of-date-postgresql-store) |

`status` needs both clusters to be reachable when given connection strings.

`-tenant acme` shows only that tenant's pin, to answer why it has not moved.

## How far has it got? `walpin progress` and `walpin top`
```bash
walpin progress -store-dsn ... -tenants-file tenants.txt -blue ... -green ...
walpin top -store-dsn ... -tenants-file tenants.txt -blue ... -green ...
```
`progress` counts the tenants that are where the ramp wants them, and lists the ones a pin still holds on the other
cluster, grouped by what they wait for: a transaction in flight, the other cluster confirming their last write (with the
largest number of bytes still to go), a drain, or only the runner's next pass. `-json` names every tenant.

```
Ramp: 50% of unpinned tenants to green
Tenants: 200
  where the ramp wants them: 96 on green, 100 on blue
  waiting to move to green: 4
    waiting for the other cluster: 3, furthest 1204224 bytes behind (acme, bolt, crane)
    transaction in flight: 1 (dune)
```

The ramp is taken from `-ramp-file`, else from a PostgreSQL pin store that keeps one (`walpin ramp`), else from
`-percent`. Use the proxies' `-migration-id` if it is not `default`. Without a tenant list only tenants that have a pin
are known, so the counts are of those. Without `-blue` and `-green` the reasons are less exact, as for `status`.

`top` shows the same every two seconds (`-every`) on one screen, with the pins that have the most transactions in flight
or are furthest behind first (`-n 15`), the proxies, and with the PostgreSQL store a line when a session or a
replication slot keeps its vacuum from working. `-once` prints one reading. Both commands only read.

One reading from a test with four tenants, two proxies and replication stalled for a moment:

```
walpin 0.44.0   10:46:57

Ramp: 0% of unpinned tenants to green
Tenants: 4
  where the ramp wants them: 0 on green, 4 on blue
  every tenant is where the ramp wants it

Pins: 4, transactions in flight: 11
TENANT  OWNER  IN FLIGHT  WAITING       LAST WRITE  STATE
t1      blue   4          523088 bytes  0s ago      transaction in flight
t4      blue   3          523088 bytes  0s ago      transaction in flight
t2      blue   3          521936 bytes  0s ago      transaction in flight
t3      blue   1          522536 bytes  0s ago      transaction in flight

Proxies: 2
ID                          VERSION  STATE  IN FLIGHT  OLDEST BEGAN
4BCAHDYQ7OPL52FWKL6K5IIDKY  0.44.0   live   3          0s ago
SKDJBJ47OY23VLY7LUWOJQIEQD  0.44.0   live   8          0s ago
```

## May the applications leave? `walpin finish`
```bash
walpin finish -store-dsn ...            # ending on green
walpin finish -store-dsn ... -to blue   # ending on blue, after going back
```
At the end of a migration, this says whether applications may connect to the cluster directly. It reads the ramp and
the pins and changes nothing. Exit status 0 means yes, 3 means not yet (the output names what is in the way), 1 means
it could not read. `-json` prints the same as JSON.

```
ok       the ramp sends every tenant to green: the ramp is at 100%; green needs 100%
ok       no tenant is fixed to blue: none
NOT YET  no pin holds a tenant on blue: 4: t1, t2, t3, t4
NOT YET  no transaction is in flight on blue: 2, of 2 tenants: t1, t2
ok       no drain is running: none

Not yet: keep applications on the proxies. See `walpin progress` for what each tenant waits for.
```

It takes the ramp from `-ramp-file`, else from the store, else from `-percent`. That is the ramp you intend; a proxy
that never loaded the last change still routes by the old one, and a tenant with no pin then goes to the other
cluster. Give `-proxies` to have that checked:

```bash
walpin finish -store-dsn ... -ramp-file /etc/walpin/ramp -proxies proxy-a:9432,proxy-b:9432
```
```
ok       every proxy named runs this ramp: all 2 at 100%
ok       every live proxy was named: 2 named with -proxies, 2 alive in the pin store
note     clients logged in to the proxies: 8 (proxy-a:9432 4, proxy-b:9432 4): do not stop the proxies yet
```
`-wait 2m` keeps asking once a second until the answer is yes, for up to that long, and says on standard error what
it is waiting for. It still exits 3 if the time runs out, and 1 at once if it cannot read.

The addresses are each proxy's `-metrics-listen`. The answer is "not yet" if a proxy runs another percentage or
another number of fixed tenants, cannot be read, or if fewer proxies were named than are alive in the pin store.
The note counts the clients still logged in, which is what to watch before stopping the proxies. Without
`-proxies` and with a ramp file, the command says that it could not check the proxies. The whole procedure is in the
[migration runbook](runbook-migration.md#6-ending-the-migration).

## Health checks
With `-metrics-listen`, both commands also answer:

| Path | Answers |
|---|---|
| `/healthz` | 200 while the process runs |
| `/readyz` | 200, or 503 from a proxy that is shutting down or fenced |

Point a load balancer or a Kubernetes readiness probe at `/readyz`. During a
shutdown the proxy keeps answering it until it exits. It does not check the
clusters or the pin store. The runner's `/readyz` is always 200 while it runs.

For a pin-store failover see the [failover runbook](runbook-failover.md). For what to do when an alert fires, see the [alert runbook](runbook-alerts.md).

All `walpin_store_*` call metrics are each process's own. `/metrics` also reads
the pin store, so it fails while the store cannot be read: alert on failed
scrapes too.

## Running it as a service
A fenced proxy exits and must be started again. Samples that do that:
[systemd units](../deploy/systemd) and a
[Compose file](../deploy/walpin/compose.example.yaml). To send `SIGHUP`, use
`systemctl reload walpin-proxy`, or in Compose
`docker compose exec proxy sh -c 'kill -HUP 1'`. Do not use `docker kill -s HUP`
or `docker compose kill -s HUP`: Docker then treats the container as stopped by
hand and does not restart it. A starting proxy logs how
long each step took:

```
walpin proxy: started in 240ms: pin store 31ms, clusters 52ms, role check 40ms, cluster pools 61ms, register 30ms, first heartbeat 21ms, listener 5ms
```

## Dashboard and alerts
[`deploy/grafana/walpin-dashboard.json`](../deploy/grafana/walpin-dashboard.json)
is a Grafana dashboard for the metrics below (import it and pick the Prometheus
data source that scrapes `-metrics-listen`): the ramp and pins, release wait,
replication slots, proxies and the pin store, and what clients see.
[`deploy/prometheus/walpin-alerts.yml`](../deploy/prometheus/walpin-alerts.yml)
has the alerts suggested under [Metrics](#metrics) as Prometheus rules. Change
the job names (`walpin-proxy`, `walpin-runner`) and the thresholds to yours. Both
use only metrics that walpin exports (checked against the source); the rules have
not been run through `promtool`, and the dashboard was checked as JSON, not
rendered in Grafana.

## Metrics
`walpin proxy` and `walpin run` take `-metrics-listen host:port` and serve
Prometheus text at `/metrics`, over plain HTTP. Metrics are aggregates; no tenant is named.

**Who may read them.** Without more, anyone who reaches the port: bind it to loopback or a private network. With
`-metrics-token-file FILE`, `/metrics` answers only a request that carries `Authorization: Bearer TOKEN` (401
otherwise); `/healthz` and `/readyz` stay open, for probes that cannot send a header. The file holds one line of at
least 16 characters, for example from `openssl rand -hex 24`, readable by the walpin user only. Prometheus sends it
with `authorization: {credentials_file: FILE}` in the scrape job; `walpin finish -proxies` with
`-proxies-token-file FILE`. The token is read at start. It travels unencrypted: walpin does not serve metrics over
TLS, so on a network you do not trust put a TLS-terminating proxy in front, or keep the port private.

| Metric | Meaning |
|---|---|
| `walpin_pins{owner}` | Tenants pinned to each cluster |
| `walpin_pins_with_writes` | Pins still carrying a write to be confirmed |
| `walpin_transactions_in_flight{owner}` | Begun and not finished |
| `walpin_oldest_pin_write_age_seconds{owner}` | Age of the oldest last write |
| `walpin_store_timeline` | PostgreSQL store only: timeline of the server reached |
| `walpin_store_accepted{cluster}` | The runner only: 0 if that cluster does not run the store's transactions |
| `walpin_oldest_transaction_age_seconds{state}` | Oldest transaction in flight, of `live` and of `condemned` proxies |
| `walpin_holders{state}` | Proxies: live, expired (lease lapsed, not yet condemned), condemned |
| `walpin_release_wait_bytes{owner}` | The runner only: WAL the slowest pin waits for |
| `walpin_slot_readable{owner}` | The runner only: could the slot be read |
| `walpin_slot_retained_bytes{owner}` | The runner only: WAL the owner's slot keeps its server from removing. Alert on growth: it can fill the disk. No series if the slot cannot be read |
| `walpin_slot_active{owner}` | The runner only: 1 if the other cluster is connected to the slot |
| `walpin_slot_lost{owner}` | The runner only: 1 if the server removed WAL the slot needed (`max_slot_wal_keep_size`). The slot cannot be used again, and has no retained bytes |
| `walpin_store_call_wait_seconds`, `walpin_store_call_run_seconds` | PostgreSQL store only, histograms: how long this process's calls waited for a pooled connection, and then ran. Long runs point at the store or its disk; long waits at a full pool, often a result of them. The heartbeat is not counted |
| `walpin_store_begin_lock_waits_total`, `walpin_store_begin_lock_wait_seconds` | PostgreSQL store only (0.47.0): transaction starts in a batch whose tenant's lock was not free, because a drain or a release had it or was waiting for it, and a histogram of how long each then took. They rise while tenants drain; a start that goes to the store alone is not counted |
| `walpin_store_call_timeouts_total` | PostgreSQL store only: calls that ran out of time |
| `walpin_store_connections{state}` | PostgreSQL store only: connections `in_use`, and `max` |
| `walpin_proxy_transactions_total{cluster,kind}` | The proxy: read, write, unknown (the cluster has no count: PostgreSQL 17 or older, or the count could not be read; before 0.48.0 also the first transaction on a connection and the first after an assumed one) or assumed (the tenant wrote within `-write-window`, so the cluster was not asked); the last two are counted as writes |
| `walpin_proxy_denied_logins_total` | The proxy: logins refused because the user may not use that [tenant](proxy.md#limiting-a-user-to-some-tenants) (only with `-auth-file`) |
| `walpin_proxy_failed_logins_total` | The proxy: logins that failed the user check (unknown user, wrong password, or without an auth file a user other than the proxy's own). The log names each user once |
| `walpin_proxy_pending_refused_logins_total` | The proxy: logins refused because more than `-max-pending-logins` connections were logging in at once. Above 0 with a limit you lowered: raise it to the size of the largest pool that connects together |
| `walpin_proxy_client_connections` | The proxy: clients logged in now. 0 on every proxy means no application uses walpin any more |
| `walpin_proxy_begin_errors_total` | The proxy: transactions that could not start, after `-begin-wait`; each ended a client session |
| `walpin_proxy_begin_waited_total` | The proxy: transactions that started after at least one retry |
| `walpin_proxy_begin_wait_max_seconds` | The proxy: the longest such wait since start (a gauge). Compare with `-begin-wait`; [runbook](runbook-failover.md) |
| `walpin_proxy_begin_retries_total` | The proxy: attempts to start a transaction that failed and were retried; a rising count means the pin store or a cluster is struggling |
| `walpin_proxy_return_wait_timeouts_total` | The proxy (0.48.0): transactions that took another server connection because the one of the session's last transaction was not back in the pool within 100 ms. Zero in normal running; a rising count means a cluster is slow to answer the proxy's own statements after a transaction |
| `walpin_proxy_pending_completions` | The proxy: ended transactions it is still trying to record |
| `walpin_proxy_refused_logins_total` | The proxy: logins refused for [settings](proxy.md#client-settings) it cannot apply |
| `walpin_proxy_ignored_settings_total{when}` | The proxy: client settings that did not take effect, at `login` or in a `session` (not those [applied](proxy.md#client-settings)) |
| `walpin_proxy_session_state_total{kind}` | The proxy, with `-report-session-state`: transactions that left session state the proxy removed. Not zero means an application relies on state that does not survive; see [proxy](proxy.md#finding-session-state-before-a-move) |
| `walpin_store_oldest_snapshot_seconds`, `walpin_store_pins_dead_rows` | The proxy, PostgreSQL store: age of the oldest snapshot another session holds on the store server, and dead pin rows not yet vacuumed. A held snapshot slows the store; see [the alert](runbook-alerts.md#walpinstoresnapshotheld) |
| `walpin_ramp_percent`, `walpin_ramp_overrides` | The proxy: current ramp, and tenants fixed by the ramp file |
| `walpin_runner_drains_total{outcome}` | The runner: drains started, done and failed |
| `walpin_runner_drain_seconds` | The runner, histogram (0.47.0): how long each drain that was done held its tenant's new transactions |
| `walpin_runner_drain_phase_seconds{phase}` | The runner, histograms (0.47.0): where that time went. `start`: the wait for transaction starts under way. `transactions`: the wait for those in flight to end. `replication`: the wait for the other cluster to confirm the tenant's last write. Long `replication` means the other cluster applies changes more slowly than they are written: look at `walpin_release_wait_bytes`. The runner's log has the same three times for each drain |
| `walpin_runner_held_seconds` | The runner: how long it has held every pin and drain back because the pin store's timeline is not recorded yet (after a store failover, it waits for replication first); 0 if not held. Alert above a few minutes |

Worth alerting on: `walpin_release_wait_bytes` or `walpin_oldest_pin_write_age_seconds`
growing for a long time (replication is stuck, or a tenant never goes quiet),
`walpin_holders{state="expired"}` or `"condemned"` above zero for more than a
minute (a proxy died and the runner is not reaping), and
`walpin_slot_readable == 0`, a `walpin_oldest_transaction_age_seconds` far above
your longest expected transaction (a hung proxy, or a long transaction), `walpin_store_accepted == 0` for more than a
few seconds, `walpin_slot_lost == 1`, `walpin_slot_active == 0` or a growing
`walpin_slot_retained_bytes`, and a rising
`walpin_store_call_timeouts_total`, and `walpin_runner_held_seconds` above a few
minutes after a pin store failover.

## What the tests establish
`dev/test-all.sh` runs everything. The [chaos tests](../test/chaos/README.md) run
a migration, forwards and back, under load while replication stalls in each
direction: no stale read, no error, and identical clusters at the end. They also
run the same load without pins and require it to go wrong, so a pass means
something.

**Known limit:** a tenant that never pauses never reaches a moment where its pin
can be released, so it does not move. The chaos workers pause 60 ms between
statements for that reason. Without draining, the busy-tenant test saw 0 of 6
tenants move in 20 seconds after the ramp changed; with `-drain-after`, all 6
moved in about 5, with no stale read and no error.
