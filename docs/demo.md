# Demo: stale read during a lag spike

Covers [use cases](use-cases.md) 1 and 4, and draining a busy tenant.

```bash
test/demo/run.sh
```

Needs Docker with Compose, the Go version in `go.mod` and the `postgres:18` image.

1. Replication from blue to green is paused.
2. A customer's address is updated on blue, and the ramp moves to 100% green.
3. After more than 2 seconds, an unpinned read on green returns the old address.
   A 2-second time-to-live pin would have expired by then.
4. The release loop drops nothing, and a pinned read still reaches blue.
5. Replication resumes, the pin is released, and green returns the new address.

## Busy-tenant drain
The same script then runs four concurrent writers for one tenant, points the
ramp at green, attempts 30 ordinary release passes and drains the tenant. Every
transaction checks that it sees all writes completed before it began. It runs
with the memory store, then with two handles on one SQLite file.

## Proxy crash
Last, a process is killed while its transaction is still running. The reaper
keeps the record until the transaction ends, the pin is released only after the
row reaches green, and the database refuses a later transaction from the dead
holder. See [reaper](reaper.md).

## What it does not show
Real load, a proxy, a multi-host pin store, or conflicts. The
time-to-live comparison is simulated by waiting; no expiring store is run.
SQL is sent through `psql` in the containers.
