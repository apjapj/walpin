# Design: noticing a restored SQLite pin store

Status: proposal, not built. Written 22 December 2026 for walpin 0.44.0.

## The problem

The pins say which tenants must stay on one cluster until replication has caught up. An old copy of the SQLite store file
has old pins. If it is put back while writes are still on their way from one cluster to the other, walpin sends reads to a
cluster that does not have them yet. The loadlab rig `walpin-store-backup`, case `sqlite-restore-held`, shows it: about
7,000 stale reads in each run, on PostgreSQL 16, 18 and 19 (18 December). Today the only protection is a line in
`pin-store.md`: do not restore an old copy.

The PostgreSQL store has a check for the same mistake: its system identifier and timeline are recorded on both clusters,
and a store with another identifier or an older timeline is refused. SQLite has neither.

## Why a number in the file is not enough

A number written at `walpin init` (an "epoch") is restored with the file, so the restored file looks exactly like the one it
replaced. Raising the number each time the file is opened fails the same way: a copy made during the current run and
restored after a restart has the number the clusters expect.

What tells an old copy from the live file is something that moves while the store is in use and is also kept where a
restore of the file does not reach: on the clusters.

## Proposal

1. `walpin init` writes a random identifier into the file, and a counter (the "beat") starting at 1.
2. The runner raises the beat every second while it runs, and once more when it stops cleanly: first in the file, then on
   blue and on green, in the table the PostgreSQL store's record already uses. In normal running the file is therefore
   never behind the clusters.
3. At start, the proxy and the runner read the beat from the file and from both clusters.
   - File at or ahead of both clusters: the file is the live one. Go on.
   - File behind either cluster, or another identifier: the file is an old copy. Its pins cannot be trusted.
4. An old copy is treated the way a failover of the PostgreSQL store is treated, which is tested: nothing starts, no pin is
   released and nothing drains until each cluster has confirmed everything the other held. After that no pin is needed for
   anything written before, and the file is given a beat ahead of the clusters. The runner logs it, and
   `walpin_runner_held_seconds` and the alert `WalpinMigrationHeld` cover a hold that does not end.
5. `walpin check` and `walpin status` show the three beats.

## What it costs

- One small update on each cluster every second from the runner. It replicates like any other row unless the table is kept
  out of the publication, which it must be.
- After a restore, a hold until replication has caught up: seconds on a healthy pair, for as long as it takes on a broken
  one. That is the point.
- The SQLite store then needs the guard schema on both clusters, as the PostgreSQL store does. Today it works without.
  Existing SQLite set-ups would have to install it, or the check stays off for them and `walpin check` says so.

## What it does not cover

- A copy restored within one beat (a second) of being made, after the runner was killed rather than stopped. The pins of
  that second are lost.
- A restore while no runner had run since `init`.
- Both clusters restored as well, to before the last beat.

## Tests it needs before release

- The rig case `sqlite-restore-held` must go from about 7,000 stale reads to none, on PostgreSQL 16, 18 and 19.
- A restore with replication broken: the hold must not end, and must be visible.
- Runner killed mid-beat, file ahead of the clusters: must start without a hold.
- A SQLite store from 0.44 opened by the new version, with and without the guard schema.

## Recommendation

Not in 0.44.0. It changes what a SQLite set-up needs on the clusters, and it uses the failover path in a new place. Build it
as 0.45.0 with the rig above.
