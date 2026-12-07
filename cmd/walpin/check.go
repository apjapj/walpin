package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/check"
	"github.com/apjapj/walpin/internal/pin"
)

// checkCmd is "walpin check": look at both clusters before relying on them.
func checkCmd(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	blue := fs.String("blue", "", "connection string for blue (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	blueSlot := fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription")
	greenSlot := fs.String("green-slot", "from_green", "slot on green used by blue's subscription")
	proxyRole := fs.String("proxy-role", "", "role the proxy connects as; checks what its clients could do to the guard")
	fs.Parse(args)
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if *blue == "" || *green == "" {
		fmt.Fprintln(os.Stderr, "usage: walpin check -blue DSN -green DSN [-blue-slot NAME] [-green-slot NAME] [-proxy-role NAME]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	worst := check.OK
	for _, c := range []struct {
		cl   pin.Cluster
		dsn  string
		slot string
	}{{pin.Blue, *blue, *blueSlot}, {pin.Green, *green, *greenSlot}} {
		conn, err := pgx.Connect(ctx, c.dsn)
		if err != nil {
			// The message may echo the connection string's parts; say only that it failed.
			fmt.Printf("%-5s FAIL     cannot connect (check host, port, user and password)\n", c.cl)
			worst = check.Fail
			continue
		}
		rs := check.Cluster(ctx, c.cl, conn, c.slot)
		if *proxyRole == "" {
			rs = append(rs, check.Result{Cluster: c.cl, Level: check.Warn, Message: "proxy role not checked (give -proxy-role)"})
		} else {
			rs = append(rs, check.ProxyRole(ctx, c.cl, conn, *proxyRole)...)
		}
		conn.Close(ctx)
		for _, r := range rs {
			fmt.Printf("%-5s %-8s %s\n", r.Cluster, r.Level, r.Message)
		}
		if w := check.Worst(rs); w > worst {
			worst = w
		}
	}
	switch worst {
	case check.Fail:
		fmt.Println("\nnot ready: fix the FAIL lines")
		return 1
	case check.Warn:
		fmt.Println("\nready, with warnings")
	default:
		fmt.Println("\nready")
	}
	return 0
}
