package sqlitemeta_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta/metatest"
	"github.com/TritonNET/TritonDrive/src/internal/vfs/meta/sqlitemeta"
)

var ctx = context.Background()

func TestConformance(t *testing.T) {
	metatest.Run(t, func(t *testing.T, opts meta.Options) meta.Store {
		s, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "meta.db"), opts)
		if err != nil {
			t.Fatal(err)
		}
		return s
	})
}

func TestOpen(t *testing.T) {
	opts := meta.Options{BlocksOf: metatest.Decode}
	if _, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "x.db"), meta.Options{}); err == nil {
		t.Fatal("opened without a decoder")
	}
	if _, err := sqlitemeta.Open(ctx, filepath.Join(t.TempDir(), "missing", "dir", "x.db"), opts); err == nil {
		t.Fatal("opened in a missing directory")
	}
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := sqlitemeta.Open(ctx, path, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(ctx, "a", "p", 0); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = sqlitemeta.Open(ctx, path, opts) // reopen: migrations already applied
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if vs, _ := s.Volumes(ctx); len(vs) != 1 {
		t.Fatalf("reopened volumes = %v", vs)
	}
}

// TestDriver checks the registered driver: opening by name, and the file
// lifecycle the server uses to create, import and set aside namespaces.
func TestDriver(t *testing.T) {
	if _, err := meta.Open(ctx, "nosuch", "x", meta.Options{BlocksOf: metatest.Decode}); err == nil {
		t.Fatal("opened an unknown driver")
	}
	d, err := meta.DriverNamed("")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "metadata.db")
	if ok, err := d.Exists(ctx, path); err != nil || ok {
		t.Fatalf("Exists before = %v, %v", ok, err)
	}
	s, err := meta.Open(ctx, "sqlite", path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	s.CreateVolume(ctx, "v", "p", 0)
	snap := filepath.Join(dir, "snap.db")
	if err := s.SnapshotTo(ctx, snap); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if ok, _ := d.Exists(ctx, path); !ok {
		t.Fatal("Exists after create = false")
	}
	if err := d.Install(ctx, path, snap); err == nil {
		t.Fatal("installed over an existing namespace")
	}
	if err := d.Retire(ctx, path, "old-1"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Exists(ctx, path); ok {
		t.Fatal("retired namespace still there")
	}
	if _, err := os.Stat(path + ".old-1"); err != nil {
		t.Fatalf("retired copy missing: %v", err)
	}
	if err := d.Retire(ctx, path, "old-2"); err != nil {
		t.Fatalf("retiring nothing: %v", err)
	}
	if err := d.Install(ctx, path, snap); err != nil {
		t.Fatal(err)
	}
	s, err = meta.Open(ctx, "sqlite", path, meta.Options{BlocksOf: metatest.Decode})
	if err != nil {
		t.Fatal(err)
	}
	if vs, _ := s.Volumes(ctx); len(vs) != 1 || vs[0].Name != "v" {
		t.Fatalf("installed snapshot volumes = %+v", vs)
	}
	s.Close()
	if err := d.Remove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if ok, _ := d.Exists(ctx, path); ok {
		t.Fatal("removed namespace still there")
	}
}
