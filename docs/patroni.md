# The PostgreSQL pin store under Patroni

walpin needs its [PostgreSQL pin store](pin-store.md) to survive the loss of its
primary. [Patroni](https://patroni.readthedocs.io/) is one way to run that pair:
it keeps the leader key in a store such as etcd, promotes a replica when the
leader's key expires, and rewinds the old leader when it returns. This page says
what to set and what was measured. It was tried with Patroni 4.1.6, PostgreSQL 18
and etcd 3.5.17, one rig, three runs ([results](#what-was-measured)), and later with [5.0.0](#patroni-500).

## What to set
**Run Patroni in synchronous mode** (`synchronous_mode: true`). walpin writes two
pin records per transaction and trusts that a promoted standby has them: with an
asynchronous standby the last pins can be lost in a failover and a stale read
becomes possible (see [pin stores](pin-store.md)). Patroni's non-strict
synchronous mode falls back to asynchronous if the synchronous standby is gone;
`synchronous_mode_strict: true` blocks writes instead. Strict mode keeps the
guarantee and stops the proxy's transactions while the standby is down; non-strict
keeps the proxy running and gives up the guarantee until the standby is back.
Which one you want is a choice about risk. Strict mode was tried with 5.0.0 only, and only for a leader that dies.

**List every node in the store connection string**, with
`target_session_attrs=read-write`, so a client finds whichever node leads:

```
postgres://walpin@node1:5432,node2:5432/walpin?target_session_attrs=read-write&connect_timeout=2
```

The same string goes to `walpin init`, `walpin proxy`, `walpin run` and
`walpin status` (`-store-dsn`). Or point at a single address that follows the
leader, such as HAProxy checking Patroni's `/primary` endpoint or a virtual
address; walpin does not mind which.

`walpin check -store-dsn ...` reports the store's timeline and whether its standby
is synchronous. Check it after every failover.

## What to expect
Patroni promotes when the old leader's key expires, so the stall is about the
`ttl` (default 30 s) plus a loop or two. With the settings below it was **29 to 30
seconds** from the kill to the new leader. For that time the proxy cannot start
transactions: it retries for `-begin-wait` (default 5 s), then ends the sessions
that are waiting with a clear error, and a client that reconnects later is served.
A lower `ttl` should shorten the stall (not tested) and makes Patroni more nervous about a slow etcd;
the [runbook](runbook-failover.md) tells how to choose `-begin-wait` for it.

The new leader has a higher timeline, so walpin's [epoch rules](pin-store.md#an-out-of-date-postgresql-store)
turn away an old leader that returns with its old pins, as they do after a manual
promotion. Patroni rewinds or reinitialises the old leader when it returns
(`use_pg_rewind: true`).

## What was measured
Two hosts (blue, green and Patroni node 2 on one, the proxy, the load and Patroni
node 1 and etcd on the other), the load of 16 clients over four tenants with every
read checked for staleness, 90 s per run, the leader killed 15 s in with
`docker kill`. Patroni: `ttl: 30`, `loop_wait: 5`, `retry_timeout: 10`,
`synchronous_mode: true`, `use_pg_rewind: true`, one etcd.

| Run | Kill to new leader | Writes committed | Writes failed | Reads failed | Stale reads | Proxy starts | Rows on blue |
|---|---|---|---|---|---|---|---|
| 1 | 29.1 s | 11,888 | 27 | 53 | 0 | 1 | 11,888 |
| 2 | 29.6 s | 12,062 | 26 | 54 | 0 | 1 | 12,062 |
| 3 | 29.6 s | 11,953 | 27 | 53 | 0 | 1 | 11,953 |

PostgreSQL 19.0 gave the same result: 29.2, 29.9 and 29.6 s to the new leader, 11,609 to 11,984
writes committed, 24 to 29 failed, 0 stale reads, one proxy start each.

The failed operations were the sessions that waited longer than `-begin-wait`
while no node was leader. Everything the clients saw acknowledged was on blue
afterwards, none twice, and the proxy was not restarted.

## Proxy settings used
The proxy ran with `-lease-ttl 60s` (the default is 10 s) and the default `-begin-wait` of 5 s. With the default lease, a store outage longer than 10 s would have fenced the proxy and it would have had to be started again; that was not tested. See [what "no downtime" means](downtime.md).

## Patroni 5.0.0
The same rig with 5.0.0, PostgreSQL 16, 18 and 19, two runs in each mode, the old leader restarted 45 s after the
kill: a new leader after 27.7 to 30.7 s, no stale reads, every acknowledged write on blue and no proxy restart.

- **Strict mode** (`synchronous_mode_strict: true`): commits resumed only when the old leader was back as a standby,
  so a second node that stays down stops the proxy's transactions.
- **If blue or green also runs under Patroni** (PostgreSQL 17 or later), walpin's replication needs failover slots. A
  test slot was copied to the standby, usable on the new leader and copied back to the returned node. 5.0.0 can set
  `synchronized_standby_slots` itself with `manage_synchronized_standby_slots: true`, which answers one `walpin check`
  warning. It also drops unsynced failover slots on standbys; [its release notes](https://patroni.github.io/latest/releases.html#version-5-0-0)
  say so before you upgrade. This was tried with a test slot, not with a running subscription.

## When the old leader returns
Two more runs restarted the killed leader 45 s after the kill, with the new leader already serving: it
rejoined as a streaming synchronous standby on the new timeline, with no effect on the load (0 stale reads,
no proxy restart), as Patroni's `use_pg_rewind` intends.

## Not tested
The old leader returning at other moments (a returning node with a lot of divergence); a planned switchover; losing etcd
(Patroni demotes the leader when it cannot reach the store, which stops the pin
store too); asynchronous mode; strict mode with a standby that only loses its link; a replica
lagging behind; Patroni versions other than 4.1.6 and 5.0.0. The rig is in loadlab, outside this
repository.
