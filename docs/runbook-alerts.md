# Runbook: what to do when an alert fires

One section per rule in [`deploy/prometheus/walpin-alerts.yml`](../deploy/prometheus/walpin-alerts.yml). Each says what the alert means,
how to look, what to do, and what has been tried. **Tried** means a test in loadlab (`targets/walpin-alerts`, `-failures`, `-store-backup`,
`-drain`, `-ha-layout`, PostgreSQL 18, one run each unless stated): the fault was caused and the metric behind the alert was read. Steps marked
**not rehearsed** come from the other documents or from reading the code. The thresholds in the rules are suggestions; the test faults
were short, so some rules would not have fired in the test for want of time, and the sections say so.

First, always:

```bash
walpin status -store-dsn "$STORE" -blue "$BLUE" -green "$GREEN"   # pins, proxies, store state, what each pin waits for
walpin check  -blue "$BLUE" -green "$GREEN"                        # the setup, including slots
```

Both only read. `walpin status -tenant NAME` shows why one tenant has not moved.

## WalpinProxyDown
**Means:** a proxy cannot be scraped: it died, or the pin store **fenced** it and it exited ("the pin store has fenced this proxy: it is refused from now on; shutting down").
**Look:** the proxy's log; `walpin status` (state `reaped`, `condemned` or missing).
**Do:** start it again. A fenced proxy never serves again by itself; a service manager must restart it ([systemd and Compose samples](operating.md#running-it-as-a-service)).
Find out why it was fenced before assuming it is safe: the usual cause is the pin store being unreachable for longer than `-lease-ttl` (10 s).
**Tried:** a pin store stopped for 20 s fenced the only proxy (it stayed down until restarted); stopped for 3 s it did not (20 retried begins, 0 failed). A PostgreSQL 16 store whose disk was full did
the same. Replacing a running PostgreSQL store with an older backup fenced both proxies. Killing one of two proxies cost clients 1 second of errors; killing both, the whole outage ([HA layout](ha-layout.md)).
Raise `-lease-ttl` above the longest store outage you accept ([downtime](downtime.md)).

## WalpinRunnerDown
**Means:** no runner. No pin is released, no dead proxy is reaped, no drain happens; proxies keep serving and pins pile up.
**Do:** start it. Two runners can run at once (active-active); start the second before the first is repaired if you have it.
**Tried:** killing one runner, or both for a while, gave clients no errors and no stale read ([HA layout](ha-layout.md)).

## WalpinHolderNotReaped
**Means:** a proxy's lease lapsed (`expired`) or it was condemned and its records have not been cleared. Its tenants stay pinned and their drains time out.
**Look:** the runner's log names the holder; `walpin status` shows the proxy and when its oldest transaction began.
**Do:** check the runner is up and can reach **both** clusters (it fences on both). If a hung proxy still holds backends, stop the process; otherwise terminate its backends on both
clusters with the SQL in [reaper](reaper.md#a-lost-proxy), only when it will not come back to finish anything. Set `tcp_user_timeout` as well as keepalives on both clusters.
**Tried:** a proxy killed with `kill -9` was reaped with the runner running, and neither `expired` nor `condemned` showed in scrapes every 2 s, so the healthy case does not trigger the alert; the case it is for (runner down or unable to fence) was **not rehearsed**. With the proxy killed its own series vanish, so this alert depends on the runner's copy of `walpin_holders` (the runner exports it too) or another proxy.
The reaping time against network faults is in [reaper](reaper.md#a-lost-proxy).

## WalpinMigrationHeld
**Means:** after a pin store failover the runner waits for replication before recording the new timeline; meanwhile proxies refuse new sessions.
**Do:** see the [failover runbook](runbook-failover.md): find the replication lag (`walpin status`, the slot alerts below).

## WalpinStoreRefused
**Means:** a cluster has seen a newer or another pin store and refuses this one: an old copy, a restored backup or a rebuilt server.
**Do:** do **not** restore an old store. If a dump and restore or `pg_upgrade` gave the store a new identity on purpose, follow
[pin-store](pin-store.md#an-out-of-date-postgresql-store) (stop everything, let replication catch up, `DELETE FROM walpin.store` on both clusters).
**Tried:** a restored old SQLite file, with replication behind at that moment, gave 7,433 stale reads; the PostgreSQL store restored from a base backup did not, for a reason I do not know (loadlab `targets/walpin-store-backup`). The dump-and-restore step was **not rehearsed**.

## WalpinSlotLost
**Means:** the server removed WAL the slot needed (`max_slot_wal_keep_size`). The subscription behind it cannot continue; `walpin check` says "its subscriber must be rebuilt".
**Effect:** while the subscription is down, pins on that cluster are never confirmed, so those tenants stay where they are; do not change the ramp.
**Do:** rebuild the subscription of the other cluster. walpin has no procedure for this: the data written during the outage must be brought across by your own means (a resync or `copy_data`),
and the two clusters compared (`walpin drift` checks the schema, not rows). **Not rehearsed.**
**Tried:** with `max_slot_wal_keep_size = 16MB` and the subscriber disabled, `walpin_slot_lost{owner="blue"}` became 1 within 35 s of 4 x 30 MB of writes; `walpin check` reported FAIL.

## WalpinSlotUnreadable
**Means:** the runner cannot read the slot (connection, permission, the slot was dropped). Pins cannot be released while it cannot be.
**Do:** check the runner's role and its connection to that cluster; `SELECT * FROM pg_replication_slots`. **Not rehearsed.**

## WalpinSlotInactive
**Means:** the other cluster is not connected to the slot: a subscription disabled, stopped or failing.
**Look:** on the other cluster, `SELECT subname, subenabled FROM pg_subscription` and its log.
**Do:** enable or repair the subscription. Replication then catches up and pins release.
**Tried:** `ALTER SUBSCRIPTION ... DISABLE` made `walpin_slot_active{owner="blue"}` 0 within 2 s and `walpin_release_wait_bytes` grow to 750 KB in 45 s at 40 writes a second;
enabling it again brought the slot back to 1 and the wait down within 30 s. Writes carried on without error.

## WalpinSlotRetainingWAL
**Means:** a slot keeps a lot of WAL (default threshold 1 GiB): its subscriber is slow, stopped or gone. It can fill the disk.
**Do:** as for an inactive slot. Setting `max_slot_wal_keep_size` bounds the disk but turns a long stall into a lost slot (above): choose deliberately.

## WalpinReleaseWaitGrowing and WalpinOldPinWrite
**Means:** replication is behind for a long time, or a tenant never goes quiet so its pin is never released.
**Look:** `walpin status` shows what each pin waits for; `-tenant NAME` for one.
**Do:** if replication: the slot sections above, then the other cluster's load and network. If a busy tenant: run the runner with `-drain-after` ([runner](runner.md#automatic-draining)).
A large transaction delays every drain until the other cluster has it ([runner](runner.md#a-drain-that-cannot-finish)).
**Tried:** the metrics rise as described under a disabled subscription. At the suggested thresholds (1 MiB growing, 10 minutes) the 45-second test faults at 40 writes a second would not have fired them: size the thresholds to your write rate.

## WalpinLongTransaction
**Means:** the oldest in-flight transaction of a live proxy is older than 5 minutes: a long transaction, an idle-in-transaction client, or a hung proxy that still renews its lease.
**Look:** `walpin status` (OLDEST BEGAN per proxy), and `SELECT pid, state, xact_start, query FROM pg_stat_activity WHERE state <> 'idle'` on the clusters.
**Do:** ask the client to finish or end that session. A hung proxy is [reaper](reaper.md#a-lost-proxy): stop the process. walpin reports; it never ends it.
**Tried:** a 40-second transaction made `walpin_oldest_transaction_age_seconds{state="live"}` reach 39.99. The same transaction blocks a drain (next section).

## WalpinDrainsFailing
**Means:** the runner's drains of busy tenants keep failing (`walpin_runner_drains_total{outcome="failed"}`). A drain fails when the tenant has a transaction that does not end within `-drain-timeout`, or replication is behind.
**Effect:** each attempt **holds the tenant's new transactions up to `-drain-timeout`** (10 s), and the runner retries 2 s later: that tenant's callers wait most of the time until it ends.
**Do:** find the old transaction (as in WalpinLongTransaction) and end it if you can; check replication. To bound the damage lower `-drain-timeout` or raise `-drain-after`, or stop draining that tenant by setting the ramp back.
**Tried:** a 60-second transaction, an idle-in-transaction client and a 1 GB transaction: the tenant stayed put, other tenants were not held (except while replication of the large one caught up), the
callers of the tenant waited up to 10 s each; 3 failed drains in 50 s were counted. Rule added to the alerts file; **it has not been run through `promtool`**.

## WalpinStoreCallTimeouts, WalpinBeginErrors and WalpinBeginRetries
**Means:** calls to the pin store are slow or failing. A begin retries for `-begin-wait` (5 s), then the client's session ends (`WalpinBeginErrors`).
**Look:** the store server and its disk (`walpin_store_call_run_seconds`), its connection count (`walpin_store_connections`), `max_connections`.
**Do:** fix the store; if it is failing over, [the failover runbook](runbook-failover.md). If it will be down longer than `-lease-ttl`, expect fenced proxies and restart them afterwards (WalpinProxyDown).
**Tried:** a 3-second store stop: `walpin_proxy_begin_retries_total` went from 0 to 20 and `begin_errors` stayed 0 (clients saw no error). A 20-second stop: the counters did not move again because the proxy was fenced (WalpinProxyDown). `store_call_timeouts_total` stayed 0 in both, so that rule would not have fired. A full store disk (PostgreSQL 16) gave SQLSTATE 53100 for the whole fault and fenced both proxies.

## WalpinStoreSnapshotHeld
**Since 0.44.0** this is far less urgent: transactions no longer rewrite the pin rows, and in the test that made 0.43.0 fall behind by minutes (800 writes a second with a session holding a snapshot) 0.44.0 ran as if nothing were held. The session still keeps vacuum from the store's other tables and should still be ended. The paragraphs below describe 0.43.0 and before.

**Means:** another session on the pin store server has had a snapshot open for more than five minutes: a dump, a session left "idle in transaction", a long report, a forgotten prepared transaction. PostgreSQL then keeps every dead version of the pin rows, each transaction has to step over more of them, and the store slows down. In a model run of the store's SQL with a snapshot held throughout, the rate fell to 4 % ([design note](design-inflight-records.md)).
**Look:** the proxy's log line "pin store: a session (...) on the pin store server has held a snapshot for ...", which names the application, user, state and pid; `walpin check`, which prints the same; on the store server `SELECT pid, usename, application_name, state, xact_start FROM pg_stat_activity WHERE backend_xmin IS NOT NULL ORDER BY xact_start`, and `pg_prepared_xacts`. `walpin_store_pins_dead_rows` shows how far it has gone.
**Do:** end that session (`pg_terminate_backend(pid)`), or commit or roll back the prepared transaction. Vacuum then catches up without help. Keep dumps and reports off the store server's primary, or give the store a server of its own.
**Slots and standbys:** a replication slot, or a query on the store's standby reported through `hot_standby_feedback`, holds vacuum back in the same way. PostgreSQL gives no time for these, so the proxy times how long the same transaction id stays held and counts that in the metric; the log line then names the slot or the standby. `walpin check` is one reading and can only say how many transactions behind it is; it warns for an inactive slot. Drop a slot nobody reads; for a standby, end its long query or turn `hot_standby_feedback` off there.
**Not covered:** the metric is 0 when the store's role cannot see other sessions (it needs `pg_monitor`).
**Tried:** a session holding a snapshot is seen by the metric, the log line and `walpin check` (unit test and by hand on the dev clusters). A long query on a real standby with `hot_standby_feedback` is seen on the primary with the standby's name, and is gone when the query ends (`TestHealthSeesAStandbysQuery`, PostgreSQL 19). A replication slot holding a horizon by itself is not tested. The alert rule itself has not been fired in a rehearsal.

## WalpinStoreNotRotating
The PostgreSQL pin store keeps in-flight records and positions in three tables each, written for 30 seconds in turn, and the
runner empties the one that comes next (it folds the positions into the pins and truncates). This alert says no runner has
managed to for 10 minutes. Nothing is unsafe and nothing stops: the tables grow, and with them the time `Release` takes.

- `walpin_store_rotation_failures_total` rising: the runner asks for the table's lock and gives up after 100 ms. Look for who
  holds it: `SELECT pid, mode, granted, a.application_name, a.state, a.xact_start FROM pg_locks l JOIN pg_stat_activity a USING (pid) WHERE relation::regclass::text LIKE 'walpin_store.%'`.
  A dump of the store database or a session left in a transaction after reading these tables is the usual one. End it.
- Rising a little under heavy load is normal: walpin's own listing queries (`walpin status`, the runner before it
  starts drains) hold the tables for longer than 100 ms at times. With proxies older than 0.48.0, a table missed
  for a whole turn can make recording the ends of transactions slow ("recording end of transaction failed" in the
  proxy's log); upgrade the proxies.
- Not rising, and the age still grows: no runner is calling `Release` at all (see the runner's own alerts), or its role may
  not truncate the tables (it must own them, or have `TRUNCATE`).
- A transaction that stays open for hours keeps its record, and so its table, from being truncated. That one table then
  keeps its dead rows until the transaction ends; the alert does not fire for it.

**Tried:** unit tests only (a fold and truncate, a table kept by a long transaction). The alert itself has not been fired.

## What this runbook does not cover
Scaling decisions, upgrades ([pin-store](pin-store.md#upgrading)), moving a migration back ([runbook-failover](runbook-failover.md)), security incidents, and a cluster failover (see
[patroni](patroni.md), [repmgr](repmgr.md), [pg-auto-failover](pg-auto-failover.md), [cloudnativepg](cloudnativepg.md)). The alert rules were checked against the exported metric names, and the faults above were
caused to see that the metrics move; the rule expressions themselves were not evaluated by Prometheus.
