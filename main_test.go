package main

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestSplitCommand(t *testing.T) {
	for _, tc := range []struct {
		in   string
		cmd  string
		rest string
	}{
		{"save x", "save", "x"},
		{"-d other_db save clean", "save", "-d other_db clean"},
		{"--url postgres://h/db restore x --no-backup", "restore", "--url postgres://h/db x --no-backup"},
		{"--db=app list", "list", "--db=app"},
		{"--allow-remote rm a b", "rm", "--allow-remote a b"},
		{"-d", "", "-d"},
		{"", "", ""},
	} {
		cmd, rest := splitCommand(strings.Fields(tc.in))
		if cmd != tc.cmd || strings.Join(rest, " ") != tc.rest {
			t.Errorf("splitCommand(%q) = %q, %q; want %q, %q", tc.in, cmd, rest, tc.cmd, tc.rest)
		}
	}
}

func TestNormalizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u@h/db":                    "postgres://u@h/db",
		"postgresql://u@h/db":                  "postgres://u@h/db",
		"postgresql+psycopg://u:p@h:5432/db":   "postgres://u:p@h:5432/db",
		"postgresql+asyncpg://u@h/db?ssl=true": "postgres://u@h/db?ssl=true",
		"postgis://u@h/db":                     "postgres://u@h/db",
		"jdbc:postgresql://h:5432/db?user=u":   "postgres://h:5432/db?user=u",
		"host=localhost dbname=db":             "host=localhost dbname=db",
		"mysql://u@h/db":                       "mysql://u@h/db",
		"":                                     "",
	} {
		if got := normalizeURL(in); got != want {
			t.Errorf("normalizeURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsLocal(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "127.0.0.1": true, "::1": true, "127.0.0.2": true,
		"/tmp": true, "": true, "app.localhost": true, "host.docker.internal": true,
		"db.example.com": false, "10.0.0.5": false, "ec2-1-2-3-4.compute.amazonaws.com": false, "db": false,
	} {
		if got := isLocal(host); got != want {
			t.Errorf("isLocal(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestResolve(t *testing.T) {
	for _, k := range []string{"PGSNAP_URL", "DATABASE_URL", "PGSNAP_DB", "PGDATABASE"} {
		t.Setenv(k, "")
	}

	// Prisma-style options are dropped instead of being sent to the server.
	o := &options{url: "postgresql://u:p@localhost:5433/shop?schema=public&connection_limit=5&pgbouncer=true", maint: "postgres"}
	cfg, src, err := resolve(o, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if src != "shop" || cfg.Database != "postgres" || cfg.Port != 5433 {
		t.Errorf("got source %q, db %q, port %d", src, cfg.Database, cfg.Port)
	}
	if !reflect.DeepEqual(cfg.RuntimeParams, map[string]string{"application_name": "pgsnap"}) {
		t.Errorf("RuntimeParams = %v", cfg.RuntimeParams)
	}

	// Database precedence: -d, then --url, then PGSNAP_DB, then env URL.
	t.Setenv("DATABASE_URL", "postgres://localhost/fromenv")
	t.Setenv("PGSNAP_DB", "fromvar")
	cases := []struct {
		o    options
		want string
	}{
		{options{db: "flag", url: "postgres://localhost/fromurl"}, "flag"},
		{options{url: "postgres://localhost/fromurl"}, "fromurl"},
		{options{}, "fromvar"},
	}
	for _, tc := range cases {
		tc.o.maint = "postgres"
		if _, src, err := resolve(&tc.o, nil, true); err != nil || src != tc.want {
			t.Errorf("resolve(%+v) = %q, %v; want %q", tc.o, src, err, tc.want)
		}
	}
	t.Setenv("PGSNAP_DB", "")
	if _, src, _ := resolve(&options{maint: "postgres"}, nil, true); src != "fromenv" {
		t.Errorf("env URL database: got %q", src)
	}

	// A URL that points at the maintenance database needs an explicit -d,
	// except for list -a, which needs no database at all.
	t.Setenv("DATABASE_URL", "postgres://localhost/postgres")
	if _, _, err := resolve(&options{maint: "postgres"}, nil, true); err == nil || !strings.Contains(err.Error(), "-d postgres") {
		t.Errorf("want a hint about -d postgres, got %v", err)
	}
	if _, _, err := resolve(&options{maint: "postgres"}, nil, false); err != nil {
		t.Errorf("list -a: %v", err)
	}
	cfg, src, err = resolve(&options{db: "postgres", maint: "postgres"}, nil, true)
	if err != nil || src != "postgres" || cfg.Database != "template1" {
		t.Errorf("-d postgres: %q %q %v", src, cfg.Database, err)
	}
}

func TestRunWithoutServer(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://db.example.com/shop")
	t.Setenv("PGSNAP_ALLOW_REMOTE", "")
	for _, tc := range []struct{ args, want string }{
		{"-d x save a b", "usage: pgsnap save [name]"},
		{"restore", "usage: pgsnap restore <name>"},
		{"rm", "usage: pgsnap rm"},
		{"bogus", `unknown command "bogus"`},
		{"save x", "refusing to change db.example.com:5432"},
		{"-d other restore x", "refusing to change"},
		{"git", "usage: pgsnap git"},
		{"git init extra", "usage: pgsnap git"},
		{"git bogus", "unknown command 'git bogus'"},
	} {
		var out bytes.Buffer
		err := run(context.Background(), strings.Fields(tc.args), &out, &out)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run(%q) = %v, want error containing %q", tc.args, err, tc.want)
		}
	}
	var out bytes.Buffer
	if err := run(context.Background(), []string{"save", "-h"}, &out, &out); err != nil || !strings.Contains(out.String(), "Usage:") {
		t.Errorf("save -h = %v, output %q", err, out.String())
	}
}
