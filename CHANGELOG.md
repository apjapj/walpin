# Changelog

## 0.51.0 - 2027-01-01
### Fixed
- **The proxy lets go of a client that cancelled its statement on a silent cluster and left.** When a cluster
  stops answering in the middle of a client's transaction, the client's statement gets no answer; most drivers
  then send a cancel request and close. The proxy forwarded the cancel request to the cluster and waited
  without a limit for the cluster to close the cancel connection, holding the lock that closing the session's
  cluster connection needs. The session, its cluster connection and its place under `-tenant-max-conns`
  therefore stayed for as long as the silence lasted, and the proxy's stop waited for it until
  `-shutdown-timeout`. Forwarding a cancel request now gives up after `-cluster-timeout`. Measured with a relay
  that keeps its connections open and passes nothing (PostgreSQL 18, a 0.5 s limit): the session was still
  there 20 s after the client had left; it is now gone after 0.56 s. A client that leaves without cancelling
  was measured only with the fix: its session was gone after 0.51 s.

  Not changed: the proxy sets no limit on a statement, so a client inside a transaction on a cluster that
  stops answering waits until its own limit passes. Not tested: a real network fault (every test uses the
  relay); in the test the proxy's reading of the cluster's position did not go through the relay, so what
  becomes of the transaction's in-flight record during a real silence is not shown.

### Changed
- The release workflow asks the registry for the image's digest up to six times. The 0.50.0 release failed at
  that step on "not found" straight after the tag was made, and passed when the step was run again.
- `docs/design-read-only-transactions.md` has the read-heavy measurement it asked for (31 December 2026): the
  pin store was not the limit, so the proposal is not built.

## 0.50.0 - 2026-12-31
### Fixed
- **A cluster that stops answering no longer stops the runner.** `walpin run` gives its pass no deadline, and
  its calls to the two clusters (the replication positions, the slot, the pin store's record, the fence, the
  pruning of backend records) had no time limit of their own. A cluster or network that went silent without
  closing the connection therefore held the pass for as long as the silence lasted: no pin was released and
  no tenant drained on either side, and nothing was logged. Each call now gives up after `-cluster-timeout`
  (new, 5 s), waits for locks apart, and the runner logs the error and goes on to the next pass, as it does
  when a cluster refuses connections. Opening a connection to a cluster has the same limit, the name look-up
  included, unless the connection string sets `connect_timeout`; `walpin run`, `status`, `progress` and
  `check` therefore no longer wait without end at start for a cluster that accepts a connection and says
  nothing.
- **A PostgreSQL pin store that stops answering no longer stops the runner either.** Every pass the runner
  asks the store to release pins, and that call first looks for a record table to empty. The look ran under
  the caller's deadline, and the runner's pass has none, so it waited without end; the call that reads the
  store's health had the same gap. Both now give up after `-store-timeout`, like every other call to the
  store.

- **A cluster that stops answering no longer holds the proxy's new connections, or its start.** The proxy
  opened its connections to a cluster with no time limit, so a transaction that needed a new one waited for as
  long as its client did when the cluster accepted the connection and said nothing; and a proxy started
  against such a cluster never finished starting. Opening a connection now gives up after `-cluster-timeout`
  (new for `walpin proxy` too, 5 s), the name look-up included, unless the connection string sets
  `connect_timeout`, and the transaction is refused or retried as for a cluster that refuses connections
  (`-begin-wait`). The proxy's own questions to a cluster at start have the same limit, and a start that gets
  no answer now fails with "connect to blue" instead of going on to report an old guard.
- **The runner stops promptly after a cluster went silent.** After a call has timed out, the driver waits up
  to 15 seconds for the cluster while closing the connection, and `walpin run`, `status`, `progress` and
  `check` waited for that on their way out. They now wait no longer than `-cluster-timeout`.

  Found by reading the code and shown by three new tests, each against a server reached through a relay that
  stops passing bytes and keeps the connections open: every call to the store (20) and every call of the
  runner to a cluster (8) must return, and the proxy must refuse the silent cluster's tenant within its
  limits, serve a tenant of the other cluster without delay, fail to start, and serve the tenant again once
  the cluster answers. Before the change the store's release and health calls and all eight cluster calls did
  not return, a new session's first transaction waited for as long as its client (20 s in the test), and the
  proxy's start had not returned after 10 s. With the change the session whose pooled connection had gone
  silent was refused after 5 s, a new session after the connection limit (0.5 s as the test sets it), the
  other cluster's tenant was served in under a second each time, and the runner's close took 0.5 s, and that
  test took 3.4 s where it had taken 17.0 s. Not tested: a real network fault, and a statement in the middle of a
  transaction on a cluster that goes silent, which waits as it would on a direct connection.

  The whole test suite (`dev/test-all.sh`) passed on PostgreSQL 16, 18 and 19. It had only been run on 18
  before: two proxy tests now leave out what the proxy can do from 18 on when the server is older, and the
  replication check adds up whichever error counters the server has (19 has more than one).

## 0.49.0 - 2026-12-29
### Changed
- **Listing the PostgreSQL pin store no longer reads every position recorded.** `Snapshot` runs for every
  metrics scrape, for `walpin status`, `progress` and `finish`, and in the runner before it starts drains, and
  while it runs the runner cannot empty a record table. For each pin it asked for the highest position and the
  latest write time recorded since the pin was last folded in; no index answers the second, so it read all of
  a tenant's positions, for every tenant. It also counted the transactions in flight for each pin and each
  holder through the indexes on tenant and holder, walking the entries of every record ended since the table's
  turn began. And PostgreSQL compiled the statements (`jit`) before running them. It now takes each pin's
  highest position from each of the three tables through the index, three lookups a pin; counts the
  transactions in flight for all tenants and holders in one pass; and sets `jit`, bitmap scans and sorts off
  for its own transaction. On a store filled as by 1,024 clients (32 tenants, 3.4 million positions, 1,000
  transactions in flight, 1.9 million ended records not yet removed, PostgreSQL 18) the two statements took
  about 4 s and 0.4 s, and now take about 3 ms and 20 to 30 ms.
  **The last write shown for a pin is now the time recorded with its highest position.** With several proxies
  writing for one tenant it can be a little older than the latest time recorded, by what their clocks and their
  batches differ. `walpin status` shows it and `walpin_oldest_pin_write_age_seconds` is derived from it; nothing is
  decided on it. Releasing a pin still reads every write time.
  On the two-proxy rig (32 tenants, 512 and 1,024 clients, PostgreSQL 16, 18 and 19, two runs each, 12 runs a
  build) the two statements averaged 190 to 270 ms and 15 to 310 ms on 0.48.0, and the two that replace them 2 to
  19 ms and 3 to 5 ms. A sampler of what kept the runner from emptying a record table named them 36 to 58 times a
  run on 0.48.0 and once in the four runs here. `walpin finish` answered yes 6 to 9 s after the cut-over on
  PostgreSQL 16 and 18 with 0.48.0, and 2 to 3 s here; on 19 it was 2 to 3 s with both. No write failed and no
  read was stale in any run.
- **Releasing pins looks at each pin's highest position first.** The statement asked, for every pin of the
  cluster, whether any position recorded for it is beyond the confirmed one or was written within the hold
  time, and PostgreSQL walked the tenant's positions to find one. It now takes the highest
  position from each of the three tables through the index, and under load that one answers; only a pin whose
  highest positions are all confirmed and old has the rest walked for a later write time, as before. It runs
  with the listing's planner settings. On the same rig the statement averaged 7 to 26 ms with 0.48.0 and 19 to 40 ms
  beside the new listing alone, and 2 to 14 ms with this change (12 runs; slowest call 0.78 s against 0.86 s);
  the sampler named it once in four runs of three versions, against one to three times a run.
### Fixed
- **Tests: the two write window tests no longer fail when a checkpoint falls before one of their reads**
  (`TestWriteWindowOfAnotherTenant` failed once in 10 runs: "3 transactions assumed to write, want 1"). The
  first read of a row version after a checkpoint writes a WAL record on a cluster with data checksums, and the
  proxy counts that read as a write. The tests now read the table once directly before the reads they count.
  The proxy is unchanged; [proxy.md](docs/proxy.md#limits) now says so.

## 0.48.0 - 2026-12-28
### Fixed
- **A session no longer takes a second server connection while its last one is on the way back to the pool.**
  The proxy answers the client as soon as a transaction has left the guard and returns the server connection
  to the pool a moment later. A client that sent its next statement at once found its connection still out and
  was given another one, so a busy session held up to two, and the first transaction on the other connection
  was counted as `unknown` in `walpin_proxy_transactions_total`. A session's next transaction now waits for
  that return, for at most 100 ms; `walpin_proxy_return_wait_timeouts_total` counts the waits that ran out.
  With 256 clients on two proxies of 200 pooled connections each (fewer clients than connections, 32 tenants,
  two runs a version for 0.47.0 and for this one, taken in turns, sampled every 2 seconds): the client
  backends on the cluster the run starts on went from 225 to 227 on average and 392 to 399 at most, to 162 to
  165 and 268; on PostgreSQL 18 and 19 the share of transactions counted `unknown` went from 9.0–9.1 % to
  2.3 %. With 512 clients, more than the pools hold, the number of connections was the same and that share
  went from 8.8–9.3 % to 7.0–7.5 % (three runs a version). Writes done, the time to `walpin finish` and the
  longest hold of a tenant stayed in the same ranges in both cases, and no write or read failed. In one more
  run of each case the wait ran out 0 times in 2.5 million transactions with 256 clients and 9 times in 2.5
  million with 512. Present since
  at least 0.46.0.
- **On PostgreSQL 18 and newer no transaction is counted `unknown` any more because of where it fell.** The
  proxy keeps a connection's count of WAL records between transactions and compares it after each one. It had
  no count for the first transaction on a connection, and none for the first one after a transaction it had
  counted `assumed` (the tenant wrote within `-write-window`, so the count was not read), and it counted both
  `unknown`. It now reads the count as such a transaction starts, one more short query on the server
  connection, and a transaction that started inside the write window is counted `assumed` even if the window
  ended while it ran. In the same two cases as above (two runs a build, taken in turns) the share of
  `unknown` on PostgreSQL 18 and 19 went from 2.3 % with 256 clients and 7.0–7.5 % with 512 to 0, and it was
  0 in all 24 runs made on those versions with this change. Writes done, the time to `walpin finish` and the holds
  stayed in the same ranges. On PostgreSQL 17 and older every transaction is still `unknown`: those versions
  give no count for one connection.

- **Recording the ends of transactions in the PostgreSQL pin store can no longer slow to seconds because of
  what the planner believes about a record table.** In one of six runs with 1,024 clients (PostgreSQL 18)
  both proxies failed to record ends in time about 33,000 times in six seconds: the statement that records a
  batch of ends went from 0.4 ms to 1 to 5 s. Clients were not affected and the pins stayed, but one proxy
  took 7 seconds to stop. Autovacuum had analysed a record table between two of its turns, while it was
  empty; the runner's truncate, which resets that, was skipped because the step before it could not get its
  lock in 11 tries; and PostgreSQL, taking the table to hold one row, read all of it for every batch, the
  ended records included. The statement no longer joins the batch to the table, so that choice is gone; the
  statements that end a record are planned at each execution, for the table as it is; and the runner tries
  the truncate even when the step before it fails. A test analyses a record table while empty and with a few
  records, lets it grow, and checks that each record is found through its key. A milder form (5 to 9 ms a
  batch, no effect seen on clients) showed in about one run in four before and in none of 12 runs with the
  change. Planning at each execution costs about 0.1 ms a batch: over two runs a build on PostgreSQL 16, 18
  and 19, taken in turns, writes done were 1.1 % lower on average with 512 clients and 1.5 % lower with
  1,024, inside the spread between runs of one build. To compare the builds with the conditions present, a
  helper on the rig then vacuumed and analysed each record table while empty and kept the truncate from
  happening, for whole runs (one run a build with 512 and with 1,024 clients on PostgreSQL 16, 18 and 19).
  Before the change: the milder form in two of three runs with 512 clients, and with 1,024 clients on
  PostgreSQL 16 a batch of up to 1.7 s and 3,291 failures to record an end in two seconds. With the change:
  no failure, and no variant of the statement above 0.6 ms on average in the six runs. The stall came up
  once in six ordinary runs and in one of three forced ones without the change, so these runs show the
  direction and the test is what holds it. What kept the runner from its lock was sampled ten times a
  second in one more ordinary run: the queries that list the pins and the proxies with their counts of
  transactions in flight (`walpin status`, and the runner before it starts drains), which read all the record tables and
  ran for up to 0.75 s there.
  Present since 0.44.0.

### Changed
- **The proxy opens its pin store connections when it starts.** Until now it opened each one when a
  transaction first needed it, so the first burst of clients waited for new connections. In one test run of
  the 512-client case, out of about 860 proxy logs kept since 22 December, one new connection took more than
  5 seconds to open at that burst; the transaction waiting for it gave up after `-begin-wait` and the client's
  write failed. The pin store's log shows no error and no slow statement in those seconds, and why that
  connection was slow to open was not found. `-store-min-conns` sets how many are opened: -1, the default, as
  many as `-store-pool` allows; 0, none until needed, as before. A connection that cannot be opened at start
  is logged and left for later; the proxy still starts. With the rig's pool of 48 the pin store step of the
  start went from 9–13 ms to 58–77 ms. Check that the pin store's `max_connections` covers every proxy's
  pool.
- **Opening a pin store connection gives up after 2 seconds**, the name look-up included, unless the
  connection string sets `connect_timeout`. There was no limit before, so one connection that hung held its
  caller until that caller's own time ran out. The slow connection above could not be brought back on
  demand, so this is checked by a test against a server that accepts and never answers, not by the rig.
  With both changes (two runs a build at 256 and at 512 clients on PostgreSQL 16, 18 and 19, taken in turns)
  writes done, the time to `walpin finish` and the holds stayed in the same ranges, no write or read failed
  and no transaction gave up waiting for the pin store.

### Added
- `-store-min-conns` on `walpin proxy`, described above.

## 0.47.0 - 2026-12-26
### Added
- **Where a drain's time goes.** The runner now times the three parts of every drain: `start` (the wait for
  transaction starts under way), `transactions` (the wait for those in flight to end) and `replication` (the wait
  for the other cluster to confirm the tenant's last write). The log line of each drain has the three times, and
  `/metrics` has `walpin_runner_drain_seconds` and `walpin_runner_drain_phase_seconds{phase}` as histograms. A
  drain holds its tenant's new transactions for all of that time, so these say how long clients waited and why.
- **The runner drains up to 16 tenants at once by default** (`-drain-max`, before 1). A drain holds its tenant's
  new transactions until the other cluster has confirmed the tenant's last write, and that cluster applies one
  stream of changes. Drained a few at a time, the tenants still waiting keep writing and keep it behind; held
  together they write nothing and it catches up sooner. With 32 busy tenants and 512 clients on PostgreSQL 18
  `walpin finish` said yes after 55 and 62 seconds with one drain at a time and a tenant was held up to 6.9
  seconds; with four, after 9 to 18 seconds and up to 7.5 (10 runs); with 16, after 4 to 8 seconds and up to 1.3
  (5 runs). PostgreSQL 16 and 19 with 16 at once: 3 to 8 seconds, no tenant held longer than 0.4 (6 runs). The
  pin store's processor use and the number of writes done were the same as with four. Set `-drain-max 1` for
  the old behaviour.
- **The guard looks up a backend's record once for a server connection, not for every transaction.**
  `walpin.enter` records the backend on the cluster so that the runner can wait for it if the proxy dies, and
  it read the backend's start time on every transaction to find that record. With many connections that one
  read cost more than the rest of the guard: with `pgbench`, 256 clients and no walpin process, a transaction of
  enter, one `INSERT` and leave ran at 15,500 to 17,400 a second with it and 65,000 to 73,000 with the start time
  read once (PostgreSQL 16, 18 and 19; see [the proposal](docs/design-guard-cost.md)). The guard has a new
  function, `walpin.reenter`: the same lock and the same refusal of a fenced proxy, without the look-up. The
  proxy calls `walpin.enter` the first time it uses a server connection and `walpin.reenter` after that, and
  remembers in its own memory which connections are recorded. Through two proxies with 512 clients and 32
  tenants, the 0.47.0 defaults, five runs a version with the old guard and five with the new one, taken in
  turns: 1.70 to 1.75 million writes were done in the same time, against 1.51 to 1.63 million (PostgreSQL 16:
  1.59 to 1.63 before; 18: 1.53 to 1.55; 19: 1.51 to 1.56). On PostgreSQL 18 a drain after the second
  or a later ramp change held its tenant for up to 0.38 seconds, against up to 1.08. `walpin finish` said yes after the same
  times with both: 5 to 9 seconds on 16, 5 to 8 on 18, 2 to 3 on 19. With `-drain-max 4` and PostgreSQL 18 it
  said yes after 5 to 7 seconds with the new guard and 10 to 16 with the old one (three runs each). In
  PostgreSQL's source the read copies the status of every live backend and takes a lock once for each of them:
  `SInvalWriteLock` in 16, `ProcArrayLock`, which every commit also needs, in 18 and 19. **Run `deploy/sql/guard.sql` again on both clusters, then
  restart the proxies**; no new grants. A proxy that finds an older guard says so in its log and calls
  `walpin.enter` every time, as before, and `walpin check` warns about it. Older proxies work with the new
  guard. After `deploy/sql/cleanup.sql`, which removes the records, restart the proxies.
- **`-min-conns` on the proxy: connections opened at start.** The proxy opened a connection to a cluster when a
  transaction first needed one, so the first time the ramp sent tenants to the other cluster their transactions
  waited while some hundreds of connections were opened, and the drains of that moment held their tenants
  longer. `-min-conns N` opens N connections to each cluster at start, in the background, and keeps them open.
  With 512 clients on two proxies and `-min-conns 200`, the longest hold of a drain after the first ramp change
  was 0.28 to 0.56 seconds, against 0.37 to 1.08 without it (15 runs each, PostgreSQL 16, 18 and 19); after
  later ramp changes it was the same with both, 0.26 to 0.61 and 0.27 to 0.41. The default is 0, as before.
- **Transaction starts that waited for a tenant's lock**, PostgreSQL store:
  `walpin_store_begin_lock_waits_total` counts the starts in a batch whose tenant's lock was not free because a
  drain or a release had it, and `walpin_store_begin_lock_wait_seconds` is how long each then took.
### Fixed
- **The proxy's checks of the guard at start leave no prepared statement behind.** They ran on a server
  connection that clients are given later, and left the text of the check there, where any client could read
  it in `pg_prepared_statements`. With a PostgreSQL store 0.46.0 did the same. The text held nothing secret.

## 0.46.0 - 2026-12-25
### Added
- **Fixed: the proxy's WAL-count statement.** To tell reads from writes the proxy asked the cluster for the
  connection's WAL count before and after every transaction. On PostgreSQL 16 and 17 the function does not exist,
  so the server logged an error for every transaction; the statement is no longer sent there. On 18 and later it
  is sent once per transaction, after it, and the value is kept on the connection for the next one. With 512
  clients the two statements slowed the other cluster's apply worker so much that drains did not finish (17 of 21
  runs); with one, `walpin finish` said yes in 26 of 30 runs on PostgreSQL 18 and 19, after 5 to 27 seconds
  (PostgreSQL 16: 6 to 11). The first transaction on each server connection is now counted as `unknown` in
  `walpin_proxy_transactions_total` and treated as a write.
- `-no-read-detection` on `walpin proxy`: the proxy does not ask the cluster after each transaction whether it
  wrote. Every transaction counts as a write, as on PostgreSQL 16 and 17, so pins last longer, and the cluster is
  spared the statement. With 512 clients PostgreSQL 18 and 19 then drained as fast as 16: `walpin finish` said yes
  after 6 to 10 seconds in 6 of 6 runs.
- Docs: 51 more runs of the 512-client case and smaller ones. PostgreSQL 19 behaves like 18. Read detection
  makes no difference at 64 and 128 clients, slows drains at 256, and with the fix `walpin finish` said yes in 26
  of 30 runs at 512 on PostgreSQL 18 and 19 (the four misses on 18); with the data on a disk the effect was not seen. The failed writes
  when 512 clients connect at once come from `-max-pending-logins` (100): logins beyond it were closed without a
  message, a log line or a metric ([proxy](docs/proxy.md#limits)).
- **`-write-window` (1 second by default).** On PostgreSQL 18 and later, once a tenant is measured to have
  written, the proxy does not ask the cluster about that tenant's transactions for the window and counts them as
  writes (`kind="assumed"` in `walpin_proxy_transactions_total`). A read within a second of a write of the same
  tenant therefore moves its pin on; tenants that only read are unaffected. With 512 clients `walpin finish` said
  yes after 4 to 10 seconds on PostgreSQL 18 and 19 in 8 of 8 runs; with `-write-window 0`, the behaviour before,
  after 10 to 14 seconds in 3 runs on 18 and never in a fourth.
- **Fixed: a proxy's ends of transactions could queue up in the PostgreSQL pin store for tens of seconds.** The
  statements that delete a transaction's in-flight record named its number, its tenant and its holder. When
  PostgreSQL had last analysed the table with only a few records in it (just after the table came into use),
  its planner could look the record up through the index on tenant instead of the primary key, and each record
  then cost a scan of all that tenant's index entries in the table, the ended ones included, until the next
  analyse. In one of 4 control runs with 512 clients one proxy's batches took up to 959 ms instead of about
  0.3 ms, ran one after another, and 43,386 ends of transactions passed the 5-second store timeout within 20
  seconds; no write failed and no read was stale. Reproduced outside walpin on PostgreSQL 16, 18 and 19: a
  batch of 512 took 290 to 350 ms instead of 3 ms. The statements now check tenant and holder only on the row
  found through the primary key.
- **Fixed: a call to the PostgreSQL pin store that timed out while queued stayed in the queue.** The proxy
  retries an end of transaction that could not be recorded, so with a slow store every retry added the same
  record to the queue once more and the store was asked to delete it several times. A call whose caller has
  stopped waiting is now taken back out of the queue if no statement has started on it.
- **A batch of transaction starts no longer waits for one tenant's lock while it holds another's.** A batch
  took the shared locks of all its tenants in one statement, one after the other. When one of them was held or
  asked for by a drain, the batch queued there with the locks it already had, the drains of those tenants
  queued behind the batch, and their new transactions behind those drains. A batch now takes the locks that
  are free and starts those transactions; the transactions of a tenant whose lock is not free are started
  afterwards, tenant by tenant, with no other tenant's lock held. With 512 clients the store's log had 96 to
  388 lock waits over 300 ms per run before (6 runs) and none after (55 runs, PostgreSQL 16, 18 and 19).
- **Fixed: with the write window, a tenant that only read was counted as writing when other tenants wrote.**
  After a transaction that was assumed to be a write the proxy kept the old WAL count on the server
  connection. The next transaction asked about on that connection, often another tenant's, then looked like a
  measured write and opened that tenant's own window. With 24 of 32 tenants only reading and 8 writing (512
  clients, PostgreSQL 18), one proxy counted 237 transactions as reads and 83,699 as assumed writes; with every
  tenant only reading, 39,521 and 1,405. The count is now forgotten after an assumed write, so the next
  transaction on that connection is `unknown` (treated as a write, opens no window) and the one after is
  measured again: the same load then gave 25,899 reads, 132 measured writes, 6,718 unknown and 9,370 assumed.
- **Logins beyond `-max-pending-logins` are no longer closed in silence.** The client gets an error (SQLSTATE
  53300, "too many connections are logging in to this walpin proxy at once"), over TLS as well; the proxy logs
  the refusal (the first, then at most one line every ten seconds) and counts it in the new
  `walpin_proxy_pending_refused_logins_total`. Clients already logged in do not count towards the limit, and the
  default is now `-max-client-conns` instead of 100. Connections beyond ten times the limit (at least 1,000) at
  once are still closed without a word, as a guard against a flood.
- **Drain mode.** `SIGUSR1` makes a proxy refuse new logins (SQLSTATE 57P03, "this walpin proxy is draining and
  takes no new connections"), keep serving the clients it has, and stop by itself with status 0 once none has been
  logged in for two seconds. `/readyz` says "draining"; `walpin_proxy_draining` and
  `walpin_proxy_drain_refused_logins_total` are new; `walpin finish -proxies` marks a draining proxy. For taking a
  proxy out of service at the end of a migration without watching the client gauge.
- A procedure for ending a migration behind PgBouncer in session pooling mode without failed statements
  ([PgBouncer](docs/pgbouncer.md#session-pooling-without-errors)): repoint, reload, drain. 18 runs on PostgreSQL 16,
  18 and 19 with both stores: 758,184 writes, none failed, no stale read. The clients must reopen their connections.
- Docs: 25 more runs of the 512-client case with the PostgreSQL store. No pin store timeout came back. On
  PostgreSQL 18 and 19 green's apply worker fell behind under that load in 17 of 21 runs, so drains ran into their
  deadline and `walpin finish` said "not yet" until the load stopped; not seen on PostgreSQL 16 and 17. The cause
  was the proxy's WAL-count statement, fixed below
  ([runbook](docs/runbook-migration.md#6-ending-the-migration)).
- `-metrics-token-file` on `walpin proxy` and `walpin run`: `/metrics` then needs `Authorization: Bearer TOKEN`;
  `/healthz` and `/readyz` stay open. `walpin finish -proxies-token-file` sends it. Still plain HTTP.
- The release workflow attests the archives, `SHA256SUMS` and the image with signed build provenance
  (`gh attestation verify`). Not run yet: the release of this version is its first run.

### Changed
- A refused login tells the client why: `28P01` "password authentication failed for user" for an unknown user or a
  wrong password, `28000` for a user other than the proxy's own when there is no auth file. Both said only "could not
  establish connection" before. The proxy's log line and counter are as before.

## 0.45.0 - 2026-12-23
### Changed
- The proxy rereads `-percent-file` every second by itself (`-percent-file-reread`, `0` for `SIGHUP` only, as
  before). A proxy that missed its `SIGHUP` used to stay on the old ramp; in a test that sent tenants back to the
  other cluster at the end of a migration. If you stage edits to the ramp file and apply them with `SIGHUP`, set
  `-percent-file-reread 0` or replace the file in one step.

### Added
- `walpin finish -wait DURATION`: keeps asking once a second until the answer is yes or the time is up.
- `walpin check -runner-role NAME` checks the runner's role (exists, not a superuser, has the grants of `roles.sql`),
  and both role checks now warn when the role owns objects outside the `walpin` schema or has `REPLICATION`,
  `BYPASSRLS` or `CREATEDB`.
- `walpin finish`: at the end of a migration, says whether applications may connect to the cluster directly. It reads
  the ramp and the pins, changes nothing, and exits 0 for yes and 3 for not yet, naming what is in the way. `-to blue`
  is for ending on blue after going back. The steps are in the
  [migration runbook](docs/runbook-migration.md#6-ending-the-migration).
- `walpin_proxy_client_connections`: the number of clients logged in to a proxy. When it is 0 on every proxy, no
  application uses walpin any more and the proxies can be stopped.
- `walpin finish -proxies HOST:PORT,...`: asks each proxy's metrics address which ramp it runs, and answers "not yet"
  if one runs another ramp, cannot be read, or was not named. It also prints how many clients are still logged in.
  A proxy that missed the last ramp-file change is the case this catches: in a test it sent a tenant back to blue
  while `walpin finish` without `-proxies` said yes.
- `deploy/sql/cleanup.sql`: removes what `guard.sql` and `roles.sql` created, for the end of a migration. It takes
  the roles' privileges away first (a role with privileges cannot be dropped) and stops if a walpin role owns anything.
- The proxy logs a refused login once per user, with the reason, and counts them in
  `walpin_proxy_failed_logins_total`. Before, a client with an unknown user or, without an auth file, a user other
  than the proxy's own, was told "could not establish connection" and the proxy's log said nothing.

## 0.44.0 - 2026-12-22
### Changed
- PostgreSQL pin store, schema version 2: a transaction no longer locks its tenant's pin row and its proxy's row while it
  begins. `Begin` takes two shared advisory locks instead, and `Release`, drains and the reaper the exclusive ones; the
  foreign key from the in-flight table to the pins, which took the same row lock, is gone. **Run `walpin store upgrade`,
  then replace the runner, then the proxies**: see [docs/pin-store.md](docs/pin-store.md#postgresql-version-2-walpin-0440-advisory-locks).
  Proxies of 0.43 may share the upgraded store; a runner of 0.43 is refused on it.
- PostgreSQL pin store, schema version 3: a transaction no longer updates its tenant's pin row. In-flight records and the
  positions reached go into tables that are written for 30 seconds in turn and truncated by the runner, which folds the
  positions into the pins first. A session holding an old snapshot on the store server no longer brings the store down with
  it. The step is part of the same `walpin store upgrade`. New: the views `walpin_store.pins_now` and `walpin_store.inflight`,
  the metrics `walpin_store_rotation_age_seconds` and `walpin_store_rotation_failures_total`, the alert `WalpinStoreNotRotating`.
- `walpin status` and `walpin top` show each proxy's walpin version.
- Release binaries are built for linux/amd64, linux/arm64 and darwin/arm64. There is none for darwin/amd64 (Intel Macs): pg-proxy v0.2.0 does not compile there.
- Built with Go 1.26.12 (`toolchain` line in `go.mod`, both Dockerfiles). `govulncheck` reported GO-2026-7052 in `net/http` of Go 1.26.11, reached through the metrics listener; with 1.26.12 it reports nothing that walpin calls.
- `walpin store upgrade` tries again, up to 12 times, when a table's lock is not free within 5 seconds.
- `Release` takes at most 256 pins per transaction and a batch of `Begin` calls at most 128, so that the advisory locks
  held at once stay far below the server's lock table.
### Added
- `walpin progress`: how many tenants are where the ramp wants them, and which a pin still holds on the other cluster,
  grouped by what they wait for. `walpin top`: the same every two seconds with the busiest pins, the proxies and the pin
  store's health. See [docs/operating.md](docs/operating.md).
- The proxy and the runner log at start when a session or a replication slot already keeps the PostgreSQL pin store's
  vacuum from working, instead of after the first heartbeat.
### Tested
- A replication slot holding vacuum back by itself (by hand, PostgreSQL 19): a physical slot left behind by a stopped
  standby with `hot_standby_feedback`, 1,600 transactions behind, was named with the advice to drop it or start its
  reader, and the line went when the slot was dropped.

## 0.43.0 - 2026-12-21
### Changed
- PostgreSQL pin store: `Complete` calls are written in batches. A call that arrives while others are in the store waits for the
  next batch, and a batch deletes its transactions' records and advances each tenant's pin once, in one transaction and one
  round trip, so the record and the pin still change together and `Release` and `FinishDrain` see no difference. Before, every
  transaction updated its tenant's pin row; with one tenant writing 800 a second, 16 or more of those updates queued behind each
  other and the store stopped keeping up for good (0.42.0: 9 of 18 runs; 0.41.1: 3 of 3). A call still runs as one
  statement of its own when nothing is queued or being written as a batch and no other call for its tenant is doing so, so a
  proxy whose tenants have one transaction at a time behaves as before. `CompleteRead` goes through the same batches and
  leaves its pin alone.
- Proxy: transactions that end together share one read of the cluster's WAL position instead of making one each. A
  transaction only takes a read that started after it ended, so the position is still at or after its commit. Metrics
  `walpin_proxy_position_reads_total` and `walpin_proxy_position_calls_total`.
- PostgreSQL pin store: `Begin` calls are batched the same way: one statement makes the missing pins, reads them with key-share
  locks in tenant order and records every call's transaction. Drains, fenced holders and a pin that changes under the statement
  behave as before. A `Begin` whose caller gives up while it waits leaves no record.
- New flags: `-store-complete-flushers` (default 4) and `-store-begin-flushers` (default 8), the batches in the store at once
  (at most a quarter and half of the pool; batches of `Complete` never share a tenant), and `-store-direct-calls`
  (how many calls go as single statements before batching; default from the pool size),
  0 for one statement per call as before; `-store-pool` (default 32, as before; `pool_max_conns` in the connection string wins).
  The SQLite store is unchanged.
### Added
- Clock check for the PostgreSQL pin store. The store keeps leases, drain deadlines and hold times as each host's own clock
  reads them, and nothing checked that the hosts agree. A proxy or runner now refuses to start when its clock is more than
  `-store-max-clock-skew` (default 2s, 0 turns it off) from the store server's, measures the difference again at every
  heartbeat, logs a larger one once a minute and exports `walpin_store_clock_skew_seconds`. A running proxy is not stopped.
- One ramp for every proxy, kept in the PostgreSQL pin store: `walpin ramp set|show|pause|resume|history`, and `-ramp-store` on
  the proxy and the runner, which then reread it every second. Every change is recorded with who made it. A paused ramp cannot
  be changed (except with `-force`) and the runner starts no drain; the runner can pause it by itself with
  `-pause-after-errors` and `-pause-lag-bytes`. Metrics `walpin_ramp_version`, `walpin_ramp_paused`, `walpin_ramp_read_failing`.
  See [docs/proxy.md](docs/proxy.md#one-ramp-for-every-proxy--ramp-store). Not tested on several hosts under load.
- `walpin drift` also compares views and materialized views, functions and procedures (arguments, result, language and a
  digest of the body), triggers and whether they are enabled, extensions by version, and row-level security with its
  policies. Objects that belong to an extension are left to the extension's version. Tested on the dev clusters.
- Metrics `walpin_store_batches_total` and `walpin_store_batched_calls_total` for the batches.
- A quick start that runs: `dev/run.sh examples/quickstart.sh` moves one tenant from blue to green on throwaway clusters,
  printing each command, and fails if a step does not do what it says. It is part of `dev/test-all.sh`.
- `walpin sequences -blue DSN -green DSN`: prints, and does not run, the SQL that makes same-named sequences on the two
  clusters hand out different numbers (both step by 2, blue odd, green even, starting above the highest number used plus
  `-gap`). Sequences that already cannot collide, step by something other than 1, cycle or have no room are listed and left
  alone. Tested on the dev clusters, with identity and serial columns.
- A held snapshot on the pin store server is now visible. While another session holds one (a dump, a session idle in a
  transaction, a prepared transaction, a replication slot, a standby's query with `hot_standby_feedback`), vacuum cannot clean the pin table and the store slows down. Each proxy reads it every
  10 s: metrics `walpin_store_oldest_snapshot_seconds` and `walpin_store_pins_dead_rows`, a log line once a minute that names
  the session, a line in `walpin check`, and the alert `WalpinStoreSnapshotHeld`. Needs `pg_monitor` to see other users.
- `walpin check` notes a pin store whose `min_wal_size` is below 1GB: new WAL files are what the tail of a few tens of
  milliseconds every 20 s in the stall rig came from. See [docs/pin-store.md](docs/pin-store.md).
- `-tenant-max-conns` and `-tenant-max-wait` on the proxy: a limit on the transactions one tenant has open at once, so that
  one tenant cannot hold every connection to a cluster. Transactions beyond it wait, then fail. Off by default. Tested on the
  dev clusters (`TestTenantMaxConns`); not tested under load.
- `-tls-client-ca-file` on the proxy: every client must present a certificate signed by one of the given authorities, and
  still logs in with its password. The name in the certificate is not compared with the user. Tested with pgx.
- `-report-session-state` on the proxy: counts (`walpin_proxy_session_state_total{kind}`) and logs, once for each tenant and
  kind, the temporary tables, session advisory locks, `LISTEN`, SQL `PREPARE` and `WITH HOLD` cursors that clients leave
  between transactions, so that an application can be checked before it is moved. One more query after every transaction;
  its cost was not measured. See [docs/proxy.md](docs/proxy.md#finding-session-state-before-a-move).
- `walpin store version` and `walpin store upgrade [-dry-run]`: the way in for future changes to the pin store's schema. There
  is no step to run yet (the schema has not changed), so both report "nothing to do". A proxy or runner on an older store now
  names the command, and on a newer store says to upgrade walpin. Rules and limits in
  [docs/pin-store.md](docs/pin-store.md#schema-versions).
### Fixed
- A tenants file accepted a name with a control character inside it (a carriage return in the middle of a line, for example),
  and `-max-lag`-style sizes such as `Inf` or `1e30` became a negative number instead of an error. Both found by the new
  fuzz tests of the file parsers (LSN, ramp file, auth file, client options, tenants file, sizes).
### Tested
- Stall rig (loadlab `walpin-stall`, one tenant, 800 writes a second, PostgreSQL 18, one workstation): with `Complete` batched
  12 of 12 runs kept up, p50 4.95 to 5.55 ms, p99 7.7 to 8.4 ms; with `Begin` batched too another 12 of 12, p50 5.11 to 5.65 ms, p99 8.05 to 8.45 ms. Both sets are from
  builds before the direct path, the batched reads and the shared position read were added. The build with those then passed
  the rig as a gate 18 of 18 times: PostgreSQL 18 (6 runs, p99 8.0 to 8.5 ms), 16 (3, p99 12.0 to 14.2), 19 (3, p99 8.1 to 8.6), the
  SQLite store (3, p99 10.4 to 10.8) and a store with a real synchronous standby (3, p50 7.5 ms, p99 25 to 47 ms, slowest 78 ms;
  the tail is a few slow Begins about every 10 s, cause not found yet). Not yet rerun after batches became exclusive by tenant.
- Benchmarks (`go test -bench`, a development machine, a sleep standing in for a synchronous standby): at 128 goroutines 2.7
  times the throughput of 0.42.0 at a pool of 32, more at smaller pools; at 8 and 16 goroutines the same within 2 %, at 32 goroutines 20 % more (one run each). Figures in
  [docs/proxy.md](docs/proxy.md).
- `go test -race` for the stores and commands with a PostgreSQL 19 test server: the conformance suite with batching on and off;
  concurrent batches; tokens used twice or never issued; a drain and a fenced holder inside a batch; a caller that gives up;
  closing with calls queued; the clock check with a shifted clock; and batches, `Release` and drains together (about 31,000 transactions a run, no call failed, no
  deadlock). The loadlab `walpin-release-safety` rig (a model of the SQL) found no unsafe release with a batched `Complete`.
- `dev/test-all.sh` (unit tests with `-race`, replication, preflight, demo, runner, proxy, chaos and PgBouncer suites,
  PostgreSQL 18 dev clusters): all passed with everything listed here.
- A proxy killed while it writes batches (loadlab T3.10, PostgreSQL 18, a development machine): 100 kills with the data in
  memory, 0 stale reads in 123,002 reads, every in-flight record cleared, both clusters equal. Run again on the build with
  tenant-exclusive batches: 100 kills, 0 stale reads in 145,977 reads, 68,641 batches of several `Complete` calls seen, every
  in-flight record cleared. See [docs/test-plan.md](docs/test-plan.md). `dev/test-all.sh` passed on that build too.
- On the newest build: `dev/test-all.sh`; T3.10 on PostgreSQL 16 and 19 (100 kills each, 0 stale in 131,433 and 129,360 reads);
  the single-host loadlab rigs (store window, HA layout, failures, store backup, pglogical, drain, alerts) with the same
  verdicts as on 0.42.0, case by case; two proxy hosts following one shared ramp (`-ramp-store`) for 10 minutes with 200
  tenants: 0 stale in 117,670 reads, all tenants moved, no restart, one client connection cut during its TLS handshake.
- Not rerun on 0.43.0: the driver suite. Not tested: `-report-session-state` through the proxy under load (its statement
  alone takes 0.2 ms); a pause of the shared ramp during a real migration.
- `-tenant-max-conns` under load (`TestTenantMaxConnsUnderLoad`): 40 clients on one tenant with a limit of 4 made 2,345
  transactions in 8 s, never more than 4 open at once, none failed, and exactly 4 places were free afterwards.
### Upgrade
- Check that the clocks of the proxy and runner hosts are within 2 s of the pin store server's before upgrading; a host
  further off now refuses to start. Otherwise nothing to do; the store's schema is unchanged. Proxies of 0.42.0 and 0.43.0 sharing a store during a rolling upgrade were not tested. To go back to one
  statement per call, pass `-store-complete-flushers 0 -store-begin-flushers 0`.

## 0.42.0 - 2026-12-19
### Changed
- pg-proxy v0.2.0 (was v0.1.0). Its `Backend.Acquire` became `Backend.Checkout`, which also returns the checkout's metadata; walpin's
  backend follows it and passes the metadata through. No flag, metric or behaviour of walpin changes.
### Tested
- `dev/test-all.sh` (formatting, vet, `go test -race ./...`, the replication, preflight, demo, runner, proxy, chaos and pgbouncer suites) passed on 0.42.0, and
  `test/drivers/run.sh` (pgJDBC, psycopg, node-postgres, lib/pq, asyncpg, database/sql) passed. Not rerun on 0.42.0: the loadlab rigs (failures, HA layout, upgrade, latency).
- The optional [retryable-begin patch](docs/patches/pg-proxy-retryable-begin.patch) still applies to v0.2.0, and the `TestBeginWait` test passes with it built in (`-tags pgproxy_reject`); the rest of the patched suite was not run.
### Upgrade
- Nothing to do.

## 0.41.1 - 2026-12-17
### Added
- The runner says when it holds every pin and drain back because the pin store's timeline is not recorded yet (after
  a store failover it waits for replication first): a log line when it starts, one a minute with the time so far, and
  one when it ends; the metric `walpin_runner_held_seconds`; an alert rule `WalpinMigrationHeld`. The "waiting for
  replication" error says how far the clusters are behind.
### Documented
- How long the wait for replication can last under write load, and that the proxies on the new store refuse sessions
  meanwhile ([pin store](docs/pin-store.md)). Tested on PostgreSQL 16, 18 and 19, also with a runner killed mid-wait
  and a pin store with a quorum of two standbys: no stale read.

## 0.41.0 - 2026-12-17
### Changed
- The proxy answers the client's COMMIT (or the end of an autocommit statement) before the store has recorded the
  end of the transaction. The cluster's clean-up, its position and the store's write finish in the background; the
  transaction's record keeps the tenant pinned until then. On one client with a slow disk a write transaction took
  about 4 to 6 ms less (16.7 to 10.6 ms). `walpin status` right after a commit can show it as in flight.
  Shutdown waits for these to finish.

## 0.40.5 - 2026-12-16
### Fixed
- Stale reads after a pin store failover in which the old server kept running: the new store lacked the pins and
  positions of transactions made on the old one after the promotion. The runner now lets the new timeline run only
  once replication has caught up in both directions, and releases no pin before that. After a store failover, a
  broken replication link therefore stops all transactions until it is repaired.

## 0.40.4 - 2026-12-16
### Added
- `docs/patroni.md`: Patroni 5.0.0 on PostgreSQL 16, 18 and 19, synchronous and strict mode, and what it does with
  failover slots.

## 0.40.3 - 2026-12-16
### Fixed
- `dev/check-pgproxy.sh` said "up to date" while upstream had commits past the pinned release, because it compared
  release tags only. It now reports them.

## 0.40.2 - 2026-12-16
### Fixed
- The optional patch `docs/patches/pg-proxy-retryable-begin.patch`: it allocated memory on every client message,
  with or without a rejection, and a rejected request left its trace span open. Builds without the patch were not
  affected.

## 0.40.1 - 2026-12-15
### Added
- `docs/repmgr.md` and `docs/downtime.md`: three nodes with two witnesses and quorum synchronous replication,
  fencing, the old primary returning and lagging standbys.
- `docs/cloudnativepg.md`: the pin store under CloudNativePG, three primary-pod
  deletions under load (new primary in 3.4 to 4.3 s, 0 stale reads, no proxy restart); also `required`
  durability, the proxy in a pod, PostgreSQL 19.0, and a lost node (65 to 75 s, once 394 s); `docs/repmgr.md` (8 s) and
  `docs/pg-auto-failover.md` (21 s to promotion, 51 s to writes; 10 to 12 s with shortened
  timers); the old primary returning (Patroni, repmgr, pg_auto_failover), a repmgr witness, repmgr on
  PostgreSQL 19; `docs/downtime.md`, on what "no downtime" does and does not mean.

## 0.40.0 - 2026-12-15
### Added
- **`walpin plan` reads the pin store** (`-store` or `-store-dsn`): tenants already
  pinned start from their pin's cluster, so a half-finished migration plans from
  where it is; it counts pins waiting for a write to be confirmed and tenants with
  a transaction in flight. `-from PCT` says the ramp now.
- **`walpin plan -back`** plans the way back to blue: falling steps (default
  75,50,25,0), the tenants that come back at each, and a reminder that green's
  changes must reach blue.
- **`walpin check` looks at the pin store** (`-store` or `-store-dsn`): that it
  opens, which server it is, what each cluster recorded about it, and for
  PostgreSQL its standbys (none, asynchronous, or synchronous but not
  synchronised). Tried on a real primary with a synchronous standby, an
  asynchronous one and none, and with the address of the standby.
- `deploy/grafana/walpin-dashboard.json` and `deploy/prometheus/walpin-alerts.yml`.
- `docs/patroni.md`: the pin store under Patroni, with three failovers under load
  (29 to 30 s, 0 stale reads, no proxy restart; PostgreSQL 18 and 19).
- Tests: `TestPlanBack`, `TestPlanFromPins`, `TestPlanReadsTheStore`,
  `TestJudgeStore`.

## 0.39.0 - 2026-12-15
### Added
- **`walpin plan`**: before a migration starts, which tenants each ramp step
  moves and how many are on green after it, from the same function the proxy
  uses; `-ramp-file` overrides, `-list`, `-json`. With `-blue` and `-green` it
  runs the checks of `walpin check` too, and exits 1 on a FAIL.
- **`walpin check`: failover slots.** For a cluster with a physical standby it
  warns when the slot the other cluster subscribes through would not survive a
  promotion: PostgreSQL older than 17, a slot that is not a failover slot, or
  `synchronized_standby_slots` empty. `-blue-standby` and `-green-standby` (or
  `WALPIN_BLUE_STANDBY`, `WALPIN_GREEN_STANDBY`) also check the standby:
  `sync_replication_slots`, `hot_standby_feedback`, `wal_level`,
  `primary_slot_name`, `dbname` in `primary_conninfo`, and that the slot has been
  copied. Tried against a real primary and standby on PostgreSQL 16, 17, 18 and
  19, set up right and set up wrong.
- Tests: `TestJudgeFailover`, `TestJudgeStandby`, `TestPlanMatchesRouter`,
  `TestPlanOverrides`, `TestPlanCmdExitCodes`.

## 0.38.0 - 2026-12-15
### Fixed
- PostgreSQL pin store: the heartbeat has its own connection. It shared the
  pool with traffic, and under load a healthy proxy could miss its lease, be
  fenced and shut down.

### Changed
- PostgreSQL pin store: finishing a read is one statement instead of a
  transaction, so it holds a pooled connection for one round trip.

### Added
- `walpin proxy` rereads `-tenants-file` on SIGHUP, together with `-auth-file`.
  Open connections stay. A bad or empty file, or a user limited to a tenant that
  is not listed, changes nothing.
- Metrics: how long pin store calls waited and ran, their timeouts and the pool
  in use (PostgreSQL store); what each replication slot holds back, whether it
  is connected and whether it is lost (runner).
- The proxy logs how long each step of starting took.
- Sample systemd units (`deploy/systemd`) and a Compose file
  (`deploy/walpin/compose.example.yaml`) that restart a fenced proxy.
- PostgreSQL pin store: a timed-out call says how long it waited for a
  connection and how long it ran, and calls over 1 s are summarised in the log.
- `walpin proxy -max-client-conns` (default 1000) and `-max-pending-logins`
  (default 100): the client connection caps, fixed until now.
- `walpin proxy -tenants-file` (or `WALPIN_TENANTS_FILE`): tenant names from a
  file, for lists longer than the 128 KiB Linux allows one argument.
- Planned tests T3.3 (runner stopped, killed mid-drain, run twice) and T3.9
  (proxy killed 100 times) passed; their harness is kept outside walpin.
- T5.1: 1,000 and 10,000 tenants on the SQLite and PostgreSQL
  stores, no error or stale read; results in `docs/test-plan.md`.
- `test/drivers/run.sh` also runs `database/sql` with pgx's stdlib driver and
  asyncpg 0.30.0 (T1.2).
### Documentation
- README: "Going back" says that tenants can be moved back (rollback, and a
  downgrade such as 19 to 18), and what to keep compatible while that is still
  possible. PostgreSQL 19.0 is listed as tested. "Not for production" now reads
  "not yet for production use" and points to the limits.

## 0.37.1 - 2026-12-12
### Added
- `.forgejo/workflows/test.yml`: on Forgejo, gofmt, `go vet` with every build
  tag and the Go tests that need no database. The GitHub workflow is skipped on
  other forges, so Forgejo never ran any test. The suites that need two
  PostgreSQL clusters still run only with `dev/test-all.sh`: the Forgejo runner
  has no Docker socket for jobs.

## 0.37.0 - 2026-12-12
### Added
- **The proxy reports how long transactions wait for a failing pin store or
  cluster.** `walpin_proxy_begin_waited_total` and
  `walpin_proxy_begin_wait_max_seconds`; a log line each time a wait is the
  longest so far, and one (at most per second) when the proxy gives up after
  `-begin-wait`. Read a failover's length off the proxy.
- `docs/runbook-failover.md`: step-by-step runbook to measure a failover, choose
  `-begin-wait`, rehearse under load, read the result and set alerts.
- `TestStoreOutage` also runs against a store that hangs instead of refusing
  (`WALPIN_OUTAGE_MODE=hang`). A hang shorter than `-store-timeout` is just a
  slow transaction; a longer one needs `-begin-wait` above `-store-timeout` and
  the failover. The test checks the proxy's reported wait against the outage.

## 0.36.1 - 2026-12-12
### Added
- `TestStoreOutage` (`WALPIN_OUTAGE=1`, `test/proxy/run.sh`): clients run while
  the PostgreSQL pin store refuses connections for 1, 3 and 8 s, for
  `-begin-wait` 0, 5s and 15s, with the stock and the patched library. Results
  in `docs/proxy.md`: the default 5s hides outages up to about 3 s; the patch
  applies cleanly to v0.1.0 and keeps every session. `test/proxy/run.sh` passes
  `WALPIN_TAGS` to the build of the binary too. `WALPIN_OUTAGE_LENS` and
  `WALPIN_OUTAGE_WAITS` choose what it measures.
- Docs: "Choosing `-begin-wait`" in `docs/proxy.md`, and a pointer in the README.

## 0.36.0 - 2026-12-12
### Changed
- Built on pg-proxy v0.1.0 (was commit da45754 of 2026-12-04). `pkg/session` is
  unchanged, so the optional retryable-Begin patch still applies.

### Added
- `dev/check-pgproxy.sh`: says whether the Forgejo mirror has a newer pg-proxy
  than the one in `go.mod`; `dev/test-all.sh` runs it first. `docs/proxy.md` has
  the steps to update.

## 0.35.0 - 2026-12-12
### Added
- **A user can be limited to listed tenants.** In the auth file a line
  `;walpin: "report" tenants=acme,globex` (a comment to PgBouncer and to
  earlier versions) limits that user. Another tenant name is refused at login,
  after the password is checked, with SQLSTATE 28000 naming user and tenant;
  `walpin_proxy_denied_logins_total` counts them. Unknown users or tenants in a
  directive make the file invalid (the proxy does not start, or keeps its old
  users on `SIGHUP`). Users without a line may use every tenant, as before.
  It checks the name given at login and does not isolate rows.
- Tests: `TestTenantAllowlist` (`test/proxy/auth_test.go`) and parser tests.

## 0.34.0 - 2026-12-12
### Added
- **`-begin-wait` (default 5s)**: a transaction that cannot start because the
  pin store or a cluster fails for a moment is retried with backoff before the
  client's session ends (the library closes the session on any failed
  `Acquire`). `walpin_proxy_begin_retries_total` counts retries.
- An optional patch for the library, `docs/patches/pg-proxy-retryable-begin.patch`,
  and the build tag `pgproxy_reject`, which make a transaction that still
  cannot start an ordinary SQLSTATE 40001 error with the session kept. Not
  applied by default; it needs a copy of the library.
- Test: `test/proxy/beginwait_test.go` (also run against the patched library:
  `GOFLAGS=-modfile=... WALPIN_TAGS=pgproxy_reject`, see `test/proxy/run.sh`);
  the busy-tenant drain test passed with 0 client errors.

### Documentation
- Drains hold new transactions (the store's `Begin` waits); they never refused
  them. The limits said so wrongly and now say what happens.

## 0.33.0 - 2026-12-12
### Added
- **Client settings are applied.** `search_path` (pgJDBC `currentSchema=`),
  `statement_timeout`, `lock_timeout`, `idle_in_transaction_session_timeout`,
  `default_transaction_isolation`, `default_transaction_read_only`,
  `default_transaction_deferrable` and `application_name`, sent at login
  (startup parameter or `options=-c ...`) or changed later (`SET`,
  `setTransactionIsolation`, `setSchema`), are kept per client session and set
  on the connection at the start of each transaction, in the message that
  already enters the guard. Before, the first were refused and the second were
  reset, so a client asking for SERIALIZABLE ran at the server's default. A
  later change takes effect from the next transaction. No extra round trip.
- Tests: `TestClientSettingsApplied` and driver checks for pgJDBC, psycopg,
  node-postgres and lib/pq that SERIALIZABLE, a custom schema and timeouts are
  in force inside transactions; `WALPIN_RUN` selects tests in
  `test/proxy/run.sh`.

### Changed
- Other login settings (`work_mem`, other `options=-c ...`) are still refused
  with 0A000 (or warned about with `-allow-ignored-settings`). The proxy's
  per-user session limit is unchanged, though each session now has a name of its
  own inside the library.

## 0.32.0 - 2026-12-12
### Added
- **`walpin check` covers what logical replication does not carry** (read-only):
  published tables without a primary key or usable replica identity (FAIL);
  large objects and `oid` columns (WARN); each cluster's sequence ranges and
  their overlap or near collision (FAIL/WARN); WAL held by every replication
  slot with `-wal-warn` (default 1GiB) and `-wal-fail`, and a note when it
  cannot be read; connections from roles other than the proxy, runner and
  replication roles, with `-runner-role` and `-allow-role` (WARN, writers that
  bypass the proxy).
- **`walpin drift`**: compares tables, columns, indexes, constraints, sequences
  and enums of the two clusters; exit 1 on drift, `-json` optional. Read-only.
- Tests: `internal/check/live_test.go`, `internal/drift/drift_test.go` (against
  the dev clusters) and `test/integration/preflight.sh` (through the binary).

### Documentation
- New: `docs/limits.md` (what is supported, tested and not, and what stays with
  the user), `docs/production-readiness.md` (checklist) and `docs/test-plan.md`
  (staged tests to close the gaps). README says plainly that there is no known
  production deployment.

## 0.31.1 - 2026-12-11
### Fixed
- **The SQLite pin store no longer starves the runner and heartbeat.** SQLite
  makes a process that wants the write lock poll for it (sleeping up to 100 ms),
  while the proxy, writing in a tight loop, took the lock again within
  microseconds, so the runner's release and the heartbeat failed with
  `database is locked` after the 5 s busy timeout and drains were cancelled. Writers now
  pass a turnstile of two `flock` files beside the pin file (`.turn`, `.gate`):
  a process that waits holds the turn, so the holder cannot write again before
  it has had its turn. Busy-tenant drain test on idle hardware, 18 to 18, eight
  runs: 5 failed before, 0 after, SQLITE_BUSY lines 17 before, 0 after. No change
  to the file format; the two lock files are created on open.
- The SQLite store logs, at most every 10 seconds, when a write waited 500 ms or
  more for the file lock.
### Documentation
- `docs/pin-store.md`: "Which store?".

## 0.31.0 - 2026-12-11
### Changed
- **The PostgreSQL pin store's pool has at least 32 connections, not 8**
  (`pool_max_conns` in the store's connection string still sets it exactly).
  With a synchronous standby on another machine, 16 tenants and 64 clients, 8
  gave 989 tps and 32 gave 2,709; with 4 tenants, 32 gave 35% to 40% more than 8.
  A proxy now holds up to 32 connections to the store server: check its
  `max_connections` if you run several proxies.
### Documentation
- `docs/proxy.md`: a new section, "What limits the PostgreSQL store". The store
  alone commits about 16,500 times a second with a synchronous standby, ten
  times what walpin used, so the earlier statement that the store's disk was the
  limit is withdrawn. The limits were the store pool and, for a few busy
  tenants, each tenant's pin row (about 360 tps per tenant with a synchronous
  standby, 610 with an asynchronous one). With 16 or more tenants a synchronous
  standby costs nothing visible.
- README: an animation explaining what walpin does (`docs/animation/`, with the
  script that draws it).

## 0.30.4 - 2026-12-11
### Documentation
- `docs/proxy.md`, across two machines: figures measured again on sound
  hardware. The earlier ones came from a machine whose kernel had a SATA write
  fault and, in part, from a busy clusters' machine, so its disk-bound figures
  were too low. New: latency with the SQLite store and with an asynchronous or
  synchronous standby (a synchronous one adds about 3.2 ms), full-load
  throughput up to 64 clients with blue at 6 CPUs, and the error clients get
  while the store is down.

## 0.30.3 - 2026-12-11
### Documentation
- `docs/proxy.md`, across two machines: full-load throughput with a store
  standby on another machine (a synchronous one costs about 20% with 1 client,
  almost nothing with 16), and store failovers whose promotion waited 8 to 110
  seconds: commits resumed within a second, none lost.

## 0.30.2 - 2026-12-11
### Changed
- Tests: in `TestChaosBusyTenantsMove`, the control without draining is skipped,
  not failed, when every busy tenant moved anyway. It shows the workload was too
  light on that machine to tell the two apart; the writes are still checked.

## 0.30.1 - 2026-12-11
### Documentation
- `docs/proxy.md`, cost across two machines: new measurements on 0.30.0 (3.8 ms
  direct, 15.9 ms through the proxy). The unexplained 3-second run is explained:
  the store's synced writes on a busy disk. A PostgreSQL store with a standby on
  another machine: a synchronous standby adds about 2 to 3 ms, and a store
  failover to it lost no transaction.

## 0.30.0 - 2026-12-10
### Changed
- PostgreSQL pin store: a transaction's two store writes are each one statement,
  so a proxy transaction makes 2 round trips to the store instead of 10. Its
  connection pool has at least 8 connections unless `pool_max_conns` is set, and
  its connections use read committed whatever the server's default. Measured on
  one machine: about 15% more throughput with 1 client and 35% to 40% more with
  16 and 64, with less proxy CPU. Figures in `docs/proxy.md`.

## 0.29.1 - 2026-12-10
### Added
- `test/drivers/run.sh` also runs psycopg 3.3.10, node-postgres 8.23.1 and
  lib/pq 1.12.3 through the proxy while the tenant moves, next to pgJDBC.

### Changed
- Documentation: what limits the proxy's throughput. With the PostgreSQL store,
  the store's connection pool (pgx's default, at least 4) was the first limit;
  `pool_max_conns` in the store's connection string raises it. Details in
  `docs/proxy.md` and `docs/pin-store.md`.

## 0.29.0 - 2026-12-10
### Added
- `walpin proxy -max-conns`: the most connections the proxy keeps to each
  cluster, 1 to 10000, default 20 as before.

### Changed
- Documentation: raising `-max-conns` did not raise the proxy's load ceiling;
  psycopg, node-postgres and lib/pq checked by hand through the proxy. Details in
  `docs/proxy.md`.

## 0.28.6 - 2026-12-10
### Changed
- Documentation: the proxy's load ceiling (about 600 to 660 tps with the
  PostgreSQL store, about 1600 tps with the store in memory, no errors up to 200
  clients) and a failover of the PostgreSQL store under load (about 3 seconds
  without transactions, none lost). Measurements in `docs/proxy.md`.

## 0.28.5 - 2026-12-10
### Changed
- Documentation: check the pin store disk's write cache. With it off, the SQLite
  store made about 6 slow writes per transaction; switching it on roughly
  doubled the proxy's throughput on one SSD. Measurements in `docs/proxy.md`,
  including both stores on two SSDs and the PostgreSQL store with a standby.

## 0.28.4 - 2026-12-10
### Changed
- Documentation: the proxy's cost depends on the pin store's disk, and a plain
  synced-write test did not predict which disk would do better. Measurements on
  two SSDs and in memory in `docs/proxy.md`.

## 0.28.3 - 2026-12-09
### Changed
- Documentation: the proxy's overhead depends mainly on the pin store's disk;
  measurements of both stores in `docs/proxy.md`.

## 0.28.2 - 2026-12-08
### Fixed
- Documentation: withdrew the earlier proxy latency figures and the claim that
  0.28.0 is slower than 0.20.1. The benchmark was flawed. New measurement in
  `docs/proxy.md`.

## 0.28.1 - 2026-12-08
### Changed
- Documentation: proxy latency measured again. 0.28.0 adds more than 0.20.1 did.

## 0.28.0 - 2026-12-08
### Added
- `walpin status` shows when each proxy's oldest transaction in flight began.
- Metric `walpin_oldest_transaction_age_seconds`, to spot a hung proxy.
- Results of a long transaction across a store failover, in docs/pin-store.md.

## 0.27.0 - 2026-12-08
### Added
- `walpin status` shows the PostgreSQL pin store's system and timeline and how
  each cluster treats it.
- Metrics `walpin_store_timeline` and `walpin_store_accepted`.
- Results of a store failover under load, in docs/pin-store.md.

## 0.26.0 - 2026-12-08
### Added
- With a PostgreSQL pin store, an out-of-date server, such as a returned old
  primary, is refused in the common case. See docs/pin-store.md for what is not
  covered.

### Changed
- **Upgrade:** run `deploy/sql/guard.sql` and the grants again on both clusters.
  The proxy refuses to start with a PostgreSQL store until then.
- After a store failover, nothing runs until the runner has recorded it on both
  clusters.
- The runner does not reap while it cannot record the store.

### Fixed
- Ending a transaction in a PostgreSQL pin store also matches the proxy, so
  that after a failover it cannot remove another proxy's record.
- A connection on which the guard failed unexpectedly is closed, not reused.

## 0.25.1 - 2026-12-08
### Fixed
- `walpin check` below PostgreSQL 16 no longer adds a raw SQL error about
  subscriptions to its "too old" finding.
### Added
- Documentation of a migration test from PostgreSQL 16 to 18.

## 0.25.0 - 2026-12-08
### Added
- The proxy rereads `-auth-file` on `SIGHUP`.
- `walpin status -tenant NAME`.

## 0.24.0 - 2026-12-08
### Added
- `/healthz` and `/readyz` on the `-metrics-listen` address. A proxy that is
  shutting down or fenced is not ready.

## 0.23.0 - 2026-12-08
### Changed
- **Upgrade:** a client that asks at login for a setting the proxy cannot apply
  is now refused, naming it, instead of being let in without it.
  `-allow-ignored-settings` warns instead.
### Added
- A warning and a metric when a client's session setting, such as the isolation
  level, is reset or its time zone differs. Two new metrics.

## 0.22.3 - 2026-12-08
### Added
- A pgJDBC test of the proxy, `test/drivers/run.sh`.
### Fixed
- Documentation: isolation level, schema and startup settings made by a client
  are silently ignored; `docs/proxy.md` now says so and what to do instead.

## 0.22.2 - 2026-12-07
### Changed
- A unit test uses a documentation address as its example listen address.
- Runner: released pins are logged as a total at most once a minute, not on
  every pass, which buried other lines under load. Reaped records are still
  logged at once. Use the metrics or `-once` for finer detail.

## 0.22.1 - 2026-12-07
### Fixed
- Documentation only: `docs/use-cases.md` said the proxy was not built and that
  per-tenant overrides did not exist.

## 0.22.0 - 2026-12-07
### Added
- The runner removes the records of ended backends from `walpin.backends`, which
  grew without limit.
### Changed
- **Upgrade:** the runner's role needs `DELETE` on `walpin.backends`
  (`roles.sql` grants it). Without it only the clean-up fails.

## 0.21.0 - 2026-12-07
### Added
- `deploy/sql/roles.sql`: creates the proxy and runner roles with their grants.
- Proxy: warns at start, per cluster, if its role could interfere with the guard.
### Changed
- README "Running it" sets up the guard and the two roles step by step.

## 0.20.5 - 2026-12-07
### Fixed
- Proxy: if a cluster refuses it as fenced or not registered while its store still
  accepts it, it now exits with status 1 instead of failing every request.
- Proxy: a fenced proxy could wait for ever for idle clients to disconnect before
  exiting. It now drains them, bounded by `-shutdown-timeout`.

## 0.20.4 - 2026-12-07
### Changed
- Documentation only: tested behaviour when the PostgreSQL store hangs or is cut
  off, and what a returned old primary does. Never let it accept writes again
  (`docs/pin-store.md`).

## 0.20.3 - 2026-12-07
### Changed
- Documentation only: what a hung or vanished proxy does to reaping, as tested,
  the server settings needed and how to recover (`docs/reaper.md`).

## 0.20.2 - 2026-12-07
### Changed
- Documentation only: proxy cost remeasured on 0.20.1, higher at 50 tps than the
  earlier figures (`docs/proxy.md`).

## 0.20.1 - 2026-12-07
### Fixed
- SQLite pin store: a caller whose deadline passed during a write could roll back
  the shared commit, failing other callers' writes with `no such savepoint`.
- Proxy: temporary tables, SQL `PREPARE`, held cursors and session advisory locks
  stayed on a server connection, where another client, of any tenant, could use
  them. The connection is now cleaned when it is returned, which costs one more
  round trip per transaction (not measured).
### Changed
- Documentation: what session state does through the proxy, now tested; where
  PgBouncer may sit; when to use something else.

## 0.20.0 - 2026-12-07
### Fixed
- A client could release the guard on its own transaction, so that a dead proxy
  was reaped while that transaction could still commit. The proxy's connections
  are now recorded, and the reaper waits for their backends to exit.
- A client could fence every proxy. With the separate proxy and runner roles now
  documented, it cannot. Running as a superuser or owner still allows it.
### Added
- `walpin check` requires `max_prepared_transactions = 0`, and `-proxy-role`
  checks what the proxy's role could do to the guard.
### Changed
- **Upgrade:** run `guard.sql` again on both clusters before the new runner.
- A dead proxy is reaped only once its server connections are gone; see
  `docs/reaper.md`. Do not pool between the proxy and a cluster.

## 0.19.1 - 2026-12-07
### Added
- Tests confirming two known weaknesses, not yet fixed: a client can release the
  guard on its own transaction, and a client can fence every proxy. See
  `SECURITY.md`.

## 0.19.0 - 2026-12-07
### Added
- Container image for walpin: `deploy/walpin/Dockerfile`.
- GitHub Actions workflow running every check and building the image. It has not
  run yet.
- `SECURITY.md`: how to report, and what walpin trusts, including that clients
  can interfere with the guard.

## 0.18.3 - 2026-12-07
### Fixed
- `walpin status -h`, and its usage after a bad flag, printed `WALPIN_BLUE` and
  `WALPIN_GREEN`, including any password in them.

## 0.18.2 - 2026-12-07
### Changed
- Documentation tidy-up: the README shows the commands instead of library code
  that others cannot import, and says the build needs CGO.
- Measurement notes describe the machine instead of naming it.

### Removed
- The empty `internal/inventory` placeholder.

## 0.18.1 - 2026-12-07
### Changed
- Documentation only: how to name two store servers for failover, and what one
  tested failover did and did not cover.

## 0.18.0 - 2026-12-07
### Added
- PostgreSQL pin store: every call is bounded by `-store-timeout` (default 5s),
  so a silent network can no longer hang a caller, and closing the store does
  not wait longer than that either.
- Proxy: if the end of a transaction cannot be recorded, it keeps retrying, so
  the tenant is no longer left pinned until the proxy restarts. New metric
  `walpin_proxy_pending_completions`.

## 0.17.0 - 2026-12-07
### Added
- PostgreSQL pin store, so proxies on several hosts can share pins:
  `-store-dsn` (env `WALPIN_STORE_DSN`) on `init`, `proxy`, `run` and `status`,
  instead of `-store`. It lives on a server that is neither blue nor green.
  See `docs/pin-store.md`, including what an outage of that server does.
- The dev setup starts a third PostgreSQL server for its tests.

## 0.16.0 - 2026-12-07
### Added
- Per-tenant overrides in the ramp file: `tenant = blue|green` lines next to the
  percentage, for canaries and holdouts. The runner's drains follow them.
- Proxy: `-shutdown-timeout`. SIGTERM already let transactions in flight finish
  and closed idle connections (the library does that when the signal context
  ends); now the wait is bounded, and tests cover both.
- Metric `walpin_ramp_overrides`.
- Proxy cost remeasured with read detection on (`docs/proxy.md`): roughly 5 to 15 ms
  per transaction at 10 to 50 tps, noisy.
- Fixed a race in the killed-proxy test, which could kill the proxy before its
  long statement started; a backend that is merely idle then rolls back at once,
  so the reaper was right to proceed. The guard was not at fault.
### Changed
- Package `ramp`: `Parse` returns a `Config`; `Reload` returns the new `Config`.

## 0.15.0 - 2026-12-07
### Added
- Automatic draining: `walpin run -drain-after D` drains a busy tenant whose pin
  has stayed D although the ramp wants it elsewhere. New flags `-drain-timeout`,
  `-drain-max`, `-percent`, `-percent-file` and `-migration-id` on `run`, and a
  `walpin_runner_drains_total` metric.
- Chaos test for busy tenants, with and without draining. The migration chaos
  test now runs with draining on and a longer window after the first stall.

## 0.14.0 - 2026-12-07
### Added
- `walpin check`: reads both clusters and reports setup mistakes (version,
  `wal_level`, guard, walpin schema published, subscription origin, slots).
- `walpin status`: pinned tenants, what each waits for, and the proxies, as text
  or JSON. Read-only.
- `-metrics-listen` on `proxy` and `run`: Prometheus metrics at `/metrics`.
- Chaos tests (`test/chaos/run.sh`): a migration under load with stalls in both
  directions, with a control that must fail without pins; two proxies with
  different ramps racing for fresh tenants.
- Store: `Snapshot`, a read of the whole store.

## 0.13.1 - 2026-12-06
### Added
- Licence: Apache-2.0 (`LICENSE`), and `NOTICE` crediting DataDog's pg-proxy.

## 0.13.0 - 2026-12-06
### Added
- Proxy: `-percent-file`, a file holding the ramp percentage, reread on `SIGHUP`.
  A bad file changes nothing. No restart, no dropped connections.
- Proxy: read-only transactions no longer extend a pin. The cluster's per-backend
  WAL count (PostgreSQL 18) says whether the connection wrote; anything uncertain
  counts as a write.

## 0.12.1 - 2026-12-06
### Changed
- Documentation only: measured proxy cost at 25 and 50 tps in `docs/proxy.md`,
  and a list item that had run into the previous line.

## 0.12.0 - 2026-12-06
### Changed
- SQLite pin store: concurrent writes in one process share a commit (group
  commit) and each runs in its own savepoint. Durability is unchanged
  (`synchronous=FULL`, a write returns after its batch is synced). The proxy
  with 8 clients went from 476 to 1008 tps on a 4-core host.

## 0.11.0 - 2026-12-06
### Added
- Client login and TLS for the proxy: `-auth-file` (PgBouncer's auth_file format,
  SCRAM-SHA-256 login), `-tls-cert-file` and `-tls-key-file` (TLS becomes
  mandatory). A listen address other than loopback now needs both.
- PgBouncer: `test/pgbouncer/front.sh` runs PgBouncer in front of the proxy, with
  SCRAM over TLS; `test/pgbouncer/guard.sh` shows why a transaction-mode pooler
  cannot sit between the proxy and a cluster.

### Changed
- Without `-auth-file` the proxy still accepts only its own role, on loopback.
- MD5 hashes in the auth file are refused.


## 0.10.0 - 2026-12-06
### Added
- The proxy now registers its holder on both clusters, sends heartbeats
  (`-lease-ttl`), and holds a guard on every checked-out connection, so a proxy
  that dies is reaped by the runner once its transactions are gone. A proxy the
  store has condemned reports it and exits.
- `walpin.enter`, `walpin.leave` and `walpin.await_idle` in `deploy/sql/guard.sql`:
  a per-connection guard that covers autocommit statements. `walpin.guard` and
  `walpin.fence` are unchanged.
- `test/proxy` kills a proxy process while a transaction runs through it.

### Changed
- `pg.Clusters.Fence` also waits for connections held through `walpin.enter`.
  Reinstall `guard.sql` on both clusters before upgrading the proxy.


## 0.9.0 - 2026-12-06
### Added
- `walpin proxy`: a PostgreSQL proxy that sends each tenant's transactions to the
  cluster that owns its pin and records where each transaction ended, so the
  runner can release the pin. Built on DataDog/pg-proxy, pinned to
  `da45754` (new dependency).
- `internal/proxy`, and `test/proxy`, which drives it over the wire protocol with
  replication stalled during a cutover, in both the simple and extended protocols.

### Limits
- Loopback only, with no client authentication.
- Every transaction counts as a write; the guard and heartbeats are not sent
  yet, so a crashed proxy leaves its tenants pinned. See `docs/proxy.md`.


## 0.8.1 - 2026-12-06
### Changed
- Reaper docs: how a proxy sends the guard without an extra round trip, and what
  its measured cost was.


## 0.8.0 - 2026-12-06
### Added
- `walpin run`: a process that releases pins and reaps dead proxies on a timer,
  with `-once` for a single pass. `walpin init` creates the SQLite pin store.
- `internal/pg`: reads replication positions and fences holders over `pgx`
  (new dependency), replacing the `psql` calls the tests used.
- `internal/runner`: the pass and the loop. A failing cluster is logged once and
  does not stop the other side.
- `test/runner`: runs against two clusters, with replication stalled and with a
  proxy killed mid-transaction.

### Changed
- Heartbeats stay with the proxies, which are not built yet; the runner sends none.


## 0.7.0 - 2026-12-05
### Added
- Reaper (`internal/reap`): clears the in-flight records of dead proxies after
  fencing them in the pin store and on both clusters.
- `deploy/sql/guard.sql`: the database fence. Every transaction must call
  `walpin.guard`.
- Holder leases (`Heartbeat`, `Condemn`, `Reap`) in every pin store.
- Crash demo: a proxy killed during a running transaction.

### Changed
- **Breaking:** `pin.Store` has new methods, and the SQLite schema is version 2.
  Version 1 pin files are refused; see `docs/pin-store.md` before initialising a
  new one.

## 0.6.1 - 2026-12-05
### Added
- `dev/test-all.sh` runs every check, including the PgBouncer smoke test.

### Changed
- Pin store cost note no longer names the test machine's processor.

## 0.6.0 - 2026-12-05
### Added
- SQLite pin store: pins survive restarts and are shared by processes on one host.
- `pin.Store` interface and a conformance suite for every backend.
- Drain leases, so a drainer that dies does not hold a tenant forever.

### Changed
- **Breaking:** the in-memory store is `pin.Memory` (`pin.NewMemory`). Store
  methods take a context and can return errors.
- First third-party dependency: `modernc.org/sqlite`.

## 0.5.0 - 2026-12-05
### Added
- Tenant drain (`release.Drain`): holds new transactions, waits for in-flight
  ones and replication, then drops the pin. Cancels itself after a timeout.
- Busy-tenant drain demo.

### Changed
- **Breaking:** `Store.Begin` takes a context and returns an error, because it
  waits while a tenant is draining.

## 0.4.1 - 2026-12-05
### Fixed
- PgBouncer test configuration now names an admin user, so `PAUSE` and `RESUME`
  work.

### Verified
- Dev container, race tests, replication test, demo and PgBouncer smoke test on
  a separate development host.

## 0.4.0 - 2026-12-05
### Added
- Containerised development: `dev/run.sh`, dev image and compose overlay.
- Test scripts and the demo can reach the clusters directly from that container.

## 0.3.0 - 2026-12-05
### Added
- Optional PgBouncer overlay, configuration, smoke script and documentation.
  Not yet built or run.

## 0.2.0 - 2026-12-05
### Added
- Release pass over both clusters (`internal/release`).
- `Store.CompleteRead`, so read-only transactions do not extend a pin.
- Demo of a stale read during a lag spike (`test/demo/run.sh`).
- Concurrency test for first-write ownership.

### Changed
- Use cases rewritten around concrete failures, with the evidence for each.
- Documented that a continuously busy tenant may never be released.

## 0.1.0 - 2026-12-05
### Added
- In-memory pin store with in-flight tracking and LSN-based release.
- Percentage ramp assignment per tenant.
- PostgreSQL LSN parsing.
- Bidirectional logical replication test on PostgreSQL 18.
- `walpin -version`.
- Design, use-case and example documentation.
