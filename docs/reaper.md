# Reaper

A proxy that dies leaves in-flight records, so its tenants stay pinned and their
drains time out. Clearing them on a timer would be unsafe: its transaction may
still be running or committing, or the proxy may only be slow.

## Protocol

| Step | Who | What |
|---|---|---|
| Start | Proxy | `walpin.register(holder)` on both clusters, then `Heartbeat` |
| While running | Proxy | `Heartbeat` well within the lease; stop on `ErrFenced` |
| Every transaction | Proxy | Call `walpin.guard(holder)` inside it, first |
| Every checkout (the walpin proxy) | Proxy | `walpin.enter(holder)` when it takes a connection (`walpin.reenter(holder)` once the connection's backend is recorded), `walpin.leave(holder)` when it returns it |
| Lease expired | Reaper | `Condemn`: the pin store refuses the holder from now on |
| | Reaper | `walpin.fence(holder)` on both clusters, in its own transaction |
| | Reaper | `walpin.await_idle(holder)`, which waits for connections still held through `enter` |
| | Reaper | Wait until every backend in `walpin.backends` for the holder has exited |
| | Reaper | Read `pg_current_wal_lsn()` on each, after all of the above |
| | Reaper | `Reap`: clear the records at those positions |
| Later | Release | The pin goes once the other side confirms that position |

`walpin.guard` holds a share lock until the transaction ends, so `fence` waits
for running transactions, including one whose client has gone. Afterwards the
database refuses that holder. If either cluster cannot be fenced, nothing is
cleared and the next pass tries again.

## Setup
Install [guard.sql](../deploy/sql/guard.sql) on both clusters. **Do not publish
the `walpin` schema.** A `FOR ALL TABLES` publication would include it and
replication would then conflict.

```sql
BEGIN;
SELECT walpin.guard('<holder>');
-- your statements
COMMIT;
```

## Why it waits for backends
The proxy's clients run SQL on the same connection as the guard, so a client can
release the lock `enter` took. `enter` therefore also records the backend, once
per connection, before any client SQL runs. `reenter` takes the same lock
without looking the record up, for a connection on which `enter` has already
succeeded; nothing but the runner removes a record, and only after the backend
has exited. A dead proxy's backend exits when it
has run what it was already sent, including statements queued in a pipeline.

## Roles
Use one role for the proxy and another for the runner, with the grants listed in
[guard.sql](../deploy/sql/guard.sql). `walpin check -proxy-role NAME` verifies the
proxy's. Keep `max_prepared_transactions` at 0.
[roles.sql](../deploy/sql/roles.sql) creates both. The proxy warns at start if
its role could interfere with the guard.

## Old records
Once a minute the runner deletes the rows of `walpin.backends` whose backend has
exited. A row whose process ID has since been reused may be kept, if the runner
cannot see start times. Without `DELETE` on the table it logs the error and does
everything else as before.

**Upgrading to 0.22:** run `GRANT DELETE ON walpin.backends TO walpin_runner;` on
both clusters, or `roles.sql` again.

## Upgrading to 0.47
Run `guard.sql` again on both clusters, then restart the proxies; no new grants.
A 0.47 proxy works with the older guard, at the older cost, and says so in its
log; older proxies work with the new guard. `walpin check` warns about a guard
without `walpin.reenter`.

## Upgrading to 0.26
Run `guard.sql` and the grants again on both clusters; see
[pin stores](pin-store.md#an-out-of-date-postgresql-store).

## Upgrading to 0.20
Run `guard.sql` again on both clusters, add the grants, then restart the runner.
Until the new `guard.sql` is in place the new runner cannot reap.

## Cost
Send the guard in the same message as `BEGIN`, not as a separate statement: the
proxy sees the client's `BEGIN` first, so `BEGIN; SELECT walpin.guard(...)` costs
no extra round trip. With the extended protocol, put the guard's messages before
the client's `Sync`.

Measured on a one-CPU database container, with the plain
transaction, the guard as its own statement and the piggybacked guard run side
by side: at 4 and 16 clients, with and without stalled replication, the
three medians differed by no more than their run-to-run spread (about 3 ms at 4
clients). An earlier estimate of 3 to 4 ms for a separate guard came from running
the variants one after another under a shifting load and was not reliable. The
test saturates the CPU, so it cannot resolve a cost below about a millisecond;
treat the guard as cheap, not as free, and measure on your own workload.

## A lost proxy
One test of each, with a proxy on another host than the clusters, a 10s lease and
a transaction running through it. No read was stale in any of them.

| What happened | Cluster settings | Reaped |
|---|---|---|
| Process frozen | defaults | Not within 60s; after the process was killed |
| All its packets dropped | defaults | Not within 60s; after its backends were terminated |
| All its packets dropped | `tcp_keepalives_idle=5`, `interval=2`, `count=3` | Not within 60s: most connections stayed open |
| All its packets dropped | the same plus `tcp_user_timeout=15000` | By itself, within 24s |

So set `tcp_user_timeout` as well as the keepalives on both clusters; keepalives
alone were not enough. The values above are test values. Nothing times out a hung
proxy, whose connections still answer.

**Spotting one.** `walpin status` shows when each proxy's oldest transaction in
flight began, and `walpin_oldest_transaction_age_seconds` gives the age. A proxy
that is hung but still renews its lease stays `live` while that age grows. A long
transaction looks the same, so walpin reports and does not act.

To recover by hand, stop the proxy process if you can. Otherwise terminate its
backends on **both** clusters, once you are sure it will not come back to finish
anything that matters; their open transactions are rolled back. `<holder>` is in
the runner's error message.

```sql
SELECT pg_terminate_backend(a.pid)
FROM walpin.backends b
JOIN pg_stat_activity a ON a.pid = b.pid AND a.backend_start = b.started
WHERE b.holder = '<holder>';
```

## Limits
- A transaction that does not call the guard is not protected.
- A transaction that hangs, or a prepared transaction left open, blocks the
  fence. The reaper does not terminate backends.
- A cluster that is down blocks reaping.
- A proxy that was only slow is permanently refused and must restart.
- Each guarded transaction takes a row lock, which writes to the database even
  for reads. The cost has not been measured.
- Fenced holder rows are never removed: one per proxy start.
- A dead proxy is reaped only once its server connections are gone. A hung proxy,
  or a host that vanishes without closing them, can hold that up; see
  [A lost proxy](#a-lost-proxy).
- A pooler between the proxy and a cluster keeps backends alive after the proxy
  dies, which holds up reaping.

## Demo
`test/demo/run.sh` kills a process during a running transaction and checks each
step. See [the test](../test/demo/reaper_test.go).
