# Runbook: a migration from start to finish

The order of work for moving tenants from blue to green, with the command for each step and where its details are.
It adds nothing new: every step is described in the page it links to, and what was tested is said there.
For a store failover see the [failover runbook](runbook-failover.md), for alerts the [alert runbook](runbook-alerts.md),
for a new walpin version the [upgrade runbook](runbook-upgrade.md).

## 1. Before the day

1. Two clusters replicating both ways, with the same schema ([examples](examples.md)).
2. The guard and the roles on both clusters, a pin store, `walpin init` ([README](../README.md#running-it)). More than one
   proxy host needs the PostgreSQL store, in a database of its own, with `min_wal_size` of 1 GB or more
   ([pin stores](pin-store.md)).
3. `walpin check -proxy-role walpin_proxy`: fix every failure, read every warning and note ([operating](operating.md)).
4. `walpin drift` and `walpin sequences`: the schemas match and the sequences cannot collide.
5. `walpin plan -tenants-file tenants.txt -steps 1,5,25,50,100`: which tenants each step moves. Keep the output.
6. Alerts and the dashboard loaded ([operating](operating.md#dashboard-and-alerts)); someone knows the
   [alert runbook](runbook-alerts.md).
7. With a PostgreSQL store: `-begin-wait` chosen and a store failover rehearsed ([failover runbook](runbook-failover.md)).
8. Decide how you go back (step 5) and who decides it.

## 2. Start at nothing

Start the runners, then the proxies, with the ramp at 0 (`-percent 0`, a ramp file, or `-ramp-store` and
`walpin ramp set 0`). Point the application at the proxies. Everything still goes to blue.

- `walpin status`: the proxies are listed as live, with their version.
- `walpin top -tenants-file tenants.txt -blue ... -green ...` in a terminal you keep open: every tenant is where the ramp
  wants it.

Run like this for as long as it takes to trust the proxy in the path. Nothing has moved yet.

## 3. Raise the ramp, one step at a time

For each step of the plan:

1. Raise it: `walpin ramp set 5` (ramp in the store), or edit the ramp file and send each proxy `SIGHUP`
   ([proxy](proxy.md)).
2. Watch `walpin top`, or `walpin progress` for the counts: tenants "waiting to move" should fall to none. A tenant waits
   for a transaction in flight, for green to confirm its last write, or for a drain.
3. Check the application's own errors and latency, and green's load, before the next step.

A tenant that writes without pause never moves by itself. Start the runner with `-drain-after` to have such tenants paused
for a moment and moved ([runner](runner.md)); read [what "no downtime" means](downtime.md) first.

Stop raising and find out why if: an alert fires, "waiting for the other cluster" grows instead of falling (replication is
behind: `walpin_release_wait_bytes`), or the application's errors rise. `walpin ramp pause -reason "..."` holds the ramp
where it is.

## 4. At 100

`walpin progress` shows every tenant on green and none waiting. Blue still receives green's writes by replication and
is your way back. Keep both clusters and walpin running until you have decided not to go back.

## 5. Going back

Set the ramp to 0, or fix single tenants to blue (`walpin ramp set 25 acme=blue`, or a line in the ramp file). Each
tenant returns once blue has its writes; watch it the same way. This works as long as replication runs both ways and the
schemas stay compatible ([limits](limits.md)).

## 6. Ending the migration

walpin has no command for this, and it is not tested as a procedure. What has to be true before the proxies are taken out
of the path: the ramp has been at 100 with no tenant waiting, `walpin status` shows no pin and no transaction in flight,
and the application has been stopped or switched to green in a way that cannot leave a session writing to blue. Then
stop the proxies and runners, and remove the subscriptions, the guard schema and the roles yourself.

## What this runbook does not cover

- Schema changes during the migration: they are not replicated ([limits](limits.md)).
- Moving between PostgreSQL major versions has its own notes in the [limits](limits.md).
- How long each step should run. That depends on your tenants; walpin only shows when a step has finished moving.
