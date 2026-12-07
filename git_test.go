package main

import (
	"context"
	"fmt"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// TestGitFlow drives real git checkouts through the installed hook. It
// needs a Postgres it may create databases on (see internal/snap's tests).
func TestGitFlow(t *testing.T) {
	url := os.Getenv("PGSNAP_TEST_URL")
	if url == "" {
		t.Skip("PGSNAP_TEST_URL not set")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	// The hook runs whatever 'pgsnap' is on PATH: make it this build.
	bin := filepath.Join(tmp, "bin")
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "pgsnap"), ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, k := range []string{"PGSNAP_URL", "PGSNAP_DB", "PGSNAP_ALLOW_REMOTE"} {
		t.Setenv(k, "")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(tmp, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")

	// A database of our own, and the URL an app would use for it.
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	db := fmt.Sprintf("pgsnapgit%d", time.Now().UnixNano()%1e9)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rows, _ := admin.Query(ctx, "SELECT datname FROM pg_database WHERE datname = $1 OR left(datname, length($2)) = $2", db, "pgsnap_"+db+"__")
		names, _ := pgx.CollectRows(rows, pgx.RowTo[string])
		for _, n := range names {
			_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{n}.Sanitize()+" WITH (FORCE)")
		}
		admin.Close(ctx)
	})
	cfg, _ := pgx.ParseConfig(url)
	cfg.Database = db
	u, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + db
	appURL := u.String()
	sql := func(q string) {
		t.Helper()
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sql("CREATE TABLE users (id int); INSERT INTO users SELECT generate_series(1, 3)")
	rows := func() int {
		t.Helper()
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		var n int
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	parked := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, "SELECT count(*) FROM pg_database WHERE left(datname, length($1)) = $1", "pgsnap_"+db+"__@").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	repoDir := filepath.Join(tmp, "app")
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run("git", "init", "-q", "-b", "main")
	// Like most apps: the URL is in an untracked .env, with app-only options.
	if err := os.WriteFile(filepath.Join(repoDir, ".env"), []byte("DATABASE_URL="+appURL+"?schema=public\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("sh", "-c", "echo .env > .gitignore && git add .gitignore && git commit -qm init")
	t.Setenv("DATABASE_URL", "")

	out := run("pgsnap", "git", "init")
	if !strings.Contains(out, "follows git") {
		t.Fatalf("init: %s", out)
	}
	conf, err := readConfig(filepath.Join(repoDir, configName))
	if err != nil || conf == nil || conf.Database != db || conf.EnvFile != ".env" {
		t.Fatalf("config: %+v, %v", conf, err)
	}

	// A new branch starts as a copy; its changes stay its own.
	out = run("git", "checkout", "-b", "feature")
	if !strings.Contains(out, "starts with a copy of main") {
		t.Fatalf("checkout -b: %s", out)
	}
	sql("INSERT INTO users VALUES (4), (5)")
	run("git", "checkout", "main")
	if n := rows(); n != 3 {
		t.Fatalf("main has %d rows, want 3", n)
	}
	run("git", "checkout", "feature")
	if n := rows(); n != 5 {
		t.Fatalf("feature has %d rows, want 5", n)
	}

	// Detached HEADs leave the database alone.
	run("git", "checkout", "-q", "--detach")
	if n := rows(); n != 5 {
		t.Fatalf("detached checkout changed the database: %d rows", n)
	}
	run("git", "checkout", "-q", "feature")

	// A deleted branch's database goes at the next checkout.
	run("git", "checkout", "-b", "throwaway")
	run("git", "checkout", "feature")
	if parked() != 2 {
		t.Fatalf("want main and throwaway parked, got %d", parked())
	}
	run("git", "branch", "-D", "throwaway")
	out = run("git", "checkout", "main")
	if !strings.Contains(out, "dropped the database of deleted branch throwaway") || parked() != 1 {
		t.Fatalf("prune: %s (parked %d)", out, parked())
	}

	// A renamed branch keeps its database.
	run("git", "branch", "-m", "feature", "feature2")
	run("git", "checkout", "feature2")
	if n := rows(); n != 5 {
		t.Fatalf("renamed branch has %d rows, want 5", n)
	}

	// Postgres unreachable: the checkout still works, and sync catches up.
	cmd := exec.Command("git", "checkout", "main")
	cmd.Dir = repoDir
	cmd.Env = append(os.Environ(), "PGSNAP_URL=postgres://localhost:1/x")
	if b, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(b), "pgsnap git sync") {
		t.Fatalf("checkout with Postgres down: %v\n%s", err, b)
	}
	if n := rows(); n != 5 {
		t.Fatalf("database changed without a server? %d rows", n)
	}
	run("pgsnap", "git", "sync")
	if n := rows(); n != 3 {
		t.Fatalf("after sync main has %d rows, want 3", n)
	}

	// off puts things back as they were.
	run("pgsnap", "git", "off")
	if _, err := os.Stat(filepath.Join(repoDir, ".git", "hooks", hookName)); !os.IsNotExist(err) {
		t.Fatalf("hook still there: %v", err)
	}
	run("pgsnap", "git", "prune", "--all")
	if parked() != 0 {
		t.Fatalf("prune --all left %d", parked())
	}
}
