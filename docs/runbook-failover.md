# Runbook: choosing `-begin-wait` and rehearsing a pin-store failover

See also [what "no downtime" does and does not mean](downtime.md).

**Who this is for:** whoever runs the proxy and its [pin store](pin-store.md).
**What it protects:** client sessions during a short failure of the pin store (or
of a cluster's connections). **What it does not:** the proxy is fenced if the
store is gone for longer than `-lease-ttl` (10s by default) and the runner
condemns it; then every session ends and the proxy must be restarted, whatever
`-begin-wait` is. See
[proxy: Limits](proxy.md#limits) for the mechanism.

Do the whole rehearsal on **staging** first, with load that looks like
production. Nothing here needs production, and nothing here should be tried there
first.

## 0. Before you start
| Check | How | Why |
|---|---|---|
| The proxy exposes metrics | start it with `-metrics-listen 127.0.0.1:9100` | the steps read counters from `/metrics` |
| You know the store's failover tool | Patroni (see [Patroni](patroni.md)), CloudNativePG (see [CloudNativePG](cloudnativepg.md)), [repmgr](repmgr.md), [pg_auto_failover](pg-auto-failover.md), a managed service's "failover" button, or `pg_ctl promote` | step 3 triggers it |
| A load generator exists | `pgbench`, see step 2 | clients must be running when it fails |
| Nobody else is using the staging proxy | ask | their sessions will be cut if you get it wrong |
| You can restart the proxy | you have the command | if it is fenced, only a restart helps |
| `walpin status` works | `walpin status -store-dsn "$WALPIN_STORE_DSN"` | you read in-flight records with it at the end |

Write down the current `-begin-wait` and `-lease-ttl` of the proxy.

## 1. Measure how long your failover takes
The number you need is **from the moment the old primary stops answering to the
moment the new one accepts a write**, as a client of the store sees it.

1. From a shell on the proxy's host, start a probe that logs the time of every
   success and failure, every 100 ms:
   ```bash
   while true; do
     if psql "$WALPIN_STORE_DSN" -XqtA -c "SELECT 1" >/dev/null 2>&1; then r=ok; else r=FAIL; fi
     echo "$(date +%T.%N | cut -c1-12) $r"; sleep 0.1
   done | tee /tmp/store-probe.log
   ```
   (If `-store-dsn` lists several hosts with `target_session_attrs=read-write`,
   use that same DSN: it is what the proxy uses.)
2. Trigger the failover with your tool (step 3 of the rehearsal does this under
   load; you can do both at once).
3. Stop the probe. The failover time is the span between the first `FAIL` and
   the first `ok` after it. Repeat three times and take the **longest**.
4. Note **how the store fails**, because it changes the answer:
   - *Refuses* (the probe's `FAIL` lines come back at once): each retry is quick.
   - *Hangs* (the probe stalls for seconds before each `FAIL`; a frozen VM, a cut
     network, a firewall that drops): every attempt also waits for
     `-store-timeout` (5s by default), so the proxy notices later and recovers
     later. Add one `-store-timeout` to the figure; `-begin-wait` must exceed
     `-store-timeout` or nothing is retried. See [what was
     measured](#what-was-measured).

## 2. Choose the value
```
begin-wait = 1.5 x the longest measured failover        (at least 2 s)
           + -store-timeout, if your store hangs instead of refusing
```
Then check it against the two limits:
- **Below `-lease-ttl`.** If the number is larger, raise `-lease-ttl` first
  (the runner reaps a proxy whose lease ran out; see [reaper](reaper.md)), or
  accept that longer outages end sessions.
- **Below what your application treats as a hung query.** During the wait a
  client's `BEGIN` or first statement just takes that long. If your driver or
  pool times out earlier (`statement_timeout`, `socketTimeout`,
  `connect_timeout`), it will give up before the proxy does.

Restart the staging proxy with `-begin-wait <value>`.

## 3. Rehearse under load
1. Create the load script, `txn.sql`, one write per transaction on the tenant:
   ```sql
   \set k random(1, 1000)
   INSERT INTO customers VALUES ('rehearsal-' || :k, 'x')
     ON CONFLICT (tenant) DO UPDATE SET address = excluded.address;
   ```
   (Use your own table; the point is a write that goes through the proxy.)
2. Take the counters before:
   ```bash
   curl -s 127.0.0.1:9100/metrics | grep -E 'walpin_proxy_(begin_|transactions_total)' > /tmp/before.txt
   ```
3. Start the load, 8 clients, 2 minutes, one line of progress per second:
   ```bash
   pgbench -h <proxy> -p 6432 -U app acme -n -f txn.sql -c 8 -T 120 -P 1
   ```
   Leave it running in this terminal.
4. After about 20 seconds, in another terminal, **trigger the failover** with the
   tool you named in step 0. Note the wall-clock time.
5. Watch the pgbench progress lines. They show the transaction rate falling to
   about zero for the length of the failover and then recovering. A line such as
   `client 3 aborted` or `connection to server was lost` means that client's
   **session ended**: the wait was too short.
6. When pgbench finishes (or after 60 s of recovery), take the counters again and
   read the log:
   ```bash
   curl -s 127.0.0.1:9100/metrics | grep -E 'walpin_proxy_(begin_|transactions_total)' > /tmp/after.txt
   diff /tmp/before.txt /tmp/after.txt
   grep -E "retrying for up to|started after waiting|gave up starting" <proxy log>
   ```

## 4. Read the result
| What you see | What it means | What to do |
|---|---|---|
| `begin_errors_total` unchanged, pgbench shows no aborted client | The wait covered the failover | Done. Record `begin_wait_max_seconds`; if it is over 70% of `-begin-wait`, raise `-begin-wait` by half and rehearse again |
| `begin_errors_total` rose, "gave up starting a transaction after ..." in the log, clients aborted | The failover was longer than the wait | Raise `-begin-wait` to 1.5 x the "gave up" time plus the failover you measured, and rehearse again. Stay below `-lease-ttl` |
| `begin_retries_total` rose, `begin_wait_max_seconds` near the failover time | Working as intended | Compare `begin_wait_max_seconds` with step 1: it should be close to it, or longer by `-store-timeout` for a hanging store |
| `begin_retries_total` did not move although the failover happened | The proxy never saw the failure: the DSN may point at a pooler, or the failover was faster than one attempt | Nothing to fix; check step 1's probe |
| The proxy exited, or logs "is refused from now on; shutting down" | The store was gone longer than `-lease-ttl`, or the new store is not the one the clusters have seen | Not a `-begin-wait` problem. See [pin store](pin-store.md) and [operating](operating.md); restart the proxy |
| pgbench errors are about something else (deadlock, constraint) | Your script, not the failover | Fix the script and repeat |

## 5. Check that nothing was left behind
1. `walpin status -store-dsn "$WALPIN_STORE_DSN"` (or `walpin top`, which refreshes) shows the tenants and any
   transactions **in flight**. Right after the rehearsal there may be a few;
   after 30 s there should be none from the staging proxy. A record that stays is
   a transaction the proxy could not record: it keeps its tenant pinned until the
   [reaper](reaper.md) clears it (the runner does this once the proxy's lease runs
   out).
2. The runner's log should show no failed drains and the proxy's no repeated
   "recording end of transaction failed" lines.
3. Run a normal client query through the proxy and confirm it works.

If any check fails, **stop** and do not repeat the rehearsal until the cause is
known.

## 6. Make it permanent
1. Put the value in the proxy's service file or compose file, with a comment
   naming the rehearsal's date and the failover time you measured.
2. Add alerts (see [operating](operating.md#metrics)):
   - `increase(walpin_proxy_begin_errors_total[5m]) > 0`: sessions are being
     ended; page someone.
   - `walpin_proxy_begin_wait_max_seconds > 0.7 * <begin-wait>`: a failover came
     close; raise the wait. (The gauge resets when the proxy restarts.)
3. Repeat the rehearsal when the store, its failover tool or its network changes,
   and at least twice a year.

## What was measured
`TestStoreOutage` (`test/proxy/outage_test.go`) automates a smaller version of
steps 3 and 4 on one machine: four clients write in a loop, the store goes away
for 1, 3 or 8 seconds, and it counts sessions lost for several `-begin-wait`
values, and checks that the proxy's own `walpin_proxy_begin_wait_max_seconds`
matches the outage (3.19s for a 3s outage, 8.38s for 8s). Run it for the outage lengths you measured in step 1, in both modes:
```bash
dev/run.sh env WALPIN_OUTAGE=1 WALPIN_OUTAGE_MODE=refuse WALPIN_OUTAGE_LENS=2s,6s WALPIN_OUTAGE_WAITS=0s,8s WALPIN_RUN=TestStoreOutage test/proxy/run.sh
dev/run.sh env WALPIN_OUTAGE=1 WALPIN_OUTAGE_MODE=hang   WALPIN_OUTAGE_LENS=2s,6s WALPIN_OUTAGE_WAITS=0s,8s WALPIN_RUN=TestStoreOutage test/proxy/run.sh
```
`refuse` is a store that refuses connections; `hang` is one that stops answering
without closing (through a forwarder that freezes traffic). The results are in
[proxy: Limits](proxy.md#limits). This does not replace the rehearsal: it uses a
single store on one machine, not your failover tool.

Results on one machine (4 clients; "lost" is sessions the proxy ended):

| Store | Outage | `-begin-wait` 0 | 5s | 15s |
|---|---|---|---|---|
| refuses | 3s | 451 lost | none, slowest 3.2s | none, slowest 3.2s |
| refuses | 8s | 1166 lost | 4 lost | none, slowest 8.4s |
| hangs | 1s, 3s | none, slowest = the outage | none | none |
| hangs | 8s | 3 lost, slowest 5.0s | 3 lost | none, slowest 8.1s |
| hangs | 12s | 6 lost | 7 lost | none, slowest 12.1s |

A hang shorter than `-store-timeout` costs a slow transaction and nothing else;
a longer one needs `-begin-wait` above both.
