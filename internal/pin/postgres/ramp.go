package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrRampPaused means the ramp is paused and was not changed.
var ErrRampPaused = errors.New("the ramp is paused")

// ErrNoRamp means no ramp has been set in the store.
var ErrNoRamp = errors.New("no ramp is set in the pin store")

// RampState is the ramp all proxies and the runner of one store follow.
type RampState struct {
	// Version grows by one with every change, pauses included.
	Version int64
	// Config is the ramp in the format of a ramp file (package ramp).
	Config string
	// Paused stops the runner's drains and refuses changes until resumed.
	Paused bool
	Reason string
	By     string
	At     time.Time
}

// RampEvent is one line of the ramp's history.
type RampEvent struct {
	Version int64
	At      time.Time
	By      string
	Action  string // set, pause, resume
	Config  string
	Note    string
}

// The ramp's tables are not part of the schema version: a store made before
// 0.43.0 gets them the first time a ramp is set, and older proxies sharing the
// store do not notice them.
const rampSchema = `
CREATE TABLE IF NOT EXISTS walpin_store.ramp (
	one     boolean PRIMARY KEY DEFAULT true CHECK (one),
	version bigint NOT NULL,
	config  text NOT NULL,
	paused  boolean NOT NULL DEFAULT false,
	reason  text NOT NULL DEFAULT '',
	set_by  text NOT NULL,
	set_at  bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS walpin_store.ramp_log (
	version bigint NOT NULL,
	at      bigint NOT NULL,
	by      text NOT NULL,
	action  text NOT NULL,
	config  text NOT NULL,
	note    text NOT NULL
);`

// rampLock keeps two sessions from creating the tables at once.
const rampLock = "SELECT pg_advisory_xact_lock(hashtext('walpin_store.ramp'))"

func missingTable(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42P01"
}

// RampGet returns the ramp; ok is false if none has been set.
func (s *Store) RampGet(ctx context.Context) (st RampState, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var at int64
	err = s.pool.QueryRow(ctx, "SELECT version, config, paused, reason, set_by, set_at FROM walpin_store.ramp").
		Scan(&st.Version, &st.Config, &st.Paused, &st.Reason, &st.By, &at)
	switch {
	case errors.Is(err, pgx.ErrNoRows), missingTable(err):
		return RampState{}, false, nil
	case err != nil:
		return RampState{}, false, fmt.Errorf("pin store: %w", err)
	}
	st.At = time.Unix(0, at)
	return st, true, nil
}

// RampSet replaces the ramp with config, which the caller has checked, and
// returns its new version. A paused ramp is not changed unless force is set;
// force leaves it paused.
func (s *Store) RampSet(ctx context.Context, config, by, note string, force bool) (version int64, err error) {
	err = s.write(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, rampLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, rampSchema); err != nil {
			return err
		}
		var paused bool
		err := tx.QueryRow(ctx, "SELECT version, paused FROM walpin_store.ramp FOR UPDATE").Scan(&version, &paused)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if paused && !force {
			return ErrRampPaused
		}
		version++
		now := s.now().UnixNano()
		if _, err := tx.Exec(ctx, "INSERT INTO walpin_store.ramp (version, config, set_by, set_at) VALUES ($1, $2, $3, $4)"+
			" ON CONFLICT (one) DO UPDATE SET version = excluded.version, config = excluded.config, set_by = excluded.set_by, set_at = excluded.set_at",
			version, config, by, now); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO walpin_store.ramp_log VALUES ($1, $2, $3, 'set', $4, $5)", version, now, by, config, note)
		return err
	})
	if errors.Is(err, ErrRampPaused) {
		return 0, ErrRampPaused
	}
	return version, err
}

// RampPause pauses the ramp, or resumes it. Pausing a paused ramp keeps the
// first reason and changes nothing; changed says whether this call did it.
func (s *Store) RampPause(ctx context.Context, pause bool, reason, by string) (changed bool, err error) {
	err = s.write(ctx, func(tx pgx.Tx) error {
		changed = false
		var version int64
		var paused bool
		var config string
		err := tx.QueryRow(ctx, "SELECT version, paused, config FROM walpin_store.ramp FOR UPDATE").Scan(&version, &paused, &config)
		if errors.Is(err, pgx.ErrNoRows) || missingTable(err) {
			return ErrNoRamp
		}
		if err != nil || paused == pause {
			return err
		}
		version++
		now := s.now().UnixNano()
		action := "resume"
		if pause {
			action = "pause"
		} else {
			reason = ""
		}
		if _, err := tx.Exec(ctx, "UPDATE walpin_store.ramp SET version = $1, paused = $2, reason = $3, set_by = $4, set_at = $5",
			version, pause, reason, by, now); err != nil {
			return err
		}
		changed = true
		_, err = tx.Exec(ctx, "INSERT INTO walpin_store.ramp_log VALUES ($1, $2, $3, $4, $5, $6)", version, now, by, action, config, reason)
		return err
	})
	if errors.Is(err, ErrNoRamp) {
		return false, ErrNoRamp
	}
	return changed && err == nil, err
}

// RampHistory returns the last n changes, newest first.
func (s *Store) RampHistory(ctx context.Context, n int) (out []RampEvent, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.pool.Query(ctx, "SELECT version, at, by, action, config, note FROM walpin_store.ramp_log ORDER BY version DESC LIMIT $1", n)
	if missingTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pin store: %w", err)
	}
	var at int64
	var e RampEvent
	_, err = pgx.ForEachRow(rows, []any{&e.Version, &at, &e.By, &e.Action, &e.Config, &e.Note}, func() error {
		e.At = time.Unix(0, at)
		out = append(out, e)
		return nil
	})
	if missingTable(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("pin store: %w", err)
	}
	return out, nil
}
