package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestShippedMigrationsAreConsistent(t *testing.T) {
	if err := checkMigrations(schemaVersion, migrations); err != nil {
		t.Fatal(err)
	}
}

func TestUpgrade(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pins")
	if err := Init(ctx, path); err != nil {
		t.Fatal(err)
	}
	version := func() int {
		have, _, err := SchemaVersion(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		return have
	}
	migs := []migration{
		{To: schemaVersion + 1, Name: "notes table", SQL: "CREATE TABLE notes (id INTEGER)"},
		{To: schemaVersion + 2, Name: "broken", SQL: "CREATE TABLE more (id INTEGER); SELECT nothing FROM nowhere"},
	}
	if from, steps, err := Upgrade(ctx, path, false); err != nil || from != schemaVersion || len(steps) != 0 {
		t.Fatalf("current store: from %d steps %v err %v", from, steps, err)
	}
	if _, steps, err := upgrade(ctx, path, schemaVersion+1, migs[:1], true); err != nil || len(steps) != 1 || version() != schemaVersion {
		t.Fatalf("dry run: steps %v err %v version %d", steps, err, version())
	}
	// Both steps or neither: the broken second step undoes the first.
	if _, _, err := upgrade(ctx, path, schemaVersion+2, migs, false); err == nil || !strings.Contains(err.Error(), "(broken)") || version() != schemaVersion {
		t.Fatalf("failing step: err %v version %d", err, version())
	}
	if _, steps, err := upgrade(ctx, path, schemaVersion+1, migs[:1], false); err != nil || len(steps) != 1 || version() != schemaVersion+1 {
		t.Fatalf("upgrade: steps %v err %v version %d", steps, err, version())
	}
	if _, steps, err := upgrade(ctx, path, schemaVersion+1, migs[:1], false); err != nil || len(steps) != 0 {
		t.Fatalf("second upgrade: steps %v err %v", steps, err)
	}
	// This walpin on the upgraded file: refused by name, both ways.
	if _, err := Open(ctx, path, 0, nil); !errors.Is(err, ErrStoreNewer) {
		t.Fatalf("Open on a newer store: %v", err)
	}
	if _, _, err := Upgrade(ctx, path, false); !errors.Is(err, ErrStoreNewer) {
		t.Fatalf("Upgrade of a newer store: %v", err)
	}
}
