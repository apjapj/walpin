# Examples

Table, publication and subscription names match
[the replication test](../test/integration/replication.sh), which runs these
steps on two disposable PostgreSQL 18 containers. Connection strings assume that
test setup; add real authentication and TLS elsewhere.

## Bidirectional logical replication (PostgreSQL 16+)

On both clusters:

```sql
CREATE TABLE orders (id text PRIMARY KEY, tenant text NOT NULL);
CREATE PUBLICATION walpin FOR TABLE orders;
```

On green, copy existing rows and follow blue:

```sql
CREATE SUBSCRIPTION from_blue
  CONNECTION 'host=blue user=postgres dbname=postgres'
  PUBLICATION walpin WITH (origin = none, copy_data = true);
```

After the initial sync finishes, and before anything writes to green, on blue:

```sql
CREATE SUBSCRIPTION from_green
  CONNECTION 'host=green user=postgres dbname=postgres'
  PUBLICATION walpin WITH (origin = none, copy_data = false);
```

## Releasing a pin

On the owning cluster, after the transaction ends:

```sql
SELECT pg_current_wal_lsn();
```

On the same cluster, read how far the other side has confirmed:

```sql
SELECT confirmed_flush_lsn FROM pg_replication_slots WHERE slot_name = 'from_blue';
```

Use `from_green` when green owns the tenant.

## Watching replication health

```sql
SELECT subname, apply_error_count, sync_error_count FROM pg_stat_subscription_stats;

SELECT slot_name, active,
       pg_size_pretty(pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn)) AS retained_wal
FROM pg_replication_slots;
```

## Go

`release.Once` reads both positions through a `Positions` implementation and
releases what it can; [the demo](../test/demo/demo_test.go) implements one.

[internal/router/example_test.go](../internal/router/example_test.go) shows the
pin lifecycle and is run by `go test`. The packages are under `internal/`, so
they are not importable from other modules.
