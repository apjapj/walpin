# Chaos tests

`dev/run.sh test/chaos/run.sh` runs them against two real clusters and the real
binaries. They take about 30 seconds.

- **Migration under load.** Eight tenants write and read back continuously while
  the ramp goes 0, 50, 100 and back to 0 by `SIGHUP`, and replication stalls in
  each direction in turn. With walpin there must be no stale read, no error, and
  both clusters must end with the same rows. A control run does the same without
  pins and must see stale reads, or the test proves nothing.
- **Busy tenants.** Six tenants write every few milliseconds while the ramp goes
  to 100. Without draining none moves; with it all do, with no stale read.
- **Two proxies that disagree.** One proxy at 0% and one at 100% share a store.
  The first writer of a tenant decides where it lives, and the other proxy follows.

## Different versions on each side
Every run in CI uses the same version for both clusters. The chaos and runner
tests were also run once with PostgreSQL 16.15 as blue and 18.7 as green: all
passed, with no stale read (control run without pins: 139 stale reads). Two
tests of read detection in `test/proxy` fail on such a pair, as they do on 16:
it needs 18. The demo, replication and PgBouncer tests were not run on it.

Not covered: a pin store outage, and a crash between commit and pin update (the
killed-proxy case is in `test/proxy`). Workers pause between statements, because
a tenant that never pauses never reaches a moment where a pin can be released.
