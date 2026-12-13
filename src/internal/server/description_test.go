package server

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestVolumeDescription: a volume's description is tidied and checked,
// shows on the volume, and is logged when it changes but not when it
// stays. It goes with the volume through a rename and a restart, a locked
// private volume takes one, and a new machine that imports the pool finds
// them.
func TestVolumeDescription(t *testing.T) {
	for in, want := range map[string]string{
		"":                               "",
		" \n\t ":                         "",
		" Off-site copy \r\nof photos\r": "Off-site copy \nof photos",
		"a\ttab":                         "a\ttab",
		strings.Repeat("é", MaxVolumeDescription): strings.Repeat("é", MaxVolumeDescription),
	} {
		if got, err := VolumeDescription(in); err != nil || got != want {
			t.Errorf("VolumeDescription(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{strings.Repeat("x", MaxVolumeDescription+1), "a\x00b", "bell\a", "\xff"} {
		if _, err := VolumeDescription(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("VolumeDescription(%q) = %v; want ErrInvalid", bad, err)
		}
	}

	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	var dirs []string
	for _, n := range accounts3 {
		dirs = append(dirs, x.folder(n))
	}
	if err := x.s.CreatePool(ctx, "abyss", accounts3); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"photos", "files"} {
		if _, err := x.s.CreateVolume(ctx, v, "parity", 0); err != nil {
			t.Fatal(err)
		}
	}
	described := func(s *Server, volume, want string) {
		t.Helper()
		vs, err := s.Volumes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(vs, func(v vfs.VolumeInfo) bool { return v.Name == volume })
		if i < 0 || vs[i].Description != want {
			t.Fatalf("volumes = %+v; want %s described %q", vs, volume, want)
		}
	}
	logged := func(text string, changes ...Change) int64 {
		t.Helper()
		e := x.latest()
		if e.Area != AreaVolumes || e.Action != "volume.describe" || e.Text != text || !slices.Equal(e.Changes, changes) {
			t.Fatalf("activity = %+v", e)
		}
		return e.ID
	}

	if err := x.s.SetVolumeDescription(ctx, "nope", "x"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a volume that isn't there: %v", err)
	}
	if err := x.s.SetVolumeDescription(ctx, "photos", strings.Repeat("x", MaxVolumeDescription+1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("too long: %v", err)
	}
	described(x.s, "photos", "")

	const note = "Off-site copy of the photos share on the NAS."
	if err := x.s.SetVolumeDescription(ctx, "photos", "  "+note+"\n"); err != nil {
		t.Fatal(err)
	}
	described(x.s, "photos", note)
	id := logged("Changed volume photos's description.", Change{What: "Description", From: "none", To: note})
	if err := x.s.SetVolumeDescription(ctx, "photos", note); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.ID != id {
		t.Fatalf("keeping the description was logged: %+v", e)
	}

	// Removing one.
	if err := x.s.SetVolumeDescription(ctx, "files", "Documents"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetVolumeDescription(ctx, "files", ""); err != nil {
		t.Fatal(err)
	}
	described(x.s, "files", "")
	logged("Changed volume files's description.", Change{What: "Description", From: "Documents", To: "none"})

	// A rename keeps it.
	if err := x.s.RenameVolume(ctx, "photos", "pictures"); err != nil {
		t.Fatal(err)
	}
	described(x.s, "pictures", note)

	// A locked private volume takes one: it is not part of its files.
	if _, err := x.s.CreatePrivateVolume(ctx, "homes", "parity", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.LockVolume(ctx, tok, "homes"); err != nil {
		t.Fatal(err)
	}
	if err := x.s.SetVolumeDescription(ctx, "homes", "Everyone's home folders."); err != nil {
		t.Fatal(err)
	}
	vs, _ := x.s.Volumes(ctx)
	if i := slices.IndexFunc(vs, func(v vfs.VolumeInfo) bool { return v.Name == "homes" }); i < 0 || !vs[i].Locked || vs[i].Description != "Everyone's home folders." {
		t.Fatalf("the locked volume: %+v", vs)
	}

	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	// After a restart.
	k, err := keys.OpenKeeper(keys.KeeperOptions{Dir: x.cfg.DataDir})
	if err != nil {
		t.Fatal(err)
	}
	x.cfg.Keeper = k
	x.reopen()
	described(x.s, "pictures", note)

	// The machine is lost; a new one imports the pool.
	if err := x.s.Close(); err != nil {
		t.Fatal(err)
	}
	b := newMachine(t, dirs)
	if _, err := b.s.ImportPool(ctx, "", accounts3, rk.Key); err != nil {
		t.Fatal(err)
	}
	described(b.s, "pictures", note)
	described(b.s, "homes", "Everyone's home folders.")
	described(b.s, "files", "")
}
