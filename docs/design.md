# walpin design

## Goal
Move tenants gradually between two writable PostgreSQL clusters joined by
bidirectional logical replication, without stale reads of recent writes.

## Rules
1. A pin names the cluster that owns a tenant. It overrides the migration ramp.
2. The pin is created or read atomically, and marked in flight, before any SQL runs.
3. After the transaction, record the owner's `pg_current_wal_lsn()`.
4. Release only when nothing is in flight, the minimum hold has passed, and the
   other side's slot `confirmed_flush_lsn` has reached the recorded position.
5. If the position cannot be read, leave the pin in flight for the
   [reaper](reaper.md).
6. A read-only transaction ends with `CompleteRead` and does not extend the pin.
   Only use it when the transaction certainly wrote nothing.

## Drain
1. Mark the pin draining. New transactions for that tenant wait.
2. Poll until nothing is in flight and the other side has confirmed the position.
3. Drop the pin and wake the waiters, which use their preferred cluster.
4. On timeout or cancellation, clear the mark; the tenant stays with its owner.

Ordinary release skips draining pins. The minimum hold does not apply to a drain.
A caller holding a token must not begin another for the same tenant. A held
caller whose ramp view is old may pin the tenant to the old cluster again: that
is safe, but the tenant has not moved. Drains carry a lease, and a shared store
(SQLite or PostgreSQL) applies them across processes. See [pin stores](pin-store.md).

## Proxy
Built on DataDog/pg-proxy; see [proxy.md](proxy.md).
- One logical database per tenant, with its own cluster name.
- `server.Inventory` returns a backend bound to the tenant.
- `Acquire` takes the pin and delegates to blue's or green's backend.
- A wrapper link records the cluster's WAL position in `Release()`.
- A failed `Acquire` ends the client session.
- The API is unstable: the dependency is pinned to a release (v0.2.0), and `dev/check-pgproxy.sh` reports newer ones.

## Optional pooling
PgBouncer may sit in front of each cluster; it takes no routing decisions. See
[pgbouncer.md](pgbouncer.md).

## Constraints
- No transaction, foreign key or unique constraint may span tenants.
- Sequences and DDL are not replicated.
- Fail closed for writes when the pin store is unavailable.

See also [use cases](use-cases.md) and [examples](examples.md).

## Open
Cancel across clusters.
