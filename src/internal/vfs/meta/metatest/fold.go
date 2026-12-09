package metatest

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Names whatever their case (ADR-0033): Samba asks for a name an SMB client
// typed in another case.

func (x *suite) lookupFold(t *testing.T) {
	s, _ := x.store(t)
	v := mustVolume(t, s, "v", 0)
	dir := mustCreate(t, s, v, v.Root, "Docs", meta.Dir)
	f := mustCreate(t, s, v, dir.ID, "Report.TXT", meta.File)
	mustCreate(t, s, v, v.Root, "report.txt", meta.File) // another folder's

	for _, typed := range []string{"Report.TXT", "report.txt", "REPORT.txt", "rEpOrT.tXt"} {
		got, err := s.LookupFold(ctx, dir.ID, typed)
		if err != nil || got.ID != f.ID || got.Name != "Report.TXT" || got.Parent != dir.ID || got.Kind != meta.File {
			t.Fatalf("LookupFold(%q) = %+v, %v", typed, got, err)
		}
	}
	for _, typed := range []string{"Report.TXT ", "Report", "Repört.TXT", ""} {
		if _, err := s.LookupFold(ctx, dir.ID, typed); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("LookupFold(%q) = %v, want ErrNotExist", typed, err)
		}
	}
	// Only ASCII letters fold.
	u := mustCreate(t, s, v, dir.ID, "Übung", meta.File)
	if got, err := s.LookupFold(ctx, dir.ID, "ÜBUNG"); err != nil || got.ID != u.ID {
		t.Fatalf("LookupFold(ÜBUNG) = %+v, %v", got, err)
	}
	if _, err := s.LookupFold(ctx, dir.ID, "übung"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a non-ASCII letter folded: %v", err)
	}

	// Several: the first by name.
	g := mustCreate(t, s, v, dir.ID, "REPORT.txt", meta.File)
	if got, _ := s.LookupFold(ctx, dir.ID, "report.TXT"); got.ID != g.ID {
		t.Fatalf("with two matches got %q, want the first by name", got.Name)
	}
	// Renamed and deleted names follow.
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Rename: &meta.RenameUpdate{Inode: g.ID, NewParent: v.Root, NewName: "moved"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LookupFold(ctx, dir.ID, "report.TXT"); got.ID != f.ID {
		t.Fatalf("after a rename got %q", got.Name)
	}
	if got, err := s.LookupFold(ctx, v.Root, "MOVED"); err != nil || got.ID != g.ID {
		t.Fatalf("the renamed name: %+v, %v", got, err)
	}
	if err := s.Apply(ctx, meta.Change{Volume: v.ID, Delete: []int64{f.ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupFold(ctx, dir.ID, "report.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a deleted name: %v", err)
	}
}
