// Package snap implements database snapshots on top of
// CREATE DATABASE ... TEMPLATE. A snapshot is an ordinary database that
// nobody can connect to; its metadata lives in the database comment, so
// pgsnap keeps no state of its own.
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
)

var (
	ErrNotFound = errors.New("snapshot not found")
	ErrExists   = errors.New("snapshot already exists")

	nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// Meta is stored as JSON in the snapshot database's comment.
type Meta struct {
	Tool    string    `json:"tool"`
	Version int       `json:"v"`
	Source  string    `json:"source"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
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
		return fmt.Errorf("invalid snapshot name %q: use letters, digits, '.', '_' and '-'", name)
	}
	return nil
}

// DBName is the database that holds snapshot name of source.
func DBName(source, name string) (string, error) {
	db := "pgsnap_" + source + "__" + name
	if len(db) > maxIdentBytes {
		return "", fmt.Errorf("snapshot database name %q is longer than %d bytes; use a shorter snapshot name", db, maxIdentBytes)
	}
	return db, nil
}

// List returns snapshots, all of them when source is empty.
func (c *Client) List(ctx context.Context, source string) ([]Snapshot, error) {
	rows, err := c.conn.Query(ctx, `
		SELECT datname, pg_get_userbyid(datdba), coalesce(shobj_description(oid, 'pg_database'), ''), pg_database_size(oid)
		FROM pg_database
		WHERE datname LIKE 'pgsnap\_%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Snapshot
	for rows.Next() {
		var s Snapshot
		var comment string
		if err := rows.Scan(&s.DBName, &s.Owner, &comment, &s.Size); err != nil {
			return nil, err
		}
		if json.Unmarshal([]byte(comment), &s.Meta) != nil || s.Tool != tool {
			continue
		}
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

type dbInfo struct {
	exists    bool
	owner     string
	allowConn bool
	comment   *string
}

func (c *Client) info(ctx context.Context, db string) (dbInfo, error) {
	var i dbInfo
	err := c.conn.QueryRow(ctx, `
		SELECT pg_get_userbyid(datdba), datallowconn, shobj_description(oid, 'pg_database')
		FROM pg_database WHERE datname = $1`, db).Scan(&i.owner, &i.allowConn, &i.comment)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, nil
	}
	i.exists = err == nil
	return i, err
}

// Save snapshots source as name. With force, an existing snapshot of the
// same name is replaced.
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
	src, err := c.info(ctx, source)
	if err != nil {
		return nil, err
	}
	if !src.exists {
		return nil, fmt.Errorf("database %q does not exist", source)
	}
	if err := c.clearTarget(ctx, target, force); err != nil {
		return nil, err
	}

	unlock, err := c.lockOut(ctx, source, src.allowConn)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := c.exec(ctx, c.createSQL(target, source, src.owner)); err != nil {
		return nil, err
	}
	meta := Meta{Tool: tool, Version: metaVersion, Source: source, Name: name, Created: time.Now().UTC().Truncate(time.Second)}
	if err := c.seal(ctx, target, meta); err != nil {
		_ = c.exec(context.Background(), "DROP DATABASE IF EXISTS "+ident(target))
		return nil, err
	}
	return c.Find(ctx, source, name)
}

// clearTarget makes sure the database name for a new snapshot is free.
func (c *Client) clearTarget(ctx context.Context, target string, force bool) error {
	t, err := c.info(ctx, target)
	if err != nil || !t.exists {
		return err
	}
	if !isOurs(t.comment) {
		return fmt.Errorf("database %q already exists and was not made by pgsnap", target)
	}
	if !force {
		return fmt.Errorf("%w (use --force to replace it)", ErrExists)
	}
	return c.exec(ctx, "DROP DATABASE "+ident(target))
}

// RestoreResult says what Restore did with the database it replaced.
type RestoreResult struct {
	Restored *Snapshot
	// Undo is the snapshot of the replaced state, nil if there was none
	// or backup was off.
	Undo *Snapshot
}

// Restore replaces source with snapshot name. With backup, the replaced
// database is kept as the UndoName snapshot; restoring UndoName swaps the
// two, so it can be toggled back and forth instantly.
func (c *Client) Restore(ctx context.Context, source, name string, backup bool) (_ *RestoreResult, err error) {
	snap, err := c.Find(ctx, source, name)
	if err != nil {
		return nil, err
	}
	cur, err := c.info(ctx, source)
	if err != nil {
		return nil, err
	}
	allow := true
	if cur.exists {
		allow = cur.allowConn
		var unlock func()
		if unlock, err = c.lockOut(ctx, source, cur.allowConn); err != nil {
			return nil, err
		}
		// On success the locked database has been replaced and there is
		// nothing to unlock; on failure, let connections back in.
		defer func() {
			if err != nil {
				unlock()
			}
		}()
	}

	undoDB, err := DBName(source, UndoName)
	if err != nil {
		return nil, err
	}
	undoMeta := Meta{Tool: tool, Version: metaVersion, Source: source, Name: UndoName, Created: time.Now().UTC().Truncate(time.Second)}

	switch {
	case name == UndoName && cur.exists && backup:
		// Swap: current -> tmp, undo -> current, tmp -> undo. Renames only.
		tmp, err2 := DBName(source, "swap")
		if err2 != nil {
			return nil, err2
		}
		if err = c.exec(ctx, "DROP DATABASE IF EXISTS "+ident(tmp)); err != nil {
			return nil, err
		}
		if err = c.rename(ctx, source, tmp); err != nil {
			return nil, err
		}
		if err = c.rename(ctx, undoDB, source); err != nil {
			_ = c.rename(context.Background(), tmp, source)
			return nil, err
		}
		if err = c.rename(ctx, tmp, undoDB); err != nil {
			return nil, err
		}
		if err = c.seal(ctx, undoDB, undoMeta); err != nil {
			return nil, err
		}
		err = c.unseal(ctx, source, cur.comment, allow)
		return c.result(ctx, snap, source, true, err)

	case name == UndoName:
		// No backup wanted (or nothing to back up): the undo snapshot becomes the database.
		if cur.exists {
			if err = c.exec(ctx, "DROP DATABASE "+ident(source)); err != nil {
				return nil, err
			}
		}
		if err = c.rename(ctx, undoDB, source); err != nil {
			return nil, err
		}
		err = c.unseal(ctx, source, nil, allow)
		return c.result(ctx, snap, source, false, err)
	}

	keptUndo := false
	if cur.exists {
		if backup {
			if err = c.clearTarget(ctx, undoDB, true); err != nil {
				return nil, err
			}
			if err = c.rename(ctx, source, undoDB); err != nil {
				return nil, err
			}
			if err = c.seal(ctx, undoDB, undoMeta); err != nil {
				_ = c.rename(context.Background(), undoDB, source)
				return nil, err
			}
			keptUndo = true
		} else if err = c.exec(ctx, "DROP DATABASE "+ident(source)); err != nil {
			return nil, err
		}
	}

	if err = c.exec(ctx, c.createSQL(source, snap.DBName, snap.Owner)); err != nil {
		if keptUndo {
			// Put the original back where it was.
			bg := context.Background()
			if c.rename(bg, undoDB, source) == nil {
				_ = c.unseal(bg, source, cur.comment, allow)
			}
		}
		return nil, err
	}
	if !allow {
		if err = c.exec(ctx, "ALTER DATABASE "+ident(source)+" ALLOW_CONNECTIONS false"); err != nil {
			return nil, err
		}
	}
	return c.result(ctx, snap, source, keptUndo, nil)
}

func (c *Client) result(ctx context.Context, snap *Snapshot, source string, undo bool, err error) (*RestoreResult, error) {
	if err != nil {
		return nil, err
	}
	r := &RestoreResult{Restored: snap}
	if undo {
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
	return c.exec(ctx, "DROP DATABASE "+ident(snap.DBName))
}

func (c *Client) createSQL(db, template, owner string) string {
	q := fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s OWNER %s", ident(db), ident(template), ident(owner))
	if c.Strategy != "" {
		q += " STRATEGY " + c.Strategy
	}
	return q
}

// seal marks db as a snapshot: no connections, metadata in the comment.
func (c *Client) seal(ctx context.Context, db string, m Meta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := c.exec(ctx, "ALTER DATABASE "+ident(db)+" ALLOW_CONNECTIONS false"); err != nil {
		return err
	}
	return c.exec(ctx, "COMMENT ON DATABASE "+ident(db)+" IS "+literal(string(b)))
}

// unseal turns a snapshot back into a normal database.
func (c *Client) unseal(ctx context.Context, db string, comment *string, allow bool) error {
	cm := "NULL"
	if comment != nil && !isOurs(comment) {
		cm = literal(*comment)
	}
	if err := c.exec(ctx, "COMMENT ON DATABASE "+ident(db)+" IS "+cm); err != nil {
		return err
	}
	return c.exec(ctx, fmt.Sprintf("ALTER DATABASE %s ALLOW_CONNECTIONS %t", ident(db), allow))
}

func (c *Client) rename(ctx context.Context, from, to string) error {
	return c.exec(ctx, "ALTER DATABASE "+ident(from)+" RENAME TO "+ident(to))
}

// lockOut stops new connections to db and ends existing ones. The returned
// func restores the previous ALLOW_CONNECTIONS setting.
func (c *Client) lockOut(ctx context.Context, db string, wasAllowed bool) (func(), error) {
	if err := c.exec(ctx, "ALTER DATABASE "+ident(db)+" ALLOW_CONNECTIONS false"); err != nil {
		return nil, err
	}
	unlock := func() {
		if wasAllowed {
			_ = c.exec(context.Background(), "ALTER DATABASE "+ident(db)+" ALLOW_CONNECTIONS true")
		}
	}
	deadline := time.Now().Add(c.Wait)
	for {
		var n int
		err := c.conn.QueryRow(ctx, `
			SELECT count(pg_terminate_backend(pid))
			FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, db).Scan(&n)
		if err != nil {
			unlock()
			return nil, err
		}
		if n == 0 {
			return unlock, nil
		}
		if time.Now().After(deadline) {
			unlock()
			return nil, fmt.Errorf("%d session(s) are still connected to %q", n, db)
		}
		select {
		case <-ctx.Done():
			unlock()
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *Client) exec(ctx context.Context, sql string) error {
	_, err := c.conn.Exec(ctx, sql)
	return err
}

func isOurs(comment *string) bool {
	if comment == nil {
		return false
	}
	var m Meta
	return json.Unmarshal([]byte(*comment), &m) == nil && m.Tool == tool
}

func ident(s string) string { return pgx.Identifier{s}.Sanitize() }

func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
