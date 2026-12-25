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
3. `walpin check -proxy-role walpin_proxy -runner-role walpin_runner`: fix every failure, read every warning and note ([operating](operating.md)).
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
   what is in the way otherwise. Right after the ramp change it says "not yet" until the last pins are released;
   `-wait 2m` keeps asking until it is yes. A tenant that never gets there has a reason `walpin progress` shows.
   **With a ramp file, do not leave `-proxies` out.** Proxies reread the file every second, but one started with
   `-percent-file-reread 0`, one from before 0.45.0 that missed its `SIGHUP`, or one reading another file sends a tenant back to the other cluster as soon as its pin is released, and without `-proxies` the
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
   Instead of watching the number, you can send each proxy `SIGUSR1` once the applications have been repointed: it
   then refuses new logins, keeps serving the clients it has, and stops by itself when the last one has left
   ([draining](proxy.md#draining-stop-when-the-last-client-has-left)). An application that was not repointed gets a
   clear refusal at its next login instead of a working connection, so do this only after step 4.
6. **Ask again, then stop.** `walpin finish` once more, then stop the proxies that still run (`SIGTERM`), then the
   runners.
7. **Clean up, by hand.** walpin does none of this:
   - Replication: `DROP SUBSCRIPTION` on the cluster you ended on, so that it no longer receives from the old one.
     Keep the other direction for as long as you want the old cluster to follow as a copy; drop it when you retire
     that cluster.
   - The guard and the roles: run [`deploy/sql/cleanup.sql`](../deploy/sql/cleanup.sql) as a superuser on both
     clusters, in each database where `guard.sql` was run. It drops the `walpin` schema, takes away the privileges you
     granted `walpin_proxy` on your tables, and drops both roles. A plain `DROP ROLE walpin_proxy` fails while those
     privileges exist. If a role owns anything, the file stops and changes nothing.
   - The pin store: drop its database, or delete the SQLite file.
   - Sequences keep the step of 2 that `walpin sequences` gave them. That is harmless; change it back if you want to.

Once an application writes to the cluster directly, going back through walpin is no longer covered by anything on
this page: the old cluster still receives the writes while replication runs, but nothing checks that it has them
before a read.

**Tested** on walpin 0.45.0 (0.46.0 where the line says so), PostgreSQL 16, 18 and 19, with both store kinds, on one host, with two proxies under
load and replication stalled 3 seconds in every 8. The ramp was a file unless the line says otherwise:

| What was done | Runs | Writes | Result |
|---|---|---|---|
| Steps 1 to 6 as written, ending on green; half the clients move first, the rest 20 seconds later | 24 | 982,616 | none failed, no stale read |
| The same, going back and ending on blue | 24 | 989,875 | none failed, no stale read |
| Ending on green with one `walpin finish -wait` call | 6 | 244,201 | none failed, no stale read |
| The same with 16 tenants and 96 clients, about 1,300 to 1,700 writes a second | 6 | 892,453 | none failed, no stale read |
| The same with 32 tenants and 256 clients, up to about 1,700 writes a second | 6 | 897,290 | none failed, no stale read |
| The ramp kept in the store, paused, and a change tried while paused (PostgreSQL store) | 9 | 397,019 | the change was refused; none failed, no stale read |
| Clients behind PgBouncer in transaction pooling mode, repointed to green | 18 | 775,405 | none failed, no stale read |
| Clients behind PgBouncer in session pooling mode | 6 | 225,344 | the reload moved nobody: the gauge showed all 16 clients until the proxies stopped; 17 writes and 79 reads failed at the stop, then the clients reconnected to green; no stale read |
| The same, then `SIGUSR1` to both proxies and clients that reopen each connection after about 10 seconds (0.46.0) | 18 | 758,184 | none failed, no stale read; 2,508 connections reopened; both proxies stopped by themselves 7 to 10 seconds after the signal |
| Steps 1 to 6 with `SIGUSR1` instead of stopping the proxies, and a token on `/metrics` (0.46.0) | 18 | 738,290 | none failed, no stale read; a login tried while draining was refused with a clear message; both proxies stopped by themselves about 2 seconds after the last client left |
| Steps 1 to 6 with clusters and store on one host and proxies, runners and clients on another | 24 | 922,438 | none failed, no stale read |
| 32 tenants and 512 clients without pause, data in memory, SQLite store: 1,061 to 1,486 writes a second through the proxies | 3 | 5,131,577 | none failed, no stale read |
| The same with the PostgreSQL store: 1,158 to 3,314 writes a second through the proxies | 3 | 4,291,313 | the check said "not yet" for longer (17 seconds once, more than 25 asks twice) while drains ran; 105 writes failed on pin store timeouts in 2 runs; stale reads only in the 2 runs where clients left before the check said yes |
| The same again with the store's activity recorded (0.46.0): PostgreSQL 16 in 4 runs, 18 and 19 in 21 | 25 | 35,672,775 | PostgreSQL 16: yes after 11 to 16 seconds in 4 of 4, no stale read. 18 and 19: yes within 25 seconds in 4 of 21; in the other 17 the check said "not yet" until the clients left, with 99 to 3,905 stale reads per run; 8 writes failed in 3 runs while clients reconnected to green; no pin store timeout |
| Clients leave although the check says "not yet" (every tenant still on blue) | 6 | 151,334 | none failed; 10,028 to 11,019 stale reads per run, about one read in five |
| Half the clients never leave and the proxies are stopped | 6 | 217,757 | the gauge showed them (4 on each proxy); 29,497 writes failed after the stop; no stale read |
| One proxy is never signalled after the last ramp change; it rereads the file by itself | 6 | 227,694 | the check with `-proxies` said yes; none failed, no stale read |
| The same with `-percent-file-reread 0`, check asked without `-proxies` | 24 | 942,209 | the check said yes; stale reads in 15 of 24 runs, up to 3,583 in one |
| The same, check asked with `-proxies` | 12 | 451,225 | "not yet" every time, naming the proxy |
| Step 7 while clients write to green: `DROP SUBSCRIPTION`, `DROP SCHEMA walpin CASCADE` on both, sequence step back to 1 | 6 | 297,023 | none failed, no stale read; blue went on following green |
| Step 7 with proxies and runners on their own roles: `walpin check` on the roles, `cleanup.sql` twice, the store database dropped | 24 | 1,194,505 | no role and no store left; none failed, no stale read; the role checks, asked in 6 of the runs, passed |

`walpin finish` said "not yet" straight after the ramp change and yes 1 to 10 seconds later. With 32 tenants and
256 clients, 18 earlier runs took up to 15 seconds; two of them lost writes after the clients had left the proxies,
because the test's database container ran out of shared memory (64 MB); the 6 runs above gave it 1 GB.

The two lines with 512 clients kept the data directories in memory and checked each read against the tenant's last
confirmed write only, so they show walpin's own rate and not a real disk. The same clients connected straight to
green wrote 31,108 to 45,438 rows a second. A refused login (a client using another user than the proxy's, without
an auth file) was logged and counted by the proxy in 6 of 6 runs.

In the 17 runs where the check never said yes, the pin store was not what held it back. The pins left on blue
were all waiting to drain and had no transaction in flight; what they waited for was green confirming that it had
applied blue's writes, and green's one apply worker was 6 to 18 MB behind blue for as long as the 512 clients
wrote. A drain gives up after `-drain-timeout` (10 seconds) and is tried again, so the pins stayed and the check
went on saying "not yet", which was the right answer: the stale reads came from clients that left anyway. When
the load stopped, green caught up within a second. The pin store timeouts of the 3 earlier runs did not come back
in these 25.

It happened on PostgreSQL 18 and 19 and in none of the 4 runs on PostgreSQL 16, and the cause is a statement of
walpin's own. On PostgreSQL 18 and later the proxy asks the cluster for the connection's WAL count before and
after every client transaction, to tell reads from writes. In 18 more runs, PostgreSQL 16 and 17 said yes after
6 to 9 seconds (6 of 6); PostgreSQL 18 never did (6 of 6, also without data checksums and with
`io_method=sync`); PostgreSQL 18 with a test build that does not ask for the count said yes after 7 to 9
seconds (3 of 3), and with one that asks and ignores the answer never did (3 of 3). With the statement, green's
apply worker waited on the process array lock in about half the samples; without it, hardly ever. The same
statement failed on PostgreSQL 16 and 17, where the function does not exist: the proxy carried on as intended, but
the server logged one error per transaction (450,819 in a 100-second run).

0.46.0 asks once per transaction instead of twice on PostgreSQL 18 and later, and not at all on older servers.
With that, 9 more runs: PostgreSQL 16 said yes after 6 to 11 seconds, 19 after 13 to 14, 18 after 10 to 27 (3 of
3 each), no stale read, and no such error in the servers' logs. On 18 and 19 the apply worker still waited on that
lock in 14 to 50 of about 200 samples per run, so they remain slower than 16 at this load. With
`-no-read-detection` on the proxies, which stops the statement, PostgreSQL 18 and 19 said yes after 6 to 10
seconds (6 of 6 runs), no stale read.

51 further runs (79,667,735 writes) filled in the rest. PostgreSQL 19 behaves like 18 with the two test builds:
yes after 5 seconds without the statement (2 of 2); after 28 seconds once and not at all once with two statements
per transaction. The effect begins between 128 and 256 clients: at 64 and 128 clients read detection made no
difference on 18 or 19 (yes after 2 to 6 seconds either way, 16 runs); at 256 clients `walpin finish` said yes
after 10 to 18 seconds with read detection and after 4 to 7 with `-no-read-detection` (4 runs each). The fix does
not always carry 512 clients in memory: with it, `walpin finish` said yes in 26 of 30 runs on 18 and 19 (19: 11 of
11; 18: 15 of 19). In the four runs on 18 where it never did, the clients that left anyway read 84 to 1,347 stale
rows. With the clusters' data on a disk (one NVMe disk)
the effect was not seen at 512 clients: yes after 6 to 8 seconds on 18 and 19 with read detection, 7 to 11
without, 7 to 11 on 16 (10 runs). The disk slows every commit, so fewer statements reach that lock.

0.46.0 therefore also has a write window (`-write-window`, 1 second by default): once a tenant is measured to
have written, the proxy does not ask about its transactions for that long and counts them as writes. With it,
PostgreSQL 18 and 19 said yes after 4 to 10 seconds in 8 of 8 runs and 16 after 7 and 9, no stale read; 99% of
the transactions were not asked about. In the same batch, with `-write-window 0`, PostgreSQL 18 said yes after
10 to 14 seconds in 3 runs and never in the fourth (437 stale reads) ([proxy](proxy.md#limits)).

The few failed writes of the 512-client runs had another cause: the proxies' `-max-pending-logins`. The load tool
connects 256 clients to each proxy in the same second, and a proxy of that build closed logins beyond that limit (100 by
default) without a message; 0.46.0 refuses them with an error, logs and counts them, and its default limit is `-max-client-conns`. With a limit of 100 set by hand, 4 of 6 runs
had refusals (14 to 52 per proxy) and none had a failed write: a refused client went on to the other proxy in
its connection string. At a limit of 10: 2,323 refusals, 339 failed writes, each with the proxy's message. With the default, writes failed in 7 of 29 runs (1 to 4 in each); with a limit of
1,000, none in 12 of 12; with a limit of 10, 324 writes failed in one run
([proxy](proxy.md#limits)).

With PgBouncer in session pooling mode, repointing and reloading is not enough: the applications' sessions have
to end first. Draining the proxies does that without errors when the applications reopen their connections from
time to time ([procedure](pgbouncer.md#session-pooling-without-errors)). An application that never closes its
connections has to be restarted.

**Not tested:** the 512-client load on more than one kind of disk, or more than two runs of each client count; proxies on more than one host; a slow or lossy network.

## What this runbook does not cover

- Schema changes during the migration: they are not replicated ([limits](limits.md)).
- Moving between PostgreSQL major versions has its own notes in the [limits](limits.md).
- How long each step should run. That depends on your tenants; walpin only shows when a step has finished moving.
