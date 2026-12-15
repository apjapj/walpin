# The PostgreSQL pin store under pg_auto_failover

[pg_auto_failover](https://github.com/hapostgres/pg_auto_failover) runs a monitor and two keeper
nodes with synchronous replication by default. Tried with release 2.2 and **PostgreSQL 17**:
release 2.2 supports PostgreSQL 13 to 17, and its development branch lists 18; nothing
for 19 was found.

## What to set
List both nodes in the store connection string with `target_session_attrs=read-write` and keep the
default synchronous replication (`number_sync_standbys=1`). The monitor is another thing that can
fail; run it somewhere other than the primary.

## What to expect
Default timers, primary container killed: the other node was **promoted 21 to 22 seconds** later,
but it accepted writes only about **51 seconds** after the kill (the proxy log shows
`read only connection` from the new node until then, while pg_auto_failover finished its own
state changes, `wait_primary` at the end). During that time the proxy failed the sessions that waited
longer than `-begin-wait`; clients that reconnected afterwards were served. 0 stale reads, one proxy
start, every acknowledged write on blue, 51 to 54 failed writes and 106 to 109 failed reads in 90 s.

The time depends on the monitor's health-check settings, which were left at their defaults. Judge a
failover by when a client can write, not by when a node leaves recovery.

## Not tested
Tuned timers, the old primary returning, a monitor failure, PostgreSQL 18 from the development branch,
more than one standby. The rig is in loadlab, outside this repository.
