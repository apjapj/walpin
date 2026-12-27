package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"time"

	"github.com/apjapj/walpin/internal/pin"
	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/pin/sqlite"
)

// writeStoreMetrics adds the store's own call metrics, if it keeps any.
func writeStoreMetrics(w io.Writer, s pinStore) {
	if m, ok := s.(interface{ WriteMetrics(io.Writer) }); ok {
		m.WriteMetrics(w)
	}
}

type pinStore interface {
	pin.Store
	pin.Inspector
	Close() error
}

// storeFlags says where the pins are: a SQLite file or a PostgreSQL database.
type storeFlags struct {
	path, dsn *string
	timeout   *time.Duration
	flushers  *int
	direct    *int
	begins    *int
	pool      *int
	skew      *time.Duration
}

func addStoreFlags(fs *flag.FlagSet) storeFlags {
	return storeFlags{
		path: fs.String("store", envOr("WALPIN_STORE", ""), "path of the SQLite pin store (env WALPIN_STORE)"),
		// No default from the environment: usage output would print it.
		dsn:      fs.String("store-dsn", "", "connection string of a PostgreSQL pin store, instead of -store (env WALPIN_STORE_DSN)"),
		timeout:  fs.Duration("store-timeout", postgres.DefaultTimeout, "longest one call to a PostgreSQL pin store may take"),
		flushers: fs.Int("store-complete-flushers", postgres.DefaultCompleteFlushers, "how many batches of end-of-transaction records a PostgreSQL pin store writes at once; 0 writes each on its own"),
		begins:   fs.Int("store-begin-flushers", postgres.DefaultBeginFlushers, "how many batches of start-of-transaction records a PostgreSQL pin store writes at once; 0 writes each on its own"),
		direct:   fs.Int("store-direct-calls", -1, "how many start and how many end records a PostgreSQL pin store may write as single statements at once before batching; -1 follows the pool size, 0 batches everything"),
		pool:     fs.Int("store-pool", 32, "most connections a PostgreSQL pin store opens (a pool_max_conns in the connection string wins)"),
		skew:     fs.Duration("store-max-clock-skew", postgres.DefaultMaxClockSkew, "how far this host's clock may be from the PostgreSQL pin store server's: refuse to start beyond it, log it later; 0 turns the check off"),
	}
}

// check reads the environment and requires exactly one of the two.
func (f storeFlags) check() error {
	if *f.dsn == "" {
		*f.dsn = os.Getenv("WALPIN_STORE_DSN")
	}
	if (*f.path == "") == (*f.dsn == "") {
		return errors.New("give exactly one of -store (WALPIN_STORE) and -store-dsn (WALPIN_STORE_DSN)")
	}
	if *f.timeout <= 0 {
		return errors.New("-store-timeout must be positive")
	}
	if *f.flushers < 0 || *f.begins < 0 {
		return errors.New("-store-complete-flushers and -store-begin-flushers must not be negative")
	}
	if *f.skew < 0 {
		return errors.New("-store-max-clock-skew must not be negative")
	}
	if *f.pool <= 0 {
		return errors.New("-store-pool must be positive")
	}
	return nil
}

func (f storeFlags) open(ctx context.Context, minHold time.Duration, more ...postgres.Option) (pinStore, error) {
	if *f.dsn != "" {
		s, err := postgres.Open(ctx, *f.dsn, minHold, nil, append(more, postgres.WithTimeout(*f.timeout), postgres.WithCompleteFlushers(*f.flushers), postgres.WithBeginFlushers(*f.begins), postgres.WithDirectCalls(*f.direct), postgres.WithPoolSize(*f.pool), postgres.WithMaxClockSkew(*f.skew))...)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	s, err := sqlite.Open(ctx, *f.path, minHold, nil)
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (f storeFlags) create(ctx context.Context) error {
	if *f.dsn != "" {
		ctx, cancel := context.WithTimeout(ctx, *f.timeout)
		defer cancel()
		return postgres.Init(ctx, *f.dsn)
	}
	return sqlite.Init(ctx, *f.path)
}
