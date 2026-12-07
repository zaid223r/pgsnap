package snap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"
)

// Branch databases: the app always uses the same database, and each git
// branch that isn't checked out has its data parked beside it as a sealed
// database named pgsnap_<db>__@<branch>. Switching branches is renames in
// one transaction, so it is instant and can't leave a half-switched state.

// ErrOtherProject is returned when a branch database belongs to another
// project that uses the same database name.
var ErrOtherProject = errors.New("belongs to another project")

// BranchDBName is the database that parks branch's data for source. Git
// branch names can't contain '~', so the hashed form of a long name can't
// collide with a short one, and '@' can't start a snapshot name.
func BranchDBName(source, branch string) (string, error) {
	prefix := "pgsnap_" + source + "__@"
	if len(prefix)+12 > maxIdentBytes {
		return "", fmt.Errorf("database name %q is too long to give branches their own copies", source)
	}
	if db := prefix + branch; len(db) <= maxIdentBytes {
		return db, nil
	}
	sum := sha256.Sum256([]byte(branch))
	tag := "~" + hex.EncodeToString(sum[:4])
	keep := maxIdentBytes - len(prefix) - len(tag)
	for keep > 0 && !utf8.RuneStart(branch[keep]) {
		keep--
	}
	return prefix + branch[:keep] + tag, nil
}

// Parked returns the parked database of branch, nil if there is none.
func (c *Client) Parked(ctx context.Context, source, project, branch string) (*Snapshot, error) {
	bs, err := c.Branches(ctx, source)
	if err != nil {
		return nil, err
	}
	for i := range bs {
		if bs[i].Branch == branch && bs[i].Project == project {
			return &bs[i], nil
		}
	}
	return nil, nil
}

// Branches returns the parked branch databases of source, of every project.
func (c *Client) Branches(ctx context.Context, source string) ([]Snapshot, error) {
	all, err := c.List(ctx, source)
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, s := range all {
		if s.Branch != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// SwitchResult says what Switch did.
type SwitchResult struct {
	// Copied is set when the new branch had no database of its own and
	// kept the one in place, while a copy was parked for the old branch.
	Copied bool
	// Parked is the old branch's database, nil if source didn't exist.
	Parked *Snapshot
}

// Switch makes source hold branch to's data, parking what it held as
// branch from's. A branch with no parked database starts as a copy of from.
func (c *Client) Switch(ctx context.Context, source, project, from, to string) (*SwitchResult, error) {
	if from == to {
		return &SwitchResult{}, nil
	}
	pFrom, err := BranchDBName(source, from)
	if err != nil {
		return nil, err
	}
	pTo, err := BranchDBName(source, to)
	if err != nil {
		return nil, err
	}
	n, err := namesFor(source)
	if err != nil {
		return nil, err
	}
	cur, release, err := c.begin(ctx, source, n)
	if err != nil {
		return nil, err
	}
	defer release()

	f, err := c.info(ctx, pFrom)
	if err != nil {
		return nil, err
	}
	if f.exists {
		if m, ok := parseMeta(f.comment); ok && m.Source == source && m.Branch == from && m.Project == project {
			return nil, fmt.Errorf("branch %q already has a parked database (%q), so %q can't be holding its data; check 'pgsnap git status'", from, pFrom, source)
		}
		return nil, fmt.Errorf("database %q already exists and isn't the parked database of branch %q", pFrom, from)
	}
	t, err := c.info(ctx, pTo)
	if err != nil {
		return nil, err
	}
	if t.exists {
		m, ok := parseMeta(t.comment)
		if !ok || m.Source != source || m.Branch != to {
			return nil, fmt.Errorf("database %q exists and isn't the parked database of branch %q", pTo, to)
		}
		if m.Project != project {
			return nil, fmt.Errorf("%q, the database of branch %q, %w (%q, not %q): give each project its own database in .pgsnap.toml", pTo, to, ErrOtherProject, m.Project, project)
		}
	}

	meta := Meta{Tool: tool, Version: metaVersion, Source: source, Name: "@" + from, Branch: from, Project: project, Created: time.Now().UTC().Truncate(time.Second)}
	r := &SwitchResult{}
	switch {
	case !cur.exists && !t.exists:
		return r, nil // nothing to park and nothing to bring in

	case !cur.exists:
		if err := c.step(ctx, "switch:commit"); err != nil {
			return nil, err
		}
		stmts := append([]string{renameSQL(pTo, source)}, unsealSQL(source, nil, true)...)
		if err := c.inTx(ctx, stmts); err != nil {
			return nil, err
		}
		return r, nil

	case t.exists:
		// Swap: park the database in place and bring in to's. Renames only.
		unlock, err := c.lockOut(ctx, source, cur.allowConn)
		if err != nil {
			return nil, err
		}
		if err := c.step(ctx, "switch:commit"); err != nil {
			return nil, errors.Join(err, unlock())
		}
		stmts := []string{renameSQL(source, pFrom)}
		stmts = append(stmts, sealSQL(pFrom, meta)...)
		stmts = append(stmts, renameSQL(pTo, source))
		stmts = append(stmts, unsealSQL(source, cur.comment, cur.allowConn)...)
		if err := c.inTx(ctx, stmts); err != nil {
			return nil, errors.Join(err, unlock())
		}

	default:
		// New branch: it keeps the database in place, and from gets a copy.
		r.Copied = true
		unlock, err := c.lockOut(ctx, source, cur.allowConn)
		if err != nil {
			return nil, err
		}
		err = c.step(ctx, "switch:create")
		if err == nil {
			err = c.exec(ctx, c.createSQL(n.new, source, cur.owner))
		}
		if uerr := unlock(); uerr != nil {
			err = errors.Join(err, fmt.Errorf("letting connections back into %q: %w (run 'pgsnap doctor --fix')", source, uerr))
		}
		if err == nil {
			err = c.step(ctx, "switch:commit")
		}
		if err != nil {
			return nil, c.abandon(ctx, err, n.new)
		}
		stmts := append([]string{renameSQL(n.new, pFrom)}, sealSQL(pFrom, meta)...)
		if err := c.inTx(ctx, stmts); err != nil {
			return nil, c.abandon(ctx, err, n.new)
		}
	}
	if r.Parked, err = c.Parked(ctx, source, project, from); err != nil {
		return nil, err
	}
	return r, nil
}

// RenameBranch moves branch from's parked database to branch to, after a
// 'git branch -m'.
func (c *Client) RenameBranch(ctx context.Context, source, project, from, to string) error {
	s, err := c.Parked(ctx, source, project, from)
	if err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("branch %q has no parked database", from)
	}
	db, err := BranchDBName(source, to)
	if err != nil {
		return err
	}
	release, err := c.claim(ctx, source)
	if err != nil {
		return err
	}
	defer release()
	i, err := c.info(ctx, db)
	if err != nil {
		return err
	}
	if i.exists {
		return fmt.Errorf("database %q already exists", db)
	}
	m := s.Meta
	m.Branch, m.Name = to, "@"+to
	stmts := append([]string{renameSQL(s.DBName, db)}, sealSQL(db, m)...)
	return c.inTx(ctx, stmts)
}

// Prune drops the parked databases of project's branches that keep rejects,
// and returns them.
func (c *Client) Prune(ctx context.Context, source, project string, keep func(branch string) bool) ([]Snapshot, error) {
	bs, err := c.Branches(ctx, source)
	if err != nil {
		return nil, err
	}
	release, err := c.claim(ctx, source)
	if err != nil {
		return nil, err
	}
	defer release()
	var dropped []Snapshot
	for _, s := range bs {
		if s.Project != project || keep(s.Branch) {
			continue
		}
		if err := c.exec(ctx, "DROP DATABASE "+ident(s.DBName)); err != nil {
			return dropped, err
		}
		dropped = append(dropped, s)
	}
	return dropped, nil
}
