# The PostgreSQL pin store under repmgr

[repmgr](https://www.repmgr.org/) with `repmgrd` promotes a standby when the primary stops
answering. Tried with repmgr 5.5.1 and PostgreSQL 18 and 19: two nodes, with and without a witness, with a
synchronous setting and asynchronous, and with the old primary returning.

## What to set
- Automatic failover needs `repmgrd` on the standby with `failover=automatic`; list both nodes in the
  store connection string with `target_session_attrs=read-write`.
- **walpin wants a synchronous standby** (see [pin stores](pin-store.md)). repmgr does not manage
  `synchronous_standby_names`: it stays as you set it, and it is not copied to the standby by itself
  if you set it after cloning. After a promotion the new primary must have its own setting that names
  a standby that exists, otherwise commits wait or (if unset) are asynchronous. Decide this on
  purpose, and check the new primary with `walpin check -store-dsn ...` after every failover.
- **Use a witness (or a third node) and `primary_visibility_consensus=true`.** Tested by cutting the standby
  off from the primary for 40 s while the primary stayed up: without a witness the standby promoted itself and
  both nodes were primary after the partition healed; with a witness it stayed a standby. A plain kill still
  promoted in 8 s with the witness present. The witness ran on the primary's host in the first runs and on a third machine in the later ones, with the same
  result: the standby stayed a standby in the partition, and a plain kill still promoted (6.6 to 8.4 s).

## What to expect
Kill of the primary to a promoted standby: **7.5 to 8.8 s** with `reconnect_attempts=3`,
`reconnect_interval=3` and `monitor_interval_secs=2`, and writes were back within a second or two
of that. 0 stale reads, one proxy start, every acknowledged write on blue, 0 to 7 failed writes
and 9 to 16 failed reads (sessions that waited longer than `-begin-wait`).

In the "synchronous" runs the setting existed only on the old primary, so the promoted node was in
effect asynchronous and carried on; what a correctly configured pair does after a promotion
was not measured.

## Proxy settings used
The proxy ran with `-lease-ttl 60s` (the default is 10 s) and the default `-begin-wait` of 5 s. With the default lease, a store outage longer than 10 s would have fenced the proxy and it would have had to be started again; that was not tested. See [what "no downtime" means](downtime.md).

## When the old primary returns
It came back as a **second primary** on its old timeline, flagged `!` by `repmgr cluster show`, and
repmgrd did not demote it; this is repmgr's documented manual step (`repmgr node rejoin`, which needs the
node stopped). In the tests the proxy stayed up and nothing went stale, but a client or proxy that connects
to the returned node would see old data: put the old node behind a fence (stop it, or keep it from taking
connections) until it is rejoined, and let walpin's [epoch rules](pin-store.md#an-out-of-date-postgresql-store)
be the last line, not the only one. Rejoining it with `repmgr node rejoin --force-rewind` (after stopping PostgreSQL on it) worked in two runs, but only
after `wal_keep_size=512MB` was set on both nodes: without it `pg_rewind` failed (`could not find previous WAL record`),
because the old primary's restart recycled the WAL it needs. Set `wal_keep_size` (or archive WAL with a
`restore_command`) before you need a rewind.

With `synchronous_standby_names` set on **both** nodes the promoted node waited for a standby that did not
exist: writes stopped at the failover and, with the old node returned as a second primary, did not resume for the
rest of the 90-s runs. When the old node was rejoined as a standby (30 s after the kill, rejoin done 11 s later) writes
resumed at once, 41 s after the kill. repmgr does not manage the setting, so decide it for the node that will be
promoted, and have the rejoin in your runbook.

PostgreSQL 19.0 gave the same result as 18: promoted in 8.3 and 8.3 s, writes back after 9 s, 0 stale reads.

## Not tested
A planned switchover, a lagging standby, repmgr versions other than 5.5.1. The rig is in loadlab,
outside this repository.

## When the primary is isolated from both the standby and the witness

Cutting the primary off from the standby and the witness for 40 s (witness on a third machine, clients and proxy
staying with the primary):

- **Asynchronous, no fencing:** the standby promoted on the majority side and the old primary kept accepting writes.
  After the partition healed there were two primaries, `repmgr cluster show` flagged the promoted one (`!`), and
  repmgrd demoted nobody. The proxy never left the old primary, so there were no failed writes and no stale reads, but
  anything that connected to the other side would have seen a different pin store.
- **Fencing with `child_nodes_disconnect_command`** (`pg_ctl -m immediate stop`, `child_nodes_disconnect_timeout=10`)
  did not fire inside 40 s with the default `wal_sender_timeout` of 60 s, because the primary kept the lost standby's
  walsender. With `wal_sender_timeout=10s` the old primary was stopped about 20 s into the partition. Add the two
  timeouts together when you size it.
- **Synchronous standby names on both nodes:** the isolated primary stopped committing at once (no synchronous standby
  reachable), 3,400 writes then 77 to 79 failed writes until the partition healed. It fences itself by stalling, at the
  price of the stall.

The first runs had the clients on the primary's host, and the same firewall rules cut them off from the promoted node, so
a fenced primary looked like an outage until the heal. Rerun with the proxy and load on a third machine that could reach
both nodes:

- **Asynchronous, no fencing:** the clients stayed on the old primary, and so did every new connection made with the pin
  store's connection string, because the old primary is listed first and still answers read-write. A proxy restarted in
  the partition would have used the old primary's pin store while the standby was a second primary. 17,164 writes,
  0 stale reads.
- **Fencing (`wal_sender_timeout=10s`):** the old primary was stopped about 20 s in and the clients moved to the promoted
  node inside the five-second begin-wait: no failed write and no second below 149 writes/s in two runs, 0 stale reads.
  The earlier outage was the rig.
- **Synchronous standby names on both nodes, no fencing:** the clients stayed with the stalled old primary until the
  heal (71 failed writes), even though the promoted node was reachable, because the old primary is listed first. List the
  standby first or fence.

## More standbys and more witnesses

Run with three data nodes (primary, two standbys) and two witnesses, and `synchronous_standby_names = 'ANY 1 (n1,n2,n4)'`
on every data node (repmgr does not manage the setting, so put it everywhere):

- **Kill the primary (4 runs):** a standby was promoted in 8 to 9 s, the other standby followed it without help, and writes
  were above 100 a second again 10 to 11 s after the kill, with 0 to 5 failed writes and 0 stale reads. The same setting
  with only two nodes never resumed (the old node could not come back as a standby in time), so a second standby is what
  makes a synchronous setting usable with repmgr.
- **Losing one standby:** no stall at all (1 run, 0 failed writes). With one standby the same loss stops synchronous commits.
- **Primary isolated from everything else:** a standby on the majority side promoted. Which one is not guaranteed:
  repmgr compares WAL position before priority, and here the lower-priority node won. The isolated primary stalled
  (no synchronous standby) and clients that list it first stayed on it until the partition healed; with fencing and
  `wal_sender_timeout=10s` it was stopped about 20 s in and writes were back 23 s after the cut (1 run each).

A second witness changed nothing we could measure; it only matters if the first is on the side of a partition you
have to tolerate. 

### The old node returning, and lagging standbys, with three nodes

- **The old primary returns (2 runs):** it came back as a second read-write primary on its old timeline, flagged but not
  demoted. The running proxy stayed on the promoted node, but every *new* connection made with the store's connection
  string landed on the returned node about 30 s later, because it is listed first and answers read-write. List the nodes
  in the order you want clients to prefer, or rejoin the returned node straight away.
- **Rejoin (2 runs):** `repmgr node rejoin --force-rewind` (PostgreSQL stopped first, `wal_keep_size=512MB`) worked both
  times and the node streamed again as a quorum standby; new connections went back to the promoted node.
- **A standby with replay paused (2 runs, about 5 MB unreplayed):** promotion was not held up; the node replayed what it
  had received and became primary in 7.5 s, writes above 100 a second again after 8 to 10 s.
- **A standby cut off from the primary (3 runs):** the other standby, with more WAL, was promoted instead of the higher
  priority one, in about 7.5 s with writes back after 10 s, and the lagging node re-followed it. No stale reads in any
  run. Priority only decides between nodes with the same WAL position.

### A proxy restarted, or a second one, during a partition

With the primary cut off and the standby promoted (two nodes, asynchronous):

- **A restarted proxy goes to whichever node is listed first and accepts writes.** With the old primary listed first it
  registered there; with the promoted node first, there. Each restart cost 63 to 103 failed writes.
- **A second proxy on the promoted store is refused** once a runner has recorded the old store on blue and green
  ("pin store failover is not recorded yet"), until a runner records the new one. Then the proxy on the old store is
  refused and exits. With two-way replication, tenants moving and replication stalled every few seconds there were
  no stale reads in either case (2 runs each), while a deliberately broken setup gave 3,579, so the check works.
- **If no runner has ever run**, nothing is recorded and both proxies are admitted. Run the runner, and supervise
  proxies so that one that exits is noticed.

Not covered: the moment between the promotion and the runner recording it ([pin store](pin-store.md)).

### Standbys that cannot see each other

With three nodes and two witnesses split evenly (one standby and one witness on each side) and the primary then killed,
**neither side promoted**, and repmgrd did not retry in the 90 seconds after the network healed: an operator has to act.
With one witness, on one side, that side promoted. Use an odd number of voters.

### Rejoining from a WAL archive

`repmgr node rejoin --force-rewind` does not use `restore_command`, so archiving alone does not help it. This worked
twice with `wal_keep_size=0`: stop PostgreSQL on the returned node, run
`pg_rewind --restore-target-wal -R --source-server=...`, start PostgreSQL, then `repmgr standby register --force`.
Do not run `node rejoin --force-rewind` after the manual rewind: in our test it wrote WAL the new primary did not have,
and the node sat there looking like a standby while receiving nothing. Check that new data actually arrives.
