package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	walpin "github.com/apjapj/walpin"
	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/pin/sqlite"
)

// storeCmd is "walpin store version|upgrade": the pin store's schema.
//
// Exit status of "version": 0 current, 3 the store needs "walpin store
// upgrade", 4 the store is newer than this walpin, 1 it could not be read.
func storeCmd(args []string) int { return storeMain(args, os.Stdout, os.Stderr) }

func storeMain(args []string, out, errw io.Writer) int {
	usage := func() int {
		fmt.Fprintln(errw, "usage: walpin store version (-store PATH | -store-dsn DSN) | walpin store upgrade [-dry-run] (-store PATH | -store-dsn DSN)")
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	verb := args[0]
	if verb != "version" && verb != "upgrade" {
		return usage()
	}
	fs := flag.NewFlagSet("store "+verb, flag.ContinueOnError)
	fs.SetOutput(errw)
	path := fs.String("store", envOr("WALPIN_STORE", ""), "path of the SQLite pin store (env WALPIN_STORE)")
	dsn := fs.String("store-dsn", "", "connection string of a PostgreSQL pin store, instead of -store (env WALPIN_STORE_DSN)")
	timeout := fs.Duration("store-timeout", postgres.DefaultTimeout*6, "longest the command may take")
	dry := false
	if verb == "upgrade" {
		fs.BoolVar(&dry, "dry-run", false, "list the steps, change nothing")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if *dsn == "" {
		*dsn = os.Getenv("WALPIN_STORE_DSN")
	}
	if (*path == "") == (*dsn == "") || fs.NArg() != 0 {
		fmt.Fprintf(errw, "walpin store %s: give exactly one of -store (WALPIN_STORE) and -store-dsn (WALPIN_STORE_DSN)\n", verb)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if verb == "version" {
		var have, want int
		var err error
		if *dsn != "" {
			have, want, err = postgres.SchemaVersion(ctx, *dsn)
		} else {
			have, want, err = sqlite.SchemaVersion(ctx, *path)
		}
		switch {
		case err != nil:
			fmt.Fprintf(errw, "walpin store version: %v\n", err)
			return 1
		case have < want:
			fmt.Fprintf(out, "pin store schema version %d; walpin %s wants %d: run walpin store upgrade\n", have, walpin.Version, want)
			return 3
		case have > want:
			fmt.Fprintf(out, "pin store schema version %d; walpin %s wants %d: this walpin is too old for the store\n", have, walpin.Version, want)
			return 4
		}
		fmt.Fprintf(out, "pin store schema version %d; walpin %s wants %d: nothing to do\n", have, walpin.Version, want)
		return 0
	}

	type step struct {
		to   int
		name string
	}
	var from int
	var steps []step
	var err error
	if *dsn != "" {
		var s []postgres.UpgradeStep
		from, s, err = postgres.Upgrade(ctx, *dsn, dry)
		for _, x := range s {
			steps = append(steps, step{x.To, x.Name})
		}
	} else {
		var s []sqlite.UpgradeStep
		from, s, err = sqlite.Upgrade(ctx, *path, dry)
		for _, x := range s {
			steps = append(steps, step{x.To, x.Name})
		}
	}
	did := "ran"
	if dry {
		did = "would run"
	}
	for _, s := range steps {
		fmt.Fprintf(out, "%s: to version %d: %s\n", did, s.to, s.name)
	}
	if err != nil {
		fmt.Fprintf(errw, "walpin store upgrade: %v\n", err)
		if errors.Is(err, postgres.ErrStoreNewer) || errors.Is(err, sqlite.ErrStoreNewer) {
			return 4
		}
		return 1
	}
	if len(steps) == 0 {
		fmt.Fprintf(out, "pin store schema version %d: nothing to do\n", from)
	} else if !dry {
		fmt.Fprintf(out, "pin store upgraded from schema version %d to %d\n", from, steps[len(steps)-1].to)
	}
	return 0
}
