# Next steps and ideas

Not promises and not a schedule. What is tested today is in [limits](limits.md) and the [test plan](test-plan.md).

## Possible, when someone needs it

| Idea | What it would do | Notes |
|---|---|---|
| Mirroring to a throwaway copy | Rehearse an upgrade, for example to PostgreSQL 19, under real load | Never to green: mirrored writes execute, and each tenant must have one writer. pg-proxy's library has best-effort mirroring (it drops copies when the target falls behind and compares no results); walpin does not wire it up. It would need prepared statements (ProxySQL's mirroring page says it does not support them), an expiry time, metrics for dropped copies, and a check that the target is neither blue nor green. |
| One ramp for several proxies | Change the ramp once instead of on every proxy | Today each proxy reads its own `-percent-file` on `SIGHUP`. Options: keep it in the pin store, which all proxies already share; or configuration sync between proxies, as ProxySQL Cluster does. A first step without code: alert when `walpin_ramp_percent` differs between proxies. The overrides in the file need the same care. |

## Not planned

- **Writing the same data to two databases that both serve.** It breaks one writer per tenant: sequences, `now()`,
  random values and commit order can differ, and one side can fail while the other commits. Splitting by tenant is the
  ramp; copying data is logical replication or a change-data-capture tool.

## Open items

- A way for pg-proxy to refuse a request without closing the session, to be offered upstream. walpin carries it as an
  [optional patch](patches/pg-proxy-retryable-begin.patch).
- Not tested: quorum setups in the stale-read check of a split.
- Two proxies with separate pin stores on the same clusters can block each other's drains. Proxies must share a store.
- **PostgreSQL store: the pin row is a hot row.** `Complete` updates `pins.lsn` and `pins.last_write` per transaction, while `Begin` and the `txns`
  foreign key take key-share locks on the same row. On one tenant at 800 tx/s with 16 or more concurrent statements the updates queue and
  throughput collapses (loadlab `targets/walpin-multixact`). Measured fix candidates, not yet in walpin: move `lsn` and `last_write` to a table that no foreign
  key points at (held 800 tx/s at 128 clients, worst lag 0.8 ms in the probe), or stop updating per transaction. Needs a schema version bump and changes to
  `Release`, the drain release and the snapshot query; then rerun `walpin-stall` on a steady-disk host. The SQLite store was not examined.
