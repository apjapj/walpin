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
- A publication exists and **does not include the `walpin` schema**.
- A subscription exists on each side, with `origin = none`, and is enabled.
- The replication slot that the other side uses (`from_blue` on blue and
  `from_green` on green; `-blue-slot` and `-green-slot` rename them) exists and
  is active.

It never changes anything. The connection error is not printed, since it can
echo parts of a connection string.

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

## Health checks
With `-metrics-listen`, both commands also answer:

| Path | Answers |
|---|---|
| `/healthz` | 200 while the process runs |
| `/readyz` | 200, or 503 from a proxy that is shutting down or fenced |

Point a load balancer or a Kubernetes readiness probe at `/readyz`. During a
shutdown the proxy keeps answering it until it exits. It does not check the
clusters or the pin store. The runner's `/readyz` is always 200 while it runs.

## Metrics
`walpin proxy` and `walpin run` take `-metrics-listen host:port` and serve
Prometheus text at `/metrics`. There is no authentication, so bind it to loopback
or a private network. Metrics are aggregates; no tenant is named.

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
| `walpin_proxy_transactions_total{cluster,kind}` | The proxy: read, write or unknown (counted as a write) |
| `walpin_proxy_begin_errors_total` | The proxy: transactions refused |
| `walpin_proxy_pending_completions` | The proxy: ended transactions it is still trying to record |
| `walpin_proxy_refused_logins_total` | The proxy: logins refused for [settings](proxy.md#settings-the-proxy-cannot-apply) it cannot apply |
| `walpin_proxy_ignored_settings_total{when}` | The proxy: client settings that did not take effect, at `login` or in a `session` |
| `walpin_ramp_percent`, `walpin_ramp_overrides` | The proxy: current ramp, and tenants fixed by the ramp file |
| `walpin_runner_drains_total{outcome}` | The runner: drains started, done and failed |

Worth alerting on: `walpin_release_wait_bytes` or `walpin_oldest_pin_write_age_seconds`
growing for a long time (replication is stuck, or a tenant never goes quiet),
`walpin_holders{state="expired"}` or `"condemned"` above zero for more than a
minute (a proxy died and the runner is not reaping), and
`walpin_slot_readable == 0`, a `walpin_oldest_transaction_age_seconds` far above
your longest expected transaction (a hung proxy, or a long transaction), and `walpin_store_accepted == 0` for more than a
few seconds.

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
