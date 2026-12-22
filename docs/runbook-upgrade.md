# Runbook: a new walpin version under a running migration

Proxies and runners are replaced while the application keeps running. Sessions on a proxy end when it stops, so clients
must reconnect, to another proxy or to the new one.

## Every upgrade

1. Read the [changelog](../CHANGELOG.md) for the versions in between.
2. With the new binary: `walpin store version -store-dsn ...` (or `-store PATH`). It says whether the store's schema has
   to change. `walpin store upgrade -dry-run` lists the steps without running them.
3. If the guard changed (the changelog says so), apply `deploy/sql/guard.sql` on both clusters first.
4. Replace the runners, then the proxies one at a time. After each, `walpin status` shows it live with the new version.
5. `walpin check`, and `walpin top` for a minute: no tenant stuck, no alert.

## From 0.43 to 0.44 with a PostgreSQL store

The store's schema changes, so the order matters. **There is no way back to 0.43 once the store is upgraded.** Try it on a
copy of the store first (a dump restored elsewhere is enough to see the upgrade run).

1. Look for sessions that would block the upgrade: a dump of the store's database, or a session left in a transaction
   after reading its tables. End them.
2. `walpin store upgrade -store-dsn ...` with the 0.44 binary. It runs two steps. It waits at most 5 seconds for a table's
   lock and tries up to 12 times; if it still fails, find the session holding the lock and run it again.
3. **Replace the runners at once.** A 0.43 runner is refused by the upgraded store ("Upgrade the runner"): until a 0.44
   runner runs, no pin is released and no dead proxy is reaped. That is safe, but tenants stay where they are.
4. Replace the proxies one by one. Proxies of 0.43 and 0.44 can share the store meanwhile. `walpin status` shows each
   proxy's version, so you can see when the last 0.43 one has gone.
5. Load the new alert rule `WalpinStoreNotRotating` (`deploy/prometheus/walpin-alerts.yml`).
6. If you look into the store by hand, read `walpin_store.pins_now` and `walpin_store.inflight`, not the tables `pins` and
   `txns`.

**Tried:** this order under load on PostgreSQL 16, 18 and 19, with 15 seconds between the steps: no stale read; failed
statements only in the second in which each proxy was stopped (24 a run); about a tenth fewer writes than a run without
an upgrade in the same two minutes. Details: [pin stores](pin-store.md#upgrading).

**Not tried:** hours between the steps, the upgrade while a session holds a snapshot, more than four tenants.

With the SQLite store nothing changes in 0.44: replace the binaries as in "Every upgrade".
