# Use cases

The [proxy](proxy.md) works, but walpin is early software, not yet for production use ([limits](limits.md)).
Each case says what the tests show today.

## Problems walpin is meant to solve

| # | Case | Without walpin | With walpin | Evidence today |
|---|---|---|---|---|
| 1 | **"I saved it and it vanished."** A billing address is updated as the tenant moves to green | The next page reads green before the row arrives | The tenant stays on blue until green confirms the write | [Demo](../test/demo/run.sh) |
| 2 | **Double charge.** A worker marks an invoice paid, then a retry runs elsewhere | The retry sees "unpaid" and charges again | Both attempts reach one cluster while the pin is live. Idempotency keys are still needed | Not demonstrated |
| 3 | **Split writes during a ramp.** Two hosts pick up a new percentage at different moments | One tenant is written on both sides | The first atomic pin decides | [Chaos test](../test/chaos/run.sh): two proxy processes at 0% and 100% race 40 fresh tenants; none is written on both clusters |
| 4 | **Lag spike during a bulk import** | A fixed time-to-live expires and traffic moves to stale data | Release waits for the replication position | [Demo](../test/demo/run.sh), lag simulated by pausing replication |
| 5 | **Rollback after a bad upgrade** | Switching back strands recent writes on green | Each tenant moves back only once blue has its writes | [Chaos test](../test/chaos/run.sh): ramp 0, 100, 0 under load with a stall in each direction; no stale read |
| 6 | **Moving one noisy tenant** to the other cluster | Usually a maintenance window | Move that tenant alone once its writes drain | Drain runs automatically ([chaos test](../test/chaos/run.sh)); [per-tenant overrides](proxy.md#changing-the-ramp) pick the tenant ([test](../test/proxy/ramp_test.go)) |
| 7 | **Region or provider move** | One cutover with everything at risk | Internal tenants first, then cohorts | Not demonstrated |

## Busy tenants
An ordinary release needs a moment with nothing in flight and replication past
the last write, which a continuously busy tenant may never reach. `release.Drain`
creates that moment by holding the tenant's new transactions.

- The tenant's requests stall for the length of the drain.
- If in-flight work or replication takes longer than the timeout, the drain is
  cancelled and the tenant stays put. Choose a timeout your callers can absorb.
- A transaction that is never completed makes every drain time out. The
  [reaper](reaper.md) clears those of dead proxies; a live proxy's are not
  cleared.
- `walpin run -drain-after` decides when: see [automatic draining](runner.md#automatic-draining).

## Helps with, but does not solve
- **Replication stalls:** pins hold and show who is stuck; someone must still fix it.
- **Proving a new version under real load:** a canary share gets real writes with a way back.
- **Data residency moves:** walpin controls timing; filtering and deleting old copies are separate.

## Does not fix
- Constraints spanning tenants, such as globally unique emails
- Sequence collisions and unreplicated DDL
- Writes that bypass the router
- Losing a cluster before its writes replicate
- Read replicas with read-after-write, or active-active writes to one tenant

## When you do not need it
- A few seconds' pause is acceptable: pause the pooler, drain lag, sync sequences, repoint.
- App-only blue/green on one database: use expand/contract schema changes.

Pooling is optional; see [PgBouncer](pgbouncer.md), including why `PAUSE` is not
a per-tenant drain.

## Requirements
- Every transaction belongs to exactly one tenant.
- Replicated tables have a primary key or replica identity.
- Sequence values cannot collide.
- Every writer, including jobs and admin sessions, goes through the router.
- With the proxy: each tenant connects with its own database name, listed at start.
