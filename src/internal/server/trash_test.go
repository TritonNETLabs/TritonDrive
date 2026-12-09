package server

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestSweepTrashAndUploads: the sweep deletes for good what the trash kept
// 30 days, and uploads no piece came to for a day; it leaves the rest.
func TestSweepTrashAndUploads(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	f, err := x.s.FS()
	if err != nil {
		t.Fatal(err)
	}
	v, err := f.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	sys := vfs.WithActor(ctx, vfs.System)
	for _, p := range []string{"old.txt", "new.txt"} {
		if err := v.WriteFile(sys, p, []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := v.Trash(sys, "old.txt", "admin"); err != nil {
		t.Fatal(err)
	}
	stale, err := v.StartUpload(sys, "stale.bin", 10, "admin")
	if err != nil {
		t.Fatal(err)
	}
	x.clock.advance(29 * 24 * time.Hour)
	if _, err := v.Trash(sys, "new.txt", "admin"); err != nil {
		t.Fatal(err)
	}
	fresh, err := v.StartUpload(sys, "fresh.bin", 10, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteUpload(sys, fresh.ID, 0, strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(2 * 24 * time.Hour)
	if _, err := v.WriteUpload(sys, fresh.ID, 3, strings.NewReader("def")); err != nil {
		t.Fatal(err)
	}

	x.s.sweep(ctx)
	items, err := v.TrashItems(sys)
	if err != nil || len(items) != 1 || items[0].Path != "/new.txt" {
		t.Errorf("trash after the sweep = %+v, %v; want new.txt only", items, err)
	}
	if _, err := v.Upload(sys, stale.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stale upload: %v", err)
	}
	if u, err := v.Upload(sys, fresh.ID); err != nil || u.Have != 6 {
		t.Errorf("the upload a piece came to = %+v, %v", u, err)
	}
}
