// Package snap implements database snapshots on top of
// CREATE DATABASE ... TEMPLATE. A snapshot is an ordinary database that
// nobody can connect to; its metadata lives in the database comment, so
// pgsnap keeps no state of its own.
//
// Safety rules:
//   - The user's database only ever changes by renames done in one
//     transaction, so an interrupted run leaves the old state or the new
//     one, never something in between.
//   - Slow copies are made beside it under temporary names (which no
//     snapshot name can produce) and only swapped in by that transaction.
//   - Statements never see cancellation: an interrupted statement would
//     close the connection and leave nothing to clean up with. Cancellation
//     is checked between steps instead.
//   - Anything an interrupted run leaves behind is found by Doctor.
package snap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	tool          = "pgsnap"
	metaVersion   = 1
	maxIdentBytes = 63

	// UndoName is the snapshot restore keeps of the state it replaced.
	UndoName = "pre-restore"

	// Temporary names. '~' can't appear in a snapshot name.
	tmpNew = "~new"
	tmpOld = "~old"
)

var (
	ErrNotFound = errors.New("snapshot not found")
	ErrExists   = errors.New("snapshot already exists")
	ErrBusy     = errors.New("another pgsnap is running")

	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// Meta is stored as JSON in the snapshot database's comment.
type Meta struct {
	Tool    string    `json:"tool"`
	Version int       `json:"v"`
	Source  string    `json:"source"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
	// Set on the databases that park a git branch's data (see Switch).
	Branch  string `json:"branch,omitempty"`
	Project string `json:"project,omitempty"`
}

type Snapshot struct {
	Meta
	DBName string
	Owner  string
	Size   int64
}

// Client runs snapshot operations over a connection to a maintenance
// database (never the one being snapshotted).
type Client struct {
	conn *pgx.Conn
	// Strategy is passed to CREATE DATABASE (Postgres 15+). FILE_COPY copies
	// the data directory instead of WAL-logging every block, which is much
	// faster for anything but tiny databases.
	Strategy string
	// Wait is how long to wait for other sessions to leave a database.
	Wait time.Duration
	// Warn receives notes worth showing the user. Nil drops them.
	Warn func(string)

	failAt string // tests: fail when this step is reached
}

func Connect(ctx context.Context, cfg *pgx.ConnConfig) (*Client, error) {
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var ver int
	if err := conn.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&ver); err != nil {
		conn.Close(ctx)
		return nil, err
	}
	c := &Client{conn: conn, Wait: 5 * time.Second}
	if ver >= 150000 {
		c.Strategy = "FILE_COPY"
	}
	return c, nil
}

func (c *Client) Close(ctx context.Context) error { return c.conn.Close(ctx) }

// ValidName reports whether name can be used as a snapshot name.
func ValidName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid snapshot name %q: use letters, digits, '.', '_' and '-', starting with a letter or digit", name)
	}
	if strings.Contains(name, "__") {
		return fmt.Errorf("invalid snapshot name %q: '__' separates the database and snapshot names, so it can't appear in a snapshot name", name)
	}
	return nil
}

// DBName is the database that holds snapshot name of source.
func DBName(source, name string) (string, error) {
	db := "pgsnap_" + source + "__" + name
	if len(db) > maxIdentBytes {
		return "", fmt.Errorf("snapshot database name %q would be longer than Postgres's %d-byte limit; use a shorter snapshot name", db, maxIdentBytes)
	}
	return db, nil
}

// names are the databases one operation on source may touch.
type names struct{ undo, new, old string }

func namesFor(source string) (n names, err error) {
	if n.undo, err = DBName(source, UndoName); err != nil {
		return n, fmt.Errorf("database name %q is too long for pgsnap: %w", source, err)
	}
	n.new, _ = DBName(source, tmpNew) // shorter than undo
	n.old, _ = DBName(source, tmpOld)
	return n, nil
}

// List returns snapshots, all of them when source is empty.
func (c *Client) List(ctx context.Context, source string) ([]Snapshot, error) {
	rows, err := c.conn.Query(nc(ctx), `
		SELECT datname, pg_get_userbyid(datdba), shobj_description(oid, 'pg_database'), pg_database_size(oid)
		FROM pg_database
		WHERE datname LIKE 'pgsnap\_%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		var s Snapshot
		var comment *string
		if err := rows.Scan(&s.DBName, &s.Owner, &comment, &s.Size); err != nil {
			return nil, err
		}
		m, ok := parseMeta(comment)
		if !ok {
			continue
		}
		s.Meta = m
		if source == "" || s.Source == source {
			out = append(out, s)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Created.Before(out[j].Created)
	})
	return out, nil
}

func (c *Client) Find(ctx context.Context, source, name string) (*Snapshot, error) {
	all, err := c.List(ctx, source)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Name == name {
			return &all[i], nil
		}
	}
	return nil, fmt.Errorf("%w: %q of database %q", ErrNotFound, name, source)
}

// Save snapshots source as name. With force, an existing snapshot of the
// same name is replaced, but only once the new copy is complete.
func (c *Client) Save(ctx context.Context, source, name string, force bool) (*Snapshot, error) {
	if err := ValidName(name); err != nil {
		return nil, err
	}
	if name == UndoName {
		return nil, fmt.Errorf("%q is reserved for the state restore replaces", UndoName)
	}
	target, err := DBName(source, name)
	if err != nil {
		return nil, err
	}
	n, err := namesFor(source)
	if err != nil {
		return nil, err
	}
	src, release, err := c.begin(ctx, source, n)
	if err != nil {
		return nil, err
	}
	defer release()
	if !src.exists {
		return nil, fmt.Errorf("database %q does not exist", source)
	}
	t, err := c.info(ctx, target)
	if err != nil {
		return nil, err
	}
	if t.exists {
		if m, ok := parseMeta(t.comment); !ok || m.Source != source || m.Name != name {
			return nil, fmt.Errorf("database %q already exists and isn't pgsnap's snapshot %q of %q", target, name, source)
		}
		if !force {
			return nil, fmt.Errorf("%w (use --force to replace it)", ErrExists)
		}
	}

	// The copy needs the source to itself; hold it only for the copy.
	unlock, err := c.lockOut(ctx, source, src.allowConn)
	if err != nil {
		return nil, err
	}
	err = c.step(ctx, "save:create")
	if err == nil {
		err = c.exec(ctx, c.createSQL(n.new, source, src.owner))
	}
	if uerr := unlock(); uerr != nil {
		err = errors.Join(err, fmt.Errorf("letting connections back into %q: %w (run 'pgsnap doctor --fix')", source, uerr))
	}
	if err == nil {
		err = c.step(ctx, "save:commit")
	}
	if err != nil {
		return nil, c.abandon(ctx, err, n.new)
	}

	meta := Meta{Tool: tool, Version: metaVersion, Source: source, Name: name, Created: time.Now().UTC().Truncate(time.Second)}
	var stmts []string
	if t.exists {
		stmts = append(stmts, renameSQL(target, n.old))
	}
	stmts = append(stmts, renameSQL(n.new, target))
	stmts = append(stmts, sealSQL(target, meta)...)
	if err := c.inTx(ctx, stmts); err != nil {
		return nil, c.abandon(ctx, err, n.new)
	}
	if t.exists {
		c.dropLeftover(ctx, n.old)
	}
	return c.Find(ctx, source, name)
}

// RestoreResult says what Restore did with the database it replaced.
type RestoreResult struct {
	Restored *Snapshot
	// Undo is the snapshot of the replaced state, nil if there was none
	// or backup was off.
	Undo *Snapshot
}

// Restore replaces source with snapshot name. With backup, the replaced
// database is kept as the UndoName snapshot (replacing any earlier one);
// restoring UndoName swaps the two, so it toggles instantly.
func (c *Client) Restore(ctx context.Context, source, name string, backup bool) (*RestoreResult, error) {
	n, err := namesFor(source)
	if err != nil {
		return nil, err
	}
	cur, release, err := c.begin(ctx, source, n)
	if err != nil {
		return nil, err
	}
	defer release()
	snap, err := c.Find(ctx, source, name)
	if err != nil {
		return nil, err
	}
	isUndo := name == UndoName
	undo, err := c.info(ctx, n.undo)
	if err != nil {
		return nil, err
	}
	if undo.exists {
		if m, ok := parseMeta(undo.comment); !ok || m.Source != source || m.Name != UndoName {
			return nil, fmt.Errorf("database %q exists but isn't pgsnap's %q snapshot of %q", n.undo, UndoName, source)
		}
	}
	allow, comment := true, (*string)(nil)
	if cur.exists {
		allow, comment = cur.allowConn, cur.comment
	}

	// The slow copy, made beside the database while it is still in use.
	if !isUndo {
		err = c.step(ctx, "restore:create")
		if err == nil {
			err = c.exec(ctx, c.createSQL(n.new, snap.DBName, snap.Owner))
		}
		if err != nil {
			return nil, c.abandon(ctx, err, n.new)
		}
	}
	fail := func(err error) (*RestoreResult, error) {
		if !isUndo {
			err = c.abandon(ctx, err, n.new)
		}
		return nil, err
	}

	unlock := func() error { return nil }
	if cur.exists {
		if unlock, err = c.lockOut(ctx, source, cur.allowConn); err != nil {
			return fail(err)
		}
	}
	if err := c.step(ctx, "restore:commit"); err != nil {
		return fail(errors.Join(err, unlock()))
	}

	undoMeta := Meta{Tool: tool, Version: metaVersion, Source: source, Name: UndoName, Created: time.Now().UTC().Truncate(time.Second)}
	var stmts []string
	dropOld, keptUndo := false, false
	switch {
	case isUndo && cur.exists && backup:
		// Swap the two. n.new is just a free name inside this transaction.
		stmts = append(stmts, renameSQL(source, n.new), renameSQL(n.undo, source), renameSQL(n.new, n.undo))
		stmts = append(stmts, sealSQL(n.undo, undoMeta)...)
		keptUndo = true
	case isUndo:
		if cur.exists {
			stmts = append(stmts, renameSQL(source, n.old))
			dropOld = true
		}
		stmts = append(stmts, renameSQL(n.undo, source))
	default:
		if cur.exists && backup {
			if undo.exists {
				stmts = append(stmts, renameSQL(n.undo, n.old))
				dropOld = true
			}
			stmts = append(stmts, renameSQL(source, n.undo))
			stmts = append(stmts, sealSQL(n.undo, undoMeta)...)
			keptUndo = true
		} else if cur.exists {
			stmts = append(stmts, renameSQL(source, n.old))
			dropOld = true
		}
		stmts = append(stmts, renameSQL(n.new, source))
	}
	stmts = append(stmts, unsealSQL(source, comment, allow)...)
	if err := c.inTx(ctx, stmts); err != nil {
		return fail(errors.Join(err, unlock()))
	}
	// Committed: the database that was locked out now has another name.
	if dropOld {
		c.dropLeftover(ctx, n.old)
	}
	r := &RestoreResult{Restored: snap}
	if keptUndo {
		if r.Undo, err = c.Find(ctx, source, UndoName); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Remove deletes snapshot name of source.
func (c *Client) Remove(ctx context.Context, source, name string) error {
	snap, err := c.Find(ctx, source, name)
	if err != nil {
		return err
	}
	release, err := c.claim(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	if name == UndoName {
		cur, err := c.info(ctx, source)
		if err != nil {
			return err
		}
		if !cur.exists {
			return fmt.Errorf("database %q doesn't exist and %q is its last copy; run 'pgsnap restore %s' instead", source, UndoName, UndoName)
		}
	}
	return c.exec(ctx, "DROP DATABASE "+ident(snap.DBName))
}

// Problem is something an interrupted run (or a hand edit) left behind.
type Problem struct {
	What string
	Fix  string
	sql  []string // run by Repair; empty when the fix is up to the user
}

func (p Problem) Fixable() bool { return len(p.sql) > 0 }

// Doctor looks for anything that would trip up pgsnap or the user's app.
func (c *Client) Doctor(ctx context.Context, source string) ([]Problem, error) {
	n, err := namesFor(source)
	if err != nil {
		return nil, err
	}
	release, err := c.claim(ctx, source)
	if err != nil {
		return nil, err
	}
	defer release()
	cur, err := c.info(ctx, source)
	if err != nil {
		return nil, err
	}
	var ps []Problem
	if !cur.exists {
		undo, err := c.info(ctx, n.undo)
		if err != nil {
			return nil, err
		}
		if m, ok := parseMeta(undo.comment); undo.exists && ok && m.Source == source {
			ps = append(ps, Problem{
				What: fmt.Sprintf("database %q is missing, but its %q snapshot exists", source, UndoName),
				Fix:  "rename the snapshot back into place",
				sql:  append([]string{renameSQL(n.undo, source)}, unsealSQL(source, nil, true)...),
			})
		} else if snaps, err := c.List(ctx, source); err != nil {
			return nil, err
		} else if len(snaps) > 0 {
			ps = append(ps, Problem{What: fmt.Sprintf("database %q is missing", source), Fix: "run 'pgsnap restore <name>' with one of its snapshots"})
		}
	} else if !cur.allowConn {
		ps = append(ps, Problem{
			What: fmt.Sprintf("connections to %q are blocked (ALLOW_CONNECTIONS false), and no pgsnap is running", source),
			Fix:  "allow connections again",
			sql:  []string{"ALTER DATABASE " + ident(source) + " ALLOW_CONNECTIONS true"},
		})
	}
	for _, t := range []struct{ db, what string }{
		{n.new, "an unfinished copy from an interrupted run"},
		{n.old, "a replaced copy an interrupted run didn't remove"},
	} {
		i, err := c.info(ctx, t.db)
		if err != nil {
			return nil, err
		}
		if i.exists {
			ps = append(ps, Problem{What: fmt.Sprintf("%q is %s", t.db, t.what), Fix: "drop it", sql: []string{"DROP DATABASE " + ident(t.db)}})
		}
	}
	return ps, nil
}

// Repair applies p's fix.
func (c *Client) Repair(ctx context.Context, source string, p Problem) error {
	if !p.Fixable() {
		return fmt.Errorf("no automatic fix: %s", p.Fix)
	}
	release, err := c.claim(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	if len(p.sql) == 1 {
		return c.exec(ctx, p.sql[0])
	}
	return c.inTx(ctx, p.sql)
}

// begin checks what every changing command needs, takes the per-database
// lock and returns what it found about source.
func (c *Client) begin(ctx context.Context, source string, n names) (src dbInfo, release func(), err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	var can bool
	if err = c.conn.QueryRow(nc(ctx), "SELECT rolsuper OR rolcreatedb FROM pg_roles WHERE rolname = current_user").Scan(&can); err != nil {
		return
	}
	if !can {
		err = errors.New("the connecting role can't create databases: it needs CREATEDB or superuser")
		return
	}
	if release, err = c.claim(ctx, source); err != nil {
		return
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	if src, err = c.info(ctx, source); err != nil {
		return
	}
	if src.exists && !src.canManage {
		err = fmt.Errorf("the connecting role isn't the owner of %q: copying and renaming it needs the owner or a superuser", source)
		return
	}
	for _, db := range []string{n.new, n.old} {
		var i dbInfo
		if i, err = c.info(ctx, db); err != nil {
			return
		}
		if i.exists {
			err = fmt.Errorf("%q is left over from an interrupted run: run 'pgsnap doctor --fix' first", db)
			return
		}
	}
	return
}

// claim takes a session-level advisory lock for source, so two pgsnap runs
// can't work on the same database. Postgres drops it if the process dies.
func (c *Client) claim(ctx context.Context, source string) (func(), error) {
	key := "pgsnap/" + source
	var ok bool
	if err := c.conn.QueryRow(nc(ctx), "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", key).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w on %q", ErrBusy, source)
	}
	return func() {
		_, _ = c.conn.Exec(context.Background(), "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key)
	}, nil
}

type dbInfo struct {
	exists, allowConn, canManage bool
	owner                        string
	comment                      *string
}

func (c *Client) info(ctx context.Context, db string) (dbInfo, error) {
	var i dbInfo
	err := c.conn.QueryRow(nc(ctx), `
		SELECT pg_get_userbyid(d.datdba), d.datallowconn, shobj_description(d.oid, 'pg_database'),
		       r.rolsuper OR pg_has_role(current_user, d.datdba, 'MEMBER')
		FROM pg_database d, pg_roles r
		WHERE d.datname = $1 AND r.rolname = current_user`, db).Scan(&i.owner, &i.allowConn, &i.comment, &i.canManage)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, nil
	}
	i.exists = err == nil
	return i, err
}

// lockOut stops new connections to db and ends existing ones. The returned
// func restores the previous ALLOW_CONNECTIONS setting.
func (c *Client) lockOut(ctx context.Context, db string, wasAllowed bool) (func() error, error) {
	if !wasAllowed {
		c.warn(fmt.Sprintf("connections to %q were already blocked; leaving them that way (if an interrupted pgsnap did that, run 'pgsnap doctor --fix')", db))
	}
	if err := c.exec(ctx, "ALTER DATABASE "+ident(db)+" ALLOW_CONNECTIONS false"); err != nil {
		return nil, err
	}
	unlock := func() error {
		if !wasAllowed {
			return nil
		}
		return c.exec(context.Background(), "ALTER DATABASE "+ident(db)+" ALLOW_CONNECTIONS true")
	}
	fail := func(err error) (func() error, error) { return nil, errors.Join(err, unlock()) }
	deadline := time.Now().Add(c.Wait)
	for {
		var n int
		err := c.conn.QueryRow(nc(ctx), `
			SELECT count(pg_terminate_backend(pid))
			FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, db).Scan(&n)
		if err != nil {
			return fail(fmt.Errorf("could not end the other sessions on %q (ending another role's sessions needs superuser or pg_signal_backend): %w", db, err))
		}
		if n == 0 {
			return unlock, nil
		}
		if time.Now().After(deadline) {
			return fail(fmt.Errorf("%d session(s) are still connected to %q", n, db))
		}
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// abandon drops the temporary copy tmp after err.
func (c *Client) abandon(ctx context.Context, err error, tmp string) error {
	if derr := c.exec(ctx, "DROP DATABASE IF EXISTS "+ident(tmp)); derr != nil {
		return errors.Join(err, fmt.Errorf("could not remove the partial copy %q (run 'pgsnap doctor --fix'): %w", tmp, derr))
	}
	return err
}

func (c *Client) dropLeftover(ctx context.Context, db string) {
	if err := c.exec(ctx, "DROP DATABASE "+ident(db)); err != nil {
		c.warn(fmt.Sprintf("could not drop the replaced copy %q (run 'pgsnap doctor --fix'): %v", db, err))
	}
}

func (c *Client) inTx(ctx context.Context, stmts []string) error {
	ctx = nc(ctx)
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return err
	}
	for _, s := range stmts {
		if _, err := tx.Exec(ctx, s); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
	}
	return tx.Commit(ctx)
}

func (c *Client) exec(ctx context.Context, sql string) error {
	_, err := c.conn.Exec(nc(ctx), sql)
	return err
}

// step is a point where a run may stop safely: on cancellation, or where a
// test injects a failure.
func (c *Client) step(ctx context.Context, name string) error {
	if c.failAt == name {
		return fmt.Errorf("injected failure at %s", name)
	}
	return ctx.Err()
}

func (c *Client) warn(s string) {
	if c.Warn != nil {
		c.Warn(s)
	}
}

func (c *Client) createSQL(db, template, owner string) string {
	q := fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s OWNER %s", ident(db), ident(template), ident(owner))
	if c.Strategy != "" {
		q += " STRATEGY " + c.Strategy
	}
	return q
}

func renameSQL(from, to string) string {
	return "ALTER DATABASE " + ident(from) + " RENAME TO " + ident(to)
}

// sealSQL marks db as a snapshot: no connections, metadata in the comment.
func sealSQL(db string, m Meta) []string {
	b, _ := json.Marshal(m) // plain struct; can't fail
	return []string{
		"ALTER DATABASE " + ident(db) + " ALLOW_CONNECTIONS false",
		"COMMENT ON DATABASE " + ident(db) + " IS " + literal(string(b)),
	}
}

// unsealSQL turns a snapshot back into a normal database.
func unsealSQL(db string, comment *string, allow bool) []string {
	cm := "NULL"
	if _, ours := parseMeta(comment); comment != nil && !ours {
		cm = literal(*comment)
	}
	return []string{
		"COMMENT ON DATABASE " + ident(db) + " IS " + cm,
		fmt.Sprintf("ALTER DATABASE %s ALLOW_CONNECTIONS %t", ident(db), allow),
	}
}

func parseMeta(comment *string) (Meta, bool) {
	var m Meta
	if comment == nil {
		return m, false
	}
	ok := json.Unmarshal([]byte(*comment), &m) == nil && m.Tool == tool
	return m, ok
}

// nc strips cancellation from ctx; see the package comment.
func nc(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

func ident(s string) string { return pgx.Identifier{s}.Sanitize() }

// literal quotes s as an escape string, which reads the same whatever
// standard_conforming_strings is set to.
func literal(s string) string {
	return "E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(s) + "'"
}
