package server

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// shardFiles lists the block shards stored in a folder account's
// directory, by path.
func shardFiles(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.Contains(filepath.ToSlash(p), "/b/") {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

// TestLostFilesShown (ADR-0040): a file two of whose block's three shards
// are gone is lost. After a light scrub the pool's health says so, with the
// count, and the lost files are listed; the file fails to read, others
// read. Deleted, it stops counting at once.
func TestLostFilesShown(t *testing.T) {
	x := newFixture(t)
	x.admin()
	var names, dirs []string
	for i := range 3 {
		name := fmt.Sprintf("disk%d", i+1)
		names, dirs = append(names, name), append(dirs, x.folder(name))
	}
	if err := x.s.CreatePool(ctx, "home", names); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	v, err := x.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	stored := func() map[string]bool {
		m := map[string]bool{}
		for _, d := range dirs {
			for _, p := range shardFiles(t, d) {
				m[p] = true
			}
		}
		return m
	}
	before := stored()
	// One block each: the tests' blocks are 256 bytes (testConfig).
	lostData, keptData := make([]byte, 100), make([]byte, 100)
	rand.Read(lostData)
	rand.Read(keptData)
	if err := v.WriteFile(ctx, "lost.bin", lostData, 0o644); err != nil {
		t.Fatal(err)
	}
	var mine []string
	for p := range stored() {
		if !before[p] {
			mine = append(mine, p)
		}
	}
	sort.Strings(mine)
	if len(mine) != 3 {
		t.Fatalf("lost.bin's shards: %v; want three, one a disk", mine)
	}
	if err := v.WriteFile(ctx, "kept.bin", keptData, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range mine[:2] {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	if err := x.s.Scrub(ctx, false); err != nil {
		t.Fatal(err)
	}
	x.waitJobs()
	ps, err := x.s.PoolStatus(ctx)
	if err != nil || ps.Health != "lost" || ps.LostBlocks != 1 {
		t.Fatalf("after the scrub: health %q, %d lost blocks, %v; want lost, 1", ps.Health, ps.LostBlocks, err)
	}
	files, err := x.s.LostFiles(ctx)
	if want := []vfs.BlockUser{{Volume: "v", Path: "/lost.bin"}}; err != nil || !reflect.DeepEqual(files, want) {
		t.Fatalf("LostFiles = %+v, %v; want %+v", files, err, want)
	}
	if _, err := v.ReadFile(ctx, "lost.bin"); err == nil {
		t.Fatal("lost.bin reads")
	}
	if got, err := v.ReadFile(ctx, "kept.bin"); err != nil || !bytes.Equal(got, keptData) {
		t.Fatalf("kept.bin: %v", err)
	}

	if err := v.Remove(ctx, "lost.bin"); err != nil {
		t.Fatal(err)
	}
	ps, err = x.s.PoolStatus(ctx)
	if err != nil || ps.Health == "lost" || ps.LostBlocks != 0 {
		t.Fatalf("lost.bin deleted: health %q, %d lost blocks, %v", ps.Health, ps.LostBlocks, err)
	}
	if files, err := x.s.LostFiles(ctx); err != nil || len(files) != 0 {
		t.Fatalf("lost.bin deleted: LostFiles = %+v, %v", files, err)
	}
}
