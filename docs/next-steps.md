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
- **PostgreSQL store: the pin row was a hot row (fixed in 0.43.0 by batching `Complete`).** Still open: the same test on PostgreSQL 16 and 19, with several busy tenants and with the SQLite store; a real synchronous standby instead of the benchmark's sleep; the stall rig as a pass/fail gate; the churn of the `txns` table at ten times the tested rate (loadlab `targets/walpin-churn`).