package snap

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBranchDBName(t *testing.T) {
	got, err := BranchDBName("shop", "feat/login")
	if err != nil || got != "pgsnap_shop__@feat/login" {
		t.Fatalf("BranchDBName = %q, %v", got, err)
	}
	long := strings.Repeat("feature/é", 10)
	a, err := BranchDBName("shop", long)
	if err != nil || len(a) > maxIdentBytes || !utf8.ValidString(a) || !strings.Contains(a, "~") {
		t.Fatalf("long branch: %q (%d bytes), %v", a, len(a), err)
	}
	b, _ := BranchDBName("shop", long+"x")
	if a == b {
		t.Fatalf("two long branches share %q", a)
	}
	if _, err := BranchDBName(strings.Repeat("d", 45), "main"); err == nil {
		t.Fatal("want error for a database name too long for branches")
	}
}

func (f *fixture) branches() string {
	f.t.Helper()
	bs, err := f.c.Branches(context.Background(), f.db)
	must(f.t, err)
	var n []string
	for _, s := range bs {
		n = append(n, s.Branch)
	}
	sort.Strings(n)
	return strings.Join(n, ",")
}

func TestBranchLifecycle(t *testing.T) {
	f := setup(t, "")
	ctx := context.Background()
	const p = "proj-1"

	// A new branch keeps the data in place and parks a copy for main.
	r, err := f.c.Switch(ctx, f.db, p, "main", "feat/x")
	must(t, err)
	if !r.Copied || r.Parked == nil || r.Parked.Branch != "main" || r.Parked.Name != "@main" {
		t.Fatalf("new branch: %+v", r)
	}
	f.healthy()
	f.sql("INSERT INTO users VALUES (4), (5)")

	// Back to main: an instant swap, main's data has 3 rows.
	r, err = f.c.Switch(ctx, f.db, p, "feat/x", "main")
	must(t, err)
	if r.Copied || r.Parked.Branch != "feat/x" {
		t.Fatalf("swap: %+v", r)
	}
	if n := f.count(); n != 3 {
		t.Fatalf("main has %d rows, want 3", n)
	}
	if got := f.branches(); got != "feat/x" {
		t.Fatalf("parked = %q", got)
	}
	f.healthy()

	// And forth again: feat/x kept its 5 rows.
	_, err = f.c.Switch(ctx, f.db, p, "main", "feat/x")
	must(t, err)
	if n := f.count(); n != 5 {
		t.Fatalf("feat/x has %d rows, want 5", n)
	}

	// A renamed branch keeps its database.
	must(t, f.c.RenameBranch(ctx, f.db, p, "main", "trunk"))
	if got := f.branches(); got != "trunk" {
		t.Fatalf("after rename: %q", got)
	}

	// Pruning drops only what keep rejects, and only this project's.
	_, err = f.c.Switch(ctx, f.db, p, "feat/x", "other")
	must(t, err)
	dropped, err := f.c.Prune(ctx, f.db, "someone-else", func(string) bool { return false })
	must(t, err)
	if len(dropped) != 0 {
		t.Fatalf("pruned another project's databases: %+v", dropped)
	}
	dropped, err = f.c.Prune(ctx, f.db, p, func(b string) bool { return b != "trunk" })
	must(t, err)
	if len(dropped) != 1 || dropped[0].Branch != "trunk" || f.branches() != "feat/x" {
		t.Fatalf("pruned %+v, left %q", dropped, f.branches())
	}
	f.healthy()
}

func TestSwitchRefusesOtherProjects(t *testing.T) {
	f := setup(t, "")
	ctx := context.Background()
	_, err := f.c.Switch(ctx, f.db, "a", "main", "dev")
	must(t, err)
	// Project b, using the same database, mustn't take a's main.
	if _, err := f.c.Switch(ctx, f.db, "b", "dev", "main"); !errors.Is(err, ErrOtherProject) {
		t.Fatalf("want ErrOtherProject, got %v", err)
	}
	// Parking under a name that's already parked means the caller's idea of
	// which branch is in place is wrong: refuse instead of overwriting.
	if _, err := f.c.Switch(ctx, f.db, "a", "main", "dev2"); err == nil || !strings.Contains(err.Error(), "already has a parked database") {
		t.Fatalf("want refusal, got %v", err)
	}
	f.healthy()
}

func TestSwitchFailures(t *testing.T) {
	for _, step := range []string{"switch:create", "switch:commit"} {
		t.Run(step, func(t *testing.T) {
			f := setup(t, "")
			ctx := context.Background()
			if step == "switch:commit" {
				// Exercise the swap path, which only has a commit step.
				_, err := f.c.Switch(ctx, f.db, "p", "main", "dev")
				must(t, err)
				f.sql("INSERT INTO users VALUES (4)")
			}
			before, parked := f.count(), f.branches()
			f.c.failAt = step
			if _, err := f.c.Switch(ctx, f.db, "p", "dev", "main"); err == nil {
				t.Fatal("want injected failure")
			}
			f.c.failAt = ""
			if f.count() != before || f.branches() != parked {
				t.Fatalf("changed: %d rows (was %d), parked %q (was %q)", f.count(), before, f.branches(), parked)
			}
			f.healthy()
		})
	}
}

func TestSwitchWithoutDatabase(t *testing.T) {
	f := setup(t, "")
	ctx := context.Background()
	_, err := f.c.Switch(ctx, f.db, "p", "main", "dev")
	must(t, err)
	must(t, f.c.exec(ctx, "DROP DATABASE "+ident(f.db)))
	// Nothing in place: main's parked database comes back.
	r, err := f.c.Switch(ctx, f.db, "p", "dev", "main")
	must(t, err)
	if r.Parked != nil || f.count() != 3 || f.branches() != "" {
		t.Fatalf("got %+v, %d rows, parked %q", r, f.count(), f.branches())
	}
	// Nothing in place and nothing parked: nothing to do.
	must(t, f.c.exec(ctx, "DROP DATABASE "+ident(f.db)))
	if _, err := f.c.Switch(ctx, f.db, "p", "main", "new"); err != nil {
		t.Fatal(err)
	}
}
