# Proposal: the in-flight records and the pin row at high rates

Status: **option F is built in 0.44.0** (store schema versions 2 and 3; see [pin-store.md](pin-store.md)). The rest of this page is the record of how it was decided: written 2026-12-21 from the loadlab `walpin-churn` runs, when nothing was built.

## The question

The PostgreSQL pin store writes, for every transaction, one row into `walpin_store.txns` at `Begin` and deletes it at
`Complete`, and `Complete` updates the tenant's row in `walpin_store.pins`. Two things could limit this at rates above what
walpin has been run at (800 transactions a second through a proxy):

1. The in-flight table is inserted into and deleted from all the time, so it depends on vacuum.
2. The pin row is updated in place, so every update leaves a dead version that only vacuum removes.

## What was measured

The store's SQL as of 0.42.0, with `pgbench` and no walpin process, 64 clients over 64 tenants, PostgreSQL 18, one test
host (48 threads, NVMe), 10 minutes, one run each. `rotate` replaces the one in-flight table by three, written in turn and
emptied with `TRUNCATE`. "Snapshot held" keeps one transaction open elsewhere for the whole run, as a dump, a stuck client
or a lagging replication slot does, so vacuum may remove nothing.

| Run | Transactions a second | Slowest 5 s | In-flight table, peak | Pin table, peak |
|---|---|---|---|---|
| one table (today) | 17,434 | 8,656 | 99 MB | 0.3 MB |
| rotating tables | 20,985 | 18,198 | 90 MB | 0.2 MB |
| one table, snapshot held | 713 | 299 | 41 MB | 33 MB |
| rotating tables, snapshot held | 657 | 291 | 6 MB | 30 MB |
| one table, data in memory | 26,928 | 9,162 | 156 MB | 0.4 MB |
| rotating tables, data in memory | 32,416 | 14,031 | 155 MB | 0.4 MB |

What this says:

- **Without a held snapshot the one table holds up.** It settles at about 100 MB and does not keep growing. Rotation is 20 %
  faster and steadier (the one table's rate fell by about 40 % in the second half of its run), which matters only far above
  today's rates.
- **With a held snapshot both designs fall to 4 % of their rate, and rotation does not help.** The in-flight table is not the
  cause: rotated, it stays at 6 MB. The pin table is: 64 rows grow to 30 MB of dead versions, and every `Begin` and `Complete`
  has to get past them. This is the same row that caused the stall at 800 a second, fixed in 0.43.0 by batching.
- So the first idea, rotating or partitioning the in-flight table, **solves the smaller problem**. The larger one is the
  update of the pin row.

Not measured: 0.43.0's batched writes (one pin update per tenant and batch), `Release` and drains running at the same time,
more than one run, other PostgreSQL versions. A held snapshot for the whole run is the worst case.

## Second series (later the same day)

Same host and settings, one run each: 0.43.0's batches (64 transactions a statement from four connections), and option E's
SQL ("progress").

| Run | Transactions a second | Slowest 10 s | Two-minute averages | Pin table, peak |
|---|---|---|---|---|
| batches | 28,077 | 15,100 | 25,700 to 29,800 | 0.7 MB |
| batches, snapshot held | 979 | 510 | 1,220 falling to 770 | 29 MB |
| progress | 19,228 | 11,047 | 22,334 falling to 15,131 | 0.1 MB |
| progress, snapshot held | 9,677 | 461 | 14,324 / 2,106 / 1,805 / 14,989 / 14,814 | 0.2 MB |
| progress, data in memory | 19,688 | 4,012 | 31,165 falling to 7,920 | 0.1 MB |

- **0.43.0's batches do not get past a held snapshot.** Fastest of all without one; under 1,000 a second and still falling
  with one, with the pin table at 29 MB again. So option A is answered: batching fixed the stall at 800 a second, not this.
- **Option E keeps the pin table small and averages 14 times more under a held snapshot, but is not steady**: four minutes of
  that run were at about 2,000 a second.
- **Option E gets slower as it runs when no snapshot is held**, in memory down to a quarter of where it started. Not
  investigated; a guess is the multixacts that pile up on a pin row that is share-locked all the time and never updated.

So E as modelled is not ready to build from. It trades one slowdown for another.

**Why it slows down (a first look, a development machine, 200 s, one run each).** Every `Begin` takes a key-share lock on its
pin row, explicitly and through the foreign key of the in-flight table; that lock is what keeps a pin from being released
under a `Begin`. Today the per-transaction update of the pin keeps resetting the row's lock state. In E nothing does, so the
row's lockers are carried as multixacts for the whole run: reads of multixact members went from 124,000 to 58 million in
three minutes, the multixact age rose without stopping, and most busy sessions were waiting for the content lock of the one
page that holds all the pins. With the lock taken out of the model (no foreign key, no `FOR KEY SHARE`) the rate was level
at 14,600 a second for the whole run, against a fall from 14,300 to about 12,500 with it. The same pair is queued on the
test host. So E needs a different way to keep `Release` and `Begin` apart than a row lock on the pin, and that interlock is
the part of the store where a mistake is an unsafe release. That is a larger design than E was meant to be.

## Third series: option E without the row lock on the pin

The test host again, 10 minutes, one run each. A `Begin` takes no lock on its pin row (no foreign key, no `FOR KEY SHARE`).
This is a model without the interlock, to see what the lock costs, not a design.

| Run | Transactions a second | Two-minute averages |
|---|---|---|
| E, no pin lock | 25,633 | 25,359 to 25,738 |
| E, no pin lock, data in memory | 36,065 | 34,498 to 38,617 |

Level for the whole run and a third faster than E with the lock at its best. So what slowed E down was the share lock
on the pin row.

Under a held snapshot (22 December, the snapshot checked to be held): 20,164 a second without the pin lock and 16,674 with
the advisory lock of option F, level after the second minute, against 400 to 1,000 for every model that updates the pin row
per transaction. The advisory lock with the pin still updated per transaction fell to about 500 a second. So the two halves
of F do different jobs: the lock is about the queue on the pin row, and "no update of the pin per transaction" with rotating
tables is what makes a held snapshot survivable.

**Option F: E with another interlock.** What the row lock does is keep `Release` from deleting a pin while a `Begin` for
that tenant is under way (`Release` takes `FOR UPDATE SKIP LOCKED`, which a key-share lock blocks). The same can be had
without touching the row: `Begin` takes a shared advisory lock on the tenant for its transaction, and `Release` tries the
exclusive one and skips the tenant if it does not get it. Advisory locks live in the server's lock table: nothing is written
to the row, nothing is kept in a multixact, nothing is left for vacuum. Two tenants whose names hash alike only make
`Release` skip one of them for a round. Open points before it could be built:

- `Begin` must take the lock before it reads the pin, in a statement of its own or with a recheck, or it reads a pin that a
  `Release` deleted in between.
- A batch of `Begin` calls takes one lock per tenant in it; the lock table has room for `max_locks_per_transaction` times
  `max_connections` in all, so a batch has to be bounded by tenants, or the store's settings checked.
- Drains (`FinishDrain`) and the reaper use the pin row lock too and need the same treatment.
- The release-safety model must pass against it, and the rolling upgrade is the two-step one below, with one more
  rule: a store with proxies of both kinds must take both locks until the last old one is gone.

Its cost in the model: 24,496 a second on disk and 34,483 in memory, about 4 % below no lock at all. The release-safety
model passes against it on PostgreSQL 16, 18 and 19 (0 unsafe releases and 0 pins taken from under a transaction in 1.3
million writes and 149,000 releases), and fails, as it should, with the lock inside the `Begin` statement or with a
`Release` that takes no lock.

**Built in 0.44.0: both halves.** The advisory locks are store schema version 2; positions in tables of their own and
rotating in-flight tables are version 3 (see [pin-store.md](pin-store.md)). Measured with the proxy, one tenant, 800 writes a
second, three runs each on one host (loadlab `walpin-stall`, 22 December 2026):

| | 0.43.0 | 0.44.0 |
|---|---|---|
| p99, PostgreSQL 18 | 7.7 to 8.4 ms (12 runs) | 6.8 to 6.9 ms |
| p99, synchronous standby | 12.9 to 40.5 ms | 8.2 to 8.3 ms |
| p99, a snapshot held on the store server | 116 to 159 s, falling behind | 6.6 to 6.8 ms (6.7 to 6.9 on PostgreSQL 16 and 19) |

0.46.0 on the same gate, 25 December 2026, 12 runs: p99 6.6 to 6.7 ms on PostgreSQL 18, and 6.6 to 6.7 ms with a
snapshot held on the store server on PostgreSQL 16, 18 and 19. No run fell behind and no transaction failed.

![p99 of each run by version](img/latency-by-version.svg)

One run of each version with the transaction left open, second by second (the recorded counts, not a simulation):

<img src="animation/snapshot.gif" alt="An animation of one recorded run of each version given the same 44,000 writes with a transaction left open on the store server: 0.44 has written all of them after 56 seconds, 0.43 about a quarter, and it needs 173 seconds" width="720">

Not measured with the proxy: more than one busy tenant, rates above 800 a second, a snapshot held for hours.

## Options

| | What changes | Gain | Cost |
|---|---|---|---|
| A. Leave it | Nothing. 0.43.0 already updates a pin once per tenant and batch under load | Unknown under a held snapshot until the queued runs are in | None |
| B. See it | A metric and a `walpin check` line for the store server: age of the oldest snapshot, dead rows in `pins` | The operator hears of a held snapshot before the store slows down. Works with any design | Small. No schema change |
| C. Table settings | A store upgrade step that sets a lower fill factor and eager autovacuum on `pins` and `txns` | Unmeasured. Cannot help while a snapshot is held | Small. First real use of `walpin store upgrade` |
| D. Rotate the in-flight table | Three tables, written in turn, emptied with `TRUNCATE` | 20 % and a steadier rate above about 15,000 a second. Nothing under a held snapshot | Schema change, a two-step upgrade (below), tokens that name their table, an idle check over four tables |
| E. Stop updating the pin per transaction | D, and `Complete` inserts its position into a table that rotates with the in-flight one, taking only a key-share lock on the pin. The runner folds a table into the pins, one update per tenant, before it empties it. `Release` reads a pin's position as the highest of the pin and its unfolded rows | Nothing is updated in place per transaction, so nothing waits for vacuum. A short local try under a held snapshot ran at about 6,000 a second against about 700; that is a smoke test on a development machine, not a result | As D, and `Release` and `FinishDrain` change, which is where a mistake would be an unsafe release |

## Recommendation

1. **Build B now** (done in 0.43.0: see [pin-store.md](pin-store.md) and the alert `WalpinStoreSnapshotHeld`). It is small, needs no schema change, and a held snapshot on the store server is a real operating
   hazard today whatever is decided below.
2. **Do not build D by itself.** It costs a schema change and an upgrade in two steps for a gain that is only visible far
   above the rates walpin runs at, and it leaves the larger problem.
3. **F is the candidate now** (third series): E with an advisory lock per tenant in place of the row lock. Not to be built
   before its cost model is in, the open points above are answered and the release-safety model passes against it.
   **E as first modelled is not ready** (second series above): first find what slows its model down as it runs, and whether
   that can be removed. Only then the other two results. The original list: **decide on E from three results, none of which exist yet:** the queued churn runs of 0.43.0's batches and of E's SQL,
   each with and without a held snapshot; the `walpin-release-safety` model run against E's SQL, which must show no unsafe
   release (the naive design it was written to catch failed in more than half of its releases); and a run with `Release`
   and drains active.
4. If E passes, build it behind the upgrade path below. 0.43.0's batches did not hold up under a held snapshot, so until
   then B is the protection: the operator is told, and ends the session that holds the snapshot.

## What E would need (and D too)

- **Rolling upgrade in two steps.** A runner of the version before knows nothing of the new tables: it would see a tenant
  as idle while a new proxy has a transaction in them, and release its pin. So the new tables cannot be written while any
  old process is alive. Step one: a version that reads the old and the new tables and still writes the old way; `walpin store
  upgrade` adds the tables. Step two, once every proxy and runner registered in the store is of that version: `walpin store
  upgrade -finish` sets a mark in the store, and processes switch to writing the new way at their next heartbeat. The
  additive rule in [pin-store.md](pin-store.md#schema-versions) holds for the tables, not for the switch; the switch is
  what needs the mark.
- **Tokens.** A token must say which table holds its record, for example the low two bits of the number.
- **Which table to write.** Each proxy picks it from its own clock. A proxy whose clock is off writes into a table the others
  have left; that is safe, because a table is emptied only when it holds no record, under a lock that excludes writers, and
  only delays the emptying. The clock check of 0.43.0 bounds how far off a proxy can be.
- **`TRUNCATE` takes an exclusive lock.** In the runs it got it within 100 ms in 113 of 117 attempts and never held
  anything up for longer; a table that still held a row was left for the next round. A long statement on the store (a
  dump taking its locks) would make it wait, so it must use a lock timeout and skip, as in the model.
  Under more load it is skipped far more often: with 512 and 1,024 clients on two proxies (27 December 2026) it gave
  up 5 to 22 times in a run of 100 seconds, and once 11 times in a row, a whole turn. What it waited for were
  walpin's own queries that list the pins and the proxies with their in-flight counts (`Snapshot`: `walpin status`,
  and the runner before it starts drains), which read every table and ran for up to 0.75 s there. A skipped
  truncate also leaves the table with the statistics of its last vacuum, taken while it was empty; until 0.48.0
  the statement that ends a batch of records was then planned to read the whole table. Since 0.48.0 that
  statement does not join the table and is planned at each execution. The listing queries are as they were.
- **The reaper and `Snapshot`** read all tables. Fenced holders' records are removed from each.
- **Tests before it ships:** the conformance suite, the release-safety model, the stall rig as a gate, the kill-mid-batch
  test, a rolling upgrade across both steps under load, and a held snapshot in the stall rig.

Data and notes: loadlab `targets/walpin-churn/findings/2026-12-21/`.
