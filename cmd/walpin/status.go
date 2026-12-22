package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"github.com/apjapj/walpin/internal/obs"
	"github.com/apjapj/walpin/internal/pg"
	"github.com/apjapj/walpin/internal/pin"
)

// statusCmd prints what the store holds: who is pinned, why, and who is alive.
// With connection strings it also reads the replication slots, so that it can say
// what each pin is waiting for.
func statusCmd(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	store := addStoreFlags(fs)
	blue := fs.String("blue", "", "connection string for blue; with -green, shows what pins wait for (env WALPIN_BLUE)")
	green := fs.String("green", "", "connection string for green (env WALPIN_GREEN)")
	blueSlot := fs.String("blue-slot", "from_blue", "slot on blue used by green's subscription")
	greenSlot := fs.String("green-slot", "from_green", "slot on green used by blue's subscription")
	asJSON := fs.Bool("json", false, "print JSON")
	tenant := fs.String("tenant", "", "show only this tenant's pin")
	fs.Parse(args)
	// Not flag defaults: usage output would print them, passwords included.
	if *blue == "" {
		*blue = os.Getenv("WALPIN_BLUE")
	}
	if *green == "" {
		*green = os.Getenv("WALPIN_GREEN")
	}
	if err := store.check(); err != nil || (*blue == "") != (*green == "") {
		fmt.Fprintln(os.Stderr, "usage: walpin status (-store PATH | -store-dsn DSN) [-blue DSN -green DSN] [-tenant NAME] [-json]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := store.open(ctx, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin status:", err)
		return 1
	}
	defer s.Close()
	snap, err := s.Snapshot(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin status:", err)
		return 1
	}
	if *tenant != "" {
		snap.Pins = onlyTenant(snap.Pins, *tenant)
	}
	var pos obs.Positions
	if *blue != "" {
		c, err := pg.Open(ctx, pg.Config{BlueDSN: *blue, GreenDSN: *green, Slots: map[pin.Cluster]string{pin.Blue: *blueSlot, pin.Green: *greenSlot}})
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin status:", err)
			return 1
		}
		defer c.Close()
		pos = c
	}
	confirmed, errs := obs.Confirmed(ctx, pos)
	st, err := obs.ReadStore(ctx, s, pos)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin status:", err)
		return 1
	}
	if *asJSON {
		return printJSON(os.Stdout, snap, st, confirmed, errs, time.Now())
	}
	printStatus(os.Stdout, snap, confirmed, errs, pos != nil, time.Now())
	printStore(os.Stdout, st)
	if *tenant != "" && len(snap.Pins) == 0 {
		// The store holds pins, not the tenant list, so a typo looks the same.
		fmt.Printf("\n%q has no pin: if the proxies serve it, its next transaction goes where the ramp says.\n", *tenant)
	}
	return 0
}

func onlyTenant(pins []pin.PinInfo, tenant string) []pin.PinInfo {
	for _, p := range pins {
		if p.Tenant == tenant {
			return []pin.PinInfo{p}
		}
	}
	return nil
}

// printStore says which pin store server this is and how the clusters treat it.
func printStore(w io.Writer, st *obs.StoreStatus) {
	if st == nil {
		return
	}
	fmt.Fprintf(w, "\nPin store: system %s, timeline %d\n", st.Epoch.System, st.Epoch.Timeline)
	for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
		if err := st.Errs[c]; err != nil {
			fmt.Fprintf(w, "  %s: cannot read: %v\n", c, err)
		} else if r, ok := st.Records[c]; ok {
			fmt.Fprintf(w, "  %s: %s\n", c, r.State(st.Epoch))
		}
	}
}

func jsonStore(st *obs.StoreStatus) map[string]any {
	if st == nil {
		return nil
	}
	clusters := map[string]string{}
	for c, r := range st.Records {
		clusters[string(c)] = r.State(st.Epoch)
	}
	for c, err := range st.Errs {
		clusters[string(c)] = "unreadable: " + err.Error()
	}
	return map[string]any{"system": st.Epoch.System, "timeline": st.Epoch.Timeline, "clusters": clusters}
}

type jsonPin struct {
	Tenant        string   `json:"tenant"`
	Owner         string   `json:"owner"`
	LSN           string   `json:"lsn"`
	WaitingBytes  *uint64  `json:"waiting_bytes,omitempty"`
	LastWriteAgeS *float64 `json:"last_write_age_seconds,omitempty"`
	InFlight      int      `json:"in_flight"`
	State         string   `json:"state"`
}

func printJSON(w io.Writer, snap pin.Snapshot, st *obs.StoreStatus, confirmed map[pin.Cluster]pin.LSN, errs map[pin.Cluster]error, now time.Time) int {
	out := struct {
		Pins    []jsonPin         `json:"pins"`
		Slots   map[string]string `json:"confirmed,omitempty"`
		Holders []map[string]any  `json:"holders"`
		Store   map[string]any    `json:"store,omitempty"`
	}{Pins: []jsonPin{}, Holders: []map[string]any{}, Store: jsonStore(st)}
	if len(confirmed) > 0 || len(errs) > 0 {
		out.Slots = map[string]string{}
		for c, v := range confirmed {
			out.Slots[string(c)] = v.String()
		}
		for c, e := range errs {
			out.Slots[string(c)] = "unreadable: " + e.Error()
		}
	}
	for _, p := range snap.Pins {
		jp := jsonPin{Tenant: p.Tenant, Owner: string(p.Owner), LSN: p.LSN.String(), InFlight: p.InFlight}
		if !p.LastWrite.IsZero() {
			a := now.Sub(p.LastWrite).Seconds()
			jp.LastWriteAgeS = &a
		}
		if c, ok := confirmed[p.Owner]; ok {
			var n uint64
			if p.LSN > c {
				n = uint64(p.LSN - c)
			}
			jp.WaitingBytes = &n
		}
		jp.State = pinState(p, confirmed, now)
		out.Pins = append(out.Pins, jp)
	}
	for _, h := range snap.Holders {
		jh := map[string]any{"id": string(h.ID), "version": h.Version, "state": holderState(h, now),
			"lease_remaining_seconds": h.Until.Sub(now).Seconds(), "in_flight": h.InFlight}
		if !h.OldestBegan.IsZero() {
			jh["oldest_transaction_age_seconds"] = now.Sub(h.OldestBegan).Seconds()
		}
		out.Holders = append(out.Holders, jh)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return 1
	}
	return 0
}

// pinState says in a few words what a pin is doing.
func pinState(p pin.PinInfo, confirmed map[pin.Cluster]pin.LSN, now time.Time) string {
	switch {
	case !p.DrainUntil.IsZero():
		return "draining"
	case p.InFlight > 0:
		return "transaction in flight"
	}
	c, ok := confirmed[p.Owner]
	switch {
	case !ok:
		if p.LSN == 0 {
			return "no write waiting"
		}
		return "waiting for the other cluster (position not read)"
	case p.LSN <= c:
		return "can be released"
	}
	return "waiting for the other cluster"
}

func holderState(h pin.HolderInfo, now time.Time) string {
	switch {
	case h.Reaped:
		return "reaped"
	case h.Condemned:
		return "condemned, waiting to be reaped"
	case h.Until.Before(now):
		return "lease expired"
	}
	return "live"
}

func ago(t time.Time, now time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return now.Sub(t).Round(time.Second).String() + " ago"
}

func printStatus(w io.Writer, snap pin.Snapshot, confirmed map[pin.Cluster]pin.LSN, errs map[pin.Cluster]error, haveSlots bool, now time.Time) {
	fmt.Fprintf(w, "walpin %s\n\n", versionString())
	if haveSlots {
		fmt.Fprintln(w, "Replication: how far the other cluster has confirmed each owner's WAL")
		for _, c := range []pin.Cluster{pin.Blue, pin.Green} {
			if e := errs[c]; e != nil {
				fmt.Fprintf(w, "  %s: cannot read: %v\n", c, e)
			} else {
				fmt.Fprintf(w, "  %s: %s\n", c, confirmed[c])
			}
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintf(w, "Pins: %d\n", len(snap.Pins))
	if len(snap.Pins) > 0 {
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "TENANT\tOWNER\tLAST WRITE\tIN FLIGHT\tWAITING\tSTATE")
		for _, p := range snap.Pins {
			wait := "-"
			if c, ok := confirmed[p.Owner]; ok && p.LSN > c {
				wait = fmt.Sprintf("%d bytes", p.LSN-c)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", p.Tenant, p.Owner, ago(p.LastWrite, now), p.InFlight, wait, pinState(p, confirmed, now))
		}
		tw.Flush()
	}
	fmt.Fprintf(w, "\nProxies: %d\n", len(snap.Holders))
	if len(snap.Holders) > 0 {
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tVERSION\tSTATE\tLEASE\tIN FLIGHT\tOLDEST BEGAN")
		for _, h := range snap.Holders {
			lease := "-"
			if !h.Reaped {
				lease = h.Until.Sub(now).Round(time.Second).String()
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", h.ID, holderVersion(h), holderState(h, now), lease, h.InFlight, ago(h.OldestBegan, now))
		}
		tw.Flush()
	}
}

// holderVersion is the proxy's walpin version as status shows it.
func holderVersion(h pin.HolderInfo) string {
	if h.Version == "" {
		return "-"
	}
	return h.Version
}
