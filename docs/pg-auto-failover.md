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

With the monitor's timers shortened (health-check period 1 s, retry delay 0.5 s, timeout 1 s, one retry,
`node_considered_unhealthy_timeout` 4 s, `primary_demote_timeout` 5 s; the defaults are 5 s, 2 s, 5 s, two
retries, 20 s and 30 s) three runs promoted in 11.0, 5.6 and 4.6 s, and clients could write again after 12, 11 and
10 s, with 1 to 13 failed writes. The long wait looks like `primary_demote_timeout`, but all six were changed at
once. Judge a failover by when a client can write, not by when a node leaves recovery, and tune the timers
before you rely on the defaults.

## When the old primary returns
The old node came back reporting `primary` on its old timeline, read-write, until the monitor demoted it (still
so 20 s after the return in the two runs). Nothing went stale and the proxy stayed up; treat that window as
the one in which a connection to the old address would see old data.

## Proxy settings used
The proxy ran with `-lease-ttl 60s` (the default is 10 s) and the default `-begin-wait` of 5 s. With the default lease, a store outage longer than 10 s would have fenced the proxy and it would have had to be started again; that was not tested. See [what "no downtime" means](downtime.md).

## Not tested
A monitor failure, PostgreSQL 18 from the development branch,
more than one standby. The rig is in loadlab, outside this repository.
