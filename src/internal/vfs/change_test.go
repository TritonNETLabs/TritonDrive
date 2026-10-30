package vfs

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"
	"time"
)

// TestChangeVolume: a volume's profile and name change after it is made
// (ADR-0052). Volumes already open store new blocks under the new profile
// and answer to the new name at once; VolumeBlocks lists every block its
// files use, kept for snapshots too, while it is locked as well.
func TestChangeVolume(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.Profiles = []string{"standard", "mirror"} })
	v := x.volume("v", 0)
	x.volume("taken", 0)
	if err := v.WriteFile(ctx, "a", pattern(3*tBlock+10, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(ctx, "b", pattern(100, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "v", "before"); err != nil {
		t.Fatal(err)
	}
	// One block of a changes; the snapshot keeps the old one.
	x.clock.advance(time.Minute)
	f := mustOpen(t, v, "a", os.O_RDWR)
	if _, err := f.WriteAt(pattern(tBlock, 9), tBlock); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	live := append(x.blocksOfFile(v, "a"), x.blocksOfFile(v, "b")...)
	got, err := x.fs.VolumeBlocks(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(live)+1 {
		t.Fatalf("VolumeBlocks = %d blocks; want the %d live ones and the one kept for the snapshot", len(got), len(live))
	}
	for _, id := range live {
		if !slices.Contains(got, id) {
			t.Fatalf("VolumeBlocks leaves out live block %s", id)
		}
	}
	if _, err := x.fs.VolumeBlocks(ctx, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("VolumeBlocks of a missing volume: %v", err)
	}

	// Another profile: the open volume's new blocks go under it at once.
	if err := x.fs.SetProfile(ctx, "v", "parity"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("an unknown profile: %v", err)
	}
	if err := x.fs.SetProfile(ctx, "nope", "mirror"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetProfile of a missing volume: %v", err)
	}
	if err := x.fs.SetProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	if v.Profile() != "mirror" {
		t.Fatalf("the open volume's profile = %q", v.Profile())
	}
	before := x.store.profiles["mirror"]
	if err := v.WriteFile(ctx, "c", pattern(2*tBlock, 3), 0o644); err != nil {
		t.Fatal(err)
	}
	if x.store.profiles["mirror"] != before+2 {
		t.Fatalf("blocks stored under mirror: %d, then %d", before, x.store.profiles["mirror"])
	}
	if info, _ := v.Info(ctx); info.Profile != "mirror" {
		t.Fatalf("info = %+v", info)
	}

	// Another name: the open volume answers to it; the old one is free.
	if err := x.fs.RenameVolume(ctx, "v", "taken"); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("renaming to a taken name: %v", err)
	}
	if err := x.fs.RenameVolume(ctx, "v", "a/b"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("renaming to an invalid name: %v", err)
	}
	if err := x.fs.RenameVolume(ctx, "v", "v"); err != nil {
		t.Fatalf("renaming to the same name: %v", err)
	}
	if err := x.fs.RenameVolume(ctx, "v", "w"); err != nil {
		t.Fatal(err)
	}
	if v.Name() != "w" {
		t.Fatalf("the open volume's name = %q", v.Name())
	}
	if _, err := x.fs.Volume(ctx, "v"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the old name still finds it: %v", err)
	}
	w, err := x.fs.Volume(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if string(mustRead(t, w, "b")) != string(pattern(100, 2)) {
		t.Fatal("b reads back wrong under the new name")
	}
	if snaps, err := x.fs.Snapshots(ctx, "w"); err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots under the new name = %+v, %v", snaps, err)
	}
	if again, err := x.fs.VolumeBlocks(ctx, "w"); err != nil || len(again) != len(got)+2 {
		t.Fatalf("VolumeBlocks after = %d, %v", len(again), err)
	}
}

// TestVolumeBlocksOfALockedVolume: a locked private volume's blocks are
// listed without its key.
func TestVolumeBlocksOfALockedVolume(t *testing.T) {
	x := newFixture(t)
	v := x.privateVolume("p", volumeKey(1))
	if err := v.WriteFile(ctx, "a", pattern(2*tBlock, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	want := x.blocksOfFile(v, "a")
	if err := x.fs.LockVolume(ctx, "p"); err != nil {
		t.Fatal(err)
	}
	got, err := x.fs.VolumeBlocks(ctx, "p")
	if err != nil || len(got) != len(want) {
		t.Fatalf("VolumeBlocks while locked = %v, %v; want %v", got, err, want)
	}
	for _, id := range want {
		if !slices.Contains(got, id) {
			t.Fatalf("VolumeBlocks leaves out %s", id)
		}
	}
}
