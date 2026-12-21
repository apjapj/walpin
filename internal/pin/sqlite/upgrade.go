package sqlite

import (
	"context"
	"errors"
	"fmt"
)

// A migration takes the file's schema from the version before To to To. The
// rules are those of the PostgreSQL store (internal/pin/postgres/upgrade.go):
// only add, never edit a step that has shipped.
type migration struct {
	To   int
	Name string
	SQL  string
}

// firstVersion is the oldest schema that can be upgraded: version 1 files were
// never released with an upgrade path.
const firstVersion = 2

// migrations lists every step from firstVersion on, in order. It is empty:
// the first schema change adds its step here and raises schemaVersion.
var migrations = []migration{}

// ErrStoreNewer means the file's schema is from a later walpin.
var ErrStoreNewer = errors.New("the pin store's schema is newer than this walpin")

// UpgradeStep is one migration that Upgrade ran, or would run.
type UpgradeStep struct {
	To   int
	Name string
}

// SchemaVersion returns the file's schema version and the one this walpin wants.
func SchemaVersion(ctx context.Context, path string) (have, want int, err error) {
	db, err := open(path, "ro")
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, "SELECT version FROM meta").Scan(&have); err != nil {
		return 0, 0, fmt.Errorf("pin store %s: %w", path, err)
	}
	return have, schemaVersion, nil
}

// Upgrade brings the file's schema to this walpin's version, all steps in one
// transaction, and returns the steps it ran; with dryRun it changes nothing.
// Stop the proxy and the runner first: they share the file.
func Upgrade(ctx context.Context, path string, dryRun bool) (from int, steps []UpgradeStep, err error) {
	return upgrade(ctx, path, schemaVersion, migrations, dryRun)
}

func upgrade(ctx context.Context, path string, target int, migs []migration, dryRun bool) (from int, steps []UpgradeStep, err error) {
	if err := checkMigrations(target, migs); err != nil {
		return 0, nil, err
	}
	db, err := open(path, "rw")
	if err != nil {
		return 0, nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("pin store %s: %w", path, err)
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, "SELECT version FROM meta").Scan(&from); err != nil {
		return 0, nil, fmt.Errorf("pin store %s: %w", path, err)
	}
	if from > target {
		return from, nil, fmt.Errorf("%w: %s has version %d, this walpin wants %d; upgrade walpin, not the store", ErrStoreNewer, path, from, target)
	}
	if from < firstVersion {
		return from, nil, fmt.Errorf("pin store %s has schema version %d: too old to upgrade, create a new store with walpin init", path, from)
	}
	for _, m := range migs {
		if m.To <= from {
			continue
		}
		steps = append(steps, UpgradeStep{m.To, m.Name})
		if dryRun {
			continue
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			return from, nil, fmt.Errorf("pin store %s: migration to version %d (%s): %w", path, m.To, m.Name, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE meta SET version = ?", m.To); err != nil {
			return from, nil, fmt.Errorf("pin store %s: %w", path, err)
		}
	}
	if dryRun || len(steps) == 0 {
		return from, steps, nil
	}
	if err := tx.Commit(); err != nil {
		return from, nil, fmt.Errorf("pin store %s: %w", path, err)
	}
	return from, steps, nil
}

func checkMigrations(target int, migs []migration) error {
	next := firstVersion + 1
	for _, m := range migs {
		if m.To != next {
			return fmt.Errorf("pin store: migrations are out of order: found a step to version %d where %d was expected", m.To, next)
		}
		if m.SQL == "" || m.Name == "" {
			return fmt.Errorf("pin store: the migration to version %d has no name or no SQL", m.To)
		}
		next++
	}
	if next-1 != target {
		return fmt.Errorf("pin store: the migrations end at version %d, but this walpin wants %d", next-1, target)
	}
	return nil
}
