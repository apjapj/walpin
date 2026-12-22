package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// A migration takes the store's schema from the version before To to To.
//
// Rules for writing one, so that proxies of two walpin versions can share a
// store while they are being replaced:
//
//   - Only add: new tables, new columns with defaults, new indexes. The proxies
//     of the walpin version before must keep working on the upgraded schema,
//     because the store is upgraded first and the proxies after. (Version 2
//     drops a constraint, which the older proxies do not rely on, and stops
//     the older runner on purpose.)
//   - Removing or renaming waits for a later version: first ship code that no
//     longer uses the thing, then drop it.
//   - One transaction per migration; anything that cannot run in a transaction
//     (CREATE INDEX CONCURRENTLY) is its own migration with NoTx set.
//   - Never edit a migration that has shipped; add another.
type migration struct {
	To   int
	Name string
	SQL  string
	// NoTx runs SQL outside a transaction; the version is then set in a second
	// statement, so the SQL must be safe to run twice.
	NoTx bool
}

// migrations lists every step from version 1 on, in order.
var migrations = []migration{{
	To:   2,
	Name: "advisory locks instead of row locks between Begin and Release",
	// The foreign key goes because checking it takes the row lock this version
	// does away with. Proxies of 0.43 keep working: their Begin locks the pin
	// itself. A runner of 0.43 is refused by the guard, see interlock.go.
	// Dropping the key needs both tables for an instant; rather than queue
	// behind a long transaction with every Begin behind it, give up and say so.
	SQL: `SET LOCAL lock_timeout = '5s';
DO $$ DECLARE r record; BEGIN
	FOR r IN SELECT conname FROM pg_constraint WHERE contype = 'f' AND conrelid = 'walpin_store.txns'::regclass LOOP
		EXECUTE format('ALTER TABLE walpin_store.txns DROP CONSTRAINT %I', r.conname);
	END LOOP;
END $$;` + interlockGuard,
}, {
	To:   3,
	Name: "in-flight records and positions in rotating tables; a transaction no longer updates its pin",
	SQL:  partsSchema,
}}

// ErrStoreNewer means the store's schema is from a later walpin.
var ErrStoreNewer = errors.New("the pin store's schema is newer than this walpin")

// UpgradeStep is one migration that Upgrade ran, or would run.
type UpgradeStep struct {
	To   int
	Name string
}

// SchemaVersion returns the store's schema version and the one this walpin wants.
func SchemaVersion(ctx context.Context, dsn string) (have, want int, err error) {
	pool, err := connect(ctx, dsn, 1)
	if err != nil {
		return 0, 0, err
	}
	defer pool.Close()
	if err := pool.QueryRow(ctx, "SELECT version FROM walpin_store.meta").Scan(&have); err != nil {
		return 0, 0, fmt.Errorf("pin store is not initialised or not reachable: %w", err)
	}
	return have, schemaVersion, nil
}

// Upgrade brings the store's schema to this walpin's version and returns the
// steps it ran. With dryRun it changes nothing and returns the steps it would
// run. It is safe to run twice and from two places at once. Proxies of the
// version before may stay running: see the rules above.
func Upgrade(ctx context.Context, dsn string, dryRun bool) (from int, steps []UpgradeStep, err error) {
	pool, err := connect(ctx, dsn, 1)
	if err != nil {
		return 0, nil, err
	}
	defer pool.Close()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("pin store: %w", err)
	}
	defer conn.Release()
	// A step that changes a table waits a few seconds for its lock and gives
	// up, so that it never queues in front of the proxies. On a busy store one
	// try may not find the gap: try again, from the step that failed.
	for try := 1; ; try++ {
		f, s, err := upgrade(ctx, conn.Conn(), schemaVersion, migrations, dryRun)
		if try == 1 {
			from = f
		}
		steps = append(steps, s...)
		var pe *pgconn.PgError
		if err == nil || try >= upgradeTries || !errors.As(err, &pe) || pe.Code != "55P03" {
			if err != nil && try > 1 {
				err = fmt.Errorf("%w (tried %d times)", err, try)
			}
			return from, steps, err
		}
		select {
		case <-ctx.Done():
			return from, steps, err
		case <-time.After(upgradePause):
		}
	}
}

// upgradeTries is how often Upgrade runs a step whose lock was not free
// (SQLSTATE 55P03), upgradePause the wait between two tries.
var (
	upgradeTries = 12
	upgradePause = time.Second
)

// upgradeLock keeps two upgrades from running at once; it is held by the
// session and released when Upgrade returns.
const upgradeLock = "SELECT pg_advisory_lock(hashtext('walpin_store.upgrade'))"

func upgrade(ctx context.Context, c *pgx.Conn, target int, migs []migration, dryRun bool) (from int, steps []UpgradeStep, err error) {
	if err := checkMigrations(target, migs); err != nil {
		return 0, nil, err
	}
	if _, err := c.Exec(ctx, upgradeLock); err != nil {
		return 0, nil, fmt.Errorf("pin store: %w", err)
	}
	defer c.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock_all()")
	if err := c.QueryRow(ctx, "SELECT version FROM walpin_store.meta").Scan(&from); err != nil {
		return 0, nil, fmt.Errorf("pin store is not initialised or not reachable: %w", err)
	}
	if from > target {
		return from, nil, fmt.Errorf("%w: it has version %d, this walpin wants %d; upgrade walpin, not the store", ErrStoreNewer, from, target)
	}
	for _, m := range migs {
		if m.To <= from {
			continue
		}
		steps = append(steps, UpgradeStep{m.To, m.Name})
		if dryRun {
			continue
		}
		set := func(q interface {
			Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
		}) error {
			_, err := q.Exec(ctx, "UPDATE walpin_store.meta SET version = $1 WHERE version = $2", m.To, m.To-1)
			return err
		}
		if m.NoTx {
			if _, err = c.Exec(ctx, m.SQL); err == nil {
				err = set(c)
			}
		} else {
			err = pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, m.SQL); err != nil {
					return err
				}
				return set(tx)
			})
		}
		if err != nil {
			return from, steps[:len(steps)-1], fmt.Errorf("pin store: migration to version %d (%s): %w", m.To, m.Name, err)
		}
	}
	return from, steps, nil
}

// checkMigrations refuses a list with a gap, a repeat or the wrong end: a
// mistake there would leave stores at a version nothing can upgrade.
func checkMigrations(target int, migs []migration) error {
	next := 2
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
