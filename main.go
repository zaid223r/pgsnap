// Command pgsnap saves and restores snapshots of local Postgres databases.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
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
  pgsnap doctor [--fix]    find and repair what an interrupted run left behind
  pgsnap version

Branches (each git branch gets its own copy of the database):
  pgsnap git init          follow git in this repository: writes .pgsnap.toml and a
                           post-checkout hook that switches the database with the branch
  pgsnap git status        show which branch the database holds and the parked ones
  pgsnap git sync          switch the database to the checked-out branch now
  pgsnap git prune [--all] drop the databases of deleted branches (--all: every branch's)
  pgsnap git off           remove the hook; the databases stay

Flags (any command, anywhere on the line):
  -d, --db <name>          database to work on
      --url <url>          connection URL
      --maintenance-db     database to connect to while working (default: postgres)
      --allow-remote       work on a server that isn't on this machine

save:     -f, --force         replace a snapshot with the same name
          --strategy <s>      CREATE DATABASE strategy: file_copy (default) or wal_log
restore:  --no-backup         don't keep the replaced state as "pre-restore"
list:     -a, --all           list snapshots of every database
doctor:   --fix               apply the repairs it finds
git init: -f, --force         install the hook despite husky/lefthook, share a database
                              another project uses

Connection: --url, then $PGSNAP_URL, then .pgsnap.toml (url, then env_file),
            then $DATABASE_URL, then the PG* variables.
Database:   -d, then the database in --url, then $PGSNAP_DB, then .pgsnap.toml,
            then the one in the URL.

Restore keeps what it replaced as "pre-restore": run 'pgsnap restore pre-restore'
to undo, and run it again to redo.
`

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sigs
		fmt.Fprintln(os.Stderr, "\npgsnap: stopping safely after the current step (interrupt again to quit at once)")
		cancel()
		<-sigs
		fmt.Fprintln(os.Stderr, "pgsnap: quitting now; run 'pgsnap doctor' to check the database")
		os.Exit(130)
	}()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if err.Error() == context.Canceled.Error() {
			// Cancellation is only acted on before the commit step, and every
			// path backs out completely. (A failed clean-up is joined to the
			// error, so it is printed as is.)
			err = errors.New("interrupted; nothing was changed")
		}
		fmt.Fprintln(os.Stderr, "pgsnap:", err)
		os.Exit(1)
	}
}

type options struct {
	url, db, maint, strategy          string
	force, noBackup, all, fix, remote bool
}

// valueFlags take a separate argument, so splitCommand can skip it.
var valueFlags = map[string]bool{}

func init() {
	for _, f := range []string{"d", "db", "url", "maintenance-db", "strategy"} {
		valueFlags["-"+f], valueFlags["--"+f] = true, true
	}
}

// splitCommand finds the command among args, which may start with flags.
func splitCommand(args []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			rest := append(append([]string{}, args[:i]...), args[i+1:]...)
			return a, rest
		}
		if valueFlags[a] {
			i++
		}
	}
	return "", args
}

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	cmd, args := splitCommand(args)
	switch cmd {
	case "":
		for _, a := range args {
			if a == "-v" || a == "--version" {
				fmt.Fprintln(out, "pgsnap", buildVersion())
				return nil
			}
		}
		fmt.Fprint(out, usage)
		return nil
	case "version":
		fmt.Fprintln(out, "pgsnap", buildVersion())
		return nil
	case "help":
		fmt.Fprint(out, usage)
		return nil
	}

	var o options
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.url, "url", "", "")
	fs.StringVar(&o.db, "d", "", "")
	fs.StringVar(&o.db, "db", "", "")
	fs.StringVar(&o.maint, "maintenance-db", "postgres", "")
	fs.BoolVar(&o.remote, "allow-remote", false, "")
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
	case "doctor":
		fs.BoolVar(&o.fix, "fix", false, "")
	case "git":
		fs.BoolVar(&o.force, "f", false, "")
		fs.BoolVar(&o.force, "force", false, "")
		fs.BoolVar(&o.all, "all", false, "")
	case "rm", "delete":
	default:
		return fmt.Errorf("unknown command %q (see 'pgsnap help')", cmd)
	}
	pos, err := parseInterspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(out, usage)
		return nil
	}
	if err != nil {
		return err
	}
	if u := checkArgs(cmd, pos); u != "" {
		return errors.New("usage: " + u)
	}
	if os.Getenv("PGSNAP_ALLOW_REMOTE") == "1" {
		o.remote = true
	}
	if cmd == "git" {
		return runGit(ctx, &o, pos, out, errOut)
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	conf, err := findConfig(wd)
	if err != nil {
		return err
	}

	listAll := (cmd == "list" || cmd == "ls") && o.all
	changes := cmd == "save" || cmd == "restore" || cmd == "rm" || cmd == "delete" || (cmd == "doctor" && o.fix)
	cfg, source, err := resolve(&o, conf, !listAll)
	if err != nil {
		return err
	}
	where := hostOf(cfg)
	if changes && !o.remote && !isLocalConfig(cfg) {
		return fmt.Errorf("refusing to change %s: it isn't on this machine, and pgsnap ends every session on the database it works on. Pass --allow-remote if this really is a development server", where)
	}

	c, err := snap.Connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	c.Warn = func(s string) { fmt.Fprintln(errOut, "pgsnap: warning:", s) }
	if err := setStrategy(c, o.strategy); err != nil {
		return err
	}

	switch cmd {
	case "save":
		return save(ctx, c, out, source, where, pos, o.force)
	case "restore":
		return restore(ctx, c, out, source, where, pos[0], !o.noBackup)
	case "list", "ls":
		if listAll {
			source = ""
		}
		return list(ctx, c, out, source)
	case "doctor":
		return doctor(ctx, c, out, source, o.fix)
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
	case cmd == "doctor" && len(pos) > 0:
		return "pgsnap doctor [--fix]"
	case (cmd == "rm" || cmd == "delete") && len(pos) == 0:
		return "pgsnap rm <name> [name ...]"
	case cmd == "git" && (len(pos) == 0 || (pos[0] != "hook" && len(pos) > 1)):
		return "pgsnap git init|status|sync|prune|off"
	}
	return ""
}

// parseInterspersed lets flags come before or after positional arguments.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, fmt.Errorf("%s: %w", fs.Name(), err)
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

// resolve works out the connection settings and the database to work on.
// Settings meant for pgsnap beat the project's config file, which beats
// the generic ones a shell may have left over from another project.
func resolve(o *options, conf *config, needSource bool) (*pgx.ConnConfig, string, error) {
	vars, err := conf.envFileVars()
	if err != nil {
		return nil, "", err
	}
	if conf == nil {
		conf = &config{}
	}
	url := normalizeURL(firstNonEmpty(o.url, os.Getenv("PGSNAP_URL"), conf.URL,
		vars["PGSNAP_URL"], vars["DATABASE_URL"], os.Getenv("DATABASE_URL")))
	cfg, err := pgx.ParseConfig(url) // "" falls back to PGHOST, PGUSER, ...
	if err != nil {
		return nil, "", fmt.Errorf("bad connection settings: %w", err)
	}
	// Apps put their own options in URLs (Prisma's ?schema=, connection_limit=,
	// ...). pgx would send them to the server, which rejects unknown ones.
	for k := range cfg.RuntimeParams {
		delete(cfg.RuntimeParams, k)
	}
	cfg.RuntimeParams["application_name"] = "pgsnap"

	source := o.db
	if source == "" && o.url != "" {
		source = cfg.Database
	}
	source = firstNonEmpty(source, os.Getenv("PGSNAP_DB"), conf.Database, cfg.Database)
	if needSource {
		switch source {
		case "":
			return nil, "", errors.New("no database to work on: pass -d <name>, set PGSNAP_DB, put the database in the URL or in " + configName)
		case o.maint:
			if o.db == "" {
				return nil, "", fmt.Errorf("no database to work on: the connection settings point at %q, the server's maintenance database. Pass -d <name> (or -d %s if your data really lives there)", source, source)
			}
		}
	}
	cfg.Database = o.maint
	if source == o.maint {
		cfg.Database = "template1"
	}
	return cfg, source, nil
}

// normalizeURL accepts the URL spellings other tools use for Postgres:
// SQLAlchemy's postgresql+driver://, dj-database-url's postgis:// and
// pgsql://, and JDBC's jdbc:postgresql://.
func normalizeURL(s string) string {
	t := strings.TrimPrefix(s, "jdbc:")
	i := strings.Index(t, "://")
	if i <= 0 {
		return s
	}
	scheme, _, _ := strings.Cut(strings.ToLower(t[:i]), "+")
	switch scheme {
	case "postgres", "postgresql", "postgis", "pgsql":
		return "postgres" + t[i:]
	}
	return s
}

func isLocalConfig(cfg *pgx.ConnConfig) bool {
	if !isLocal(cfg.Host) {
		return false
	}
	for _, f := range cfg.Fallbacks {
		if !isLocal(f.Host) {
			return false
		}
	}
	return true
}

func isLocal(host string) bool {
	if host == "" || strings.HasPrefix(host, "/") {
		return true // Unix socket
	}
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	switch {
	case h == "localhost", strings.HasSuffix(h, ".localhost"), h == "host.docker.internal", h == "host.orb.internal":
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func hostOf(cfg *pgx.ConnConfig) string {
	if strings.HasPrefix(cfg.Host, "/") {
		return cfg.Host
	}
	return net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port))
}

func setStrategy(c *snap.Client, s string) error {
	switch s = strings.ToUpper(s); s {
	case "":
		return nil
	case "FILE_COPY", "WAL_LOG":
		if c.Strategy == "" {
			return errors.New("--strategy needs Postgres 15 or newer")
		}
		c.Strategy = s
		return nil
	}
	return fmt.Errorf("unknown strategy %q: use file_copy or wal_log", s)
}

func save(ctx context.Context, c *snap.Client, out io.Writer, source, where string, pos []string, force bool) error {
	name := time.Now().Format("20060102-150405")
	if len(pos) == 1 {
		name = pos[0]
	}
	start := time.Now()
	s, err := c.Save(ctx, source, name, force)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ Saved %s → %s (%s) on %s in %s\n", source, s.Name, size(s.Size), where, since(start))
	return nil
}

func restore(ctx context.Context, c *snap.Client, out io.Writer, source, where, name string, backup bool) error {
	start := time.Now()
	r, err := c.Restore(ctx, source, name, backup)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "✔ Restored %s ← %s on %s in %s\n", source, r.Restored.Name, where, since(start))
	if r.Undo != nil {
		fmt.Fprintf(out, "  previous state kept as %q, undo with: pgsnap restore %s\n", snap.UndoName, snap.UndoName)
	}
	fmt.Fprintln(out, "  restart running apps and workers: their caches still describe the old state")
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Name, s.Source, size(s.Size), ago(s.Created))
	}
	return tw.Flush()
}

func doctor(ctx context.Context, c *snap.Client, out io.Writer, source string, fix bool) error {
	ps, err := c.Doctor(ctx, source)
	if err != nil {
		return err
	}
	if len(ps) == 0 {
		fmt.Fprintf(out, "✔ Nothing to fix for %s\n", source)
		return nil
	}
	left := 0
	for _, p := range ps {
		fmt.Fprintf(out, "✘ %s\n  fix: %s\n", p.What, p.Fix)
		if fix && p.Fixable() {
			if err := c.Repair(ctx, source, p); err != nil {
				return err
			}
			fmt.Fprintln(out, "  ✔ fixed")
			continue
		}
		left++
	}
	switch {
	case left == 0:
		return nil
	case !fix:
		return fmt.Errorf("%d problem(s) found; run 'pgsnap doctor --fix' to repair the ones it can", left)
	default:
		return fmt.Errorf("%d problem(s) need fixing by hand", left)
	}
}

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return version
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func size(n int64) string {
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
