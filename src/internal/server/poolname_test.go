package server

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestRenamePool: a new name shows on the pool and in the activity log,
// stays through a restart, and is what a new machine finds in the
// accounts. Names it can't take are refused, and so is a rename too few
// accounts answer; the pool keeps its name.
func TestRenamePool(t *testing.T) {
	x := newFixture(t)
	x.admin()
	if err := x.s.RenamePool(ctx, "abyss"); !errors.Is(err, ErrNoPool) {
		t.Fatalf("RenamePool without a pool: %v", err)
	}
	var dirs []string
	for _, n := range accounts3 {
		dirs = append(dirs, x.folder(n))
	}
	if err := x.s.CreatePool(ctx, "home", accounts3); err != nil {
		t.Fatal(err)
	}
	named := func(want string) {
		t.Helper()
		if ps, err := x.s.PoolStatus(ctx); err != nil || ps.Name != want {
			t.Fatalf("pool name = %q, %v; want %q", ps.Name, err, want)
		}
		if sb, err := x.s.store.current().Superblock(ctx); err != nil || sb.Name != want {
			t.Fatalf("the accounts' name = %q, %v; want %q", sb.Name, err, want)
		}
	}

	for _, bad := range []string{"", strings.Repeat("x", 65), "two\nlines"} {
		if err := x.s.RenamePool(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("RenamePool(%q) = %v; want ErrInvalid", bad, err)
		}
	}
	if err := x.s.RenamePool(ctx, "home"); err != nil {
		t.Fatalf("the same name: %v", err)
	}
	named("home")
	if e := x.latest(); e.Action == "pool.rename" {
		t.Fatalf("keeping the name was logged: %+v", e)
	}

	if err := x.s.RenamePool(ctx, "abyss"); err != nil {
		t.Fatal(err)
	}
	named("abyss")
	e := x.latest()
	if e.Area != AreaStorage || e.Action != "pool.rename" || e.Text != "Renamed storage pool home to abyss." ||
		!slices.Equal(e.Changes, []Change{{What: "Name", From: "home", To: "abyss"}}) {
		t.Fatalf("activity = %+v", e)
	}

	x.reopen()
	named("abyss")

	// Two of the three accounts can't be written: refused, in plain words.
	for _, d := range dirs[:2] {
		if err := os.Rename(d, d+".away"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(d, nil, 0o600); err != nil { // a file where the folder was
			t.Fatal(err)
		}
	}
	err := x.s.RenamePool(ctx, "reef")
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "too few of the pool's accounts answered, so it keeps the name abyss") {
		t.Fatalf("RenamePool with 1 of 3 accounts = %v", err)
	}
	for _, d := range dirs[:2] {
		os.Remove(d)
		if err := os.Rename(d+".away", d); err != nil {
			t.Fatal(err)
		}
	}
	named("abyss")

	// A new machine looking in the accounts finds the pool by its new name.
	b := newMachine(t, dirs)
	if found, err := b.s.ScanPools(ctx, accounts3); err != nil || len(found) != 1 || found[0].Name != "abyss" {
		t.Fatalf("ScanPools = %+v, %v", found, err)
	}
}
