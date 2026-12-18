# High-availability layout

How to run the proxy, the runner and the pin store so that the loss of one host does not
cause a stale read or stop the migration for long. What is tested is at the end; read it
before you rely on this.

## The layout

```
 clients ──► load balancer (or a client host list) ──► proxy A, proxy B (one per host, two or more)
                                                         │         │
                                                         ▼         ▼
                                                  PostgreSQL pin store  ◄──  runner 1, runner 2 (two hosts)
                                                  (primary + synchronous standby, own failover tool)
                                                         ▲
                              proxies and runners also connect to blue and green
```

- **Proxies:** two or more, on different hosts, all with the same `-store-dsn`, `-tenants` and
  ramp file. A proxy keeps no pins of its own; they are in the store. Clients reach them through
  a load balancer or a connection string that lists them all (`host=a,b` in libpq and pgx).
- **Runners:** two or more, on different hosts from each other, same store and the same
  `-percent-file`. They are active-active, not leader and standby: [`walpin run`](runner.md) is safe to run more than
  once on a store, so a "standby" runner is a second running runner. Each does its own
  drains (`-drain-max` is per runner).
- **Pin store:** [PostgreSQL with a synchronous standby](pin-store.md), failed over by Patroni,
  repmgr, pg_auto_failover or CloudNativePG, with the connection string listing both nodes
  (`target_session_attrs=read-write`). SQLite is for one proxy host only and gives no HA.
  The [runbook](runbook-failover.md) covers a store failover and `-begin-wait`.
- **Clocks:** NTP on every proxy and runner host. Leases, holds and drains depend on time.

## What each failure does

| Failure | What happens | What you do |
|---|---|---|
| A proxy dies | Its clients' connections break; they reconnect to another proxy. After `-lease-ttl` (default 10 s) a runner condemns and fences it and clears its record (`reaped` in `walpin status`). | Restart it. A fenced proxy must be restarted ([operating](operating.md#running-it-as-a-service)). |
| A runner dies | The other runner carries on. Nothing visible to clients. | Restart it. |
| Every runner is down | Writes and reads carry on. Pins are not released and no drain starts, so tenants stay where they are. Nothing is lost. | Restart a runner. `walpin_oldest_pin_write_age_seconds` and `walpin_release_wait_bytes` show it. |
| Every proxy is down | Clients get errors for as long as no proxy is up. No stale read. | Restart a proxy. Keep proxies on separate hosts so this takes more than one failure. |
| The pin store is unreachable for longer than `-lease-ttl` (a full disk on PostgreSQL 16 did this for 30 s) | The heartbeats fail, the runner or the store fences the proxies and they shut down ("the pin store has fenced this proxy"). No stale read; clients fail until the proxies are back. | Run every proxy under a service manager that restarts it ([operating](operating.md#running-it-as-a-service)). |
| The pin store primary dies | See the [runbook](runbook-failover.md): the store's failover tool promotes the standby; walpin refuses sessions until the new store's timeline is recorded, and the runner holds migrations until replication has caught up ([pin-store](pin-store.md)). | Follow the runbook. |

## Rules for the layout

1. Every proxy and every runner uses the **same store**. Two proxies with separate pin stores on the same clusters
   do not see each other's pins and can serve stale reads ([limits](limits.md)).
2. Every proxy and runner uses the same `-percent-file` (or the same `-percent`) and the same `-min-hold`.
3. Keep `-lease-ttl` longer than the longest store failover you expect, or the runner condemns live proxies after an outage
   ([pin-store](pin-store.md)).
4. Put the runners where an outage of one proxy host does not also take a runner. At least two runner hosts.
5. Alert on `walpin_oldest_pin_write_age_seconds`, `walpin_release_wait_bytes`, `walpin_runner_held_seconds`
   and on a runner that is not running ([operating](operating.md#metrics)).

## What was tested

A rig in loadlab (`targets/walpin-ha-layout`) runs this layout under the stale-read load: two proxies, two runners
and one PostgreSQL pin store, blue and green replicated both ways, 16 clients over four tenants checking every read,
the ramp flipping between 0 and 100 % every 8 s, replication stalled 3 s in every 8 s, 60 s per case, one component
killed (SIGKILL) at 20 s. Every client lists both proxies, its own first.

| Killed at 20 s | Stale reads (PostgreSQL 16, 18, 19) | Seconds with client errors | Failed writes and reads |
|---|---|---|---|
| Nothing (control) | 0, 0, 0 | none | 0 and 0 |
| One proxy (a, then b), not restarted | 0, 0, 0 | 1 | 0 to 2 writes, 6 to 8 reads |
| One proxy, restarted after 15 s | 0, 0, 0 | 1 | 1 to 2 writes, 6 to 7 reads |
| One runner, not restarted | 0, 0, 0 | none | 0 and 0 |
| One runner, restarted after 15 s | 0, 0, 0 | none | 0 and 0 |
| Both runners, restarted after 20 s | 0, 0, 0 | none | 0 and 0 |
| Both proxies, restarted after 10 s | 0, 0, 0 | 11 (the whole outage) | about 7,100 to 7,200 writes, 14,200 to 14,400 reads |

24 runs, one per case and version. A failed count is of attempts by clients that retry at once, so a
10-second outage of every proxy shows thousands. The surviving proxy took the killed one's clients in
the same second. At the end of every run `walpin status` showed no pins left, and a killed proxy
showed as `reaped`. Writes were lower in the runs where a proxy was killed (PostgreSQL 19: 26,881 in the control,
21,394 with proxy a killed). That is one run each on one machine, not a capacity figure.

Not tested, so do not assume:
- A load balancer or health checks (the clients listed both proxies themselves).
- Components on separate hosts or a network partition between them (all on one machine in containers).
- A synchronous standby for the pin store, or a store failover in this layout (the store failover has its own tests, see [production readiness](production-readiness.md)).
- Longer outages than the ones above, more than two proxies or runners, other loads, PostgreSQL versions other than those listed.
- A rolling restart of all proxies (T4.3) and a kill of a proxy that holds a drain mid-flight.
