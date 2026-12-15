# The PostgreSQL pin store under repmgr

[repmgr](https://www.repmgr.org/) with `repmgrd` promotes a standby when the primary stops
answering. Tried with repmgr 5.5.1 and PostgreSQL 18: two nodes, no witness, two runs with a
synchronous setting and two asynchronous.

## What to set
- Automatic failover needs `repmgrd` on the standby with `failover=automatic`; list both nodes in the
  store connection string with `target_session_attrs=read-write`.
- **walpin wants a synchronous standby** (see [pin stores](pin-store.md)). repmgr does not manage
  `synchronous_standby_names`: it stays as you set it, and it is not copied to the standby by itself
  if you set it after cloning. After a promotion the new primary must have its own setting that names
  a standby that exists, otherwise commits wait or (if unset) are asynchronous. Decide this on
  purpose, and check the new primary with `walpin check -store-dsn ...` after every failover.
- A third node or witness is the usual advice against a split decision; two nodes were tested.

## What to expect
Kill of the primary to a promoted standby: **7.5 to 8.8 s** with `reconnect_attempts=3`,
`reconnect_interval=3` and `monitor_interval_secs=2`, and writes were back within a second or two
of that. 0 stale reads, one proxy start, every acknowledged write on blue, 0 to 7 failed writes
and 9 to 16 failed reads (sessions that waited longer than `-begin-wait`).

In the "synchronous" runs the setting existed only on the old primary, so the promoted node was in
effect asynchronous and carried on; what a correctly configured pair does after a promotion
was not measured.

## Not tested
The old primary returning (`repmgr node rejoin`), a witness, a planned switchover, a lagging
standby, PostgreSQL versions other than 18, repmgr versions other than 5.5.1. The rig is in loadlab,
outside this repository.
