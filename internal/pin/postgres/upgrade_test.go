package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestShippedMigrationsAreConsistent(t *testing.T) {
	if err := checkMigrations(schemaVersion, migrations); err != nil {
		t.Fatal(err)
	}
}

func TestCheckMigrations(t *testing.T) {
	ok := []migration{{To: 2, Name: "a", SQL: "x"}, {To: 3, Name: "b", SQL: "y"}}
	if err := checkMigrations(3, ok); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		target int
		migs   []migration
	}{
		"gap":       {3, []migration{{To: 3, Name: "b", SQL: "y"}}},
		"repeat":    {3, []migration{ok[0], ok[0]}},
		"short":     {4, ok},
		"long":      {2, ok},
		"no sql":    {2, []migration{{To: 2, Name: "a"}}},
		"no name":   {2, []migration{{To: 2, SQL: "x"}}},
		"nothing 2": {2, nil},
	} {
		if err := checkMigrations(c.target, c.migs); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The upgrade with made-up steps: a dry run changes nothing, a real run applies
// each step once, a second run does nothing, a failing step leaves the version
// where it was, and a store from a later walpin is refused.
func TestUpgrade(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	version := func() (v int) {
		if err := c.QueryRow(ctx, "SELECT version FROM walpin_store.meta").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	// The made-up steps start from version 1.
	if _, err := c.Exec(ctx, "UPDATE walpin_store.meta SET version = 1"); err != nil {
		t.Fatal(err)
	}
	migs := []migration{
		{To: 2, Name: "notes table", SQL: "CREATE TABLE walpin_store.notes (id int)"},
		{To: 3, Name: "notes index", SQL: "CREATE INDEX CONCURRENTLY IF NOT EXISTS notes_id ON walpin_store.notes (id)", NoTx: true},
		{To: 4, Name: "broken", SQL: "CREATE TABLE walpin_store.more (id int); SELECT 1/0"},
	}
	from, steps, err := upgrade(ctx, c, 3, migs[:2], true)
	if err != nil || from != 1 || len(steps) != 2 || version() != 1 {
		t.Fatalf("dry run: from %d steps %v err %v version %d", from, steps, err, version())
	}
	from, steps, err = upgrade(ctx, c, 3, migs[:2], false)
	if err != nil || from != 1 || len(steps) != 2 || steps[1].Name != "notes index" || version() != 3 {
		t.Fatalf("upgrade: from %d steps %v err %v version %d", from, steps, err, version())
	}
	if from, steps, err = upgrade(ctx, c, 3, migs[:2], false); err != nil || from != 3 || len(steps) != 0 {
		t.Fatalf("second upgrade: from %d steps %v err %v", from, steps, err)
	}
	// The failing step is rolled back whole: no table, no new version.
	if _, steps, err = upgrade(ctx, c, 4, migs, false); err == nil || !strings.Contains(err.Error(), "version 4 (broken)") || len(steps) != 0 || version() != 3 {
		t.Fatalf("failing step: steps %v err %v version %d", steps, err, version())
	}
	var n int
	if err := c.QueryRow(ctx, "SELECT count(*) FROM pg_tables WHERE schemaname = 'walpin_store' AND tablename = 'more'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the failed step left its table: %d %v", n, err)
	}
	if _, _, err = upgrade(ctx, c, 2, migs[:1], false); !errors.Is(err, ErrStoreNewer) {
		t.Fatalf("newer store: %v", err)
	}
	// This walpin on a store that a later one upgraded: refused at Open, by name.
	if _, err := c.Exec(ctx, "UPDATE walpin_store.meta SET version = $1", schemaVersion+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, dsn, 0, nil); !errors.Is(err, ErrStoreNewer) {
		t.Fatalf("Open on a newer store: %v", err)
	}
	if _, err := c.Exec(ctx, "UPDATE walpin_store.meta SET version = 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, dsn, 0, nil); err == nil || !strings.Contains(err.Error(), "walpin store upgrade") {
		t.Fatalf("Open on an older store: %v", err)
	}
}

func TestUpgradeOfACurrentStoreDoesNothing(t *testing.T) {
	ctx := context.Background()
	dsn := newStore(t)
	from, steps, err := Upgrade(ctx, dsn, false)
	if err != nil || from != schemaVersion || len(steps) != 0 {
		t.Fatalf("from %d steps %v err %v", from, steps, err)
	}
	have, want, err := SchemaVersion(ctx, dsn)
	if err != nil || have != want {
		t.Fatalf("version %d want %d err %v", have, want, err)
	}
}
