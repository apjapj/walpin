# Proxy

`walpin proxy` speaks the PostgreSQL protocol, so an application connects to it
like to a database. For each transaction it picks the cluster that owns the
tenant's pin, runs the transaction there, and records where the transaction
ended. The [runner](runner.md) releases the pin once the other cluster has caught
up, so a tenant moved from blue to green reads its own writes at every step.

It is built on [DataDog/pg-proxy](https://github.com/DataDog/pg-proxy)
(Apache-2.0), pinned to a release (v0.1.0 from walpin 0.36.0, v0.2.0 from 0.42.0; before that a commit).
`dev/check-pgproxy.sh` says whether upstream has a newer release or untagged commits, see
[Updating the library](#updating-the-library).

## Use
```bash
walpin init -store /var/lib/walpin/pins.db
WALPIN_BLUE='host=blue user=app dbname=app' \
WALPIN_GREEN='host=green user=app dbname=app' \
  walpin proxy -store /var/lib/walpin/pins.db -tenants acme,globex -percent 10
```
Clients connect with the **tenant as the database name**:
`postgres://app@127.0.0.1:6432/acme`. Both clusters hold the same database; the
tenant name only selects the pin.

Without `-auth-file` the proxy is in trust mode: loopback only, and a client must
connect as the role in the connection strings. For anything else, add users and
TLS:

```bash
walpin proxy -store /var/lib/walpin/pins.db -tenants acme,globex \
  -listen 0.0.0.0:6432 -auth-file /etc/walpin/users.txt \
  -tls-cert-file /etc/walpin/cert.pem -tls-key-file /etc/walpin/key.pem
```

| Flag | Default | Meaning |
|---|---|---|
| `-store` | `$WALPIN_STORE` | SQLite pin store file; run the runner on the same one |
| `-store-dsn` | `$WALPIN_STORE_DSN` | [PostgreSQL pin store](pin-store.md), instead of `-store` |
| `-store-timeout` | 5s | Longest one call to the PostgreSQL store may take |
| `-store-pool` | 32 | Most connections to the PostgreSQL store; `pool_max_conns` in the connection string wins |
| `-store-min-conns` | -1 | Connections to the PostgreSQL store opened at start and kept open, so that the first transactions do not wait for them to be opened; -1: as many as the pool allows, 0: open them when first needed (0.48.0) |
| `-store-direct-calls` | -1 (from the pool size: 10 at a pool of 32) | How many start and how many end records may be written as single statements at once before calls are batched; more go directly while nothing is queued and the pool has a free connection. 0 batches everything |
| `-store-complete-flushers`, `-store-begin-flushers` | 4, 8 | Batches of end-of-transaction and start-of-transaction records in the PostgreSQL store at once, at most a quarter and half of the pool; 0 writes each call on its own |
| `-store-max-clock-skew` | 2s | How far this host's clock may be from the PostgreSQL store server's: beyond it the proxy (and the runner) refuses to start, and logs it once a minute if it happens later; 0 turns the check off. Metric `walpin_store_clock_skew_seconds` |
| `-blue`, `-green` | `$WALPIN_BLUE`, `$WALPIN_GREEN` | Connection strings |
| `-tenants` | `$WALPIN_TENANTS` | Names clients may connect to. Others are refused |
| `-tenants-file` | `$WALPIN_TENANTS_FILE` | The same names from a file, instead of `-tenants`: one or more per line (comma-separated), `#` lines are comments. For long lists: an argument or environment variable is capped at 128 KiB on Linux. Reread on `SIGHUP`, see below |
| `-percent` | 0 | Share of unpinned tenants sent to green |
| `-percent-file` | none | A file holding the percentage, and optionally tenants fixed to a cluster, instead of `-percent`; reread every second and on `SIGHUP`, see below |
| `-percent-file-reread` | `1s` | How often the proxy rereads `-percent-file` by itself; `0` rereads on `SIGHUP` only |
| `-ramp-store` | off | Follow the [ramp kept in the PostgreSQL pin store](#one-ramp-for-every-proxy--ramp-store) instead |
| `-shutdown-timeout` | 30s | On `SIGTERM`, how long transactions in flight may finish before the proxy exits anyway |
| `-metrics-token-file` | none | A file holding a token that a reader of `/metrics` must send, see [operating](operating.md#metrics) |
| `-migration-id` | `default` | Seed that spreads tenants over the ramp |
| `-min-hold` | 0 | Minimum pin time. The runner must use the same value |
| `-listen` | `127.0.0.1:6432` | `host:port`. Anything but loopback needs `-auth-file` and TLS |
| `-auth-file` | `$WALPIN_AUTH_FILE` | Client logins, see below |
| `-tls-cert-file`, `-tls-key-file` | none | Server certificate and key (PEM). Setting them makes TLS mandatory |
| `-tls-client-ca-file` | none | Certificate authorities (PEM). Every client must present a certificate signed by one of them, and still logs in with its password. See [client certificates](#client-certificates) |
| `-tenant-max-conns` | 0 (no limit) | Most transactions one tenant may have open at once; more wait for up to `-tenant-max-wait` (30s), then fail and the session ends. Without it one tenant can hold all `-max-conns` connections to a cluster. Metrics `walpin_proxy_tenant_limit_waits_total`, `walpin_proxy_tenant_limit_timeouts_total` |
| `-report-session-state` | off | Count and log what clients leave on a connection between transactions. See [finding session state](#finding-session-state-before-a-move) |
| `-no-read-detection` | off | Do not ask the cluster after every transaction whether it wrote (PostgreSQL 18 and later). Every transaction then counts as a write, as on PostgreSQL 16 and 17: pins last longer, and the cluster is spared one statement per transaction. For very many clients, see [limits](#limits) |
| `-write-window` | 1s | PostgreSQL 18 and later: after a tenant is seen to write, its transactions count as writes for this long without the cluster being asked. 0 asks after every transaction. See [limits](#limits) |
| `-lease-ttl` | 10s | How long a heartbeat keeps the proxy alive |
| `-cluster-timeout` | 5s | Longest opening a connection to a cluster may take, the name look-up included, unless its connection string sets `connect_timeout`. Also the limit for each of the proxy's own questions to a cluster at start (0.50.0), and for forwarding a client's cancel request (0.51.0) |
| `-min-conns` | 0 | Connections to each cluster opened at start, in the background, and kept open. With 0 the proxy opens a connection when a transaction first needs one, so the first time the ramp sends tenants to a cluster their transactions wait while connections are opened: up to about a second with 256 clients on a proxy in a test (see the changelog for 0.47.0). At most `-max-conns`; each cluster must allow them from the start |
| `-max-conns` | 20 | Most connections to each cluster, shared by all clients. Each cluster must allow this many, plus what else connects |
| `-max-client-conns` | 1000 | Most client connections at once; more are refused with SQLSTATE 53300 ("pg-proxy is at capacity"). Also the most per user. Each costs memory and a file descriptor: raise `ulimit -n` to match |
| `-max-pending-logins` | same as `-max-client-conns` | Most connections still negotiating TLS or logging in. A login that finds more is refused with an error (SQLSTATE 53300, "too many connections are logging in to this walpin proxy at once"), logged, and counted in `walpin_proxy_pending_refused_logins_total`. See [limits](#limits) |
| `-begin-wait` | 5s | How long a transaction that cannot start is retried before the client's session ends, see [Limits](#limits). 0 fails at once |
| `-allow-ignored-settings` | off | Warn instead of refusing, see [client settings](#client-settings) |

## What it does per transaction
1. When a transaction starts, `Begin` in the pin store: an unpinned tenant goes
   where the ramp says, a pinned one stays where its pin is.
2. It borrows a connection from that cluster's pool.
3. When the transaction ends and the connection is returned, it reads the
   cluster's WAL position and stores it with the pin. Replication has to confirm
   that position before the pin goes. A read-only transaction stores nothing new
   (see [Reads and writes](#reads-and-writes)).
4. If the position cannot be read or stored, the record stays, the tenant stays
   pinned, and the proxy retries until it succeeds. When stopping, it tries once
   more; what is left is cleared by the reaper.

Autocommit statements are transactions of one statement. Prepared statements,
cancel and the extended protocol are handled by the library; the tests cover
both the simple and extended protocols, with pgx, and with pgJDBC 42.7.15,
psycopg 3.3.10, node-postgres 8.23.1 and lib/pq 1.12.3 (`test/drivers/run.sh`).
While the tenant moves between blue and green, each driver runs prepared
statements, transactions with rollback and savepoints, an error followed by more
work, and eight connections at once; COPY (pgJDBC, psycopg, lib/pq), cancel
(pgJDBC, psycopg, lib/pq) and pipeline mode (psycopg) where the driver has them.

## Logins and TLS
`-auth-file` uses [PgBouncer's auth_file format](https://www.pgbouncer.org/config.html#authentication-file-format),
so one file can serve both:

```text
"app"    "plain-text password"
"report" "SCRAM-SHA-256$4096:salt$storedkey:serverkey"
```
Fields are in double quotes (write a quote inside as two), lines starting with `;`
are comments, and anything after the second field is ignored. Plain-text
passwords are turned into SCRAM verifiers at start; a SCRAM secret copied from
`pg_authid` is used as it is. **MD5 hashes are refused.** Clients log in with
SCRAM-SHA-256, which every current driver supports.

These are logins to the proxy and have nothing to do with the roles on the
clusters: the proxy always connects to them as the role in `-blue` and `-green`.
By default a user may connect to every tenant.

### Limiting a user to some tenants
A line that starts with `;walpin:` after the user's own line limits that user to
the listed tenants (since 0.35.0):

```text
"app"    "plain-text password"
"report" "another password"
;walpin: "report" tenants=acme,globex
```
PgBouncer and earlier versions of walpin read it as a comment, so one file can
still serve both (an old walpin ignores the limit, though: do not go back to one
with a file that relies on it). A user without such a line may use every tenant.
The directive may come before or after the user's line; a user can have only one,
with at least one tenant, each in `-tenants`. Anything else makes the file
invalid: at start the proxy does not run, on `SIGHUP` the old users stay and the
log says why.

A login for another tenant fails after the password is checked, with SQLSTATE
`28000` and `user "report" may not connect to tenant "globex"`, so that only
someone who knows the password learns what the user may use. `walpin_proxy_denied_logins_total`
counts them and the log names each pair once. A reload applies to new logins;
open connections stay.

**This stops a client from using the wrong tenant name. It is not row
isolation.** Every statement still runs as the proxy's database role on a
database that holds all tenants, so a client that may use only `acme` can still
read `globex`'s rows with SQL. Trusted applications only; see
[SECURITY.md](../SECURITY.md). Without `-auth-file` there are no users and no
limits.

TLS needs 1.2 or later.
Traffic from the proxy to the clusters is set by the connection strings, for
example `sslmode=verify-full` and `sslrootcert=...`.

### Client certificates
With `-tls-client-ca-file` the proxy accepts a connection only from a client that presents a
certificate signed by one of the authorities in that file (`sslcert` and `sslkey` in libpq).
The client then logs in with its user and password as before.

- It is a second lock, not a login: the name in the certificate is **not** compared with the
  user, so any valid certificate may log in as any user whose password it knows. Logging in by
  certificate alone, as PostgreSQL's `cert` method does, is not possible with the library walpin
  uses (see [next steps](next-steps.md)).
- The file is read at start. A changed file needs a restart; there is no revocation list.
- An authority whose own certificate is limited to server use (extended key usage) cannot sign
  client certificates: such clients are refused with "bad certificate".

**Tested** on the dev clusters with pgx (`TestClientCertificate`): a certificate from the
authority gets in with the right password; no certificate, a certificate from another
authority, and a good certificate with a wrong password are refused. Not tested: other drivers,
intermediate authorities.

**Changing users:** edit the file and send the proxy `SIGHUP`; the log says
`users reloaded: 2`. New logins follow the new file. Connections already open
stay, including those of a removed user: restart the proxy to cut them off. A
file that is missing, empty or invalid changes nothing, and the log says so.
Replace the file whole (write a temporary file, then rename it).

**Changing tenants:** with `-tenants-file`, edit the file and send `SIGHUP`;
the log says `tenants reloaded: 12`. New connections follow the new list.
Connections already open stay, including those to a removed tenant: restart the
proxy to cut them off. The tenants and users files are applied together: if
either is missing, empty or invalid, or a user is limited to a tenant that is not
listed, neither changes. Replace a file whole (write a temporary file, then
rename it): a half-written list would drop tenants. Every proxy needs the signal.

A bad configuration stops the proxy at start: a non-loopback address without
logins or without TLS, an MD5 hash, an unreadable certificate.

## Dying safely
At start the proxy registers its holder on both clusters and sends a heartbeat
every third of `-lease-ttl` (default 10s). While it has a connection checked out
it holds `walpin.enter` on that cluster, which covers autocommit statements
too, and it calls `walpin.leave` when the connection goes back.

`walpin.enter` also records the backend on the cluster, for the runner to wait
for if the proxy dies. Looking that record up costs more than the rest of the
guard when a cluster has many connections, so since 0.47.0 the proxy calls
`walpin.enter` the first time it uses a server connection and `walpin.reenter`
after that: the same lock and the same refusal, without the look-up. The proxy
remembers in its own memory which connections are recorded; a client cannot
change that. A cluster whose guard is older has no `walpin.reenter`: the proxy
says so in its log at start and calls `walpin.enter` every time, as before.
After running `deploy/sql/cleanup.sql`, which removes the records, restart the
proxies.

If the proxy dies, its lease runs out and the [runner](runner.md) condemns it,
fences it on both clusters, and clears its records. The fence waits for every
connection that still holds the guard, so a transaction that is running or
committing is finished first, and the pin is recorded at a position after it.
Nothing from the dead proxy can start afterwards: the store and the clusters
both refuse it. If the store condemns a proxy that is still alive, for example
after a long pause, it reports that and exits. It does the same if a cluster
refuses it as fenced or not registered.

Give the proxy and the runner separate roles ([reaper](reaper.md#roles)).
Install [guard.sql](../deploy/sql/guard.sql) on both clusters first, and run the
runner next to the proxy, or no one reaps it. The guard costs two small
statements per checkout, one at each end. Their cost has not been measured on
its own (it is part of the figures under [Cost](#cost)); measure your own
workload before relying on the proxy for latency-sensitive work.

## With PgBouncer
- **In front of the proxy** works and is tested (`test/pgbouncer/front.sh`):
  apps connect to PgBouncer, which holds many client connections on a few proxy
  sessions. Point the database entry at the proxy, give PgBouncer
  and the proxy the same user in their auth files, and set
  `server_tls_sslmode = require`; PgBouncer then logs in with SCRAM over TLS. The proxy already pools per transaction, so this only
  helps with very many client connections. See [PgBouncer](pgbouncer.md).
- **Between the proxy and a cluster does not work in transaction mode.** The
  guard is a session-level lock, and the pooler can run the release on another
  server connection and leave the lock held for good
  (`test/pgbouncer/guard.sh` shows it). Session pooling keeps server connections
  open after a proxy dies, which holds up reaping. Use no pooler there: the proxy
  already pools.

## Stopping
`SIGTERM` or `SIGINT` stops the listener at once. Each open connection finishes
its transaction, if it is in one, and is then told to reconnect (SQLSTATE 57P01,
"session has been terminated"); idle connections get that at once. The proxy
exits when the last one is gone. `-shutdown-timeout` bounds the wait: after it the
proxy exits with status 1 and the records of transactions still running stay in
the store, for the [reaper](reaper.md) to clear once the lease runs out. Clients
that retry on 57P01 and connect to another proxy lose nothing.

### Draining: stop when the last client has left
`SIGUSR1` puts the proxy into drain mode, for taking it out of service without ending anyone's session:

- A new login is refused with SQLSTATE 57P03 and "this walpin proxy is draining and takes no new connections".
- Clients already logged in keep working, transaction after transaction, for as long as they stay.
- `/readyz` answers "not ready: draining", so a load balancer stops sending new clients.
- When no client has been logged in for two seconds, the proxy stops by itself, with exit status 0.

`walpin_proxy_draining` is 1 meanwhile, `walpin_proxy_drain_refused_logins_total` counts the refused logins, and the
log says how many clients are left each time the number changes. Drain mode cannot be undone: start the proxy again
to take logins. `SIGTERM` still stops a draining proxy at once, as above. In a container:
`docker kill --signal USR1 NAME`.

Drain a proxy only when its clients have somewhere else to log in: another proxy, or at the
[end of a migration](runbook-migration.md#6-ending-the-migration) the cluster itself.

## Changing the ramp
Start with `-percent-file /etc/walpin/ramp` instead of `-percent`. The file holds
one whole number from 0 to 100, for example `25`. To move the ramp, edit the file.
The proxy rereads it every second (`-percent-file-reread`) and on `SIGHUP`
(`kill -HUP <pid>`); the log says `ramp 25% -> 50%`. The next transaction of an
unpinned tenant uses the new value. Replace the file in one step (write a new
file and rename it over the old one), so that the proxy never reads half of it;
a file it cannot parse leaves the ramp as it was, and the log says so.

`-percent-file-reread 0` turns the timer off: the proxy then follows the file on
`SIGHUP` only, as before 0.45.0. A proxy that misses the signal stays on the old
ramp, and a tenant with no pin is then sent to the other cluster by that proxy
alone. Leave the timer on unless you need to stage changes to the file.

The file can also fix named tenants to a cluster, whatever the percentage says:
```
25
acme = green      # a canary
globex = blue     # a holdout, even at 100%
```
One line is the percentage; every `name = blue` or `name = green` line fixes one
tenant; blank lines and `#` lines are ignored. An override decides only where an
unpinned tenant goes: a pinned tenant still follows its pin, and the runner's
drains follow the same file. A name that is not in `-tenants` is logged as a
probable typo. Removing a line removes the override. Open connections
stay open and pinned tenants stay where they are. A file that is empty, missing
or not a number from 0 to 100 changes nothing, and the log says so. Write the file
as a whole (write a temporary file, then rename it) so a signal never meets half
of it. Giving both `-percent` and `-percent-file` is refused.

### One ramp for every proxy: `-ramp-store`
With a PostgreSQL pin store the ramp can live in the store instead of a file on each host (since 0.43.0):

```
walpin ramp set 5                      # 5% of unpinned tenants to green
walpin ramp set 25 acme=green          # 25%, and acme fixed to green
walpin ramp set -file /etc/walpin/ramp # the same format as a ramp file
walpin ramp show
walpin ramp pause -reason "lag on green"
walpin ramp resume
walpin ramp history
```

All take `-store-dsn` or `WALPIN_STORE_DSN`. Start every proxy and the runner with `-ramp-store` (instead of `-percent` or `-percent-file`; giving two is
refused). They reread the ramp every second and log each change with its version; `walpin ramp history` shows who changed what and when. A proxy or
runner refuses to start with `-ramp-store` until a ramp has been set.

- **If the store cannot be read**, or holds a ramp a proxy cannot understand, the last ramp read stays in force, the failure is logged once and
  `walpin_ramp_read_failing` is 1. Proxies that read different versions for a second or two send some unpinned tenants to different sides, as with
  ramp files changed one host at a time; pins keep each tenant with one writer either way.
- **A paused ramp** cannot be changed (`walpin ramp set` says why; `-force` changes it and leaves it paused, for backing out), and the runner starts no
  drain. It does not move anything back and does not stop tenants that are unpinned from following the percentage already set.
- **The runner can pause it by itself**: `-pause-after-errors N` when N passes in a row failed, and `-pause-lag-bytes B` (with `-pause-lag-for`, 30s)
  when replication in either direction stays more than B bytes behind. It never resumes; that is yours to decide. `walpin_ramp_paused` is 1 while paused.
- The ramp's two tables are made in the store the first time a ramp is set; the store's schema version does not change, and proxies without
  `-ramp-store` ignore them. The SQLite store has no shared ramp: it is on one host, where a ramp file does the same.

Tested: the store calls, the follower and the pause rules in unit tests, and the commands by hand against PostgreSQL 19. Two proxy hosts followed one ramp under load for 10 minutes (loadlab `walpin-hosts`, `RAMP=store`, 200 tenants, 10 changes): no stale read in 117,670 reads, every tenant moved. Not tested: a pause during a real migration.

## Reads and writes
A transaction counts as a read, and leaves its pin as it was, only if the
cluster's count of WAL records written by that connection did not move while the
proxy had it checked out. The proxy reads the count at checkout and at release
(after `pg_stat_force_next_flush()`), which adds one round trip at each end.
This does not depend on parsing the SQL, so a write hidden in a function or a
`WITH` clause still counts as a write. Anything uncertain counts as a write. A
read that happens to write WAL (for example a page cleanup) is counted as a
write. Work that writes no WAL (temporary tables) is invisible; it is not
replicated either.

## Cost
**The overhead depends mainly on the disk that holds the pin store.** Each
transaction waits for durable writes to the store when it starts and ends. A
quick test of a disk's synced writes did not predict how it would do (see below),
so measure the proxy on the disk you will use.

Each transaction costs the proxy the guard and WAL-count statements at both ends,
the clean-up of the connection, two durable writes to the pin store (shared
between concurrent transactions by group commit), and one extra network hop.

Since 0.41.0 the client is answered once the transaction has committed on the
cluster and the proxy has left the guard and read the client's settings. The rest
of the end runs afterwards: the WAL count, the clean-up, the cluster's position and
the store's durable write. Until the store has recorded the end, the
transaction's record keeps the tenant pinned, as it does when the store is down, so
a pin is never released early; `walpin status` just after a commit can show it as
in flight. A proxy that dies in that moment leaves the record for the
[reaper](reaper.md), as it does for a crash during a transaction. Measured with one
client, one tenant and a store on a disk that syncs in 3.5 to 4 ms, a write
transaction took 16.7 ms before and 10.6 ms after (median), a read 12.0 and 8.4 ms;
the begin's durable write is still before the transaction runs.

### Tail latency
Measured on 0.41.1 with paced single-statement transactions (8 clients, measured from the scheduled start), one workstation whose
disk does a synced 8 kB write in about 0.7 ms, PostgreSQL 18 (two rounds) and 19 (one round), 200 and 800 transactions a second.
Direct to the cluster the median was 0.6 to 1.4 ms and the p99 1.3 to 2.6 ms. Through the proxy the median was 1.6 to 3.0 ms
(about 1 to 2 ms more), the p99 2.6 to 7 ms and the p99.9 4 to 50 ms, with either store. Two points in one round had a p99 of 0.7 s with
the PostgreSQL store at 800 a second; a second round and PostgreSQL 19 did not repeat it, and I did not find the cause. A slower
disk will raise these numbers; see the first paragraph. Details: loadlab `targets/walpin-latency`.

**Caveat found afterwards (December 2026): a hot tenant can stall the PostgreSQL pin store.** At 800 writes a second on one tenant the proxy
sometimes stops keeping up (in 9 of 18 runs of 0.42.0 and 3 of 3 of 0.41.1 on a workstation with a steady disk): throughput falls to a few hundred a
second, a backlog builds and p99 reaches 18 to 46 s, while single begins, statements and commits stay in milliseconds. The cause, reproduced with
`pgbench` running the store's own Begin and Complete SQL and no walpin: `Complete` updates the tenant's pin row (`lsn`, `last_write`) in every
transaction while every `Begin` and every `txns` insert takes a key-share lock on that row. Up to about 8 concurrent statements the row keeps up; from 16 on the
updates queue behind each other and the store drops to 115 to 300 transactions a second at 800 offered. The same load held 800 a second at 128 concurrent
clients when the update was left out or moved to a separate table. Tenants spread over the load (4 tenants) did not stall in the probe. The tail figures above
and the 0.7 s stall come from this and, on one workstation, partly from the disk's own slowdowns, so do not quote them as the proxy's cost. **Fixed in 0.43.0:** `Complete` calls are written in batches, one pin update per tenant and batch. With batching the same rig kept up in 12 of 12
runs on the same workstation (p50 4.95 to 5.55 ms, p99 7.7 to 8.4 ms, slowest transaction 30 to 46 ms), and in another 12 of 12 with `Begin` batched as well (p50 5.11 to 5.65 ms, p99 8.05 to 8.45 ms, slowest 35 to 46 ms: on average 0.1 ms more, inside the spread of the runs, so `Begin` batching is on by default); those two sets are PostgreSQL 18 only, one tenant, PostgreSQL store only. The final build of that day then ran the rig as a pass/fail gate (no failed transaction, p99 under 100 ms), 18 of 18 passed: PostgreSQL 18 six times (p50 5.2 to 5.5 ms, p99 8.0 to 8.5 ms), 16 three times (p50 6.0 to 6.4, p99 12.0 to 14.2; slower in the read-only part too, cause not looked for), 19 three times (p50 5.3 to 5.6, p99 8.1 to 8.6), the SQLite store three times (p50 6.3 to 6.7, p99 10.4 to 10.8) and a store with a real synchronous standby three times (p50 7.5, p99 25 to 47 ms, slowest 78 ms: a few transactions of 55 to 78 ms about every 10 s, nearly all in Begin, cause not found yet). That build is from before batches became exclusive by tenant and before the held-snapshot check; both still need this gate. Details: loadlab `targets/walpin-stall` and `targets/walpin-multixact`.

### What applying client settings costs
None in round trips. A transaction makes two messages to the cluster at its
start (the guard, which since 0.33.0 also sets the client's settings and reads
the watched ones; the WAL count) and three at its end (leave the guard and read
the watched settings; the WAL count; the clean-up), as in 0.32.0, which read the
watched settings in the clean-up instead. The extra statements are a
`set_config` per setting and one more read of the watched settings in the
messages that were there already.

Measured on 0.32.0 and 0.33.0 with `test/proxy/profile.sh` (one 4-core machine,
8-second runs, the same insert transaction, two rounds each in alternating
order, mean latency, clients without settings). The store in memory shows the
proxy itself; the SQLite store on this machine's slow disk is dominated by it:

| | 0.32.0 | 0.33.0 |
|---|---|---|
| 1 client, store in memory | 8.2 and 10.6 ms | 8.4 and 7.2 ms |
| 4 clients, store in memory | 13.6 and 16.2 ms | 76.7 and 9.8 ms |
| 1 client, SQLite on disk | 31.0 and 31.7 ms | 28.6 and 31.8 ms |
| 4 clients, SQLite on disk | 57.3 and 58.0 ms | 57.6 and 54.1 ms |

The one slow 0.33.0 run (4 clients, store in memory, first round, 53 tps) was
not repeated in the second round and coincided with other work on the machine;
no difference between the versions can be read from these runs. They are not
precise enough to show a cost of a fraction of a millisecond.

### On one machine
Measured on 0.28.1: an idle 4-core machine with a consumer SATA SSD (about 6 ms
for a synced 4 KB write by `dd`), with the clusters, the store server and the
proxy in containers on it. One tenant, the same insert transaction, runs of 10 seconds,
two rounds that agreed closely (the second is shown). Mean latency:

| Load | Direct | SQLite store | PostgreSQL store |
|---|---|---|---|
| 1 client, unthrottled | 3.1 ms | 20.3 ms | 12.2 ms |
| 4 clients, unthrottled | 4.1 ms | 31.4 ms | 16.5 ms |
| 4 clients, 50 tps | 3.5 ms | 25.2 ms | 14.0 ms |
| 1 client, 10 tps | 3.7 ms | 24.4 ms | 14.8 ms |
| Throughput, 4 clients unthrottled | 982 tps | 127 tps | 243 tps |

### Which disk
The same machine has a second SATA SSD of another make. `dd` measured a synced
4 KB write at 7.0 ms on it, against 6.0 ms on the first, yet with the SQLite
store on it the proxy did much better. Two rounds agreed closely (the second is
shown). Four clients, the same transaction, runs of 8 seconds:

| Pin store (SQLite) on | 1 client | 4 clients, one tenant | 4 clients, four tenants |
|---|---|---|---|
| First SSD (6.0 ms per synced write) | 53 tps, 19 ms | 120 tps, 33 ms | 119 tps, 34 ms |
| Second SSD (7.0 ms per synced write) | 102 tps, 9.8 ms | 330 tps, 12 ms | 333 tps, 12 ms |
| Held in memory | 167 tps, 6.0 ms | 716 tps, 5.6 ms | 714 tps, 5.6 ms |
| Direct to the database | | 1041 tps, 3.8 ms | |

The number of tenants made no difference: nothing is serialised per tenant. The
in-memory row shows where the time goes. **Do not run it that way:** a crash
would lose pins.

**Check the disk's write cache.** Both SSDs had it switched off (`hdparm -W
/dev/sdX` showed 0), so every write went straight to flash. The SQLite store
made about 6 separate writes, some 65 KB, per transaction on either disk, and a
write took about 3 ms on the first SSD and 1.5 ms on the second, which accounts
for the difference between them. With the cache switched on for the first SSD,
the kernel flushes it when the store syncs, and results were about twice as good:

| First SSD | Cache off | Cache on |
|---|---|---|
| Synced 4 KB write by `dd` | 6.0 ms | 2.0 ms |
| Direct to the database, 4 clients | 1041 tps, 3.8 ms | 2475 tps, 1.6 ms |
| Proxy, 1 client | 53 tps, 19 ms | 114 tps, 8.8 ms |
| Proxy, 4 clients, one tenant | 120 tps, 33 ms | 324 tps, 12.3 ms |

The database itself was 2.4 times faster too. Writing to flash with the cache on
and honouring flushes is the normal way to run a drive, but a drive without
power-loss protection may still lose what it acknowledged if the cache is not
flushed; a power cut was not tested.

With the cache on for both SSDs, the two disks gave about the same results with
either store. Two rounds agreed closely (the second is shown). Runs of 8 seconds;
the 16 clients were spread over four tenants:

| Pin store on | 1 client | 4 clients | 16 clients |
|---|---|---|---|
| SQLite, first SSD | 115 tps, 8.7 ms | 328 tps, 12.2 ms | 948 tps, 16.9 ms |
| SQLite, second SSD | 119 tps, 8.4 ms | 370 tps, 10.8 ms | 1028 tps, 15.6 ms |
| PostgreSQL, first SSD | 121 tps, 8.2 ms | 479 tps, 8.3 ms | 716 tps, 22.3 ms |
| PostgreSQL, second SSD | 113 tps, 8.9 ms | 576 tps, 6.9 ms | 805 tps, 19.9 ms |

Neither store was better throughout: PostgreSQL did better with 4 clients and
SQLite with 16.

### With a standby
The PostgreSQL store with a streaming standby, the primary on the first SSD and
the standby on the second, both containers on the same machine, so with no
network delay. The standby was asynchronous or synchronous
(`synchronous_standby_names`), checked before each run. Three rounds each, in
alternating order, SSD write caches on, 8-second runs, 16 clients spread over
four tenants:

| Clients | Standby asynchronous | Standby synchronous |
|---|---|---|
| 1 | 121 to 122 tps, 8.2 to 8.3 ms | 77 to 98 tps, 10.2 to 13.0 ms |
| 4 | 456 to 460 tps, 8.7 to 8.8 ms | 363 to 365 tps, 10.9 to 11.0 ms |
| 16 | 644 to 671 tps, 23.8 to 24.9 ms | 428 to 553 tps, 28.9 to 37.4 ms |

A synchronous standby cost about 20% of the throughput with 1 and 4 clients,
and 15% to 35% with 16, where the results varied widely. For a standby on
another machine, see [Across two machines](#across-two-machines). With
4 clients the synchronous PostgreSQL store was about as fast as the SQLite store
(363 against 328 to 370 tps); with 16, SQLite was ahead (about 950 to 1030 tps).
No proxy errors were logged.

### Load ceiling
Measured on 0.28.3 on one machine, SSD write caches on, 8-second runs, the
clients spread over four tenants. The PostgreSQL store had an asynchronous
standby; the SQLite store was kept in memory, so it shows the proxy without a
slow disk. Each level started with an emptied table:

| Clients | Direct | PostgreSQL store | SQLite store in memory |
|---|---|---|---|
| 4 | 2452 tps, 1.6 ms | 526 tps, 7.6 ms | 975 tps, 4.1 ms |
| 16 | 7437 tps, 2.2 ms | 665 tps, 24.1 ms | 1474 tps, 10.9 ms |
| 64 | 9748 tps, 6.6 ms | 614 tps, 104 ms | 1625 tps, 39.4 ms |
| 128 | 8948 tps, 14.3 ms | 596 tps, 215 ms | 1606 tps, 79.7 ms |
| 200 | 8769 tps, 22.8 ms | 536 tps, 373 ms | 1598 tps, 125 ms |

Throughput through the proxy stopped rising at about 16 clients, at about 600
to 660 tps with the PostgreSQL store and about 1600 tps with the store in
memory. Above that, more clients only wait longer. No transaction failed and the
proxy logged no errors, even with 200 clients. During a run with 64 clients the
proxy used about 90% of one CPU core.

The limit is not the number of connections to each cluster. With `-max-conns`
at 20, 50, 100 and 200, throughput stayed the same within a few percent at 16,
64 and 200 clients, for both stores. Nor, on that machine, was it the number of
tenants: 64 clients over 1, 4, 16 or 64 tenants gave 496 to 662 tps with the
PostgreSQL store and 1545 to 1583 tps with the store in memory. That machine's
CPUs were the limit; on separate machines, with the store pool raised, the
number of tenants matters a lot (see [What limits the PostgreSQL
store](#what-limits-the-postgresql-store)).

Profiling 0.29.1 showed two things:

- With the PostgreSQL store, the proxy spent most of its waiting time for a
  connection to the store. Its pool had pgx's default size, the larger of 4 and
  the number of CPUs; 8 connections gave about 750 tps against 640 with 4, and
  16, 32 and 64 gave no more.
- About half the proxy's CPU time went to system calls, mostly network writes:
  each client transaction made two store transactions of 10 round trips in all.

0.30.0 changes both. The store pool has at least 8 connections (32 since 0.31.0), unless
`pool_max_conns` in the store's connection string says otherwise, and each store
write is one statement, so a client transaction makes 2 round trips to the store
instead of 10. Same machine, PostgreSQL store, three rounds each in alternating
order, the range shown:

| Clients | 0.29.1 | 0.30.0, store pool 4 | 0.30.0 |
|---|---|---|---|
| 1 | 118 to 120 tps, 8.3 to 8.5 ms | 135 to 138 tps, 7.3 to 7.4 ms | 135 to 137 tps, 7.3 to 7.4 ms |
| 4 | 509 to 515 tps, 7.8 to 7.9 ms | 564 tps, 7.1 ms | 556 to 569 tps, 7.0 to 7.2 ms |
| 16 | 618 to 650 tps, 24.6 to 25.9 ms | 744 to 767 tps, 20.9 to 21.5 ms | 826 to 870 tps, 18.4 to 19.4 ms |
| 64 | 597 to 621 tps, 103 to 107 ms | 728 to 742 tps, 86 to 88 ms | 833 to 862 tps, 74 to 77 ms |

No transaction failed. The proxy also used less CPU for more transactions: with
64 clients, 68% to 72% of a core against 81% to 86%. The middle column shows
what the fewer round trips gave alone; the larger pool adds the rest from 16
clients on.

With 0.29.1 and the larger store pool the machine itself was the limit: its four
cores were about 94% busy, shared by blue, the store server, the proxy and the
load. Through the proxy, each transaction costs much more database work than
direct, since blue runs the guard's statements and the store commits twice. Test
on the machines you will use.

### Failover under load
Measured on 0.28.3. The PostgreSQL store had a synchronous standby, and the
proxy's store DSN named both servers with `target_session_attrs=read-write`.
Sixteen clients over four tenants ran the insert transaction in 1-second
pgbench runs. The primary was killed and the standby promoted 1.2 seconds later.

- No transactions completed for about 3 seconds; clients saw connection errors.
- The proxy kept running and recovered without a restart, logging "end of
  transaction recorded after retrying" for transactions caught by the failover.
- The clients counted 24,495 committed transactions, and blue held exactly
  24,495 rows: none lost, none added.
- Throughput afterwards was higher (about 800 against 530 a second), as the
  promoted server had no synchronous standby of its own.

### Across two machines
Measured on 0.30.0. blue and green, each limited to one CPU unless said
otherwise, ran on one machine and the proxy, its store and the load on another
(0.3 ms ping, both quiet). The insert transaction was sent straight to blue and
through the proxy for one tenant at 50 tps each, while another 48 tps went
through the proxy, spread over four tenants, and blue took 200 tps of background
load. blue's table was emptied before every 6-second run.

An earlier version of this section was measured while the proxy's machine ran a
Linux kernel with a SATA write fault (about 1,700 failed and retried disk
writes per 4 GB) and, in part, while the clusters' machine was busy with other
jobs. Its disk-bound figures were too low and are replaced by those below.

**Latency at 50 tps,** medians through the proxy for one tenant:

| Pin store | direct | through the proxy | four tenants |
|---|---|---|---|
| SQLite (40 runs) | 2.8 ms | 12.6 ms | 13.6 ms |
| PostgreSQL, standby asynchronous (2 x 15 runs) | 2.9 ms | 10.7 ms | 11.4 ms |
| PostgreSQL, standby synchronous (2 x 15 runs) | 2.9 ms | 13.9 ms | 15.0 ms |

The PostgreSQL store's primary ran next to the proxy and its streaming standby
on the clusters' machine. A synchronous standby across the network added about
3.2 ms per transaction. The slowest of the 40 SQLite runs averaged 22 ms; none
failed, and the rounds agreed within about 3%.

**A busy store disk.** With the proxy on a machine whose disk was busy with other
work, the median through the proxy rose to 159 ms and one run averaged 3.0
seconds, while direct stayed at 6.2 ms. Each transaction waits for two synced
store writes; when those are slow, one tenant's transactions queue behind each
other, and in that run the proxy served about 10 of the 50 tps offered. With
the store in memory on the same machine the median was 17.5 ms. This explains a
3-second run seen on 0.28.1. Freezing blue for 1 second raised a run's mean by a
few hundred milliseconds at most, for direct and the proxy alike.

**Full load.** No rate limit, 8-second runs, the clients spread over four
tenants, the store pool at 0.30's default of 8, blue limited to 6 CPUs, four rounds (two with NCQ off and two on, which
made no difference):

| Clients | PostgreSQL, standby synchronous | PostgreSQL, standby asynchronous | SQLite store |
|---|---|---|---|
| 1 | 83 to 84 tps | 109 to 110 tps | 90 to 94 tps |
| 4 | 340 to 342 tps | 416 to 418 tps | 306 to 309 tps |
| 16 | 828 to 843 tps | 1,151 to 1,296 tps | 987 to 1,006 tps |
| 64 | 787 to 832 tps | 1,281 to 1,347 tps | 2,271 to 2,495 tps |

- With a PostgreSQL store, throughput levels off at about 830 tps (synchronous
  standby) and 1,300 tps (asynchronous) whatever blue's CPUs. This was the
  store pool of 8 connections, not the store's disk (next section). With the
  SQLite store, 64 clients were limited by blue: 1,590 tps with
  4 CPUs, 2,460 with 6.
- A synchronous standby on another machine cost 18% to 24% of the throughput
  with 1 and 4 clients, and 34% to 39% with 16 and 64.
- With blue limited to one CPU, every setup stopped at about 340 tps from 4
  clients.

**Failover of that store.** The store DSN listed both hosts with
`target_session_attrs=read-write`. Sixteen clients over four tenants ran the
insert transaction; the store primary was killed and the standby promoted 2.1
seconds later. (This and the next test ran on the faulty kernel above. Their
results concern correctness, not speed, and a repeat on a sound kernel agreed.)

- No transactions completed until the promotion; they resumed within the next
  second. The proxy logged "pin stays, retrying", then "end of transaction
  recorded after retrying", and followed the DSN to the promoted server without
  a restart.
- The clients counted 12,232 committed transactions, and blue held exactly
  12,232 rows: none lost, none added.

**A slow promotion.** Three more failovers, each with a fresh store, promoted
the standby after a random delay: 72, 8 and 110 seconds.

- Nothing committed while the store was down. Clients were refused quickly
  rather than left waiting: each 1-second client run ended in about 0.17
  seconds.
- Twice the outage outlasted the proxy's 60-second lease. Its heartbeat failed
  every 20 seconds, and after the promotion it carried on without a restart.
- Commits resumed within a second of each promotion (0.8, 1.0 and 0.8 s).
  Committed transactions matched blue's rows exactly every time (10,079, 10,882
  and 9,278).

**What clients see while the store is down.** In a repeat with a 20-second wait
before the promotion, each new connection was refused at once with this error,
after which pgbench dropped the client:

```
FATAL:  closing pg-proxy session with err: error linking session to a postgres
conn: tenant "t1": pin store: failed to connect to `user=postgres database=postgres`: ...
```

The proxy's log showed the connection refused by the dead primary, then the
standby refusing TLS and, once reachable, still read-only. After the promotion
transactions resumed; the clients counted 10,711 commits and blue held 10,711
rows.

### What limits the PostgreSQL store
Measured on 0.30.0 with the store primary, blue, green and the proxy and load on
one machine (store 6 CPUs, blue and green 4, proxy and load 4; 16 threads) and
the store's standby on another, 0.3 ms away. 8-second runs, no failed
transaction. The first measurement above blamed the store's disk; these show it
was not.

**The store alone,** with `pgbench` straight at its primary and each iteration
two single-statement commits (the pattern of a proxy transaction's two store
writes). Commits per second at 64 clients: **16,400 to 16,650** with a
synchronous standby and **42,500** with an asynchronous one. That is ten times
what walpin used at its earlier ceilings (830 tps is 1,660 commits a second).

**The store pool.** A proxy transaction holds a store connection for two
commits, so the pool bounds how many are in flight. 4 tenants, 64 clients:

| Store pool | Standby synchronous | Standby asynchronous |
|---|---|---|
| 8 | 809 to 823 tps | 1,150 to 1,241 tps |
| 32 | 1,020 to 1,159 tps | 1,642 to 1,793 tps |
| 64 | 923 tps | 1,190 tps |

Giving the proxy and load 8 CPUs instead of 4 changed nothing.

**Tenants.** Each transaction holds its tenant's pin row through its two
commits, so one tenant's transactions queue behind each other. Pool 32, 64
clients:

| Tenants | Standby synchronous | Standby asynchronous |
|---|---|---|
| 1 | 294 tps (362 at 16 clients) | 461 tps (607 at 16 clients) |
| 4 | 864 tps | 1,556 tps |
| 16 | 2,709 tps | 2,728 tps |
| 64 | 2,478 tps | 2,739 tps |

A single tenant reaches about 360 tps with a synchronous standby (about 610
with an asynchronous one) at best, and falls when more clients pile on. Spread
over 16 or more tenants, the throughput is the same with either standby, about
2,700 tps: the synchronous standby's cost vanishes into the other tenants'
waiting.

**The default pool.** With 16 tenants and 64 clients, a pool of 8 gave 989 tps
(synchronous standby) and 1,609 (asynchronous); a pool of 32 gave 2,709 and
2,728. Sweeping the pool with 64 tenants (64 clients, synchronous): 16 gave
2,155, 32 gave 2,478, 64 gave 2,734 and 128 gave 2,738 to 2,505, so about 32 is
where the plateau begins. With 4 tenants a pool of 64 was worse than 32. 0.31.0
therefore makes 32 the default.

**The pool since 0.43.0 (batched `Complete`).** A batch holds one connection for many transactions' ends, so the pool is held about half as long per
transaction. Measured with a Go benchmark (`go test -bench ManyTenants`) on a development workstation against PostgreSQL 19, 16 tenants, 64 or 128
goroutines doing Begin and Complete in a loop, with a wait of 3 or 10 ms added to every statement that writes `txns` to stand in for a synchronous
standby (a sleep inside the statement, so the connection and locks are held as during a commit wait; it is not a real standby). Operations a second:

| Commit wait | Pool | One statement per `Complete` (0.42.0) | Batched (0.43.0) |
|---|---|---|---|
| none | 8 | 5,350 | 8,030 |
| none | 32 | 9,860 | 9,430 |
| 3 ms | 8 | 1,060 | 1,820 |
| 3 ms | 32 | 3,110 | 4,300 |
| 10 ms | 8 | 350 | 650 |
| 10 ms | 32 | 1,070 | 2,510 |
| 10 ms | 64 | 1,480 | 3,130 |

With a fast commit the pool of 32 is not the limit and batching changes nothing; with a slow commit batching gives 1.7 to 2.3 times the throughput at the same pool, and a
pool of 8 now does about what 16 did. What is left is `Begin`: each one still holds a connection for its own commit, so at 10 ms the ceiling is about the pool size divided by
the commit wait (3,200 a second at 32). 0.43.0 batches `Begin` as well (`-store-begin-flushers`, default 4). Same benchmark, 128 goroutines: at a 3 ms wait a pool of 8 gave 6,700 and a pool of 32 gave 5,100 to 6,500; at 10 ms
a pool of 8 gave 2,500 and a pool of 32 gave 1,800 to 2,500 (runs differ that much on this machine). These figures are one machine, one run each.

**Light load.** A call goes to the store directly, as one statement, when nobody is working on its tenant: batches of
`Complete` calls never share a tenant with each other or with a direct call, so batches for different tenants run side by
side and one pin row is never updated by two statements at once. A `Begin` goes directly whenever no other direct `Begin` of
its tenant is running. Only calls that pile up are batched. Reads end in the same batches, and transactions
that end together share one read of the cluster's WAL position. The same benchmark over 16 tenants with a 3 ms wait and a
pool of 32, transactions a second, 0.42.0's way against 0.43.0's:

| Goroutines | One statement per call | 0.43.0 |
|---|---|---|
| 8 | 1,061 | 1,056 |
| 16 | 2,080 | 2,046 |
| 32 | 2,724 | 3,256 |
| 128 | 2,946 | 8,010 |

So batching costs nothing measurable up to one transaction per tenant (2 % less at 16, inside what runs differ by), and is
ahead from there: 20 % more at 32 and 2.7 times at 128. One run each, on a development machine; an earlier build of 0.43.0,
whose batches could share tenants and whose `Begin` waited while any batch was running, was 13 to 18 % behind at 16 and 32.
With a pool of 8 the same benchmark gave 1,078 against 1,080 at 8 goroutines, 1,657 against 1,086 at 16, 2,519 against
1,076 at 32 and 7,764 against 1,085 at 128. A small pool leaves room for one direct call beside the batches, so beyond that
a call also goes directly while nothing is queued and the pool has a connection nobody uses; before that rule the pool of
8 was 14 % behind at 8 goroutines. A larger pool uses more of the server's `max_connections` (each proxy opens up to the pool size), so with many proxies set `pool_max_conns` in the connection string.

Figures published here before 0.28.2 are withdrawn. The benchmark's table grew
from run to run, and its query scanned all of it, which distorted the results.
That includes the claim that 0.28.0 added more than 0.20.1.

Measure your own workload, on the disk that will hold the store, and keep that
disk free of other heavy work.

## Session state is not kept
Transactions from different clients, and different tenants, share server
connections. When a connection is returned, the proxy removes what the
transaction left behind (tested in `test/proxy/session_test.go`):

| A client uses | What happens |
|---|---|
| `SET` | Gone from the connection after the transaction. The [settings below](#client-settings) are applied again to the client's next transactions; any other `SET` is lost. `SET LOCAL` always works |
| Temporary tables | Dropped after the transaction |
| SQL `PREPARE` | Deallocated after the transaction. Use the wire protocol's prepared statements |
| Session advisory locks | Released after the transaction |
| `WITH HOLD` cursors, sequence state (`currval`) | Discarded after the transaction |
| `LISTEN` | Dropped after the transaction: notifications do not arrive. A notification delivered during one ends the session |

An autocommit statement is a transaction of its own.

### Finding session state before a move
An application that relies on any row of the table above breaks behind the proxy, and it is
better to learn that in a rehearsal. With `-report-session-state` the proxy asks the cluster,
after each transaction and before it cleans the connection, what the client left there:
temporary tables, session advisory locks, `LISTEN`, SQL `PREPARE` and `WITH HOLD` cursors. It
logs each kind once for each tenant and counts every occurrence in
`walpin_proxy_session_state_total{kind}`.

- Cost: the question goes in the message that cleans the connection, so no round trip is added. The statement alone took
  0.2 ms of server time on PostgreSQL 19 (0.1 ms prepared; `pgbench`, one client, a development machine). Its cost through
  the proxy under load is not measured; it is meant for a rehearsal, not to be left on.
- It reports what is there, so it also sees what functions and triggers did, and it does not
  report state that ended with the transaction (`ON COMMIT DROP` tables, transaction-level
  advisory locks, `SET LOCAL`).
- It does not see sequence state (`currval`): PostgreSQL has no list of it. Settings are
  reported separately, see below.
- It is one more query on the cluster after every transaction, sent with the clean-up, after
  the client has its answer. It reads `pg_locks`, which is costly on a busy server. Its cost
  was not measured: use it in a rehearsal or for a while, not as a permanent setting.
- It only reports. The state is removed as before.

**Tested** on the dev clusters (`TestReportSessionState`): each of the five kinds is reported
once, and transaction-level state is not.

### Client settings
The library does not forward a client's settings, and the proxy resets the
connection when a transaction ends. So walpin keeps them itself (since 0.33.0):
it remembers, for each client session, what the client asked for at login and
what it changed later, and sets them on the server connection when each
transaction starts, in the same message that enters the guard. The reset when
the transaction ends takes them off again, so the next client does not inherit
them. Tested with pgx and, through `test/drivers/run.sh`, with pgJDBC,
psycopg, node-postgres and lib/pq: SERIALIZABLE and a custom schema are in
force inside the transactions.

**Applied** (login: startup parameter or `options=-c name=value` /
`--name=value`; later: `SET`, `SET SESSION`, `SET SESSION CHARACTERISTICS`,
`RESET`):

| Setting | Notes |
|---|---|
| `search_path` | pgJDBC's `currentSchema=` and `setSchema(...)` too |
| `statement_timeout`, `lock_timeout`, `idle_in_transaction_session_timeout` | A number with an optional unit (`us`, `ms`, `s`, `min`, `h`, `d`) |
| `default_transaction_isolation` | `setTransactionIsolation(...)` and psycopg's `isolation_level` too |
| `default_transaction_read_only`, `default_transaction_deferrable` | `on`, `off`, `true`, `false`, `yes`, `no`, `0`, `1` |
| `application_name` | Shows in `pg_stat_activity` while the transaction runs |

A value that fails these checks is refused at login; one PostgreSQL still
rejects (for example an isolation level the server does not know) fails the
first transaction, with the server's message. A change after login takes effect
**from the next transaction**: the statement that makes it, and any transaction
already open, are not affected. `SET LOCAL` and `SET TRANSACTION` work as
always, inside their transaction. Settings are kept per client session, so
another client of the proxy never sees them.

**Sent at login, accepted and not applied**

| Sent at login | |
|---|---|
| `user`, `database`, PG Proxy's own `pg_proxy.*` options | Accepted |
| `client_encoding`, `DateStyle`, `IntervalStyle`, `standard_conforming_strings` | Accepted if they match blue's (`SQL_ASCII` too), else refused. Configure green the same |
| `DateStyle` of `ISO` with another day and month order | **Accepted and not applied**, with a warning: lib/pq always sends `ISO, MDY` |
| `extra_float_digits` of 1 or more | Accepted |
| `TimeZone` | **Accepted and not applied**, with a warning if it differs: the server's zone is used in SQL |
| Anything else (`work_mem`, other `options=-c ...`) | Refused with SQLSTATE `0A000`, naming the setting. `-allow-ignored-settings` lets such clients in with a warning, and the setting is still not applied |

**Made after login and not applied: reset, and only reported.** The proxy
cannot block the statement. The log names each setting once per tenant, and
`walpin_proxy_ignored_settings_total` counts it each time a connection is
cleaned. A connection that is closed instead, for example after a failed
cleanup, is not counted. Only these are watched, as reading every setting cost
too much: `TimeZone`, `DateStyle`, `IntervalStyle`, `client_encoding`,
`bytea_output`, `transaction_timeout`, `synchronous_commit` and `work_mem`.
Others are reset without a word. Set those inside each transaction with
`SET LOCAL`.

**How it is done.** Each login gets a name that the library carries into every
checkout (it is part of the session's service name, which the proxy hides from
the library's per-user session limit). The checkout finds the session's
settings by it. The settings are set by `set_config(..., false)` right after
the guard is entered, so a bad `statement_timeout` cannot stop the guard; the
values of the watched settings are read in the same message. When the
transaction ends they are read again, in the message that leaves the guard, and
the applied ones are put back (`RESET`) before it, so that a read-only default
cannot make leaving fail. What differs from the start is what the client changed.

**What is still shared:** the wire protocol's prepared statements stay on the
server connection, and another client can read their SQL text in
`pg_prepared_statements`, or run them. Do not put secrets or tenant data as
literals in statement text; send them as parameters. Anything else a client can
do with the proxy's database role, it can also do: the tenant name is not an
access boundary.

The clean-up and the settings add no round trip to the three the proxy
already made at the end of a transaction and the two at its start; see
[Cost](#cost).

## Choosing `-begin-wait`
`-begin-wait` is the longest a client waits for a transaction to start while the
pin store or a cluster fails. Within it the client sees a slow transaction;
after it the client's session ends (or, with the [patch](patches/pg-proxy-retryable-begin.patch),
the transaction gets a retryable error).
1. Find the longest failover you expect (store primary dies, standby promoted,
   DSN follows) and set `-begin-wait` above it. 5s covers about 3s in the tests.
2. Keep it below what your application counts as a hung query, and below
   `-lease-ttl` (10s): once the lease has run out the runner can condemn the
   proxy, and then every session ends whatever the setting. (A 12s hang with no
   runner running did not condemn it in the test.)
3. Rehearse it and read the result off the proxy's log and metrics
   (`walpin_proxy_begin_wait_max_seconds`): [runbook](runbook-failover.md). Or
   measure on your setup: `dev/run.sh env WALPIN_OUTAGE=1 WALPIN_OUTAGE_LENS=2s,6s
   WALPIN_OUTAGE_WAITS=0s,8s WALPIN_RUN=TestStoreOutage test/proxy/run.sh`
   prints sessions lost per outage length and wait (see
   [Limits](#limits) for what it showed).
4. Outages that outlast the wait but not the lease are the only case where the
   patch helps. If your clients reconnect cleanly, do not carry it.

## Updating the library
Run `dev/check-pgproxy.sh` now and then (`dev/test-all.sh` does) (it asks the upstream
repository, read-only, reports a newer release or untagged commits, and exits 0 when it can reach it; set `PGPROXY_REMOTE` to use a mirror). To upgrade: `go get
github.com/DataDog/pg-proxy@<version>`, diff `pkg/session` and `pkg/link` against
the old version (walpin relies on `Checkout` (`Acquire` before v0.2.0), `Link.Conn()`, `Idle()`,
`ForceClose()` and on how a failed `Checkout` closes the session), run the proxy
suite, `test/drivers/run.sh` and the chaos suite, check that
[the patch](patches/pg-proxy-retryable-begin.patch) still applies, and update
`NOTICE`. v0.1.0 left `pkg/session` as it was and changed `pkg/link` and the pool
health code; the suites passed on it. v0.2.0 replaced `Backend.Acquire` with `Backend.Checkout`
(it returns the link and its metadata), which is a rename in walpin's backend.

## Limits
Early software, not yet for production use: see [limits](limits.md) and
[production readiness](production-readiness.md) before it meets real data.
- A refused login tells the client why in PostgreSQL's terms: `28P01` "password authentication failed for user" for an
  unknown user or a wrong password (the two read the same, as with PostgreSQL), `28000` for a user who may not use the
  tenant or, without an auth file, any user but the proxy's own. Before 0.46.0 the first and the last said only
  "could not establish connection".
- Logins are SCRAM-SHA-256 only, from a file read at start and on `SIGHUP`. A client
  certificate can be required as well, but not used as the login. No LDAP or `auth_query`.
- A user may reach every tenant unless the auth file [limits it](#limiting-a-user-to-some-tenants); the limit is on the name used at login, not on rows.
- **Read detection needs PostgreSQL 18** (per-backend WAL counters). On an older
  server every transaction counts as a write: safe, but pins last longer.
  Since 0.46.0 the count is read once for each transaction, after it, and kept on the server connection as the
  next one's starting point. A connection with none (on its first use, or after a transaction that was assumed
  to write) has it read as the transaction starts, since 0.48.0; before that such a transaction counted as
  "unknown", which is treated as a write. On an older server the statement is not sent. Before 0.46.0 it was sent twice per
  transaction: at 512 clients that slowed the other cluster's apply worker enough to hold drains up on 18 and
  later ([runbook](runbook-migration.md#6-ending-the-migration)), and on 16 and 17 it failed each time and the
  server logged an error per transaction. With one statement, 18 and 19 still drain more slowly than 16 at that
  load. `-no-read-detection` stops the statement: every transaction then counts as a write, as on 16 and 17, and
  18 and 19 drained as fast as 16 in 6 of 6 runs. In the tests read detection made no difference at 64 and 128
  clients, slowed drains at 256 (10 to 18 seconds against 4 to 7), and at 512 four runs of 30 did not finish (all on PostgreSQL 18); with
  the clusters' data on a disk it made no difference at 512 either. Those figures are without the write window (below), which
  removes most of the questions for tenants that write. Use `-no-read-detection` when drains are still slow with
  it, for example with very many clients that mostly read; the price is that a tenant that only reads stays pinned for as long as it does. PostgreSQL
  offers no other way to learn whether a finished transaction wrote: the count is only available through that
  one function.
- **Logins beyond `-max-pending-logins` are refused.** The limit bounds connections that have not finished
  logging in; clients already logged in do not count. By default it equals `-max-client-conns`, so every client
  the proxy can hold may connect at the same moment. A login that finds more in progress gets a PostgreSQL error,
  SQLSTATE 53300, "too many connections are logging in to this walpin proxy at once (more than N)", over TLS
  as well; the proxy logs it (the first, then at most one line every ten seconds) and counts it in
  `walpin_proxy_pending_refused_logins_total`. Before 0.46.0 the default was 100 and such logins were closed
  without a message, a log line or a metric: with 256 clients connecting to each proxy in the same second,
  writes failed in 7 of 29 runs. As a guard against a flood, connections beyond ten times the limit (at least
  1,000) at once are still closed without a word. A lower limit makes sense where logins are expensive (TLS,
  SCRAM) and clients retry.
- **A read just after a write counts as a write (`-write-window`, 1 second).** Once a tenant is measured to have
  written, the proxy does not ask the cluster about that tenant's transactions for the window and counts them as
  writes (`kind="assumed"` in `walpin_proxy_transactions_total`): its pin moves on to the cluster's position at
  the end of each. Only measured writes open the window, so a tenant that stops writing is asked about again
  within the window and its reads are reads again. After an assumed write the count kept on that server
  connection is forgotten, so for the next transaction asked about on it, whichever tenant's, the count is read
  again as it starts (since 0.48.0; before, that transaction was `unknown`: treated as a write, but it opened
  no window). This is what keeps the question off a busy cluster: with 512
  clients writing without pause, 99% of transactions were not asked about, and `walpin finish` said yes after 4
  to 10 seconds on PostgreSQL 18 and 19 in 8 of 8 runs (16: 7 and 9), against 10 to 14 seconds and one run that
  never finished with `-write-window 0` (4 runs). The price: a tenant that reads within the window after a
  write stays pinned until the other cluster has confirmed the position at that read, a little later than its
  write. `-write-window 0` restores the question after every transaction.
- **A read can count as a write right after a checkpoint.** The proxy tells a read from a write by the
  connection's count of WAL records. On a cluster with data checksums (the default from PostgreSQL 18) or
  `wal_log_hints`, the first read of a row version after a checkpoint writes one record, a page image for the
  hint it sets, and that read is counted as a write: its tenant stays pinned until the other cluster confirms
  that position, and its write window opens. The safe side, and rare: once per changed page per checkpoint.
- **Reads still cost the pin store two writes.** The in-flight record is made
  before the proxy knows whether the transaction will write. Telling reads apart
  shortens pins; it does not reduce store traffic.
- **A transaction that cannot start ends the client's session.** The library
  closes the connection (FATAL 08006) when a backend connection cannot be
  acquired, at `session.go` `handleOneMessage`, and nothing the proxy returns
  from `Acquire` changes that. What walpin does about it:
  - **A drain does not do this.** `Begin` in the pin store waits for the drain
    to end (bounded by the drain's lease, `-drain-timeout`), so clients see a
    slower transaction, not an error. The busy-tenant chaos test counts client
    errors during drains and requires 0.
  - **Short failures are retried.** A pin store that fails over or stalls, or a
    cluster that cannot hand out a connection for a moment, is retried with
    backoff for `-begin-wait` (5s by default) before the session ends. The
    client sees a slow transaction. Longer failures still end the session, and
    `walpin_proxy_begin_errors_total` counts them; retries are counted by
    `walpin_proxy_begin_retries_total`. Not retried: a fenced proxy, a stale
    pin store, a guard refusal. Tested in `test/proxy/beginwait_test.go`.
  - **Measured with a real PostgreSQL store** (`TestStoreOutage`, 0.36.1; one
    machine, 4 clients writing in a loop, the store's database refusing
    connections for the outage and then accepting them again, as when a primary
    fails until a standby is promoted; the proxy was not restarted). Sessions
    lost / transactions failed with SQLSTATE 40001 (patched library only), and
    the slowest transaction:

    | Outage | `-begin-wait` 0 | 5s (default) | 15s |
    |---|---|---|---|
    | 1s | 149 lost; patched: 121 x 40001 | none, slowest 1.2s | none, slowest 1.2s |
    | 3s | 451 lost; patched: 402 x 40001 | none, slowest 3.2s | none, slowest 3.6s |
    | 8s | 891 lost; patched: 892 x 40001 | **4 lost**; patched: 4 x 40001; slowest 5.0s | none, slowest 8.4s |

    (A "lost" session is counted each time the test's client had to reconnect,
    so with no wait the counts show how fast clients fail, not how many
    clients there are.) So the default 5s covers outages up to about 3s with no
    client noticing them, and a transaction waits as long as the outage lasts.
    For 8s, only the transactions that began in the first 3s ran out of wait.
    Set `-begin-wait` above the longest failover you expect, and keep it below
    what your application treats as a hung query. With the patch, no session is
    lost at any setting, and an outage longer than the wait costs the client a
    retryable error instead of a reconnect.
  - **A store that hangs instead of refusing** (the same test, through a
    forwarder that stops passing bytes without closing anything; `WALPIN_OUTAGE_MODE=hang`).
    A hang shorter than `-store-timeout` (5s) is absorbed by that timeout alone: the
    transaction is slow (1s and 3s hangs: slowest 1.0s and 3.0s) and nothing fails
    or is retried, whatever `-begin-wait` is. A longer hang fails the attempt
    after 5s, and then `-begin-wait` decides: with 5s or less the session ends
    (8s hang: 3 lost; 12s: 6 to 7 lost), with 15s it does not (8s hang: slowest
    8.1s; 12s: slowest 12.1s, no error). So for a store that hangs, `-begin-wait`
    must be **larger than `-store-timeout`**, as well as the failover.
  - Not measured: a real standby promotion, and a store gone for longer than the
    lease (10s) while the runner is running, which condemns the proxy.
  - **A retryable error instead of closing needs a patch to the library**,
    [`docs/patches/pg-proxy-retryable-begin.patch`](patches/pg-proxy-retryable-begin.patch)
    (about 25 lines in `pkg/session/session.go`): an `Acquire` that returns the
    new `session.RejectError` gets an ordinary `ERROR` (walpin uses SQLSTATE
    `40001`) and the session carries on, as it does when the library sheds load.
    It is **not applied** here, because it means carrying a copy of the whole
    library (`replace github.com/DataDog/pg-proxy => ./third_party/pg-proxy`)
    and merging it at every update of the pin. Build with `-tags
    pgproxy_reject` against the patched copy to turn it on; the test then
    expects the session to survive. Worth it if your clients cannot reconnect
    cleanly or your store failovers outlast `-begin-wait`; otherwise raise
    `-begin-wait`.
- With SQLite, one host: the file is local to it. Several hosts need the
  [PostgreSQL store](pin-store.md).
- No read replicas, no dynamic routing.
