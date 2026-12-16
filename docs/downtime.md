# What "no downtime" does and does not mean

walpin's pitch is moving tenants between two PostgreSQL clusters without a
maintenance window. That is true of the move and false as a general promise.
This page says which is which, with the measurements behind it.

## What the move gives you
While tenants move between blue and green, in the tests here:

- **No stale reads.** A read after a write never sees older data than that write.
- **No lost writes.** Everything a client saw acknowledged was there afterwards.
- **No client errors from the move itself.** The tests that moved tenants under load
  counted zero failed reads and writes, up to a two-hour run with 200 tenants.

No tenant is switched off to be moved, and clients keep one connection string.
That is the claim, and it is about the move.

## Expectations and reality
Anyone who has migrated with logical replication knows the shape of it: copy the data, let
the subscriber catch up, and then there is a **cutover**. The usual cutover stops writes on the old
database, waits until the new one has every change, repoints the application, and starts writes
again. The write freeze is the downtime, and it is the step logical replication itself does not
remove: replication runs in the background and is always a little behind, so something has to make
the application wait for it. People hope a better tool can skip the wait. It cannot make
replication instant, so the question is only who waits and for how long.

walpin's answer is to make only the tenant that just wrote wait, and only to the extent of its own
replication lag. After a tenant's write, its reads stay on the cluster that took the write (the pin)
until the other cluster has that write, and then the tenant moves. There is no global freeze and no
moment when every tenant is stopped. That is what the tests measured as "no stale reads, no lost
writes, no errors in moves". It is a real difference from a cutover, and it is the whole of what
"no downtime" can honestly claim here.

What it does not remove is everything else on the path. A cutover has one planned pause that you
choose the time of. walpin trades it for new things that can fail at any time, and they are the rest
of this page: a pin store that has to be highly available, a proxy that sessions go through, and
the clusters themselves. Logical replication also carries data, not everything in the database
(sequences, schema changes and large objects, for example, need their own handling), which is a
reason migrations are not seamless whatever tool moves the sessions; see the [limits](limits.md).

## What it does not give you
**Every transaction goes through walpin's pin store.** If the store cannot take a
write, the proxy cannot start a transaction. It waits for `-begin-wait` (5 s by
default), then ends the session with an error; the client must reconnect and
retry. So a pin store failover is a stall that clients see, however safe it is for
the data. The same applies to a proxy restart (its sessions end) and to losing a
cluster (writes not yet replicated are lost to the other side).

How long the stall lasts depends on the tool that runs the store. Measured here,
one rig each, PostgreSQL 18 unless said, with the load of 16 clients over four
tenants, the store's primary killed 15 s into a 90 s run:

| Store run by | Primary stops → a client can write again | Failed writes / reads in the run | Stale reads |
|---|---|---|---|
| Manual promotion (a script) | about 8 s | 0 to 3 / 13 to 16 | 0 |
| CloudNativePG 1.31.0, pod deleted | 3.4 to 4.3 s by the cluster status; clients wrote again after 7 to 10 s (measured in the switchover and two-lost runs) | 0 to 5 / 11 to 16 | 0 |
| repmgr 5.5.1 | 8 to 9 s | 0 to 7 / 9 to 16 | 0 |
| repmgr 5.5.1, three nodes, two witnesses, quorum sync | writes above 100 a second again after 10 to 11 s | 0 to 5 / 11 to 16 | 0 |
| Patroni 4.1.6 (`ttl: 30`) | 29 to 30 s | 24 to 29 / 51 to 56 | 0 |
| pg_auto_failover 2.2, default timers (PostgreSQL 17) | 51 s in the run measured (promoted at 21 s in all three) | 51 to 54 / 106 to 109 | 0 |
| pg_auto_failover 2.2, timers shortened | 10 to 12 s (promoted in 5 to 11 s) | 1 to 13 / 15 to 23 | 0 |
| CloudNativePG, a whole node lost | 64 to 75 s by the cluster status, once 394 s | 72 to 80 / 144 to 179 | 0 |

The old primary returning did not stall the running proxy or make a read stale in any of the tools: Patroni
rejoined it as a standby, while pg_auto_failover and repmgr brought it back as a second primary on its old timeline.
With repmgr, about 30 seconds after the return every *new* connection made with the store's connection string went to
that second primary, because it was listed first and accepted writes. A restarted proxy could end up on it. Two things to take from the table. First, **the stale reads column is the point of
walpin and it stayed at zero in every run**, so data was never wrong. Second, the
"failed" columns are the cost, and they are counted per run of 90 seconds, not per
failover: a longer or busier load fails more. Treat the figures as the order of
magnitude for a tool and a configuration like these, not as a promise for yours.

## What to do about it
1. **Measure your own failover** with the [runbook](runbook-failover.md) before you
   rely on it, and set `-begin-wait` above it (otherwise sessions fail
   during the stall; above it, they only wait).
2. **Set `-lease-ttl` above the failover, too.** A proxy that cannot reach its
   store for longer than the lease is fenced and shuts down; the default is 10 s.
   All the runs above used `-lease-ttl 60s`; a 30 s failover with the default would
   have fenced the proxy (not tested), and it would have had to be started again.
   Run the proxy under a supervisor that does.
3. **Make the application retry.** A failed session at the wrong moment is a normal
   event here. Retrying a transaction that did not commit is safe; walpin does not
   make a charge or an email idempotent ([limits](limits.md)).
4. **Pick a store setup that fails over quickly**, and give the store its own host or
   fast disk. A slow disk cost throughput as well as failover time in the CloudNativePG test.
5. **Decide what happens to the old primary.** Rejoin it straight away, fence it, or at least list the nodes in the
   connection string in the order you want new connections to prefer. With repmgr, keep enough WAL (`wal_keep_size`)
   for `node rejoin --force-rewind`. Cutting a primary off from its standby and witness left two primaries unless it
   was fenced, and the fence only fired with a short `wal_sender_timeout` ([repmgr](repmgr.md)).
6. **If you use synchronous replication, have two standbys.** With one, losing it stops commits, and after a failover
   the promoted node waits for a standby that may not exist. A quorum over two standbys kept writing.
7. **Say what you mean.** "No stale reads, no lost writes, no errors from the move"
   is what the tests support. "No downtime" is not, for as long as the pin store can
   fail over.

Where each number comes from: [Patroni](patroni.md), [CloudNativePG](cloudnativepg.md),
[repmgr](repmgr.md), [pg_auto_failover](pg-auto-failover.md) and the [test plan](test-plan.md).
