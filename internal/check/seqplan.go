package check

import (
	"context"
	"fmt"
	"math"
	"sort"
)

// SequencePlan is what "walpin sequences" prints: for each cluster the SQL
// that makes the sequences of the same name hand out different numbers, and
// notes about the sequences it left alone.
type SequencePlan struct {
	Blue, Green []string
	// Fine lists sequences that already cannot collide; Skipped those that need
	// a decision by hand, with the reason.
	Fine, Skipped []string
}

// PlanSequences reads both clusters' sequences and proposes, for every one that
// could hand out the same number on both sides, the same change: both step by
// two, blue takes the odd numbers and green the even ones, starting above the
// highest number either has handed out plus gap. It only reads; the caller
// prints the SQL.
//
// gap covers numbers handed out between reading and applying, and numbers that
// sessions hold in a sequence cache.
func PlanSequences(ctx context.Context, blue, green Querier, gap int64) (SequencePlan, error) {
	var p SequencePlan
	if gap < 0 {
		return p, fmt.Errorf("the gap must not be negative")
	}
	bs, _, err := readSequences(ctx, blue)
	if err != nil {
		return p, fmt.Errorf("blue: %w", err)
	}
	gs, _, err := readSequences(ctx, green)
	if err != nil {
		return p, fmt.Errorf("green: %w", err)
	}
	quoted, err := quotedSequences(ctx, blue)
	if err != nil {
		return p, fmt.Errorf("blue: %w", err)
	}
	names := map[string]bool{}
	for n := range bs {
		names[n] = true
	}
	for n := range gs {
		names[n] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	skip := func(n, why string, a ...any) {
		p.Skipped = append(p.Skipped, n+": "+fmt.Sprintf(why, a...))
	}
	for _, n := range sorted {
		b, onBlue := bs[n]
		g, onGreen := gs[n]
		switch {
		case !onBlue:
			skip(n, "only on green")
			continue
		case !onGreen:
			skip(n, "only on blue")
			continue
		}
		blo, bhi := b.declared()
		glo, ghi := g.declared()
		if (b.inc == g.inc && b.inc != 1 && b.inc != -1 && b.phase() != g.phase()) || !intersects(blo, bhi, glo, ghi) {
			p.Fine = append(p.Fine, n)
			continue
		}
		switch {
		case b.inc != 1 || g.inc != 1:
			skip(n, "steps by %d on blue and %d on green; only sequences that step by 1 are planned", b.inc, g.inc)
			continue
		case b.cycle || g.cycle:
			skip(n, "cycles: it reuses numbers, so no split holds")
			continue
		}
		top := max(b.start-1, g.start-1)
		if b.last != nil {
			top = max(top, *b.last)
		}
		if g.last != nil {
			top = max(top, *g.last)
		}
		limit := min(b.max, g.max)
		if top > math.MaxInt64-gap-3 || top+gap+3 > limit {
			skip(n, "no room: the highest number used is %d, and the sequence ends at %d", top, limit)
			continue
		}
		odd := top + gap + 1
		if odd%2 == 0 {
			odd++
		}
		q := quoted[n]
		p.Blue = append(p.Blue, fmt.Sprintf("ALTER SEQUENCE %s INCREMENT BY 2 START WITH %d RESTART;", q, odd))
		p.Green = append(p.Green, fmt.Sprintf("ALTER SEQUENCE %s INCREMENT BY 2 START WITH %d RESTART;", q, odd+1))
	}
	return p, nil
}

// quotedSequences maps each sequence's plain name to its name quoted for SQL.
func quotedSequences(ctx context.Context, q Querier) (map[string]string, error) {
	type row struct{ Name, Quoted string }
	rs, err := rowsOf[row](ctx, q, `
		SELECT schemaname || '.' || sequencename, pg_catalog.format('%I.%I', schemaname, sequencename)
		FROM pg_sequences WHERE schemaname NOT IN `+systemSchemas)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for _, r := range rs {
		m[r.Name] = r.Quoted
	}
	return m, nil
}
