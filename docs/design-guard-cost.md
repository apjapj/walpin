# Proposal: what the guard costs for each transaction

Status: **option A is built in 0.47.0** (`walpin.reenter`; see [proxy.md](proxy.md), "Dying safely"). A proxy
falls back to `walpin.enter` where the guard is older. The rest of this page is the record of how it was decided.

## The question

For every transaction the proxy enters the [guard](proxy.md) on the cluster before the client's first statement
and leaves it after the last. A profile of two proxies under 512 clients (loadlab, `walpin-finish`, 26 December
2026) showed 90 to 175 of about 256 backends on a cluster waiting for one of PostgreSQL's lock-manager locks at
any moment, most of them inside the statement that enters or leaves the guard. The cluster's apply worker waits
for the same locks, which is why the other cluster falls behind under this load.

The first reading was that the guard's two advisory locks are the cost. The measurement below says otherwise.

## What `walpin.enter` does

1. Takes a shared advisory lock on the proxy's key. The runner fences a dead proxy by marking it fenced and then
   taking that key exclusively (`walpin.await_idle`), which waits for every connection still checked out.
2. Checks that the proxy is not fenced.
3. Reads this backend's start time (`pg_stat_get_activity(pg_backend_pid())`) and records the backend in
   `walpin.backends` if it is not there yet. The record is the second line of defence: a client can release an
   advisory lock, but it cannot remove the record, and the runner waits until every recorded backend of a fenced
   proxy has exited.
4. Takes a shared advisory lock on the pin store's timeline, for a store failover (`walpin.await_store`).
5. Checks that timeline against the one recorded on the cluster.

`walpin.leave` gives both locks back.

## What was measured

`pgbench` against one PostgreSQL in memory, no walpin process, 256 clients, one host (48 threads). Each
transaction is: enter, one `INSERT`, leave. "No guard" replaces enter and leave by `SELECT 1`. 15 to 20 seconds
a run; the scripts and logs are in loadlab (`walpin-finish/findings/2026-12-25/guardbench`).

Each part of enter on its own, transactions a second:

| Part | PostgreSQL 16 | 18 | 19 |
|---|---|---|---|
| No guard | 101,576 | 103,969 | 102,886 |
| The guard as it is | 15,454 | 16,532 | 17,378 |
| Only the two advisory locks (and leave) | 72,149 | 81,379 | 80,091 |
| Only the fence check | 91,122 | 94,218 | 92,769 |
| Only reading the backend's start time | 15,876 | 15,544 | 16,235 |
| Only the look-up in `walpin.backends` | 89,244 | 91,581 | 89,577 |
| Only the timeline check | 92,705 | 95,112 | 93,205 |
| The whole guard, start time read once for a connection | 65,467 | 72,712 | 71,111 |

Ways of holding the locks, the rest of enter unchanged, transactions a second:

| Variant | PostgreSQL 16 | 18 (two runs) | 19 |
|---|---|---|---|
| The guard as it is | 15,255 | 17,207; 17,132 | 16,631 |
| Each lock on one of 16 keys | 17,227 | 17,747; 17,722 | 17,228 |
| Each lock on one of 64 keys | 17,498 | 17,761; 17,748 | 17,206 |
| Each lock on one of 256 keys | 17,625 | 17,717; 17,697 | 17,124 |
| One lock for proxy and timeline, on one of 64 keys | 17,676 | 15,384; 15,381 | 17,297 |
| No locks in the transaction (held for the connection's life) | 18,102 | 18,340; 18,353 | 17,798 |

What this says:

- **One call is the cost: reading the backend's start time.** Alone it brings 104,000 transactions a second
  down to 15,500, the same as the whole guard. It is asked for on every transaction, to find a record that was
  written the first time the connection was used.
- **The advisory locks cost about a fifth** (104,000 to 81,000 on PostgreSQL 18), and how they are held matters
  little while that call is there: spreading them over many keys gains 3 % on PostgreSQL 18 and 19 and 13 to
  16 % on 16; dropping them from the transaction gains 7 % on 18 and 19 and 19 % on 16.
- With the start time read once for a connection the whole guard, both locks included, runs at 65,000 to 73,000
  transactions a second: 4.1 to 4.4 times today's.
- With 64 clients the guard as it is ran at 40,590 and without a guard at 108,752 (PostgreSQL 18): the cost
  grows with the number of connections.

None of this was measured in walpin itself: how much of a transaction's time through the proxy the guard is,
next to the pin store and the proxy's other statements, is not known.

Why that call is slow with many connections, from PostgreSQL's source (read after the proposal, branches
`REL_16_STABLE`, `REL_18_STABLE` and `master`): `pg_stat_get_activity(pid)` calls
`pgstat_read_current_status()`, which copies the status of every live backend on each call (the copy is dropped
at the end of the transaction) and takes a lock once for each live backend to read its transaction ids:
`SInvalWriteLock`, shared, in 16 (`BackendIdGetTransactionIds`), and `ProcArrayLock`, shared, in 18 and
`master` (`ProcNumberGetTransactionIds`). Every commit takes `ProcArrayLock` exclusively
(`ProcArrayEndTransaction`), so on 18 and 19 the read delays commits, the apply worker's among them. The code
on this path is the same in 18 and `master`, so it does not say why PostgreSQL 18 was slower to catch up than
19 in walpin's tests: that is not found. Not checked: how waiters for the lock queue, and the size of the copy.

## Options

### A. Record the backend once for each server connection (recommended)

The proxy already keeps facts on a server connection between transactions (the WAL count). It would also keep
"this backend is recorded for this proxy". The first transaction on a connection calls `walpin.enter` as today;
later ones call a new function that does steps 1, 2, 4 and 5 and leaves out step 3.

- **Safety argument.** The record's purpose is that the runner can wait for every backend a fenced proxy ever
  used. It is written before any client statement runs on the connection, as today, and nothing removes it but
  the runner. A server connection belongs to one proxy for its whole life, so the record stays true. What changes
  is who remembers that the record exists: the proxy process, not a look-up on the cluster. A client cannot
  reach the proxy's memory. The session setting used for the measurement would not do: the proxy resets all
  settings after each transaction, and a client could set it.
- **What can go wrong.** A proxy that believed a connection was recorded when it was not would leave a backend
  the runner does not wait for. That matters only if a client also released the advisory lock by hand. Tests: the
  first checkout of a connection records it and later ones do not; a connection that failed its first enter is
  not marked; the existing fence tests, unchanged.
- **Upgrade.** The new function comes with `deploy/sql/guard.sql`, which must be installed before the new
  proxies start; `walpin check` would report an old guard, as it does today for other additions. Old proxies keep
  calling `walpin.enter` and are unaffected. A new proxy that finds the function missing can fall back to
  `walpin.enter`.
- **Expected gain.** 4.1 to 4.4 times for the guard alone at 256 connections. In walpin the pin store and the
  proxy's other statements remain, so the gain there has to be measured with the 512-client test.
- **Size.** One function in `guard.sql`, a few lines in the proxy, the check, tests, documentation.

### B. Spread each lock over several keys

Each connection takes its shared locks on one of N keys chosen by its process ID; the runner takes all N
exclusively in turn. The safety argument is unchanged. Measured gain today: 3 to 16 %. After option A it would have to
be measured again; the most it can gain then is the difference between 72,712 and about 81,000 on PostgreSQL 18.
Not recommended now.

### C. Hold the locks for the life of the connection

A transaction then runs only the checks. Fencing would wait for a proxy's connections to close, not for its
transactions to end: a proxy that is alive but cut off from the pin store keeps its connections, so the runner
would have to end them itself, which it does not do today. This changes the fence's argument and the runner's
role. Measured gain today: 7 to 19 %. Not recommended.

### D. Leave it

The guard as it is carries about 15,000 to 17,000 transactions a second for each cluster at 256 connections. A
deployment below that does not need the change.

## Recommendation

Build A alone, measure it with the 512-client test on PostgreSQL 16, 18 and 19, and look at B again only if the
lock manager still stands out in the profile afterwards.

## Open questions for the decision

1. Is keeping "recorded" in the proxy's memory acceptable for the dead-proxy guard, given the argument above?
2. Should a new proxy fall back to `walpin.enter` when the new function is missing, or refuse to start until the
   guard is updated? Falling back is gentler; refusing makes the state plain.
3. The proxy's clean-up after each transaction (`RESET ALL`, closing cursors, dropping temporary objects) was not
   measured here. Should it be, in the same way, before or after A?
