// Command pgsnap saves and restores snapshots of local Postgres databases.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/zaid223r/pgsnap/internal/snap"
)

var version = "dev"

const usage = `pgsnap: git-style snapshots for local Postgres databases

Usage:
  pgsnap save [name]       snapshot the database (name defaults to a timestamp)
  pgsnap restore <name>    replace the database with a snapshot
  pgsnap list              list snapshots
  pgsnap rm <name>...      delete snapshots
  pgsnap version

Flags (any command, anywhere on the line):
  -d, --db <name>          database to work on (default: the one in the URL)
      --url <url>          connection URL (default: $PGSNAP_URL, $DATABASE_URL, then PG* variables)
      --maintenance-db     database to connect to while working (default: postgres)

save:     -f, --force         replace a snapshot with the same name
          --strategy <s>      CREATE DATABASE strategy: file_copy (default) or wal_log
restore:  --no-backup         don't keep the replaced state as "pre-restore"
list:     -a, --all           list snapshots of every database

Restore keeps what it replaced as "pre-restore": run 'pgsnap restore pre-restore'
to undo, and run it again to redo.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pgsnap:", err)
		os.Exit(1)
	}
}

type options struct {
	url, db, maint, strategy string
	force, noBackup, all     bool
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(out, usage)
		return nil
	}
	cmd, args := args[0], args[1:]

	var o options
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.url, "url", "", "")
	fs.StringVar(&o.db, "d", "", "")
	fs.StringVar(&o.db, "db", "", "")
	fs.StringVar(&o.maint, "maintenance-db", "postgres", "")
	switch cmd {
	case "save":
		fs.BoolVar(&o.force, "f", false, "")
		fs.BoolVar(&o.force, "force", false, "")
		fs.StringVar(&o.strategy, "strategy", "", "")
	case "restore":
		fs.BoolVar(&o.noBackup, "no-backup", false, "")
	case "list", "ls":
		fs.BoolVar(&o.all, "a", false, "")
		fs.BoolVar(&o.all, "all", false, "")
	case "rm", "delete":
	case "version", "--version", "-v":
		fmt.Fprintln(out, "pgsnap", version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(out, usage)
		return nil
	default:
		return fmt.Errorf("unknown command %q (see 'pgsnap help')", cmd)
	}
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return err
	}
	if u := checkArgs(cmd, pos); u != "" {
		return errors.New("usage: " + u)
	}

	c, source, err := connect(ctx, &o)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())

	switch cmd {
	case "save":
		return save(ctx, c, out, source, pos, &o)
	case "restore":
		return restore(ctx, c, out, source, pos[0], !o.noBackup)
	case "list", "ls":
		if o.all {
			source = ""
		}
		return list(ctx, c, out, source)
	default: // rm
		for _, name := range pos {
			if err := c.Remove(ctx, source, name); err != nil {
				return err
			}
			fmt.Fprintf(out, "✔ Removed %s\n", name)
		}
		return nil
	}
}

// checkArgs returns the usage line when cmd got the wrong number of arguments.
func checkArgs(cmd string, pos []string) string {
	switch {
	case cmd == "save" && len(pos) > 1:
		return "pgsnap save [name]"
	case cmd == "restore" && len(pos) != 1:
		return "pgsnap restore <name>"
	case (cmd == "list" || cmd == "ls") && len(pos) > 0:
		return "pgsnap list [-a]"
	case (cmd == "rm" || cmd == "delete") && len(pos) == 0:
		return "pgsnap rm <name> [name ...]"
	}
	return ""
}

// parseInterspersed lets flags come before or after positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%s: %w", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

func connect(ctx context.Context, o *options) (*snap.Client, string, error) {
	url := firstNonEmpty(o.url, os.Getenv("PGSNAP_URL"), os.Getenv("DATABASE_URL"))
	cfg, err := pgx.ParseConfig(url) // "" falls back to PGHOST, PGUSER, ...
	if err != nil {
		return nil, "", fmt.Errorf("bad connection settings: %w", err)
	}
	source := firstNonEmpty(o.db, os.Getenv("PGSNAP_DB"))
	if source == "" {
		source = cfg.Database
		if source == "" || source == o.maint {
			return nil, "", fmt.Errorf("no database to work on: pass -d <name> (the URL points at %q)", cfg.Database)
		}
	}
	cfg.Database = o.maint
	if source == o.maint {
		cfg.Database = "template1"
	}
	c, err := snap.Connect(ctx, cfg)
	if err != nil {
		return nil, "", err
	}
	switch s := strings.ToUpper(o.strategy); s {
	case "":
	case "FILE_COPY", "WAL_LOG":
		if c.Strategy == "" {
			c.Close(ctx)
			return nil, "", errors.New("--strategy needs Postgres 15 or newer")
		}
		c.Strategy = s
	default:
		c.Close(ctx)
		return nil, "", fmt.Errorf("unknown strategy %q: use file_copy or wal_log", o.strategy)
	}
	return c, source, nil
}

func save(ctx context.Context, c *snap.Client, out io.Writer, source string, pos []string, o *options) error {
	name := time.Now().Format("20060102-150405")
	if len(pos) == 1 {
		name = pos[0]
	}
	start := time.Now()
	s, err := c.Save(ctx, source, name, o.force)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ Saved %s → %s (%s) in %s\n", source, s.Name, bytes(s.Size), since(start))
	return nil
}

func restore(ctx context.Context, c *snap.Client, out io.Writer, source, name string, backup bool) error {
	start := time.Now()
	r, err := c.Restore(ctx, source, name, backup)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ Restored %s ← %s in %s\n", source, r.Restored.Name, since(start))
	if r.Undo != nil {
		fmt.Fprintf(out, "  previous state kept as %q, undo with: pgsnap restore %s\n", snap.UndoName, snap.UndoName)
	}
	return nil
}

func list(ctx context.Context, c *snap.Client, out io.Writer, source string) error {
	all, err := c.List(ctx, source)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		if source == "" {
			fmt.Fprintln(out, "No snapshots yet. Make one with: pgsnap save <name>")
		} else {
			fmt.Fprintf(out, "No snapshots of %s yet. Make one with: pgsnap save <name>\n", source)
		}
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDATABASE\tSIZE\tCREATED")
	for _, s := range all {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Source, bytes(s.Size), ago(s.Created))
	}
	return tw.Flush()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func bytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func since(t time.Time) string {
	d := time.Since(t)
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
