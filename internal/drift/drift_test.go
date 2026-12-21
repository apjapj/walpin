package drift_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/apjapj/walpin/internal/drift"
)

// These tests need the two dev clusters: run them through dev/run.sh.

var dbCounter atomic.Int32

func testDB(t *testing.T, host string) *pgx.Conn {
	t.Helper()
	if os.Getenv("WALPIN_DIRECT") == "" {
		t.Skip("WALPIN_DIRECT not set: run through dev/run.sh")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, "host="+host+" user=postgres dbname=postgres")
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("drift_%d_%d", os.Getpid(), dbCounter.Add(1))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, "host="+host+" user=postgres dbname="+name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close(ctx)
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	return conn
}

func exec(t *testing.T, c *pgx.Conn, sql string) {
	t.Helper()
	if _, err := c.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

const schema = `
CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy');
CREATE SEQUENCE ticket_no;
CREATE TABLE people (id bigint PRIMARY KEY, name text NOT NULL DEFAULT 'x', mood mood, age int CHECK (age >= 0));
CREATE INDEX people_name ON people (name);
CREATE TABLE notes (id int PRIMARY KEY, person bigint REFERENCES people (id), body text)`

func TestDrift(t *testing.T) {
	ctx := context.Background()
	b, g := testDB(t, "blue"), testDB(t, "green")
	exec(t, b, schema)
	exec(t, g, schema)
	// Sequence positions and ranges differ on purpose and are not drift.
	exec(t, b, "SELECT nextval('ticket_no'); ALTER SEQUENCE ticket_no MAXVALUE 999")
	exec(t, g, "ALTER SEQUENCE ticket_no START 1000 MINVALUE 1000 RESTART WITH 1000")

	diffs, err := drift.Compare(ctx, b, g)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 0 {
		t.Fatalf("identical schemas drift: %v", diffs)
	}

	exec(t, g, `ALTER TABLE people ADD COLUMN email text;
		ALTER TABLE people ALTER COLUMN age TYPE bigint;
		ALTER TABLE people ALTER COLUMN name DROP NOT NULL;
		ALTER TABLE people ALTER COLUMN name SET DEFAULT 'y';
		DROP INDEX people_name;
		ALTER TABLE people DROP CONSTRAINT people_age_check;
		ALTER TYPE mood ADD VALUE 'angry';
		ALTER SEQUENCE ticket_no INCREMENT 5;
		DROP TABLE notes;
		CREATE TABLE extra (id int)`)
	both := `CREATE VIEW grown AS SELECT id, name FROM people WHERE age >= 18;
		CREATE FUNCTION greet(who text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT 'hello ' || who $$;
		CREATE FUNCTION stamp() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
		CREATE TRIGGER people_stamp BEFORE INSERT ON people FOR EACH ROW EXECUTE FUNCTION stamp();
		ALTER TABLE people ENABLE ROW LEVEL SECURITY;
		CREATE POLICY own ON people USING (id > 0)`
	exec(t, b, both)
	exec(t, g, both)
	exec(t, g, `CREATE OR REPLACE VIEW grown AS SELECT id, name FROM people WHERE age >= 21;
		CREATE OR REPLACE FUNCTION greet(who text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT 'hi ' || who $$;
		ALTER TABLE people DISABLE TRIGGER people_stamp;
		DROP POLICY own ON people;
		CREATE EXTENSION pg_trgm`)
	diffs, err = drift.Compare(ctx, b, g)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, d := range diffs {
		all = append(all, d.String())
	}
	text := strings.Join(all, "\n")
	for _, w := range []string{
		"column public.people.email: only on green",
		"column public.people.age: blue integer; green bigint",
		"column public.people.name: blue text NOT NULL DEFAULT 'x'::text; green text DEFAULT 'y'::text",
		"index public.people_name: only on blue",
		"constraint public.people.people_age_check: only on blue",
		"enum public.mood: blue sad, ok, happy; green sad, ok, happy, angry",
		"sequence public.ticket_no: blue bigint increment 1; green bigint increment 5",
		"table public.notes: only on blue",
		"table public.extra: only on green",
		"view public.grown: blue",
		"function public.greet(who text): blue returns text, sql, immutable, body",
		"(disabled)",
		"policy public.people.own: only on blue",
		"extension pg_trgm: only on green",
	} {
		if !strings.Contains(text, w) {
			t.Errorf("missing %q in:\n%s", w, text)
		}
	}
	// The dropped table's columns and constraints are not repeated one by one.
	if strings.Contains(text, "public.notes.") {
		t.Errorf("columns of a missing table are listed too:\n%s", text)
	}
}
