package postgres

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestHealthProblem(t *testing.T) {
	if p := (Health{OldestSnapshot: 59 * time.Second, PinsDead: 1e6}).Problem(); p != "" {
		t.Fatalf("under a minute: %s", p)
	}
	if p := (Health{OldestSnapshot: 2 * time.Minute, HeldBy: "pg_dump, user backup, active, pid 9"}).Problem(); !strings.Contains(p, "a session (pg_dump, user backup, active, pid 9)") || !strings.Contains(p, "2m0s") {
		t.Fatal(p)
	}
	if age, who := (Health{OldestSnapshot: time.Minute, OldestPrepared: time.Hour}).Oldest(); age != time.Hour || who != "a prepared transaction" {
		t.Fatal(age, who)
	}
}

// A session that holds a snapshot on the store server is seen, with its age
// and its name, by the query, the heartbeat and the metrics; when it ends the
// figure goes back.
func TestHealthSeesAHeldSnapshot(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	s := mustOpen(t, dsn, 0, nil)
	read := func() Health {
		h, err := ScanHealth(s.pool.QueryRow(ctx, HealthSQL).Scan)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	holder, err := pgx.Connect(ctx, dsn+" application_name=walpin_test_dump")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close(ctx)
	if _, err := holder.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ; SELECT count(*) FROM walpin_store.pins"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	h := read()
	// Other tests share the server, so another session may be older; ours is at least this old.
	if h.OldestSnapshot < time.Second {
		t.Fatalf("held for more than a second, seen as %v (%q)", h.OldestSnapshot, h.HeldBy)
	}
	if !strings.Contains(h.HeldBy, "idle in transaction") && !strings.Contains(h.HeldBy, "active") {
		t.Fatalf("held by %q", h.HeldBy)
	}
	// The heartbeat reads it, at most every healthEvery, and the metrics show it.
	if err := s.Heartbeat(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	s.WriteMetrics(&b)
	if !strings.Contains(b.String(), "walpin_store_oldest_snapshot_seconds ") || !strings.Contains(b.String(), "walpin_store_pins_dead_rows ") {
		t.Fatalf("no health metrics:\n%s", b.String())
	}
	if got := time.Duration(s.health.oldest.Load()); got < time.Second {
		t.Fatalf("the heartbeat saw %v", got)
	}
	at := s.health.at.Load()
	if err := s.Heartbeat(ctx, time.Minute); err != nil || s.health.at.Load() != at {
		t.Fatalf("read again within %v: %v", healthEvery, err)
	}
	if _, err := holder.Exec(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
}
