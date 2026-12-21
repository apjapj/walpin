# Test plan

Planned tests that would close the open items in
[production readiness](production-readiness.md) and replace the "not tested"
entries in [limits](limits.md). Nothing here is done unless it says so.

## How to use it
- **Each test stands alone.** Start with any one; the *Needs* column names the
  only prerequisites. Run a whole group in order when you want a full pass.
- **One convention.** A test is named `TestPlanT<group>_<n>` and logs its
  environment and results; the harness is kept outside this repository (see
  [running](#running-the-planned-tests)).
- **Every test says what a pass is.** A test that cannot fail does not count.
  Where possible, run a control without pins and require it to go wrong, as the
  chaos tests do.
- **Hardware.** Use an idle test host (note kernel, CPUs, NUMA, disks in the
  log). Record the walpin version and the PostgreSQL versions.
- **Order of risk.** Groups T3 and T4 first for unattended use; T1 first if your
  stack is not already on the tested list.

Existing coverage is marked **have**.

## T0. Baseline (run before any other group)
| ID | Test | Pass | Needs |
|---|---|---|---|
| T0.1 | `dev/test-all.sh` and the chaos suite on the host under test | All pass, including the busy-tenant drain test 8 times in a row | a test host |
| T0.2 | `walpin check` against the test clusters | No FAIL | two clusters |

## T1. Protocol and driver coverage
| ID | Test | Pass | Needs |
|---|---|---|---|
| T1.1 | **have:** five drivers, simple and extended protocol, prepared statements, savepoints (`test/drivers/run.sh`) | as today | docker |
| T1.2 | Go `database/sql` with pgx stdlib and lib/pq; Python asyncpg; Ruby `pg`; .NET Npgsql | each runs the same suite as T1.1 while a tenant moves; no error, no wrong row. **Done for** `database/sql` with pgx stdlib (`test/drivers/pgxstd`) and asyncpg 0.30.0 (`test/drivers/asyncpg`), run by `test/drivers/run.sh`, with lib/pq already there; Ruby `pg` and Npgsql open (each needs its own image) | T1.1 harness |
| T1.3 | Extended-protocol features: portals with row limits, `Describe` of statements, binary format parameters, many parameters, very long statements | results equal to a direct connection | T1.1 |
| T1.4 | `COPY` in and out of 1 GB; `COPY` interrupted by cancel; `COPY` during a drain | no hang; correct row count; tenant releasable afterwards | T1.1 |
| T1.5 | ORMs: Hibernate (pgJDBC), Django, Rails ActiveRecord, SQLAlchemy run their own suites or a sample app through the proxy | no failure not also seen with a direct connection, or each difference listed in [limits](limits.md) | T1.1 |
| T1.6 | PgBouncer in front of the proxy, transaction and session modes, under the chaos load | no stale read; documented behaviour of `SET` and prepared statements | T0 |
| T1.7 | Misbehaving clients: oversize or truncated messages, slow readers, half-open connections, thousands of connections, fuzzed startup packets | the proxy stays up; no leaked in-flight record (`walpin status` shows none after) | T0 |
| T1.8 | Settings: each refused login setting and each reported setting from [client settings](proxy.md#client-settings) | matches the documented table. Done for the applied settings (search_path, timeouts, isolation, read-only, application name) with pgx, pgJDBC, psycopg, node-postgres and lib/pq; ORMs and the unapplied ones open | T1.1 |
| T1.9 | Clients across a pin-store failover and a cluster restart, with and without the [patch](proxy.md#limits) | sessions that outlast `-begin-wait` are the only ones lost; with the patch none. **Store refusing connections for 1, 3 and 8 s, and a store that hangs for 1, 3, 8 and 12 s: done** (`TestStoreOutage`, results in [proxy](proxy.md#limits)); a real standby promotion and a cluster restart: open; the [runbook](runbook-failover.md) is the drill for it | T0 |
| T1.10 | Allowlist across SIGHUP under load; a user limited to one tenant opens connections to every other name in a loop | every attempt refused with 28000, no pin touched, `walpin_proxy_denied_logins_total` equals the attempts | T1.1 |

## T2. Replication limits (what logical replication does not carry)
These tests *show users the consequence*, then confirm the documented guidance
works.
| ID | Test | Pass | Needs |
|---|---|---|---|
| T2.1 | DDL: `ALTER TABLE ADD COLUMN` on one side only while a tenant moves | the failure is visible and documented; applying it to both sides first, with an app version that tolerates both, shows no error | T0 |
| T2.2 | Sequences: two clusters with the same sequence range | collision shown; ranges or UUIDs prevent it | T0 |
| T2.3 | Large objects (`lo_create`) written on blue, read on green after the move | absence shown; limits page matches | T0 |
| T2.4 | Table without a key or replica identity | update fails with the documented error; `walpin check` or a note catches it | T0 |
| T2.5 | Slot growth: stop the subscriber for N minutes under write load | WAL retention measured; the alert in [operating](operating.md) fires; the release wait grows and drains time out cleanly | T0 |
| T2.6 | A writer that bypasses the proxy | conflict shown, documented; the guard's refusal behaviour recorded | T0 |
| T2.7 | A constraint that spans tenants | shown, documented | T0 |

**Status (0.32.0).** The detection half of T2.2 to T2.6 is done and tested
(`internal/check/live_test.go`, `internal/drift/drift_test.go`,
`test/integration/preflight.sh`): `walpin check` finds tables without a key
(T2.4), large objects (T2.3), overlapping sequence ranges (T2.2), WAL held by
slots (T2.5, the threshold only; the measurement under load is open) and
connections that bypass the proxy (T2.6, a snapshot only); `walpin drift` finds
schema differences (T2.1). Still open: showing each *consequence* under load,
and T2.7.

## T3. Failure injection
Use `tc`, `iptables`, `pg_ctl` or container pause/kill. Each test runs the
chaos load (writes, reads, a ramp change) and checks for stale reads, errors,
and identical clusters at the end. Log the time to recover.
| ID | Test | Pass | Needs |
|---|---|---|---|
| T3.1 | Pin store (PostgreSQL) outage of 10 s, 1 min, 10 min, then failover to a synchronous standby, then to an asynchronous standby | during the outage writes fail closed and nothing stale is served; after it, work resumes without manual repair; the asynchronous case's pin loss is measured and matches [pin stores](pin-store.md) | T0 |
| T3.2 | The same for the SQLite store: file on a full disk, file made read-only, `.turn` or `.gate` removed | clear errors; no stale read; recovery documented | T0 |
| T3.3 | Runner stopped for 1 min, 10 min; runner killed mid-drain; two runners | no stale read; pins release after it returns; two runners do not conflict. **Done** (`TestPlanT3_3`) for a stop of 5 s and of 1 min, a kill 0.9 s after a ramp change, and two runners, in both directions: 0 stale reads, 0 client errors, no tenant moved while the runner was stopped, all moved after. A 10 min stop also passed (Z840, 2026-12-14: 164,447 writes, 0 stale, 0 errors) | T0 |
| T3.4 | Replication stopped one way for 10 min, then resumed, with a ramp change in between | tenants stay pinned; none moves early; all move after catch-up | T0 |
| T3.5 | Network partition between the proxy and one cluster, and between the clusters | no stale read; no tenant written on both sides; recovery measured | T0. **Done in part**: 30 s cuts, PostgreSQL 16, 18, 19, 0 stale reads (loadlab `walpin-failures`); no packet loss tried |
| T3.6 | A cluster killed mid-move, then promoted from a standby | losses are bounded to unreplicated writes; documented in [limits](limits.md) | T3.4 |
| T3.7 | Disk full on a cluster, on the pin store, and on a slot's WAL | the failure is visible in metrics and status; no wrong data | T0. **Done in part**: a cluster and the store, 30 s; the slot's WAL and the metrics are not |
| T3.8 | Clock skew between hosts (±30 s) | leases and the reaper behave as documented | T0 |
| T3.9 | Proxy killed at random, repeatedly, under load (100 times) | in-flight records always cleared; no stuck drain. **Done** (`TestPlanT3_9`): 100 kills with SIGKILL at random 0.5 to 2 s intervals, 8 tenants, ramp flipping each time, 1 s lease: 0 stale reads; 776 client errors (the connections that were open at each kill: at most one per tenant and kill is the pass line); after the load stopped every in-flight record and drain was cleared and both clusters held the same, at least the last acknowledged, value | T0 |
| T3.10 | Proxy killed while it writes batches to the PostgreSQL pin store (0.43.0) | no stale read; in-flight records always cleared; nothing acknowledged is lost. **Done** (loadlab `TestPlanT3_10`), walpin 0.43.0, PostgreSQL 18, a development machine, one run each: 10 kills with the data on disk and 100 kills with it in memory (24 clients on 4 tenants, 5 ms added to every write of the in-flight table so that batches overlap the kills): 0 stale reads in 123,002 reads, about 19,600 `Begin` and 14,000 `Complete` batches of several calls, every one of the 100 kills left more than one in-flight record (2,578 in all, which can include records of the kill before that were not yet cleared), all cleared afterwards, both clusters equal. Not tested: PostgreSQL 16 and 19, a kill of the store server mid-batch | T3.9 |

## T4. High availability and operations
| ID | Test | Pass | Needs |
|---|---|---|---|
| T4.1 | Write the HA layout: several proxies behind a load balancer, one runner with a standby, the PostgreSQL store with a synchronous standby | a page in these docs | none (written: [ha-layout](ha-layout.md), with two active runners instead of a standby) |
| T4.2 | Run that layout under the chaos load and kill each component in turn | no stale read; recovery time recorded per component | T4.1 (done on one machine for proxies and runners, PostgreSQL 16, 18, 19; the store and a load balancer are not in it) |
| T4.3 | Rolling restart of all proxies under load | no client sees more than the documented number of errors; no in-flight leak | T4.1 |
| T4.4 | Upgrade walpin from each earlier minor version to the current one, under load, store in place (SQLite and PostgreSQL) | the store opens; no stale read; documented steps | T0 |

T4.4 partial: 8 tags, PostgreSQL 18, loadlab `targets/walpin-upgrade`. See [Upgrading](pin-store.md#upgrading).

| T4.5 | Back up and restore the pin store; restore an old one | behaviour documented and safe (the [epoch rules](pin-store.md#an-out-of-date-postgresql-store) refuse an old server) | T0 |
| T4.6 | A runbook: stuck drain, stuck pin, expired holders, slot not readable, store not accepted | each alert in [operating](operating.md) has a reproduction and a fix, checked by T3 tests | T3 |

T4.6 partial: [alert runbook](runbook-alerts.md). Reproduced on PostgreSQL 18 (loadlab `targets/walpin-alerts`): inactive slot, lost slot, killed and fenced proxy, long transaction, failing drains, short and long store outage. Not reproduced: unreadable slot, holder not reaped (runner down), store refused after a dump and restore.


## T5. Scale and soak
| ID | Test | Pass | Needs |
|---|---|---|---|
| T5.1 | 1,000 then 10,000 tenants, a few busy, most idle, a ramp change | throughput and memory recorded; pin table and `status` stay usable. **Done** (`TestPlanT5_1`, [results](#scale-results-t51)) | T0 |
| T5.2 | **Partial (1 hour and 12 hours done)** 72-hour soak at about half of peak, with ramp changes every hour | no memory, goroutine, connection or store growth; no error | T0 |
| T5.3 | **Partial** Latency at p50/p99/p99.9 through the proxy against a direct connection, for reads, writes and mixed | the added latency is stated in [proxy](proxy.md#cost) with its load | T0 |
| T5.4 | **Partial** A 60 s transaction, a 10 GB `COPY`, and an idle-in-transaction client during a drain | the drain times out and cancels cleanly; the tenant stays put; nothing else stalls beyond the timeout | T0 |
| T5.5 | PostgreSQL store pool size and `max_connections` with several proxies | the guidance in [proxy](proxy.md) matches measured limits | T0 |
| T5.6 | A multi-table application, skewed traffic over many tenants, ramp 0, 1, 5, 25, 0, 25, 100%, about 10 GB | no error or stale read; each tenant's balance equals its orders on both clusters; no replication conflict; everything moves. **Done** ([results](#application-workload-t56)) | T0 |

## T6. Versions and environments
| ID | Test | Pass | Needs |
|---|---|---|---|
| T6.1 | **have (partly):** 16→18, 17→18, 18→18 (`loadlab/tools/walpin-versions`); 16→17 and 17→17 (and 16→18, 17→18, 17→19.0) passed once each on the Z840, 2026-12-14; add the next major release when available | 0 stale reads with pins; the control without pins goes wrong | T0 |
| T6.2 | Managed PostgreSQL (RDS, Cloud SQL, Azure): replication slots, roles, the guard, `walpin check` | what works and what does not is listed in [limits](limits.md) | an account |
| T6.3 | Different collations, encodings and time zones between clusters | the documented login-time refusal; data comparison clean | T0 |
| T6.4 | Extensions and data types that replicate poorly (generated columns, partitioned tables, domains, enums, `citext`, PostGIS) | each either works or is added to the limits page | T0 |

## T7. Acceptance
| ID | Test | Pass | Needs |
|---|---|---|---|
| T7.1 | A real migration, supervised, of a staging copy of real traffic | written up with every problem found | T3, T4 |
| T7.2 | A second migration of a different application, by someone other than the author | the docs were enough, or the gaps are fixed | T7.1 |

## Suggested sequences
- **Quick confidence (about a day):** T0, T1.2, T1.3, T3.1, T3.3, T3.9.
- **Before unattended use:** all of T3 and T4, then T5.2.
- **Before telling others it is ready:** T1.5, T2 (all), T6.2, T7.1, T7.2.

## Running the planned tests
The harness for the planned tests is not part of this repository: test rigs and
their logs are kept in the author's loadlab repository (private), so the names
`TestPlanT...` below refer to tests there. This page records what each one does
and what it showed. The driver tests of T1.2 are part of walpin
(`test/drivers/run.sh`). Results so far, walpin 0.37.1: T3.3, T3.9 and T5.1
passed, as below.

## Results
### Scale results (T5.1)
walpin 0.37.1, 2026-12-14, one HP Z840 (2 x 12 cores, 256 GB, NVMe, kernel
6.14.0-37), PostgreSQL 18, everything in containers on that host, not pinned to
a NUMA node, one run each. 20 busy tenants; every tenant connected once at
ramp 0 and the idle ones again at ramp 100, 16 at a time. All four runs: no
client error, no stale read, clusters equal at the end.

| Tenants, pin store | New connections/s (ramp 0 / 100) | Busy write+read pairs/s | Busy tenants moved | Peak pins | `walpin status` (max) | Proxy, runner memory (max) |
|---|---|---|---|---|---|---|
| 1,000, SQLite | 320 / 250 | 435 | 0.8 s | 128 | 18 ms | 48, 27 MB |
| 10,000, SQLite | 317 / 252 | 434 | 1.5 s | 152 | 17 ms | 52, 28 MB |
| 1,000, PostgreSQL | 715 / 691 | 560 | 1.7 s | 215 | 32 ms | 50, 24 MB |
| 10,000, PostgreSQL | 752 / 753 | 559 | 1.1 s | 264 | 276 ms | 53, 25 MB |

A later run the same day, after `-tenants-file` was added, passed with 100,000
tenants on the PostgreSQL store: 599 and 423 new connections a second (ramp 0
and 100), at most 75 MB in the proxy, 346 pins and 66 ms for `walpin status`.

The busy rates are set by a 20 ms pause per tenant and are not a throughput
limit. Not covered: thousands of connections open at once, thousands of busy
tenants, or large tables. These runs passed the list with `-tenants`, which Linux
limits to 128 KiB; `-tenants-file`, added since, has no such limit.

### Application workload (T5.6)
2026-12-14, the same Z840 and settings as T5.1, SQLite pin store: 1,000 tenants,
4 tables, 9 GB growing to 12 GB, 200 clients, Zipf-skewed tenants, 60 s per ramp
step. Run twice: with 4 connections per client, and with 20 (up to 4,000, with
`-max-client-conns`). Both passed every check.

| | 800 connections | up to 4,000 |
|---|---|---|
| Transactions a second, ramp 0 / 100% | 2,841 / 2,127 | 2,691 / 1,833 |
| Read p50 / p99 at 100% | 110 / 209 ms | 125 / 240 ms |
| Order write p50 / p99 at 100% | 53 / 95 ms | 61 / 132 ms |
| Proxy memory | 92 MB | 243 MB |

Throughput was lower and latency higher with everything on green. Later runs
against the clusters directly did not settle why: green was slower than blue
with a pool of 20 (4,816 against 6,334 tx/s) and faster with 80.

Further runs the same day, one each, 80 server connections unless said:

- **Against the clusters directly:** 4,816 to 7,124 tx/s, against 900 to 2,200
  through the proxy.
- **PostgreSQL pin store beside the clusters:** failed twice with pin store
  timeouts (51 and 118 client errors, no stale reads, no broken balances). It
  passed with 20 connections, and SQLite passed with 80. The one disk was about
  90% busy while the CPU was about 25%.
- **PostgreSQL pin store on a second host** (4 cores, 0.22 ms away): passed, 839
  to 2,306 tx/s. Write p99 still reached 4 to 8 s during the ramp.
- **Failures injected** (proxy and runner killed, replication stalled, store
  refusing connections; 20 connections): passed, no stale reads. Clients saw
  errors during each failure.
- **On a 4-core host with everything on it:** the CPU was the limit, and a
  second disk for the store made no difference.

## How to record a result
For each test: version, host, PostgreSQL versions, command, log path, pass or
fail, and the first line of the cause if it failed. Update the status columns in
[production readiness](production-readiness.md) and the "not tested" list in
[limits](limits.md) in the same change that adds the test.
