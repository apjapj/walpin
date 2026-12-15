// Go database/sql with pgx's stdlib driver through the walpin proxy, while the
// tenant moves between clusters (test plan T1.2). Part of the walpin module: pgx
// is already a dependency, so nothing new is pulled in.
// Each check opens its own connections, so one failure does not hide the next.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const dsn = "host=127.0.0.1 port=6432 dbname=acme user=postgres sslmode=disable"

const upsert = "INSERT INTO items (tenant, k, v) VALUES ('acme', $1, $2)" +
	" ON CONFLICT (tenant, k) DO UPDATE SET v = excluded.v"

var failed int

func check(name string, f func() error) {
	if err := f(); err != nil {
		failed++
		fmt.Println("FAIL  " + name + ": " + strings.ReplaceAll(err.Error(), "\n", " "))
		return
	}
	fmt.Println("ok    " + name)
}

func expect(got, want any) error {
	if fmt.Sprint(got) != fmt.Sprint(want) {
		return fmt.Errorf("got %v, want %v", got, want)
	}
	return nil
}

func open() (*sql.DB, error) { return sql.Open("pgx", dsn) }

func value(q interface {
	QueryRow(string, ...any) *sql.Row
}, k string) (v int, err error) {
	err = q.QueryRow("SELECT v FROM items WHERE tenant = 'acme' AND k = $1", k).Scan(&v)
	return
}

// moving repeats prepared statements on one connection with pauses that let the
// pin go and the ramp move, so both clusters are used.
func moving() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	w, err := c.PrepareContext(ctx, upsert)
	if err != nil {
		return err
	}
	r, err := c.PrepareContext(ctx, "SELECT v, host(inet_server_addr()) FROM items WHERE tenant = 'acme' AND k = $1")
	if err != nil {
		return err
	}
	servers := map[string]bool{}
	for i := 0; i < 80; i++ {
		if _, err := w.Exec("pgxstd-repeat", i); err != nil {
			return err
		}
		var v int
		var host string
		if err := r.QueryRow("pgxstd-repeat").Scan(&v, &host); err != nil {
			return err
		}
		if err := expect(v, i); err != nil {
			return err
		}
		servers[host] = true
		if i%10 == 9 {
			time.Sleep(1500 * time.Millisecond)
		}
	}
	return expect(len(servers), 2)
}

func transactions() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	for i, end := range []string{"COMMIT", "ROLLBACK"} {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(upsert, "pgxstd-tx", i+1); err != nil {
			return err
		}
		if _, err := tx.Exec(end); err != nil {
			return err
		}
		tx.Rollback()
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for _, s := range []string{"INSERT INTO items (tenant, k, v) VALUES ('acme', 'pgxstd-tx', 3) ON CONFLICT (tenant, k) DO UPDATE SET v = 3",
		"SAVEPOINT s", "UPDATE items SET v = 4 WHERE tenant = 'acme' AND k = 'pgxstd-tx'", "ROLLBACK TO SAVEPOINT s"} {
		if _, err := tx.Exec(s); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	v, err := value(db, "pgxstd-tx")
	if err != nil {
		return err
	}
	return expect(v, 3)
}

func errorThenReuse() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	var pe *pgconn.PgError
	if _, err := tx.Exec("SELECT 1/0"); !errors.As(err, &pe) || pe.Code != "22012" {
		return fmt.Errorf("want division by zero, got %v", err)
	}
	if err := tx.Rollback(); err != nil {
		return err
	}
	var one int
	if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
		return err
	}
	return expect(one, 1)
}

// copyIn uses pgx's CopyFrom on the connection under database/sql.
func copyIn() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "DELETE FROM items WHERE tenant = 'acme' AND k LIKE 'pgxstd-copy-%'"); err != nil {
		return err
	}
	rows := make([][]any, 50)
	for i := range rows {
		rows[i] = []any{"acme", fmt.Sprint("pgxstd-copy-", i), i}
	}
	err = c.Raw(func(driverConn any) error {
		pc := driverConn.(*stdlib.Conn).Conn()
		n, err := pc.CopyFrom(ctx, pgx.Identifier{"items"}, []string{"tenant", "k", "v"}, pgx.CopyFromRows(rows))
		if err == nil {
			err = expect(n, 50)
		}
		return err
	})
	if err != nil {
		return err
	}
	var n int
	if err := c.QueryRowContext(ctx, "SELECT count(*) FROM items WHERE tenant = 'acme' AND k LIKE 'pgxstd-copy-%'").Scan(&n); err != nil {
		return err
	}
	return expect(n, 50)
}

func cancel() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	ctx, stop := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer stop()
	start := time.Now()
	_, err = db.ExecContext(ctx, "SELECT pg_sleep(10)")
	if err == nil || time.Since(start) > 5*time.Second {
		return fmt.Errorf("not cancelled: %v after %v", err, time.Since(start))
	}
	var one int
	if err := db.QueryRow("SELECT 1").Scan(&one); err != nil {
		return err
	}
	return expect(one, 1)
}

func eightConnections() error {
	db, err := open()
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(8)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			k := fmt.Sprint("pgxstd-par-", n)
			for i := 0; i < 25; i++ {
				tx, err := db.Begin()
				if err == nil {
					if _, err = tx.Exec(upsert, k, i); err == nil {
						err = tx.Commit()
					} else {
						tx.Rollback()
					}
				}
				if err != nil {
					errs <- err
					return
				}
				v, err := value(db, k)
				if err == nil {
					err = expect(v, i)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}(n)
	}
	wg.Wait()
	close(errs)
	return <-errs
}

func main() {
	check("prepared statements across a moving tenant", moving)
	check("transaction commit, rollback and savepoint", transactions)
	check("error in a transaction, then the connection is reused", errorThenReuse)
	check("COPY in", copyIn)
	check("cancel by context, then the connection works", cancel)
	check("eight connections, each reading its own writes", eightConnections)
	if failed == 0 {
		fmt.Println("all checks passed")
		return
	}
	fmt.Println(failed, "checks failed")
	os.Exit(1)
}
