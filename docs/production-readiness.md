# Production readiness

An honest checklist of what walpin would need before it could be called
production-ready, and what is true today. Status is one of **done** (a test or
document exists), **partial** (some of it is shown) or **open**. Each open item
links to a test in the [test plan](test-plan.md).

For what users may and may not expect today, see [limits](limits.md).

## Summary
walpin is credible for **planned, supervised migrations** and has a careful
consistency test suite. It has **no production history**, one maintainer and no
tested high-availability story for the proxy. Until the items marked open below
are closed, use it on staging copies of real traffic, not unattended on
business-critical systems.

## 1. Correctness
| Item | Status | Evidence or test |
|---|---|---|
| No stale reads with pins during a migration under load, forwards and back | done | [chaos tests](../test/chaos/README.md); the same load without pins goes wrong |
| Ending a migration: clients leave the proxies and connect to one cluster | partial | `walpin finish` (0.45.0), PostgreSQL 16, 18 and 19, both stores, one host and two hosts, behind PgBouncer, with a proxy that missed a ramp change: no stale read whenever clients left after it said yes; proxies that drain and stop by themselves (0.46.0, 36 runs, no failed statement) ([runbook](runbook-migration.md#6-ending-the-migration), with what was not tested) |
| One tenant never written on both sides when hosts disagree | done | chaos: two proxies at 0% and 100% |
| Busy tenants can be moved by draining | done | chaos busy-tenant test; SQLite lock starvation fixed in 0.31.1. Drains hold new transactions and clients see no error (0 errors required by the test) |
| A short pin-store or cluster failure does not end client sessions | partial | `-begin-wait` retries Begin for 5s (`test/proxy/beginwait_test.go`); longer failures still end the session, and the library offers no retryable error without [a patch](proxy.md#limits); tested with a real PostgreSQL store refusing connections for 1, 3 and 8 s (`TestStoreOutage`)and a hung store for 1 to 12 s; a real standby promotion is not. [Runbook](runbook-failover.md) |
| Stale reads and errors across PostgreSQL versions | partial | 16→17, 16→18, 17→17, 17→18, 17→19.0, 18→18, 18→19.0, 19.0→19.0 and 19.0→18 passed; 19 pairs repeated on idle hosts |
| Conflicting writes under replication lag and partition | open | T3.4, T3.5 |
| Behaviour with DDL, sequences and large objects | partial | `walpin check` and `walpin drift` detect the setups (T2.2 to T2.4 checkers, tested); the consequences are not yet shown under load (T2.1 to T2.4) |

## 2. Protocol and driver coverage
| Item | Status | Evidence or test |
|---|---|---|
| Simple and extended protocol, prepared statements, savepoints, errors | done | `test/drivers/run.sh` with five drivers |
| COPY, cancel, pipeline mode | partial | where the driver has them; large COPY untested (T1.4) |
| ORMs and frameworks | open | T1.5. Drivers: also `database/sql` with pgx stdlib and asyncpg (T1.2); Ruby `pg` and Npgsql open |
| Pooler in front (PgBouncer, other poolers) | partial | smoke test only (T1.6) |
| Session-state behaviour documented and tested | done | [session state](proxy.md#session-state-is-not-kept), `test/proxy/session_test.go` |
| Odd client behaviour: oversize messages, slow clients, aborted connections | open | T1.7 |

## 3. Failure behaviour
| Item | Status | Evidence or test |
|---|---|---|
| Proxy killed with transactions in flight | done | `test/proxy/crash_test.go`, [reaper](reaper.md); and 100 kills under load with the ramp flipping, no stale read, every record cleared (T3.9, `TestPlanT3_9`); and killed while writing batches to the PostgreSQL store (T3.10, 100 kills, 0.43.0, twice: the second time on the build with tenant-exclusive batches) |
| Pin store failover (PostgreSQL store, synchronous standby) | partial | one scripted run each; longer outages untested (T3.1). Also tested on PostgreSQL 16, 18 and 19 (0.41.0): writes by a proxy still on the old store before the new timeline is recorded, a runner killed while it waits, a store with a quorum of two standbys, and a failover under write load: no stale read. Under sustained write load the migration stays held for minutes while replication catches up, and the new store's proxies refuse sessions ([pin store](pin-store.md#an-out-of-date-postgresql-store)) |
| Pin store unreachable: proxy fails closed for writes | partial | documented in [design](design.md); not proven under a timed outage (T3.1) |
| Runner dead or slow | partial | T3.3 (`TestPlanT3_3`): runner stopped up to 10 min, killed mid-drain, two runners; 0 stale reads, 0 errors; no tenant moves without a runner |
| Replication link down or slow | partial | chaos stalls replication in each direction for short periods; long outages open (T3.4) |
| Network partition between proxy and one cluster | partial | T3.5: blue cut from the proxies for 30 s, and the two clusters cut from each other for 30 s, PostgreSQL 16, 18, 19, one run each: 0 stale reads, clients stall, recovery without repair. Docker removes the interface; no packet loss or delay tried |
| A cluster lost mid-move | partial | T3.6: blue killed (SIGKILL) under load and started again after 30 s, PostgreSQL 16, 18, 19: 0 stale reads. Promotion of a standby after the loss is untested |
| Disk full on the pin store or a replication slot | partial | T3.7: 30 s on a cluster (PostgreSQL 16, 18, 19) and on the pin store (18, 19): 0 stale reads, writes fail or stall, recovery without repair. On PostgreSQL 16 a full store disk outlasted the 10 s lease, the store fenced both proxies and they had to be restarted. A full slot WAL is untested |

## 4. High availability and operations
| Item | Status | Evidence or test |
|---|---|---|
| More than one proxy sharing a store | done | tested across processes and, for the PostgreSQL store, hosts |
| Documented HA layout for the proxy and the runner | partial | [ha-layout](ha-layout.md) (T4.1) and a kill-each-component test, 24 runs, PostgreSQL 16, 18, 19, one machine (T4.2); no load balancer, no separate hosts, no store failover in the layout |
| Rolling restart of proxies without dropped transactions | partial | graceful shutdown tested; end-to-end rolling restart open (T4.3) |
| Upgrade path between walpin versions (store format, lock files) | partial | rolling upgrade from 8 tags (v0.22.2 to v0.40.1), SQLite and PostgreSQL stores, 18 runs on PostgreSQL 18: 0 stale reads; 0.43.0 to 0.44.0, the first change of the store's schema (two steps of `walpin store upgrade`), under load on PostgreSQL 16, 18 and 19: 0 stale reads, failures only in the two seconds in which a proxy is replaced (loadlab `walpin-ha-layout`, case `upgrade`); an old guard fails closed. Not possible: going back to 0.43.0 once the store is upgraded. Not tested: grants (T4.4) |
| Backup and restore of the pin store | partial | PostgreSQL 16, 18 and 19, one run each: an old SQLite copy restored while replication was held gave 7,000 to 7,400 stale reads; a PostgreSQL base backup restored gave none, but I do not know why; a hot restore fenced both proxies. Not tested: dump and restore, point-in-time recovery (T4.5) |
| Metrics, status and check commands | done | [operating](operating.md) |
| Tenants added or removed without a restart | done | `TestReloadTenants`; with `-tenants-file` only, on each proxy |
| A fenced proxy is restarted | partial | [samples](operating.md#running-it-as-a-service) tried once each under systemd and Compose; not part of `dev/test-all.sh` |
| Alerts and runbook | partial | 16 alert rules, each with a section in the [alert runbook](runbook-alerts.md) (what it means, how to look, what to do, what was tried), plus the [failover runbook](runbook-failover.md). The faults were caused on PostgreSQL 18 and the metrics read; the rules were not evaluated by Prometheus or `promtool`; slot lost, slot unreadable, dump and restore of the store were not rehearsed (T4.6) |

## 5. Performance and scale
| Item | Status | Evidence or test |
|---|---|---|
| Throughput and what limits it | done | [proxy](proxy.md#what-limits-the-postgresql-store) |
| Behaviour when the proxies are saturated | partial | 512 clients without pause on two proxies, data in memory (0.45.0): the SQLite store carried it with no failure; with the PostgreSQL store drains ran into their deadline and were retried, and in 2 of 3 runs sessions were closed on a pin store timeout (105 failed writes in 4.3 million). No stale read in either. In 25 more runs with the PostgreSQL store (0.46.0) no pin store timeout came back; on PostgreSQL 18 and 19 green's apply worker fell behind blue under this load in 17 of 21 runs, so drains kept running into their deadline and `walpin finish` said "not yet" until the load stopped; not seen on PostgreSQL 16 and 17. The cause was the proxy's own WAL-count statement, run twice per transaction on 18 and later. 0.46.0 runs it once: in 9 more runs `walpin finish` said yes every time, after 6 to 11 seconds on PostgreSQL 16 and 10 to 27 on 18 and 19, which remain slower at this load unless the proxies run with `-no-read-detection` (6 to 10 seconds, 6 runs). In 24 later runs on 18 and 19 it said yes in 20 and never in four, all on 18. The effect begins between 128 and 256 clients and was not seen with the data on a disk. With the write window (`-write-window`, on by default in 0.46.0) 18 and 19 said yes after 4 to 10 seconds in 8 of 8 runs ([runbook](runbook-migration.md#6-ending-the-migration)). 1,024 clients on the same two proxies (0.48.0, PostgreSQL 16, 18 and 19, 24 runs): no failed write or read and no stale read, `walpin finish` said yes after 2 to 9 seconds, about 4 % fewer writes done than with 512 clients. In one of the first six runs the proxies failed to record transaction ends in time for six seconds (the pins stayed, clients were not affected); 0.48.0 removes the cause, see the [changelog](../CHANGELOG.md). More than 1,024 clients, and more than two proxies, not tried |
| Many tenants (thousands) | partial | T5.1: 1,000 and 10,000 tenants, 20 busy, both stores, no error or stale read ([results](test-plan.md#scale-results-t51)); thousands busy or connected at once not tested |
| Long soak (days) without leaks or growth | partial | 12 hours (0.42.0), PostgreSQL store, 143 ramp flips, 12.96 million transactions: none failed; memory, descriptors, threads and connections levelled off after the first one to two hours (proxy 31 to 33 MB, runner 23 to 24 MB over hours 6 to 12); a leak slower than that is not ruled out; no stale-read check in this rig, max stall about 1.5 s with unknown cause; 72 hours not run (T5.2) |
| Latency added by the proxy at the 99th percentile | partial | p50/p99/p99.9 measured at 200 and 800 transactions a second, PostgreSQL 18 and 19, one fast-disk workstation ([proxy](proxy.md#tail-latency)); a slow disk and other hosts not measured (T5.3); the PostgreSQL-store write point at 800 tx/s on one tenant stalls in about half the runs (backlog, p99 18 to 46 s): cause found, the per-transaction update of the pin row queues beyond about 16 concurrent statements; fix not yet made, tail figures are not final (T5.3); the one-hot-tenant stall of the PostgreSQL store is fixed in 0.43.0 (24 of 24 runs kept up, p99 7.7 to 8.5 ms, one workstation, PostgreSQL 18); 0.44.0: p99 6.8 to 6.9 ms on PostgreSQL 16, 18 and 19, 8.2 to 8.3 ms with a synchronous standby, and the same with a snapshot held on the store server, where 0.43.0 falls behind (24 runs, [chart](img/latency-by-version.svg)) |
| Large transactions and long transactions during a drain | partial | 60 s, idle-in-transaction and a 1 GB transaction on PostgreSQL 18: the drain times out and the tenant stays; the tenant's own new transactions are held up to the timeout again and again ([runner](runner.md#a-drain-that-cannot-finish)); 10 GB COPY not run (T5.4) |

## 6. Security
| Item | Status | Evidence or test |
|---|---|---|
| SCRAM login and server TLS | done | `test/proxy/auth_test.go` |
| A user limited to listed tenants at login | done | `TestTenantAllowlist` in `test/proxy/auth_test.go`. Name check only, not row isolation: see [limits](limits.md) |
| Isolation between tenants (rows, roles) | open (not planned) | one shared role; use separate databases if tenants must not see each other |
| Least-privilege roles checked by `walpin check` | done | [operating](operating.md) |
| Client certificates, per-tenant authorisation | open | not planned; documented as a limit |
| Third-party review or fuzzing of the protocol layer | open | T1.7, T6.1 |

## 7. Project maturity
| Item | Status |
|---|---|
| A real migration with real traffic, written up with its problems | open |
| Published release and container image | partial: GitHub pre-releases since 0.44.0 from a tag-triggered [release workflow](releasing.md), with Linux binaries (amd64, arm64), checksums and a ghcr.io image; a macOS arm64 binary when GitHub has a runner free (0.45.0 has none). Signed build provenance is in the workflow since 0.46.0 and has not run yet |
| 1.0 with a compatibility and support policy | open |
| More than one maintainer | open |
| Documented, tested supported-versions matrix | partial ([limits](limits.md)) |

## How to use this page
Close the open items in the order of risk to *your* use: failure behaviour (3)
and operations (4) first for unattended use, protocol coverage (2) if your
stack is not on the tested list. Each closed item should leave a repeatable test
and a log, not only a statement.
