package snap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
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
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"a", "v1.2", "before-refactor", "x_y"} {
		if err := ValidName(ok); err != nil {
			t.Errorf("ValidName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "a b", `a"b`, "a/b", "é"} {
		if ValidName(bad) == nil {
			t.Errorf("ValidName(%q) = nil, want error", bad)
		}
	}
}

// TestLifecycle needs a Postgres it may create databases on:
//
//	PGSNAP_TEST_URL=postgres://postgres:secret@localhost:5432/postgres go test ./...
func TestLifecycle(t *testing.T) {
	url := os.Getenv("PGSNAP_TEST_URL")
	if url == "" {
		t.Skip("PGSNAP_TEST_URL not set")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)

	db := fmt.Sprintf("pgsnap_it_%d", time.Now().UnixNano()%1e9)
	must(t, c.exec(ctx, "CREATE DATABASE "+ident(db)))
	t.Cleanup(func() {
		all, _ := c.List(ctx, db)
		for _, s := range all {
			_ = c.exec(ctx, "DROP DATABASE IF EXISTS "+ident(s.DBName))
		}
		_ = c.exec(ctx, "DROP DATABASE IF EXISTS "+ident(db)+" WITH (FORCE)")
	})

	// An app connection that stays open: pgsnap must kick it out.
	appCfg := cfg.Copy()
	appCfg.Database = db
	app, err := pgx.ConnectConfig(ctx, appCfg)
	if err != nil {
		t.Fatal(err)
	}
	q := func(sql string) {
		t.Helper()
		conn, err := pgx.ConnectConfig(ctx, appCfg)
		must(t, err)
		defer conn.Close(ctx)
		_, err = conn.Exec(ctx, sql)
		must(t, err)
	}
	count := func() int {
		t.Helper()
		conn, err := pgx.ConnectConfig(ctx, appCfg)
		must(t, err)
		defer conn.Close(ctx)
		var n int
		must(t, conn.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&n))
		return n
	}

	q("CREATE TABLE users (id int); INSERT INTO users SELECT generate_series(1, 3)")

	s, err := c.Save(ctx, db, "three", false)
	must(t, err)
	if s.Name != "three" || s.Source != db || s.Size == 0 {
		t.Fatalf("Save returned %+v", s)
	}
	if err := app.Ping(ctx); err == nil {
		t.Error("open connection survived save")
	}
	if _, err := c.Save(ctx, db, "three", false); !errors.Is(err, ErrExists) {
		t.Fatalf("second save without force: %v", err)
	}
	if _, err := c.Save(ctx, db, UndoName, false); err == nil {
		t.Fatal("saving under the reserved undo name should fail")
	}

	q("INSERT INTO users VALUES (4), (5)")
	if n := count(); n != 5 {
		t.Fatalf("count = %d, want 5", n)
	}

	r, err := c.Restore(ctx, db, "three", true)
	must(t, err)
	if r.Undo == nil {
		t.Fatal("restore kept no undo snapshot")
	}
	if n := count(); n != 3 {
		t.Fatalf("after restore count = %d, want 3", n)
	}

	// Undo, then redo, by restoring pre-restore twice.
	_, err = c.Restore(ctx, db, UndoName, true)
	must(t, err)
	if n := count(); n != 5 {
		t.Fatalf("after undo count = %d, want 5", n)
	}
	_, err = c.Restore(ctx, db, UndoName, true)
	must(t, err)
	if n := count(); n != 3 {
		t.Fatalf("after redo count = %d, want 3", n)
	}

	// The snapshot is untouched and can be restored again.
	q("DELETE FROM users")
	_, err = c.Restore(ctx, db, "three", false)
	must(t, err)
	if n := count(); n != 3 {
		t.Fatalf("second restore count = %d, want 3", n)
	}

	all, err := c.List(ctx, db)
	must(t, err)
	if len(all) != 2 {
		t.Fatalf("List = %d snapshots, want 2 (three, pre-restore): %+v", len(all), all)
	}

	must(t, c.Remove(ctx, db, "three"))
	if _, err := c.Find(ctx, db, "three"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find after Remove: %v", err)
	}
	if _, err := c.Restore(ctx, db, "three", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Restore of removed snapshot: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
