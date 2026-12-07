package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/zaid223r/pgsnap/internal/snap"
)

// With 'pgsnap git init', every git branch gets its own copy of the
// project's database. The app keeps using the same database name: a
// post-checkout hook parks the data of the branch you leave and puts the
// data of the branch you check out in its place (see snap.Switch).
//
// Which branch the database holds is kept in .git/pgsnap.json, so a missed
// checkout (Postgres was down, hooks were skipped) is caught up on the next
// one instead of filing data under the wrong branch.

const (
	hookName   = "post-checkout"
	hookMark   = "# pgsnap-hook"
	chainedExt = ".pre-pgsnap"
	stateName  = "pgsnap.json"
)

type repo struct{ root, common string }

type state struct {
	// Live is the branch whose data the database holds.
	Live string `json:"live"`
	// Set while a switch is under way, so an interrupted one can be
	// finished in the books (see settle).
	Switching string `json:"switching,omitempty"`
	ToParked  bool   `json:"to_parked,omitempty"`
	// Config is the project's config when the hook was set up, for
	// branches that don't have the file.
	Config config `json:"config"`
}

func openRepo() (*repo, error) {
	out, err := git("", "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("not in a git repository: %w", err)
	}
	f := strings.Split(out, "\n")
	if len(f) != 2 {
		return nil, fmt.Errorf("unexpected output from git rev-parse: %q", out)
	}
	return &repo{root: f[0], common: f[1]}, nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// branch is the checked-out branch, "" on a detached HEAD.
func (r *repo) branch() string {
	ref, err := git(r.root, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(ref, "refs/heads/")
}

func (r *repo) branches() (map[string]bool, error) {
	out, err := git(r.root, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	m := map[string]bool{}
	for _, ref := range strings.Fields(out) {
		m[strings.TrimPrefix(ref, "refs/heads/")] = true
	}
	return m, nil
}

// renamedTo finds the existing branch that old was renamed to ('git branch
// -m' copies the reflog over and notes the rename in it).
func (r *repo) renamedTo(old string, branches map[string]bool) string {
	want := "Branch: renamed refs/heads/" + old + " to refs/heads/"
	for b := range branches {
		out, err := git(r.root, "reflog", "show", "--format=%gs", "refs/heads/"+b, "--")
		if err == nil && strings.Contains(out, want) {
			return b
		}
	}
	return ""
}

func (r *repo) statePath() string { return filepath.Join(r.common, stateName) }

func (r *repo) loadState() (*state, error) {
	data, err := os.ReadFile(r.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", r.statePath(), err)
	}
	return &st, nil
}

func (r *repo) saveState(st *state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.statePath() + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, r.statePath())
}

// config is the project's config file, or the copy saved at 'git init'
// when the checked-out branch doesn't have one.
func (r *repo) config(st *state) (*config, error) {
	c, err := readConfig(filepath.Join(r.root, configName))
	if c != nil || err != nil {
		return c, err
	}
	if st != nil && st.Config.Dir != "" {
		saved := st.Config
		saved.Dir = r.root
		return &saved, nil
	}
	return nil, nil
}

func (r *repo) hooksDir() (string, error) {
	return git(r.root, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
}

// runGit runs 'pgsnap git <sub>'.
func runGit(ctx context.Context, o *options, pos []string, out, errOut io.Writer) error {
	sub := pos[0]
	if sub == "hook" {
		// Git ignores what a post-checkout hook says, but passes its exit
		// status on to 'git checkout': report problems without failing it.
		if err := hook(ctx, o, pos[1:], out); err != nil {
			fmt.Fprintln(errOut, "pgsnap:", err)
		}
		return nil
	}
	r, err := openRepo()
	if err != nil {
		return err
	}
	switch sub {
	case "init":
		return gitInit(ctx, o, r, out)
	case "off":
		return gitOff(ctx, o, r, out)
	case "status", "sync", "prune":
		st, err := r.loadState()
		if err != nil {
			return err
		}
		if st == nil {
			return errors.New("pgsnap doesn't follow git in this repository yet: run 'pgsnap git init'")
		}
		s, err := connectProject(ctx, o, r, st, errOut, sub != "status")
		if err != nil {
			return err
		}
		defer s.c.Close(context.Background())
		switch sub {
		case "status":
			return s.status(ctx, out)
		case "sync":
			b := r.branch()
			if b == "" {
				return errors.New("HEAD is detached: check out a branch first")
			}
			return s.follow(ctx, b, out)
		default:
			if o.all {
				_, err := s.prune(ctx, out, func(string) bool { return false })
				return err
			}
			return s.pruneDeleted(ctx, out)
		}
	}
	return fmt.Errorf("unknown command 'git %s' (see 'pgsnap help')", sub)
}

// session is a connection to the server of a repository's database.
type session struct {
	r       *repo
	st      *state
	c       *snap.Client
	source  string
	project string
	where   string
}

func connectProject(ctx context.Context, o *options, r *repo, st *state, errOut io.Writer, changes bool) (*session, error) {
	conf, err := r.config(st)
	if err != nil {
		return nil, err
	}
	if conf == nil {
		return nil, fmt.Errorf("no %s in %s: run 'pgsnap git init'", configName, r.root)
	}
	cfg, source, err := resolve(o, conf, true)
	if err != nil {
		return nil, err
	}
	where := hostOf(cfg)
	if changes && !o.remote && !isLocalConfig(cfg) {
		return nil, fmt.Errorf("refusing to change %s: it isn't on this machine. Set PGSNAP_ALLOW_REMOTE=1 if this really is a development server", where)
	}
	c, err := snap.Connect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	c.Warn = func(s string) { fmt.Fprintln(errOut, "pgsnap: warning:", s) }
	return &session{r: r, st: st, c: c, source: source, project: conf.Project, where: where}, nil
}

// hook handles git's post-checkout: <previous HEAD> <new HEAD> <branch flag>.
func hook(ctx context.Context, o *options, args []string, out io.Writer) error {
	if len(args) != 4 || args[0] != hookName {
		return errors.New("usage: pgsnap git hook post-checkout <old> <new> <flag>")
	}
	// Only branch checkouts count; a previous HEAD of all zeros is a clone or
	// a new worktree, which shouldn't move the shared database.
	if args[3] != "1" || strings.Trim(args[1], "0") == "" {
		return nil
	}
	r, err := openRepo()
	if err != nil {
		return err
	}
	b := r.branch()
	if b == "" {
		return nil // detached: a rebase, a bisect, looking at an old commit
	}
	st, err := r.loadState()
	if err != nil || st == nil {
		if err == nil {
			err = errors.New("this repository has pgsnap's hook but no state: run 'pgsnap git init'")
		}
		return err
	}
	o.remote = o.remote || os.Getenv("PGSNAP_ALLOW_REMOTE") == "1"
	s, err := connectProject(ctx, o, r, st, out, true)
	if err != nil {
		// pgx lists every address it tried; the first and last say enough.
		msg := strings.Split(err.Error(), "\n")
		if len(msg) > 2 {
			msg = []string{msg[0], strings.TrimSpace(msg[len(msg)-1])}
		}
		return fmt.Errorf("couldn't switch the database to %q: %s\n  it still holds %q; run 'pgsnap git sync' to catch up", b, strings.Join(msg, " "), st.Live)
	}
	defer s.c.Close(context.Background())
	if err := s.follow(ctx, b, out); err != nil {
		return fmt.Errorf("couldn't switch the database to %q: %w\n  it still holds %q; run 'pgsnap git sync' to catch up", b, err, s.st.Live)
	}
	return nil
}

// settle finishes the books on a switch that was interrupted after the
// database changed but before the state file did. Switch refuses to start
// when from already has a parked database, so one existing now means it
// went through; so does to's parked database having been moved into place.
func (s *session) settle(ctx context.Context) error {
	if s.st.Switching == "" {
		return nil
	}
	from, err := s.c.Parked(ctx, s.source, s.project, s.st.Live)
	if err != nil {
		return err
	}
	to, err := s.c.Parked(ctx, s.source, s.project, s.st.Switching)
	if err != nil {
		return err
	}
	if from != nil || (s.st.ToParked && to == nil) {
		s.st.Live = s.st.Switching
	}
	s.st.Switching, s.st.ToParked = "", false
	return s.r.saveState(s.st)
}

// follow makes the database hold branch to, then drops the databases of
// deleted branches.
func (s *session) follow(ctx context.Context, to string, out io.Writer) error {
	if err := s.settle(ctx); err != nil {
		return err
	}
	branches, err := s.r.branches()
	if err != nil {
		return err
	}
	if !branches[s.st.Live] {
		if n := s.r.renamedTo(s.st.Live, branches); n != "" {
			s.st.Live = n
			if err := s.r.saveState(s.st); err != nil {
				return err
			}
		}
	}
	// Before switching: the branch being checked out may be a renamed one.
	if err := s.followRenames(ctx, branches, out); err != nil {
		return err
	}
	if s.st.Live != to {
		if p, err := s.c.Parked(ctx, s.source, s.project, s.st.Live); err != nil {
			return err
		} else if p != nil {
			return fmt.Errorf("branch %q already has a parked database, so %q can't be holding its data; see 'pgsnap git status'", s.st.Live, s.source)
		}
		p, err := s.c.Parked(ctx, s.source, s.project, to)
		if err != nil {
			return err
		}
		s.st.Switching, s.st.ToParked = to, p != nil
		if err := s.r.saveState(s.st); err != nil {
			return err
		}
		start, from := time.Now(), s.st.Live
		res, err := s.c.Switch(ctx, s.source, s.project, from, to)
		if err != nil {
			return errors.Join(err, s.settle(ctx))
		}
		s.st.Live, s.st.Switching, s.st.ToParked = to, "", false
		if err := s.r.saveState(s.st); err != nil {
			return err
		}
		switch {
		case res.Copied:
			fmt.Fprintf(out, "pgsnap: %s starts with a copy of %s's data (%s, %s)\n", to, from, size(res.Parked.Size), since(start))
		case res.Parked == nil && p == nil:
			fmt.Fprintf(out, "pgsnap: %s doesn't exist yet; when it does, it's %s's\n", s.source, to)
		default:
			fmt.Fprintf(out, "pgsnap: %s now holds %s's data (%s)\n", s.source, to, since(start))
		}
	}
	return s.pruneDeleted(ctx, out)
}

// pruneDeleted drops the parked databases of branches that no longer exist,
// after moving those of renamed branches to their new names.
func (s *session) pruneDeleted(ctx context.Context, out io.Writer) error {
	branches, err := s.r.branches()
	if err != nil {
		return err
	}
	if len(branches) == 0 {
		return nil // unborn HEAD or a broken repository: don't judge
	}
	if err := s.followRenames(ctx, branches, out); err != nil {
		return err
	}
	_, err = s.prune(ctx, out, func(b string) bool { return branches[b] })
	return err
}

// followRenames moves the parked databases of renamed branches to their
// new names, and marks the old names as handled in branches.
func (s *session) followRenames(ctx context.Context, branches map[string]bool, out io.Writer) error {
	bs, err := s.c.Branches(ctx, s.source)
	if err != nil {
		return err
	}
	parked := map[string]bool{}
	for _, b := range bs {
		if b.Project == s.project {
			parked[b.Branch] = true
		}
	}
	for _, b := range bs {
		if b.Project != s.project || branches[b.Branch] {
			continue
		}
		n := s.r.renamedTo(b.Branch, branches)
		if n == "" || n == s.st.Live || parked[n] {
			continue
		}
		if err := s.c.RenameBranch(ctx, s.source, s.project, b.Branch, n); err != nil {
			return err
		}
		parked[n] = true
		fmt.Fprintf(out, "pgsnap: %s was renamed to %s; its database moved with it\n", b.Branch, n)
	}
	return nil
}

func (s *session) prune(ctx context.Context, out io.Writer, keep func(string) bool) ([]snap.Snapshot, error) {
	dropped, err := s.c.Prune(ctx, s.source, s.project, keep)
	for _, d := range dropped {
		fmt.Fprintf(out, "pgsnap: dropped the database of deleted branch %s (%s)\n", d.Branch, size(d.Size))
	}
	return dropped, err
}

func (s *session) status(ctx context.Context, out io.Writer) error {
	if err := s.settle(ctx); err != nil {
		return err
	}
	bs, err := s.c.Branches(ctx, s.source)
	if err != nil {
		return err
	}
	branches, err := s.r.branches()
	if err != nil {
		return err
	}
	cur := s.r.branch()
	fmt.Fprintf(out, "%s on %s holds the data of %s\n", s.source, s.where, s.st.Live)
	if cur != "" && cur != s.st.Live {
		fmt.Fprintf(out, "but %s is checked out: run 'pgsnap git sync'\n", cur)
	}
	tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(out)
	fmt.Fprintln(tw, "BRANCH\tSIZE\tPARKED")
	fmt.Fprintf(tw, "%s\t\tin place\n", s.st.Live)
	others := 0
	for _, b := range bs {
		if b.Project != s.project {
			others++
			continue
		}
		parked := ago(b.Created)
		if !branches[b.Branch] {
			parked += " (branch deleted: dropped on the next checkout)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", b.Branch, size(b.Size), parked)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if others > 0 {
		fmt.Fprintf(out, "\n%d branch database(s) of %s belong to other projects: two projects sharing one database overwrite each other's data\n", others, s.source)
	}
	return nil
}

func gitInit(ctx context.Context, o *options, r *repo, out io.Writer) error {
	b := r.branch()
	if b == "" {
		return errors.New("HEAD is detached: check out a branch first")
	}
	st, err := r.loadState()
	if err != nil {
		return err
	}
	confPath := filepath.Join(r.root, configName)
	conf, err := readConfig(confPath)
	if err != nil {
		return err
	}
	created := conf == nil
	if created {
		conf = &config{Dir: r.root}
		if o.url == "" {
			if vars, _ := (&config{Dir: r.root, EnvFile: ".env"}).envFileVars(); vars["DATABASE_URL"] != "" || vars["PGSNAP_URL"] != "" {
				conf.EnvFile = ".env"
			}
		} else if u, ok := withoutPassword(o.url); ok {
			conf.URL = u
		}
	}
	addProject := conf.Project == ""
	if addProject {
		conf.Project = newProjectID(r.root)
	}
	cfg, source, err := resolve(o, conf, true)
	if err != nil {
		return err
	}
	if conf.Database == "" {
		conf.Database = source
	}
	where := hostOf(cfg)
	if !o.remote && !isLocalConfig(cfg) {
		return fmt.Errorf("refusing to follow git on %s: it isn't on this machine. Pass --allow-remote if this really is a development server", where)
	}
	c, err := snap.Connect(ctx, cfg)
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	bs, err := c.Branches(ctx, source)
	if err != nil {
		return err
	}
	for _, p := range bs {
		if p.Project != conf.Project && !o.force {
			return fmt.Errorf("database %q already has branch databases of project %q: two projects sharing one database overwrite each other's data. Give this one its own database in %s (or pass --force)", source, p.Project, configName)
		}
	}
	// Turned on again after 'git off': the database still holds the branch
	// the state says, so catch up from there below. The first time, the
	// data in place counts as the checked-out branch's.
	resume := st != nil && st.Live != "" && st.Config.Project == conf.Project
	if !resume {
		if p, err := c.Parked(ctx, source, conf.Project, b); err != nil {
			return err
		} else if p != nil {
			return fmt.Errorf("branch %q already has a parked database (%s), so pgsnap can't tell whose data %q holds. Check out the branch it belongs to and run 'pgsnap git init' there, or drop the parked one with 'pgsnap rm @%s'", b, p.DBName, source, b)
		}
	}

	switch {
	case created:
		if err := os.WriteFile(confPath, []byte(renderConfig(conf)), 0o644); err != nil {
			return err
		}
	case addProject:
		f, err := os.OpenFile(confPath, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(f, "\n# Names this project's branch databases, so projects sharing a server don't touch each other's.\nproject = %s\n", quote(conf.Project))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	installed, note, err := installHook(r, o.force)
	if err != nil {
		return err
	}
	if !resume {
		st = &state{Live: b}
	}
	st.Config = *conf
	if err := r.saveState(st); err != nil {
		return err
	}

	verb := "uses"
	if created {
		verb = "wrote"
	}
	if installed {
		fmt.Fprintf(out, "✔ pgsnap follows git in %s\n", filepath.Base(r.root))
	} else {
		fmt.Fprintf(out, "✔ pgsnap is set up in %s; one step left (below)\n", filepath.Base(r.root))
	}
	fmt.Fprintf(out, "  database   %s on %s (%s %s)\n", source, where, verb, configName)
	if resume && st.Live != b {
		s := &session{r: r, st: st, c: c, source: source, project: conf.Project, where: where}
		if err := s.follow(ctx, b, out); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(out, "  %-10s holds the current data\n", b)
	}
	if installed {
		fmt.Fprintln(out, "  on checkout, each branch gets its own copy; a new branch starts as a copy of the one you left,")
		fmt.Fprintln(out, "  and the databases of deleted branches are dropped. 'pgsnap git off' stops this.")
		fmt.Fprintln(out, "  checkout ends the sessions on the database, so apps reconnect to the new branch's data")
	}
	if note != "" {
		fmt.Fprintln(out, note)
	}
	if created {
		fmt.Fprintf(out, "  commit %s so your team gets the same setup (it holds no password)\n", configName)
	}
	return nil
}

func renderConfig(c *config) string {
	var b strings.Builder
	b.WriteString("# pgsnap: https://github.com/zaid223r/pgsnap\n")
	b.WriteString("# Safe to commit: keep passwords out (use env_file, PGPASSWORD or ~/.pgpass).\n\n")
	b.WriteString("# The database your app uses.\n")
	fmt.Fprintf(&b, "database = %s\n\n", quote(c.Database))
	b.WriteString("# Names this project's branch databases, so projects sharing a server don't touch each other's.\n")
	fmt.Fprintf(&b, "project = %s\n\n", quote(c.Project))
	b.WriteString("# A dotenv file to read DATABASE_URL (or PGSNAP_URL) from.\n")
	if c.EnvFile != "" {
		fmt.Fprintf(&b, "env_file = %s\n\n", quote(c.EnvFile))
	} else {
		b.WriteString("# env_file = \".env\"\n\n")
	}
	b.WriteString("# Or the connection URL itself, without the password.\n")
	if c.URL != "" {
		fmt.Fprintf(&b, "url = %s\n", quote(c.URL))
	} else {
		b.WriteString("# url = \"postgres://postgres@localhost:5432/" + c.Database + "\"\n")
	}
	return b.String()
}

// newProjectID names a project after its directory, plus a random part
// for different checkouts that share a name.
func newProjectID(root string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(filepath.Base(root)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 24 {
		name = name[:24]
	}
	if name == "" {
		name = "project"
	}
	var rnd [2]byte
	_, _ = rand.Read(rnd[:])
	return name + "-" + hex.EncodeToString(rnd[:])
}

func hookScript() string {
	exe, err := os.Executable()
	if err != nil {
		exe = "pgsnap"
	}
	return `#!/bin/sh
` + hookMark + `: gives each git branch its own copy of the database.
# Installed by 'pgsnap git init'; 'pgsnap git off' removes it.
pgsnap=$(command -v pgsnap || echo ` + shellQuote(exe) + `)
if [ -x "$pgsnap" ]; then
	"$pgsnap" git hook post-checkout "$@"
fi
if [ -x "$0` + chainedExt + `" ]; then
	exec "$0` + chainedExt + `" "$@"
fi
`
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// installHook writes the post-checkout hook, keeping one that's already
// there as <hook>.pre-pgsnap and running it afterwards. Hook managers that
// rewrite their hooks get instructions instead.
func installHook(r *repo, force bool) (bool, string, error) {
	dir, err := r.hooksDir()
	if err != nil {
		return false, "", err
	}
	if !force {
		if strings.Contains(filepath.ToSlash(dir), "/.husky") {
			return false, `  husky manages this repository's hooks: add this line to .husky/post-checkout
    pgsnap git hook post-checkout "$@"`, nil
		}
		for _, f := range []string{"lefthook.yml", "lefthook.yaml", ".lefthook.yml", ".lefthook.yaml"} {
			if _, err := os.Stat(filepath.Join(r.root, f)); err == nil {
				return false, `  lefthook manages this repository's hooks: add this to ` + f + `, then run 'lefthook install'
    post-checkout:
      commands:
        pgsnap:
          run: pgsnap git hook post-checkout {1} {2} {3}`, nil
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, "", err
	}
	path := filepath.Join(dir, hookName)
	cur, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, "", err
	case bytes.Contains(cur, []byte(hookMark)):
		// Ours already; rewrite it in case pgsnap moved.
	default:
		if _, err := os.Stat(path + chainedExt); err == nil {
			return false, "", fmt.Errorf("both %s and %s exist; move one of them away first", path, path+chainedExt)
		}
		if err := os.Rename(path, path+chainedExt); err != nil {
			return false, "", err
		}
	}
	return true, "", os.WriteFile(path, []byte(hookScript()), 0o755)
}

func gitOff(ctx context.Context, o *options, r *repo, out io.Writer) error {
	dir, err := r.hooksDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, hookName)
	cur, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) || (err == nil && !bytes.Contains(cur, []byte(hookMark))):
		fmt.Fprintf(out, "pgsnap's hook isn't installed in %s\n", dir)
	case err != nil:
		return err
	default:
		if err := os.Remove(path); err != nil {
			return err
		}
		if _, err := os.Stat(path + chainedExt); err == nil {
			if err := os.Rename(path+chainedExt, path); err != nil {
				return err
			}
		}
		fmt.Fprintln(out, "✔ pgsnap no longer follows git here; the database stays as it is")
	}
	// Say what's left behind, if the server can be reached.
	st, err := r.loadState()
	if err != nil || st == nil {
		return err
	}
	s, err := connectProject(ctx, o, r, st, io.Discard, false)
	if err != nil {
		return nil
	}
	defer s.c.Close(context.Background())
	bs, err := s.c.Branches(ctx, s.source)
	if err != nil {
		return nil
	}
	n := 0
	for _, b := range bs {
		if b.Project == s.project {
			n++
		}
	}
	if n > 0 {
		fmt.Fprintf(out, "  %d branch database(s) kept: 'pgsnap git status' lists them, 'pgsnap git prune --all' drops them\n", n)
	}
	return nil
}
