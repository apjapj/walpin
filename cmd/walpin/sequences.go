package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/check"
)

// sequencesCmd is "walpin sequences": print the SQL that keeps the two
// clusters' sequences from handing out the same numbers. It only reads; the
// operator runs the SQL. Exit 0 with or without statements, 2 when it could
// not look.
func sequencesCmd(args []string) int {
	fs := flag.NewFlagSet("sequences", flag.ExitOnError)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	gap := fs.Int64("gap", 100000, "start this far above the highest number either cluster has handed out; it must cover what is handed out before the SQL is applied")
	fs.Parse(args)
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if *blue == "" || *green == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: walpin sequences -blue DSN -green DSN [-gap N]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var conns [2]*pgx.Conn
	for i, c := range []struct{ name, dsn string }{{"blue", *blue}, {"green", *green}} {
		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			fmt.Fprintf(os.Stderr, "walpin sequences: cannot connect to %s (check host, port, user and password)\n", c.name)
			return 2
		}
		defer conn.Close(ctx)
		conns[i] = conn
	}
	p, err := check.PlanSequences(ctx, conns[0], conns[1], *gap)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin sequences:", err)
		return 2
	}
	printSequencePlan(os.Stdout, p, *gap)
	return 0
}

func printSequencePlan(w io.Writer, p check.SequencePlan, gap int64) {
	for _, n := range p.Fine {
		fmt.Fprintf(w, "-- fine as it is: %s\n", n)
	}
	for _, n := range p.Skipped {
		fmt.Fprintf(w, "-- NOT planned, decide by hand: %s\n", n)
	}
	if len(p.Blue) == 0 {
		fmt.Fprintln(w, "-- nothing to change")
		return
	}
	fmt.Fprintf(w, "-- Both clusters step by 2: blue hands out odd numbers, green even ones, from %d above the\n", gap)
	fmt.Fprintln(w, "-- highest number used so far. Run each part on its cluster, blue first, then walpin check.")
	fmt.Fprintln(w, "\n-- On blue:")
	for _, s := range p.Blue {
		fmt.Fprintln(w, s)
	}
	fmt.Fprintln(w, "\n-- On green:")
	for _, s := range p.Green {
		fmt.Fprintln(w, s)
	}
}
