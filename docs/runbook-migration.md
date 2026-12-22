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

The migration ends when every tenant is on one cluster and the applications connect to that cluster without walpin.
The cluster is green after a full move, or blue if you went back. The order matters: an application that leaves the
proxies too early reads from a cluster its tenant is not on.

1. **Send everything to one side.** `walpin ramp set 100` (or the ramp file and `SIGHUP`), and remove any line that
   fixes a tenant to blue. To end on blue instead: `walpin ramp set 0`, and no tenant fixed to green.
2. **Ask whether it is safe.** `walpin finish -store-dsn ... -proxies HOST:PORT,...` (add `-to blue` to end on blue;
   `-ramp-file FILE` if the proxies use a ramp file). `-proxies` lists every proxy's `-metrics-listen` address. It
   changes nothing. It exits 0 when the ramp sends every tenant to that cluster, no pin holds a tenant on the other
   one, no transaction is in flight there, no drain is running, and every proxy runs that ramp; it exits 3 and names
   what is in the way otherwise. Right after the ramp change it says "not yet" until the last pins are released. A
   tenant that never gets there has a reason `walpin progress` shows.
   **With a ramp file, do not leave `-proxies` out.** A proxy that never loaded the last change (no `SIGHUP`, or
   another file) sends a tenant back to the other cluster as soon as its pin is released, and without `-proxies` the
   command cannot see that.
3. **Freeze the ramp.** From here on nothing may send a tenant back. With the ramp in the store:
   `walpin ramp pause -reason "ending the migration"`. With a ramp file: leave the file alone.
4. **Move the applications, at your own pace.** Point each one at the cluster's own address, one at a time if you
   like. Sessions through the proxies and sessions straight to the cluster may run side by side: both now reach the
   same cluster. Leave the proxies and runners running until the last application has moved.
5. **Wait until the proxies are idle.** `walpin finish -proxies ...` prints how many clients are logged in to each
   proxy; the same number is `walpin_proxy_client_connections` on each proxy's metrics address. It must be 0 on all
   of them. A client that is still there when its proxy stops gets "connection refused" from then on: an outage for
   that application, not wrong data.
6. **Ask again, then stop.** `walpin finish` once more, then stop the proxies (`SIGTERM`), then the runners.
7. **Clean up, by hand.** walpin does none of this:
   - Replication: `DROP SUBSCRIPTION` on the cluster you ended on, so that it no longer receives from the old one.
     Keep the other direction for as long as you want the old cluster to follow as a copy; drop it when you retire
     that cluster.
   - `DROP SCHEMA walpin CASCADE` on both clusters removes the guard; then the proxy and runner roles.
   - The pin store: drop its database, or delete the SQLite file.
   - Sequences keep the step of 2 that `walpin sequences` gave them. That is harmless; change it back if you want to.

Once an application writes to the cluster directly, going back through walpin is no longer covered by anything on
this page: the old cluster still receives the writes while replication runs, but nothing checks that it has them
before a read.

**Tested** on walpin 0.45.0, PostgreSQL 16, 18 and 19, with both store kinds, on one host, with two proxies under
load, a ramp file, and replication stalled 3 seconds in every 8. One run per combination, so 6 runs per line:

| What was done | Writes | Result |
|---|---|---|
| Steps 1 to 6 as written, ending on green; half the clients move first, the rest 20 seconds later | 242,573 | none failed, no stale read |
| The same, going back and ending on blue | 245,747 | none failed, no stale read |
| The same with 16 tenants and 96 clients, about 1,300 to 1,700 writes a second | 892,453 | none failed, no stale read |
| Clients leave although the check says "not yet" (every tenant still on blue) | 151,334 | none failed; 10,028 to 11,019 stale reads per run, about one read in five |
| Half the clients never leave and the proxies are stopped | 217,757 | the gauge showed them (4 on each proxy); 29,497 writes failed after the stop; no stale read |
| One proxy never loads the last ramp change, check asked without `-proxies` | 469,805 in 12 runs | the check said yes; stale reads in 8 of 12 runs, up to 3,583 in one |
| The same, check asked with `-proxies` | 225,184 | "not yet" every time, naming the proxy |
| Step 7 while clients write to green: `DROP SUBSCRIPTION`, `DROP SCHEMA walpin CASCADE` on both, sequence step back to 1 | 297,023 | none failed, no stale read; blue went on following green |

`walpin finish` said "not yet" straight after the ramp change and yes 1 to 8 seconds later.

**Not tested:** clients behind a connection pooler such as PgBouncer (clients holding their own connections were);
dropping the proxy and runner roles and the pin store in step 7; a ramp kept in the store instead of a file; more
than 16 tenants or about 1,700 writes a second; more than one run per combination.

## What this runbook does not cover

- Schema changes during the migration: they are not replicated ([limits](limits.md)).
- Moving between PostgreSQL major versions has its own notes in the [limits](limits.md).
- How long each step should run. That depends on your tenants; walpin only shows when a step has finished moving.
