package snap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestDBName(t *testing.T) {
	got, err := DBName("app", "before-refactor")
	if err != nil || got != "pgsnap_app__before-refactor" {
		t.Fatalf("DBName = %q, %v", got, err)
	}
	if _, err := DBName("app", strings.Repeat("x", 60)); err == nil {
		t.Fatal("want error for name over 63 bytes")
	}
	if _, err := namesFor(strings.Repeat("d", 50)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("namesFor(long) = %v", err)
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "v1.2", "before-refactor", "x_y", "swap", "a_"} {
		if err := ValidName(ok); err != nil {
			t.Errorf("ValidName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "_x", "a b", `a"b`, "a/b", "é", "b__c", "~new", "a__"} {
		if ValidName(bad) == nil {
			t.Errorf("ValidName(%q) = nil, want error", bad)
		}
	}
}

func TestLiteral(t *testing.T) {
	if got := literal(`it's a \"x\"`); got != `E'it''s a \\"x\\"'` {
		t.Fatalf("literal = %s", got)
	}
}

// The tests below need a Postgres they may create databases on:
//
//	PGSNAP_TEST_URL=postgres://postgres:secret@localhost:5432/postgres go test ./...
//
// Each creates its own uniquely named database and drops only what it made.

var seq atomic.Int64

type fixture struct {
	t   *testing.T
	c   *Client
	cfg *pgx.ConnConfig
	db  string
}

func setup(t *testing.T, suffix string) *fixture {
	t.Helper()
	url := os.Getenv("PGSNAP_TEST_URL")
	if url == "" {
		t.Skip("PGSNAP_TEST_URL not set")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(url)
	must(t, err)
	c, err := Connect(ctx, cfg)
	must(t, err)
	c.Wait = 3 * time.Second
	f := &fixture{t: t, c: c, cfg: cfg, db: fmt.Sprintf("pgsnapit%d_%d%s", time.Now().UnixNano()%1e8, seq.Add(1), suffix)}
	must(t, c.exec(ctx, "CREATE DATABASE "+ident(f.db)))
	t.Cleanup(func() {
		prefix := "pgsnap_" + f.db + "__"
		rows, _ := c.conn.Query(ctx, "SELECT datname FROM pg_database WHERE datname = $1 OR left(datname, length($2)) = $2", f.db, prefix)
		names, _ := pgx.CollectRows(rows, pgx.RowTo[string])
		for _, n := range names {
			_ = c.exec(ctx, "DROP DATABASE IF EXISTS "+ident(n)+" WITH (FORCE)")
		}
		c.Close(ctx)
	})
	f.sql("CREATE TABLE users (id int); INSERT INTO users SELECT generate_series(1, 3)")
	return f
}

func (f *fixture) connect() *pgx.Conn {
	f.t.Helper()
	cfg := f.cfg.Copy()
	cfg.Database = f.db
	conn, err := pgx.ConnectConfig(context.Background(), cfg)
	must(f.t, err)
	return conn
}

func (f *fixture) sql(q string) {
	f.t.Helper()
	conn := f.connect()
	defer conn.Close(context.Background())
	_, err := conn.Exec(context.Background(), q)
	must(f.t, err)
}

func (f *fixture) count() int {
	f.t.Helper()
	conn := f.connect()
	defer conn.Close(context.Background())
	var n int
	must(f.t, conn.QueryRow(context.Background(), "SELECT count(*) FROM users").Scan(&n))
	return n
}

func (f *fixture) snaps() string {
	f.t.Helper()
	all, err := f.c.List(context.Background(), f.db)
	must(f.t, err)
	var n []string
	for _, s := range all {
		n = append(n, s.Name)
	}
	sort.Strings(n)
	return strings.Join(n, ",")
}

// healthy checks the database is usable and nothing is left behind.
func (f *fixture) healthy() {
	f.t.Helper()
	i, err := f.c.info(context.Background(), f.db)
	must(f.t, err)
	if !i.exists || !i.allowConn {
		f.t.Fatalf("database %q: exists=%v allowConn=%v", f.db, i.exists, i.allowConn)
	}
	ps, err := f.c.Doctor(context.Background(), f.db)
	must(f.t, err)
	if len(ps) > 0 {
		f.t.Fatalf("doctor found problems: %+v", ps)
	}
}

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	c, db := f.c, f.db

	app := f.connect() // an app connection pgsnap must end
	s, err := c.Save(ctx, db, "three", false)
	must(t, err)
	if s.Name != "three" || s.Source != db || s.Size == 0 {
		t.Fatalf("Save returned %+v", s)
	}
	if app.Ping(ctx) == nil {
		t.Error("open connection survived save")
	}
	if _, err := c.Save(ctx, db, "three", false); !errors.Is(err, ErrExists) {
		t.Fatalf("second save without force: %v", err)
	}
	if _, err := c.Save(ctx, db, UndoName, false); err == nil {
		t.Fatal("saving under the reserved undo name should fail")
	}

	f.sql("INSERT INTO users VALUES (4), (5)")
	app = f.connect() // open during the restore this time
	r, err := c.Restore(ctx, db, "three", true)
	must(t, err)
	if r.Undo == nil {
		t.Fatal("restore kept no undo snapshot")
	}
	if app.Ping(ctx) == nil {
		t.Error("open connection survived restore")
	}
	if n := f.count(); n != 3 {
		t.Fatalf("after restore count = %d, want 3", n)
	}

	app = f.connect()
	_, err = c.Restore(ctx, db, UndoName, true) // undo
	must(t, err)
	if n := f.count(); n != 5 {
		t.Fatalf("after undo count = %d, want 5", n)
	}
	if app.Ping(ctx) == nil {
		t.Error("open connection survived undo")
	}
	_, err = c.Restore(ctx, db, UndoName, true) // redo
	must(t, err)
	if n := f.count(); n != 3 {
		t.Fatalf("after redo count = %d, want 3", n)
	}

	f.sql("DELETE FROM users")
	_, err = c.Restore(ctx, db, "three", false)
	must(t, err)
	if n := f.count(); n != 3 {
		t.Fatalf("second restore count = %d, want 3", n)
	}
	if got := f.snaps(); got != "pre-restore,three" {
		t.Fatalf("snapshots = %s", got)
	}
	f.healthy()

	must(t, c.Remove(ctx, db, "three"))
	if _, err := c.Find(ctx, db, "three"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find after Remove: %v", err)
	}
	if _, err := c.Restore(ctx, db, "three", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore of removed snapshot: %v", err)
	}
}

// Undo used to swap through pgsnap_<db>__swap and drop whatever had that
// name, including a user's snapshot called "swap".
func TestSnapshotNamedSwapSurvivesUndo(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	_, err := f.c.Save(ctx, f.db, "swap", false)
	must(t, err)
	_, err = f.c.Save(ctx, f.db, "x", false)
	must(t, err)
	_, err = f.c.Restore(ctx, f.db, "x", true)
	must(t, err)
	_, err = f.c.Restore(ctx, f.db, UndoName, true)
	must(t, err)
	if got := f.snaps(); got != "pre-restore,swap,x" {
		t.Fatalf("snapshots = %s", got)
	}
	f.healthy()
}

// "a" + "b__c" and "a__b" + "c" used to map to the same database.
func TestNamesCannotCollide(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "__b")
	base := strings.TrimSuffix(f.db, "__b")
	_, err := f.c.Save(ctx, f.db, "c", false)
	must(t, err)
	if _, err := f.c.Save(ctx, base, "b__c", true); err == nil || !strings.Contains(err.Error(), "'__'") {
		t.Fatalf("want '__' rejected, got %v", err)
	}
	if got := f.snaps(); got != "c" {
		t.Fatalf("snapshots = %s", got)
	}
}

func TestForceReplacesOnlyWhenNewCopyIsReady(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	_, err := f.c.Save(ctx, f.db, "base", false)
	must(t, err)
	f.sql("INSERT INTO users VALUES (4)")

	f.c.failAt = "save:commit" // the new copy is made, then the run dies
	if _, err := f.c.Save(ctx, f.db, "base", true); err == nil {
		t.Fatal("want injected failure")
	}
	f.c.failAt = ""
	f.healthy()
	_, err = f.c.Restore(ctx, f.db, "base", false)
	must(t, err)
	if n := f.count(); n != 3 {
		t.Fatalf("old snapshot damaged: count = %d, want 3", n)
	}

	f.sql("INSERT INTO users VALUES (4)")
	_, err = f.c.Save(ctx, f.db, "base", true)
	must(t, err)
	_, err = f.c.Restore(ctx, f.db, "base", false)
	must(t, err)
	if n := f.count(); n != 4 {
		t.Fatalf("forced save not used: count = %d, want 4", n)
	}
	f.healthy()
}

// Every step that can fail leaves the database as it was, open to
// connections, with every snapshot intact and nothing left over.
func TestFailureAtEveryStep(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		step string
		run  func(*Client, string) error
	}{
		{"save:create", func(c *Client, db string) error { _, err := c.Save(ctx, db, "base", true); return err }},
		{"save:commit", func(c *Client, db string) error { _, err := c.Save(ctx, db, "base", true); return err }},
		{"restore:create", func(c *Client, db string) error { _, err := c.Restore(ctx, db, "base", true); return err }},
		{"restore:commit", func(c *Client, db string) error { _, err := c.Restore(ctx, db, "base", true); return err }},
		{"restore:commit", func(c *Client, db string) error { _, err := c.Restore(ctx, db, "base", false); return err }},
		{"restore:commit", func(c *Client, db string) error { _, err := c.Restore(ctx, db, UndoName, true); return err }},
	} {
		t.Run(tc.step, func(t *testing.T) {
			f := setup(t, "")
			_, err := f.c.Save(ctx, f.db, "base", false)
			must(t, err)
			f.sql("INSERT INTO users VALUES (4)")
			_, err = f.c.Restore(ctx, f.db, "base", true) // creates pre-restore (4 rows)
			must(t, err)
			f.sql("INSERT INTO users VALUES (4), (5)") // live: 5 rows
			app := f.connect()
			defer app.Close(ctx)

			f.c.failAt = tc.step
			if err := tc.run(f.c, f.db); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("want injected failure, got %v", err)
			}
			f.c.failAt = ""
			f.healthy()
			if n := f.count(); n != 5 {
				t.Fatalf("live data changed: count = %d, want 5", n)
			}
			if got := f.snaps(); got != "base,pre-restore" {
				t.Fatalf("snapshots = %s", got)
			}
			_, err = f.c.Restore(ctx, f.db, UndoName, false)
			must(t, err)
			if n := f.count(); n != 4 {
				t.Fatalf("pre-restore damaged: count = %d, want 4", n)
			}
		})
	}
}

func TestCancelledBeforeStartChangesNothing(t *testing.T) {
	f := setup(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.c.Save(ctx, f.db, "x", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("Save = %v", err)
	}
	f.healthy()
	if got := f.snaps(); got != "" {
		t.Fatalf("snapshots = %s", got)
	}
}

func TestSecondRunIsRefused(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	other, err := pgx.ConnectConfig(ctx, f.cfg)
	must(t, err)
	defer other.Close(ctx)
	_, err = other.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", "pgsnap/"+f.db)
	must(t, err)
	if _, err := f.c.Save(ctx, f.db, "x", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("Save while busy = %v", err)
	}
	if _, err := f.c.Doctor(ctx, f.db); !errors.Is(err, ErrBusy) {
		t.Fatalf("Doctor while busy = %v", err)
	}
}

func TestDoctor(t *testing.T) {
	ctx := context.Background()
	repairAll := func(f *fixture, want int) {
		t.Helper()
		ps, err := f.c.Doctor(ctx, f.db)
		must(t, err)
		if len(ps) != want {
			t.Fatalf("Doctor found %d problems, want %d: %+v", len(ps), want, ps)
		}
		for _, p := range ps {
			must(t, f.c.Repair(ctx, f.db, p))
		}
		f.healthy()
	}

	t.Run("blocked connections", func(t *testing.T) {
		f := setup(t, "")
		must(t, f.c.exec(ctx, "ALTER DATABASE "+ident(f.db)+" ALLOW_CONNECTIONS false"))
		repairAll(f, 1)
	})

	t.Run("leftover copies", func(t *testing.T) {
		f := setup(t, "")
		n, _ := namesFor(f.db)
		must(t, f.c.exec(ctx, "CREATE DATABASE "+ident(n.new)))
		must(t, f.c.exec(ctx, "CREATE DATABASE "+ident(n.old)))
		if _, err := f.c.Save(ctx, f.db, "x", false); err == nil || !strings.Contains(err.Error(), "doctor") {
			t.Fatalf("Save with leftovers = %v", err)
		}
		repairAll(f, 2)
	})

	t.Run("missing database with pre-restore", func(t *testing.T) {
		f := setup(t, "")
		_, err := f.c.Save(ctx, f.db, "x", false)
		must(t, err)
		f.sql("INSERT INTO users VALUES (4)")
		_, err = f.c.Restore(ctx, f.db, "x", true)
		must(t, err)
		must(t, f.c.exec(ctx, "DROP DATABASE "+ident(f.db)+" WITH (FORCE)"))
		if err := f.c.Remove(ctx, f.db, UndoName); err == nil {
			t.Fatal("removing the last copy of a missing database should fail")
		}
		repairAll(f, 1)
		if n := f.count(); n != 4 {
			t.Fatalf("count = %d, want 4", n)
		}
	})
}

func TestRestoreKeepsDatabaseSettings(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	must(t, f.c.exec(ctx, "COMMENT ON DATABASE "+ident(f.db)+" IS 'the shop'"))
	_, err := f.c.Save(ctx, f.db, "x", false)
	must(t, err)
	for _, name := range []string{"x", UndoName} {
		_, err = f.c.Restore(ctx, f.db, name, true)
		must(t, err)
		i, err := f.c.info(ctx, f.db)
		must(t, err)
		if i.comment == nil || *i.comment != "the shop" || !i.allowConn {
			t.Fatalf("after restore %s: comment %v, allowConn %v", name, i.comment, i.allowConn)
		}
	}
}

func TestRestoreIntoMissingDatabase(t *testing.T) {
	ctx := context.Background()
	f := setup(t, "")
	_, err := f.c.Save(ctx, f.db, "x", false)
	must(t, err)
	must(t, f.c.exec(ctx, "DROP DATABASE "+ident(f.db)+" WITH (FORCE)"))
	r, err := f.c.Restore(ctx, f.db, "x", true)
	must(t, err)
	if r.Undo != nil {
		t.Error("nothing to keep as pre-restore")
	}
	if n := f.count(); n != 3 {
		t.Fatalf("count = %d, want 3", n)
	}
	f.healthy()
}

// Quotes, spaces and non-ASCII in the database name, with the server reading
// backslashes the pre-9.1 way.
func TestOddDatabaseName(t *testing.T) {
	ctx := context.Background()
	f := setup(t, ` "Odd" Ñame`)
	must(t, f.c.exec(ctx, "SET standard_conforming_strings = off"))
	_, err := f.c.Save(ctx, f.db, "x", false)
	must(t, err)
	if got := f.snaps(); got != "x" {
		t.Fatalf("snapshots = %q", got)
	}
	f.sql("DELETE FROM users")
	_, err = f.c.Restore(ctx, f.db, "x", true)
	must(t, err)
	if n := f.count(); n != 3 {
		t.Fatalf("count = %d, want 3", n)
	}
	f.healthy()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
