package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/user"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apjapj/walpin/internal/pin/postgres"
	"github.com/apjapj/walpin/internal/ramp"
)

// rampStore is a pin store that keeps the ramp: the PostgreSQL one.
type rampStore interface {
	RampGet(ctx context.Context) (postgres.RampState, bool, error)
	RampSet(ctx context.Context, config, by, note string, force bool) (int64, error)
	RampPause(ctx context.Context, pause bool, reason, by string) (bool, error)
	RampHistory(ctx context.Context, n int) ([]postgres.RampEvent, error)
}

var errNoRampStore = errors.New("the shared ramp needs a PostgreSQL pin store (-store-dsn); with a SQLite store use -percent-file")

func asRampStore(s any) (rampStore, error) {
	rs, ok := s.(rampStore)
	if !ok {
		return nil, errNoRampStore
	}
	return rs, nil
}

func whoami() string {
	name := "unknown"
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	host, _ := os.Hostname()
	return name + "@" + host
}

const rampUsage = `usage:
  walpin ramp set  [-by WHO] [-note TEXT] [-force] (PERCENT [TENANT=blue|green ...] | -file RAMPFILE)
  walpin ramp show
  walpin ramp pause -reason TEXT [-by WHO]
  walpin ramp resume [-by WHO]
  walpin ramp history [-n 20]
All take -store-dsn (or WALPIN_STORE_DSN). Proxies and the runner started with -ramp-store follow it within a second.`

func rampCmd(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, rampUsage)
		return 2
	}
	verb := args[0]
	fs := flag.NewFlagSet("ramp "+verb, flag.ExitOnError)
	store := addStoreFlags(fs)
	by := fs.String("by", whoami(), "who is making the change, for the history")
	note := fs.String("note", "", "set: a note for the history")
	force := fs.Bool("force", false, "set: change the ramp although it is paused; it stays paused")
	file := fs.String("file", "", "set: read the ramp from a ramp file instead of the arguments")
	reason := fs.String("reason", "", "pause: why")
	n := fs.Int("n", 20, "history: how many changes to show")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, rampUsage); fs.PrintDefaults() }
	fs.Parse(args[1:])
	if err := store.check(); err != nil {
		fmt.Fprintln(os.Stderr, "walpin ramp:", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := store.open(ctx, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin ramp:", err)
		return 1
	}
	defer s.Close()
	rs, err := asRampStore(s)
	if err != nil {
		fmt.Fprintln(os.Stderr, "walpin ramp:", err)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "walpin ramp:", err)
		return 1
	}
	switch verb {
	case "set":
		var text string
		switch {
		case *file != "" && fs.NArg() > 0:
			fmt.Fprintln(os.Stderr, "walpin ramp set: give -file or a percentage, not both")
			return 2
		case *file != "":
			b, err := os.ReadFile(*file)
			if err != nil {
				return fail(err)
			}
			text = string(b)
		case fs.NArg() > 0:
			text = strings.Join(fs.Args(), "\n") + "\n"
		default:
			fmt.Fprintln(os.Stderr, rampUsage)
			return 2
		}
		c, err := ramp.Parse(text)
		if err != nil {
			fmt.Fprintln(os.Stderr, "walpin ramp set:", err)
			return 2
		}
		v, err := rs.RampSet(ctx, text, *by, *note, *force)
		if errors.Is(err, postgres.ErrRampPaused) {
			st, _, _ := rs.RampGet(ctx)
			fmt.Fprintf(os.Stderr, "walpin ramp set: the ramp is paused (%s) and was not changed. Look into it, then `walpin ramp resume`; or repeat with -force\n", st.Reason)
			return 1
		}
		if err != nil {
			return fail(err)
		}
		fmt.Printf("ramp version %d: %s\n", v, c.Describe())
	case "show":
		st, ok, err := rs.RampGet(ctx)
		if err != nil {
			return fail(err)
		}
		if !ok {
			fmt.Println("no ramp is set in this store")
			return 1
		}
		printRamp(os.Stdout, st)
	case "pause", "resume":
		pause := verb == "pause"
		if pause && *reason == "" {
			fmt.Fprintln(os.Stderr, "walpin ramp pause: give -reason")
			return 2
		}
		changed, err := rs.RampPause(ctx, pause, *reason, *by)
		if err != nil {
			return fail(err)
		}
		st, _, err := rs.RampGet(ctx)
		if err != nil {
			return fail(err)
		}
		if !changed {
			fmt.Print("nothing changed: ")
		}
		printRamp(os.Stdout, st)
	case "history":
		evs, err := rs.RampHistory(ctx, *n)
		if err != nil {
			return fail(err)
		}
		for _, e := range evs {
			what := ""
			if c, err := ramp.Parse(e.Config); err == nil {
				what = c.Describe()
			}
			line := fmt.Sprintf("%d  %s  %-6s  by %s  %s", e.Version, e.At.UTC().Format(time.RFC3339), e.Action, e.By, what)
			if e.Note != "" {
				line += "  (" + e.Note + ")"
			}
			fmt.Println(line)
		}
	default:
		fmt.Fprintln(os.Stderr, rampUsage)
		return 2
	}
	return 0
}

func printRamp(w io.Writer, st postgres.RampState) {
	what := st.Config
	if c, err := ramp.Parse(st.Config); err == nil {
		what = c.Describe()
	}
	fmt.Fprintf(w, "ramp version %d: %s\n", st.Version, what)
	if st.Paused {
		fmt.Fprintf(w, "PAUSED by %s at %s: %s\n", st.By, st.At.UTC().Format(time.RFC3339), st.Reason)
	} else {
		fmt.Fprintf(w, "last changed by %s at %s\n", st.By, st.At.UTC().Format(time.RFC3339))
	}
}

// followedRamp is what a proxy or runner last read from the store.
type followedRamp struct {
	version atomic.Int64
	paused  atomic.Bool
	// failing is set while the store's ramp cannot be read or understood; the
	// last good ramp stays in force.
	failing atomic.Bool
}

// load reads the store's ramp into r once. A ramp that cannot be parsed is an
// error and changes nothing.
func (f *followedRamp) load(ctx context.Context, src rampStore, r *ramp.Ramp) (changed bool, err error) {
	st, ok, err := src.RampGet(ctx)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, postgres.ErrNoRamp
	}
	f.paused.Store(st.Paused)
	if st.Version == f.version.Load() {
		return false, nil
	}
	c, err := ramp.Parse(st.Config)
	if err != nil {
		return false, fmt.Errorf("ramp version %d in the store: %w", st.Version, err)
	}
	old := r.Get().Describe()
	r.Apply(c)
	f.version.Store(st.Version)
	return c.Describe() != old, nil
}

// follow rereads the store's ramp every interval until ctx ends. While it
// cannot be read the last ramp stays; the failure is logged once.
func (f *followedRamp) follow(ctx context.Context, src rampStore, r *ramp.Ramp, every time.Duration, who string, changedFn func(ramp.Config)) {
	t := time.NewTicker(every)
	defer t.Stop()
	bad := ""
	wasPaused := f.paused.Load()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		changed, err := f.load(c, src, r)
		cancel()
		switch {
		case err != nil:
			f.failing.Store(true)
			if err.Error() != bad {
				bad = err.Error()
				log.Printf("%s: ramp not read from the store, still %s: %v", who, r.Get().Describe(), err)
			}
			continue
		case bad != "":
			bad = ""
			log.Printf("%s: ramp read from the store again", who)
		}
		f.failing.Store(false)
		if changed {
			log.Printf("%s: ramp now %s (version %d)", who, r.Get().Describe(), f.version.Load())
			if changedFn != nil {
				changedFn(*r.Get())
			}
		}
		if p := f.paused.Load(); p != wasPaused {
			wasPaused = p
			if p {
				log.Printf("%s: the ramp is paused", who)
			} else {
				log.Printf("%s: the ramp is resumed", who)
			}
		}
	}
}

func (f *followedRamp) writeMetrics(w io.Writer) {
	b := map[bool]int{true: 1}
	fmt.Fprintln(w, "# HELP walpin_ramp_version Version of the ramp last read from the pin store (-ramp-store).")
	fmt.Fprintln(w, "# TYPE walpin_ramp_version gauge")
	fmt.Fprintf(w, "walpin_ramp_version %d\n", f.version.Load())
	fmt.Fprintln(w, "# HELP walpin_ramp_paused 1 while the ramp in the pin store is paused.")
	fmt.Fprintln(w, "# TYPE walpin_ramp_paused gauge")
	fmt.Fprintf(w, "walpin_ramp_paused %d\n", b[f.paused.Load()])
	fmt.Fprintln(w, "# HELP walpin_ramp_read_failing 1 while the ramp cannot be read from the pin store; the last one read stays in force.")
	fmt.Fprintln(w, "# TYPE walpin_ramp_read_failing gauge")
	fmt.Fprintf(w, "walpin_ramp_read_failing %d\n", b[f.failing.Load()])
}
