# Runner

`walpin run` does the background work that nothing else schedules: it releases
pins once replication has confirmed their writes, and reaps proxies that stopped
sending heartbeats. Heartbeats belong to the proxies, so the runner sends none.

## Use
```bash
walpin init -store /var/lib/walpin/pins.db
WALPIN_BLUE='host=blue user=walpin dbname=app' \
WALPIN_GREEN='host=green user=walpin dbname=app' \
  walpin run -store /var/lib/walpin/pins.db -min-hold 2s
```

| Flag | Default | Meaning |
|---|---|---|
| `-store` | `$WALPIN_STORE` | SQLite pin store file; it must exist (`walpin init`) |
| `-store-dsn` | `$WALPIN_STORE_DSN` | [PostgreSQL pin store](pin-store.md), instead of `-store` |
| `-store-timeout` | 5s | Longest one call to the PostgreSQL store may take |
| `-blue`, `-green` | `$WALPIN_BLUE`, `$WALPIN_GREEN` | Connection strings. Prefer the environment: a flag shows in the process list |
| `-interval` | 1s | Time between passes |
| `-min-hold` | 0 | Use the same value as the proxies; release applies it |
| `-blue-slot`, `-green-slot` | `from_blue`, `from_green` | The slot on each cluster used by the other's subscription |
| `-lock-timeout` | 2s | How long a fence waits for a dead proxy's transaction |
| `-cluster-timeout` | 5s | Longest one call to a cluster may take, waits for locks apart. Also the limit for opening a connection to a cluster, unless its connection string sets `connect_timeout` |
| `-once` | off | One pass, then exit; status 1 if it failed |
| `-drain-after` | 0 (off) | Drain a tenant whose pin has stayed this long though the ramp wants it elsewhere |
| `-drain-timeout` | 10s | Longest a drain may hold a tenant's new transactions |
| `-drain-max` | 16 | Tenants that may drain at once (1 before 0.47.0) |
| `-percent`, `-percent-file`, `-migration-id` | 0, none, `default` | The proxies' ramp, so that only tenants that want to move are drained. The file is reread every second, overrides included. Required with `-drain-after` |
| `-ramp-store` | off | Follow the ramp kept in the PostgreSQL pin store instead of `-percent` or `-percent-file` ([proxy](proxy.md#one-ramp-for-every-proxy--ramp-store)) |
| `-pause-after-errors`, `-pause-lag-bytes`, `-pause-lag-for` | 0, 0, 30s | Pause the ramp in the store when that many passes in a row failed, or replication stays that far behind for that long; 0 never. Need `-ramp-store` |
| `-metrics-listen` | none | Prometheus metrics, see [operating](operating.md) |

Stop it with SIGINT or SIGTERM. It is safe to run more than one against the same
store, and safe to restart: all state is in the pin store and the clusters.

## Each pass
1. For each cluster, read the slot's `confirmed_flush_lsn` and release the pins
   it covers ([release](pin-store.md)).
2. Condemn holders whose lease has expired, fence them on both clusters, and
   clear their records ([reaper](reaper.md)).

Both always run. If one cluster is unreachable its pins stay, the other side's
are still released, and the error is logged once until it changes or clears.

Released pins are summed into at most one `released N pins` line a minute, and
once more on stopping. Reaped records are logged at once. `-once` prints the
counts of its one pass.

## Automatic draining
A tenant that never pauses never reaches the quiet moment an ordinary release
needs, so after the ramp moves it stays where it was. With `-drain-after`, the
runner notices a pin that has stayed unchanged for that long while the ramp now
sends its tenant to the other cluster, and drains it: the tenant's new
transactions wait while the ones in flight finish and replication catches up,
then the pin is released and the held transactions go to the new cluster.

- Only tenants that want to move are drained. The runner needs the proxies'
  ramp (`-percent-file`, the same file the proxies use) for that.
- A drain holds the tenant's transactions for as long as it takes, up to
  `-drain-timeout`; those callers see that delay. Choose a timeout they can
  absorb. After a drain that failed (replication stalled, or a transaction that
  never completes) the tenant is left alone for another `-drain-after`.
- `-drain-max` limits how many tenants are held at once.
- A drain holds its tenant's new transactions until the other cluster has confirmed the tenant's last write. The
  other cluster applies one stream of changes, so the tenant waits for everything written before, by any tenant.
  When the other cluster is behind, draining few tenants at a time is the slow way: the tenants not yet drained
  keep writing and keep it behind. Tenants held together write nothing, and it catches up sooner. That is why the
  default is 16 since 0.47.0. The log line of each drain and `walpin_runner_drain_phase_seconds` say how long it
  waited for replication.
- The wait is measured from when this runner first saw the pin, so a restart
  starts it again.
- Test: with six tenants writing every few milliseconds, none moved in 20 seconds
  without draining; with it all moved in about 5, with no stale read or error
  ([chaos tests](../test/chaos/README.md)).

### A drain that cannot finish
If the tenant has a transaction that does not end (a long one, or a client idle in a transaction), the drain waits for it, holding the
tenant's new transactions, until `-drain-timeout`, then gives up; two seconds later it tries again. So for as long as the old
transaction lasts the tenant's new transactions wait up to the timeout each time, about 10 s in every 12 s with the defaults. The tenant
stays on its cluster and other tenants are not held. A large transaction on any tenant delays the drain of every tenant that wants to move,
because the drain waits for the other cluster to have the write. Tested on PostgreSQL 18: a 60 s transaction, a 60 s idle-in-transaction
client and a 1 GB transaction (loadlab `targets/walpin-drain`). Not tested: a 10 GB `COPY`, other timeouts.

## Database access
The role needs `EXECUTE` on `walpin.fence` and `walpin.register`, and the right to
read `pg_replication_slots` (any role can, for its own view of the slots). Install
[guard.sql](../deploy/sql/guard.sql) on both clusters first.

## Limits
- With a SQLite store the runner runs on that host. With the PostgreSQL store it
  can run anywhere that reaches the store and both clusters.
- It reads slot positions, so it assumes the replication setup in the
  [design](design.md): one slot per direction.
- Run `-once` from cron if you prefer not to keep a process.
