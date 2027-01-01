# Read-only transactions without pin store writes

Status: proposal, 28 December 2026; the read-heavy measurement it asked for was run on 31 December 2026 (see
"What was measured"). Nothing here is built.

## What a read costs today

Every transaction, read or write, makes two calls to the pin store: `Begin` creates or reads the tenant's pin
and adds an in-flight record, and `Complete` or `CompleteRead` removes the record. Both are writes to the store.
The proxy learns that a transaction was a read only when it ends (PostgreSQL 18 and later, from the connection's
WAL count), so telling reads apart shortens pins but saves the store nothing.

The in-flight record of a read does two things:

1. **It makes a drain wait for the read.** A drain moves the tenant only when nothing is in flight.
2. **`Begin` pins an unpinned tenant** to the caller's preferred cluster, so that two proxies whose view of the
   ramp differs still send the tenant to one cluster.

## The idea

A transaction that is declared read-only asks the store one question, "which cluster owns this tenant now", and
writes nothing: no pin is created, no in-flight record, no call at the end.

## What it gives up

- **A drain no longer waits for these reads.** A read-only transaction that is open while its tenant is moved
  stays on the old cluster. A later statement in it does not see a write that another session committed on the
  new cluster until replication brings it back. A single-statement read is not affected: it began before that
  write was acknowledged, so either order is a correct answer. A multi-statement `READ COMMITTED` transaction
  is, for as long as replication takes.
- **"Declared" cannot be enforced before PostgreSQL 18.** The proxy can see `default_transaction_read_only = on`
  in a session's settings, which it already tracks and applies. A client can still open `BEGIN READ WRITE`, or
  send `SET TRANSACTION READ WRITE` as its first statement, and the server allows it. Such a transaction would
  write on a cluster with no pin and no in-flight record: the case walpin exists to prevent. On 18 and later
  the WAL count shows it afterwards, which is too late to stop a drain that passed it by. Refusing those
  statements needs the proxy to read the SQL it forwards, which it does not do today.

## Options

| | Store calls for a read | Drain waits for reads | Safe against a client that lies |
|---|---|---|---|
| Today | 2 writes | yes | yes |
| A. Skip for sessions with `default_transaction_read_only = on` | 1 read | no | no |
| B. A, and the proxy refuses `READ WRITE` in such a session | 1 read | no | yes, if the SQL check has no gap |
| C. A separate read-only login (its own user list or port), cluster role without write rights | 1 read | no | yes: the cluster refuses the write |

C is the only one whose safety does not rest on the proxy parsing SQL or on the client. It needs the operator to
create a role without write rights; `walpin check` could verify that.

## What is not known

- **How much it would save on a setup where the store is the limit.** The run of 31 December 2026 (below) did
  not reach the store's limit with reads.
- Whether clients that would use it open multi-statement read-only transactions.

## What was measured

A read-heavy run on walpin 0.50.0, 31 December 2026: one 48-thread host, clusters in memory, 32 tenants, a
PostgreSQL pin store, PostgreSQL 16, 18 and 19, two rounds of about 100 s each, against the same rig's normal
mix. With 28 of the 32 tenants only reading, the proxies completed 7.83 to 8.35 million transactions, against
5.11 to 5.24 million for the normal mix: 51 to 59 per cent more. No transaction failed and none read stale
data. In the first round the pin store's processes used less processor time under the read-heavy load (390 to
620 per cent of one thread) than under the normal mix (940 to 990 per cent), while the cluster that
served the tenants used 2,000 to 2,500 per cent and the container with the proxies, runners and load about
1,250 to 1,330. The store was not what limited the run.

What the run does not show: every part shared the one host, so no part was measured alone; only processor
time was read, not the store's waits; and the clusters were in memory.

## Recommendation

Not built. The measurement did not find the store to be the limit for a read-heavy load, so the saving would
not show where it was measured, and each option gives up that a drain waits for reads. Build C only if a
measurement on another setup finds the store's calls for reads to be the limit.
