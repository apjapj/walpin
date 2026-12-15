package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/drift"
)

// driftCmd is "walpin drift": compare the schemas of the two clusters. It only
// reads. Exit 1 when they differ, 2 when it could not look.
func driftCmd(args []string) int {
	fs := flag.NewFlagSet("drift", flag.ExitOnError)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	asJSON := fs.Bool("json", false, "print the differences as JSON")
	fs.Parse(args)
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if *blue == "" || *green == "" {
		fmt.Fprintln(os.Stderr, "usage: walpin drift -blue DSN -green DSN [-json]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var conns [2]*pgx.Conn
	for i, c := range []struct{ name, dsn string }{{"blue", *blue}, {"green", *green}} {
		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			// The message may echo the connection string's parts; say only that it failed.
			fmt.Fprintf(os.Stderr, "walpin drift: cannot connect to %s (check host, port, user and password)\n", c.name)
			return 2
		}
		defer conn.Close(ctx)
		conns[i] = conn
	}
	diffs, err := drift.Compare(ctx, conns[0], conns[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin drift:", err)
		return 2
	}
	if *asJSON {
		if diffs == nil {
			diffs = []drift.Diff{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.Encode(map[string]any{"drift": len(diffs) > 0, "differences": diffs})
	} else {
		for _, d := range diffs {
			fmt.Println(d)
		}
		if len(diffs) == 0 {
			fmt.Println("no drift: tables, columns, indexes, constraints, sequences and enums match")
		} else {
			fmt.Printf("\n%d differences: apply the same DDL to both clusters\n", len(diffs))
		}
	}
	if len(diffs) > 0 {
		return 1
	}
	return 0
}
