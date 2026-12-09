package vfs

import (
	"reflect"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// blocksAt are the blocks of the file at p.
func blocksAt(t *testing.T, v *Volume, p string) []blockstore.BlockID {
	t.Helper()
	n, err := v.lookup(asAdmin, p)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := blocksOf(n.Content)
	if err != nil || len(ids) == 0 {
		t.Fatalf("blocks of %s: %v, %v", p, ids, err)
	}
	return ids
}

// TestFilesUsing (ADR-0040): the files that use given blocks, in every
// volume, by each of their names; none for blocks no file uses, and
// nothing the upload area holds.
func TestFilesUsing(t *testing.T) {
	x := newFixture(t)
	v, w := x.volume("v", 0), x.volume("w", 0)
	ok(t, "a folder", v.MkdirAll(asAdmin, "d", 0o755))
	ok(t, "a", v.WriteFile(asAdmin, "d/a.bin", []byte("first file"), 0o644))
	ok(t, "b", v.WriteFile(asAdmin, "b.bin", []byte("second file"), 0o644))
	ok(t, "a hard link to a", v.Link(asAdmin, "d/a.bin", "z-link.bin"))
	ok(t, "c, in another volume", w.WriteFile(asAdmin, "c.bin", []byte("third file"), 0o644))
	u, err := v.Uploads(asUploader)
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "an upload", u.WriteFile(asUploader, "part", []byte("uploading"), 0o600))

	a, c := blocksAt(t, v, "/d/a.bin"), blocksAt(t, w, "/c.bin")
	got, err := x.fs.FilesUsing(ctx, append(append([]blockstore.BlockID{}, a[0]), c...))
	want := []BlockUser{{Volume: "v", Path: "/d/a.bin"}, {Volume: "v", Path: "/z-link.bin"}, {Volume: "w", Path: "/c.bin"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("FilesUsing(a, c) = %+v, %v; want %+v", got, err, want)
	}
	part, err := u.lookup(asUploader, "/part")
	if err != nil {
		t.Fatal(err)
	}
	ids, _ := blocksOf(part.Content)
	if got, err := x.fs.FilesUsing(ctx, append(ids, blockstore.Sum([]byte("no file's")))); err != nil || len(got) != 0 {
		t.Fatalf("FilesUsing(an upload's block, no file's) = %+v, %v; want none", got, err)
	}
	if got, err := x.fs.FilesUsing(ctx, nil); err != nil || got != nil {
		t.Fatalf("FilesUsing(nothing) = %+v, %v", got, err)
	}

	// Referenced: a's block while a has a name, not once it is gone.
	if n, err := x.fs.Referenced(ctx, []blockstore.BlockID{a[0], blockstore.Sum([]byte("no file's"))}); err != nil || n != 1 {
		t.Fatalf("Referenced(a, no file's) = %d, %v; want 1", n, err)
	}
	ok(t, "remove a", v.Remove(asAdmin, "d/a.bin"))
	ok(t, "remove its link", v.Remove(asAdmin, "z-link.bin"))
	if n, err := x.fs.Referenced(ctx, a[:1]); err != nil || n != 0 {
		t.Fatalf("Referenced(a) once a is removed = %d, %v; want 0", n, err)
	}
}
