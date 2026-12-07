package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseConfig(t *testing.T) {
	c, err := parseConfig(`
# comment
database = "shop"   # trailing comment
project = 'shop-1a2b'
url = "postgres://u@localhost/shop?x=\"y\""
env_file = ".env.local"
`)
	if err != nil {
		t.Fatal(err)
	}
	want := config{Database: "shop", Project: "shop-1a2b", URL: `postgres://u@localhost/shop?x="y"`, EnvFile: ".env.local"}
	if c != want {
		t.Fatalf("got %+v", c)
	}
	for in, msg := range map[string]string{
		"database = shop":         "must be quoted",
		`database = "shop`:        "unterminated",
		`databse = "shop"`:        "unknown setting",
		`database = "a" "b"`:      "unexpected text",
		"[section]":               "want key",
		`database = "\x"`:         "unsupported escape",
		"database = \"a\"\nx = 1": "line 2",
	} {
		if _, err := parseConfig(in); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("parseConfig(%q) = %v, want %q", in, err, msg)
		}
	}
	// What renderConfig writes reads back the same.
	c = config{Database: `we"ird\db`, Project: "p-1", EnvFile: ".env"}
	back, err := parseConfig(renderConfig(&c))
	if err != nil || back != c {
		t.Fatalf("round trip: %+v, %v", back, err)
	}
}

func TestParseEnv(t *testing.T) {
	vars, err := parseEnv(strings.NewReader(`
# comment
DATABASE_URL="postgres://u:p@localhost:5432/shop?schema=public"
export PGSNAP_URL='postgres://localhost/x'
PLAIN=value # comment
EMPTY=
not a variable
`))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"DATABASE_URL": "postgres://u:p@localhost:5432/shop?schema=public",
		"PGSNAP_URL":   "postgres://localhost/x",
		"PLAIN":        "value",
		"EMPTY":        "",
	}
	if !reflect.DeepEqual(vars, want) {
		t.Fatalf("got %v", vars)
	}
}

func TestWithoutPassword(t *testing.T) {
	for in, want := range map[string]string{
		"postgres://u:secret@localhost:5432/shop":          "postgres://u@localhost:5432/shop",
		"postgresql://localhost/shop?password=x&sslmode=a": "postgres://localhost/shop?sslmode=a",
		"postgres://u@localhost/shop":                      "postgres://u@localhost/shop",
	} {
		if got, ok := withoutPassword(in); !ok || got != want {
			t.Errorf("withoutPassword(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	if _, ok := withoutPassword("host=localhost password=x"); ok {
		t.Error("a keyword/value string isn't a URL")
	}
}

func TestResolveWithConfig(t *testing.T) {
	for _, k := range []string{"PGSNAP_URL", "DATABASE_URL", "PGSNAP_DB", "PGDATABASE"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, ".env"), []byte("DATABASE_URL=postgres://localhost:5444/fromfile?schema=x\n"), 0o644))
	conf := &config{Dir: dir, EnvFile: ".env"}

	// The project's env_file beats a DATABASE_URL left in the shell.
	t.Setenv("DATABASE_URL", "postgres://localhost:5433/othershell")
	cfg, src, err := resolve(&options{maint: "postgres"}, conf, true)
	must(err)
	if cfg.Port != 5444 || src != "fromfile" {
		t.Fatalf("got port %d, source %q", cfg.Port, src)
	}
	// database in the config beats the URL's.
	conf.Database = "configured"
	if _, src, _ := resolve(&options{maint: "postgres"}, conf, true); src != "configured" {
		t.Fatalf("config database: %q", src)
	}
	// Settings for pgsnap itself beat the config.
	t.Setenv("PGSNAP_DB", "fromvar")
	t.Setenv("PGSNAP_URL", "postgres://localhost:5555/x")
	cfg, src, err = resolve(&options{maint: "postgres"}, conf, true)
	must(err)
	if cfg.Port != 5555 || src != "fromvar" {
		t.Fatalf("got port %d, source %q", cfg.Port, src)
	}
	// A missing env_file is an error, not a silent fall-back.
	if _, _, err := resolve(&options{maint: "postgres"}, &config{Dir: dir, EnvFile: "nope"}, true); err == nil {
		t.Fatal("want error for a missing env_file")
	}
}

func TestFindConfig(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, configName), []byte(`database = "x"`), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := findConfig(sub)
	if err != nil || c == nil || c.Database != "x" || c.Dir != root {
		t.Fatalf("findConfig = %+v, %v", c, err)
	}
}

func TestNewProjectID(t *testing.T) {
	id := newProjectID("/home/me/My Shop.API")
	if !strings.HasPrefix(id, "my-shop-api-") || len(id) != len("my-shop-api-")+4 {
		t.Fatalf("newProjectID = %q", id)
	}
}
