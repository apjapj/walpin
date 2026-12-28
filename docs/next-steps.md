# Next steps and ideas

Not promises and not a schedule. What is tested today is in [limits](limits.md) and the [test plan](test-plan.md).

## Possible, when someone needs it

| Idea | What it would do | Notes |
|---|---|---|
| Mirroring to a throwaway copy | Rehearse an upgrade, for example to PostgreSQL 19, under real load | Never to green: mirrored writes execute, and each tenant must have one writer. pg-proxy's library has best-effort mirroring (it drops copies when the target falls behind and compares no results); walpin does not wire it up. It would need prepared statements (ProxySQL's mirroring page says it does not support them), an expiry time, metrics for dropped copies, and a check that the target is neither blue nor green. |
| Login by client certificate | The certificate's common name is the user, no password, as PostgreSQL's `cert` method | Checked against pg-proxy main of 2026-12-21 (16 commits after v0.2.0, all dependency and CI changes): the library's login callback gets the startup request and a message exchange, not the connection, so it cannot see the certificate. Requiring a certificate as well as the password is in 0.43.0 |
| Sessions that keep their connection | Temporary tables, session advisory locks and `LISTEN` would work | Not in the library: it returns the connection after every transaction and its documents list these as unsupported. It also works against walpin's design: a tenant with such a session open could not be moved until the client disconnects |

## Not planned

- **Writing the same data to two databases that both serve.** It breaks one writer per tenant: sequences, `now()`,
  random values and commit order can differ, and one side can fail while the other commits. Splitting by tenant is the
  ramp; copying data is logical replication or a change-data-capture tool.

## Open items

- A way for pg-proxy to refuse a request without closing the session, to be offered upstream. walpin carries it as an
  [optional patch](patches/pg-proxy-retryable-begin.patch).
- Not tested: quorum setups in the stale-read check of a split.
- **The PostgreSQL store's listing queries were slow under heavy load (fixed in 0.49.0).** Still open: the
  statement that releases pins reads all of a tenant's positions when none is beyond the confirmed one (19 to 40 ms
  on average with 1,024 clients, 0.74 s at most). Asking the index first was tried and dropped: with fresh
  statistics PostgreSQL then read whole position tables for each pin (up to 4.1 s).
- Two proxies with separate pin stores on the same clusters can block each other's drains. Proxies must share a store.
- **PostgreSQL store under a held snapshot (fixed in 0.44.0).** A transaction no longer updates its pin row; see [design-inflight-records.md](design-inflight-records.md). Still open: several busy tenants, rates above 800 a second with the proxy, a snapshot held for hours, the loadlab safety model extended to the rotation.
- **A restored SQLite store file is not noticed.** Proposal: [design-sqlite-restore-check.md](design-sqlite-restore-check.md).
- **PostgreSQL store: the pin row was a hot row (fixed in 0.43.0 by batching `Complete`).** Still open: the same test on PostgreSQL 16 and 19, with several busy tenants and with the SQLite store; a real synchronous standby instead of the benchmark's sleep; the stall rig as a pass/fail gate; the churn of the `txns` table at ten times the tested rate (loadlab `targets/walpin-churn`).