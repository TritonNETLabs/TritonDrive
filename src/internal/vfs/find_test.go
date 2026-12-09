package vfs

import (
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

func foundPaths(found []Found) []string {
	out := make([]string, len(found))
	for i, f := range found {
		out[i] = f.Path
	}
	return out
}

// TestFind: names with every word, in any case, below a folder, in
// folders the finder may list; never in the hidden areas.
func TestFind(t *testing.T) {
	v := staffFolder(t)
	ok(t, "plans", v.MkdirAll(asAlice, "d/plans", 0o755))
	ok(t, "private", v.MkdirAll(asAlice, "d/private", 0o755))
	for _, p := range []string{"d/Budget 2026.xlsx", "d/plans/budget-2025.XLSX", "d/plans/notes.txt", "d/private/budget secret.xlsx"} {
		ok(t, "write "+p, v.WriteFile(asAlice, p, nil, 0o644))
	}
	ok(t, "keep bob out of private", v.SetACL(asAdmin, "d/private", &acl.ACL{Entries: []acl.Entry{
		denyE(acl.User, bobID, acl.ListDirectory, 0),
		allowE(acl.User, aliceID, acl.All, tree),
	}}))
	ok(t, "a folder named like it", v.MkdirAll(asAlice, "d/budgets", 0o755))
	ok(t, "a trashed budget", v.WriteFile(asAlice, "d/budget old.xlsx", nil, 0o644))
	if _, err := v.Trash(asAlice, "d/budget old.xlsx", "alice"); err != nil {
		t.Fatal(err)
	}

	got, more, err := v.Find(asAlice, "/d", []string{"BUDGET", "xlsx"}, 10)
	want := []string{"/d/Budget 2026.xlsx", "/d/plans/budget-2025.XLSX", "/d/private/budget secret.xlsx"}
	if err != nil || more || !slices.Equal(foundPaths(got), want) {
		t.Errorf("alice finds %v, %v, %v; want %v", foundPaths(got), more, err, want)
	}
	got, _, _ = v.Find(asBob, "d", []string{"budget"}, 10)
	want = []string{"/d/Budget 2026.xlsx", "/d/budgets", "/d/plans/budget-2025.XLSX"}
	if !slices.Equal(foundPaths(got), want) {
		t.Errorf("bob finds %v; want %v", foundPaths(got), want)
	}
	if !got[1].Entry.IsDir {
		t.Errorf("%s found as %+v", got[1].Path, got[1].Entry)
	}
	got, more, _ = v.Find(asAlice, "d/plans", []string{"budget"}, 10)
	if !slices.Equal(foundPaths(got), []string{"/d/plans/budget-2025.XLSX"}) || more {
		t.Errorf("below plans: %v, %v", foundPaths(got), more)
	}
	got, more, _ = v.Find(asAlice, "/", []string{"budget"}, 2)
	if len(got) != 2 || !more {
		t.Errorf("at most 2: %v, %v", foundPaths(got), more)
	}
	if got, _, _ := v.Find(asAlice, "/", []string{"tritondrive"}, 10); len(got) != 0 {
		t.Errorf("found the hidden areas: %v", foundPaths(got))
	}
	if got, _, _ := v.Find(asAlice, "/", []string{" "}, 10); len(got) != 0 {
		t.Errorf("no words found %v", foundPaths(got))
	}
}
