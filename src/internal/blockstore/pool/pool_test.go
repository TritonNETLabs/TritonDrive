package pool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

var ctx = context.Background()

func mems(n int) ([]*memory.Backend, []backend.Backend) {
	var ms []*memory.Backend
	var bs []backend.Backend
	for i := 0; i < n; i++ {
		m := memory.New(fmt.Sprintf("b%d", i), fmt.Sprintf("p%d", i))
		ms = append(ms, m)
		bs = append(bs, m)
	}
	return ms, bs
}

func sample(gen uint64) Superblock {
	return Superblock{
		Name: "home-nas", Generation: gen,
		Backends:       []BackendRef{{Name: "b0", Provider: "memory", Domain: "p0"}},
		Profiles:       []redundancy.Profile{{Name: "standard", Scheme: redundancy.SchemeReedSolomon, DataShards: 2, ParityShards: 1}},
		DefaultProfile: "standard",
	}
}

func TestNewID(t *testing.T) {
	a, b := NewID(), NewID()
	if len(a) != 16 || a == b || redundancy.ValidatePoolID(a) != nil {
		t.Fatalf("NewID = %q, %q", a, b)
	}
}

func TestSuperblockRoundTrip(t *testing.T) {
	ms, bs := mems(3)
	v := NewVault("p1", bs)
	if err := v.WriteSuperblock(ctx, sample(1)); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if !m.Has("td/p1/sb") {
			t.Fatalf("superblock missing on %s", m.Name())
		}
	}
	sb, err := v.ReadSuperblock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if sb.PoolID != "p1" || sb.Name != "home-nas" || sb.Generation != 1 || sb.Format != FormatVersion ||
		len(sb.Profiles) != 1 || sb.Profiles[0].DataShards != 2 || sb.Updated.IsZero() {
		t.Fatalf("read back %+v", sb)
	}
}

func TestReadSuperblockTakesNewestValidCopy(t *testing.T) {
	ms, bs := mems(3)
	v := NewVault("p1", bs)
	v.WriteSuperblock(ctx, sample(1))
	// Generation 2 reached only two backends; one of those copies rotted.
	ms[0].SetOffline(true)
	v.WriteSuperblock(ctx, sample(2))
	ms[0].SetOffline(false)
	ms[1].Corrupt("td/p1/sb")

	sb, err := v.ReadSuperblock(ctx)
	if err != nil || sb.Generation != 2 {
		t.Fatalf("ReadSuperblock = gen %d, %v; want 2 from b2", sb.Generation, err)
	}
	ms[2].Wipe()
	if sb, _ := v.ReadSuperblock(ctx); sb.Generation != 1 {
		t.Fatalf("with only stale and corrupt copies left, got gen %d, want 1", sb.Generation)
	}
}

func TestReadSuperblockRejectsForeignAndFutureCopies(t *testing.T) {
	ms, bs := mems(2)
	// A superblock of pool p2 placed under p1's name, and a future format.
	other := sample(5)
	other.PoolID, other.Format = "p2", FormatVersion
	ms[0].Put(ctx, "td/p1/sb", other.marshal())
	future := sample(9)
	future.PoolID, future.Format = "p1", FormatVersion+1
	ms[1].Put(ctx, "td/p1/sb", future.marshal())

	_, err := NewVault("p1", bs).ReadSuperblock(ctx)
	if !errors.Is(err, ErrNoPool) || !strings.Contains(err.Error(), "belongs to pool") || !strings.Contains(err.Error(), "format") {
		t.Fatalf("ReadSuperblock = %v", err)
	}
}

func TestReadSuperblockNoPool(t *testing.T) {
	_, bs := mems(2)
	if _, err := NewVault("p1", bs).ReadSuperblock(ctx); !errors.Is(err, ErrNoPool) {
		t.Fatalf("ReadSuperblock on empty backends: %v", err)
	}
}

func TestWriteSuperblockNeedsMajority(t *testing.T) {
	ms, bs := mems(3)
	ms[0].SetOffline(true)
	if err := NewVault("p1", bs).WriteSuperblock(ctx, sample(1)); err != nil {
		t.Fatalf("2 of 3 backends is a majority: %v", err)
	}
	ms[1].SetOffline(true)
	if err := NewVault("p1", bs).WriteSuperblock(ctx, sample(2)); err == nil || !strings.Contains(err.Error(), "reached 1 of 3") {
		t.Fatalf("1 of 3 backends: %v", err)
	}
}

func writeFile(t *testing.T, dir, name string, size int) (string, []byte) {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251) // compressible, but not trivially
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

func TestSnapshotRoundTripSurvivesDamage(t *testing.T) {
	ms, bs := mems(3)
	v := NewVault("p1", bs)
	v.chunkSize = 1000
	dir := t.TempDir()
	dbPath, db := writeFile(t, dir, "placements.db", 4500) // 5 chunks
	l3Path, l3 := writeFile(t, dir, "namespace.db", 10)
	emptyPath, _ := writeFile(t, dir, "empty", 0)

	ref, err := v.WriteSnapshot(ctx, 7, map[string]string{"placements": dbPath, "namespace": l3Path, "empty": emptyPath})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := ref.Part("placements")
	if ref.Generation != 7 || len(ref.Parts) != 3 || len(p.Chunks) != 5 || p.Size != 4500 {
		t.Fatalf("ref = %+v", ref)
	}

	// Damage: one backend gone, another with a rotten chunk.
	ms[0].SetOffline(true)
	ms[1].Corrupt(chunkObject("p1", 7, "placements", 2))

	for name, want := range map[string][]byte{"placements": db, "namespace": l3, "empty": {}} {
		dst := filepath.Join(dir, "restored-"+name)
		if err := v.RestorePart(ctx, ref, name, dst); err != nil {
			t.Fatalf("restore %s: %v", name, err)
		}
		got, _ := os.ReadFile(dst)
		if !bytes.Equal(got, want) {
			t.Fatalf("restored %s differs", name)
		}
	}
}

func TestRestoreFailures(t *testing.T) {
	ms, bs := mems(2)
	v := NewVault("p1", bs)
	v.chunkSize = 100
	dir := t.TempDir()
	path, _ := writeFile(t, dir, "db", 250)
	ref, err := v.WriteSnapshot(ctx, 1, map[string]string{"placements": path})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.RestorePart(ctx, ref, "nope", filepath.Join(dir, "x")); err == nil {
		t.Fatal("restored a part that does not exist")
	}
	if err := v.RestorePart(ctx, ref, "placements", path); err == nil {
		t.Fatal("restore overwrote an existing file")
	}
	for _, m := range ms {
		m.Corrupt(chunkObject("p1", 1, "placements", 1))
	}
	dst := filepath.Join(dir, "restored")
	if err := v.RestorePart(ctx, ref, "placements", dst); err == nil || !strings.Contains(err.Error(), "no intact copy") {
		t.Fatalf("restore with every copy of a chunk corrupt: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("failed restore left a partial file")
	}
}

func TestWriteSnapshotNeedsMajorityAndCleansUp(t *testing.T) {
	ms, bs := mems(3)
	v := NewVault("p1", bs)
	dir := t.TempDir()
	path, _ := writeFile(t, dir, "db", 100)
	if _, err := v.WriteSnapshot(ctx, 1, map[string]string{"Bad Name": path}); err == nil {
		t.Fatal("invalid part name accepted")
	}
	ms[0].SetOffline(true)
	ms[1].SetOffline(true)
	if _, err := v.WriteSnapshot(ctx, 1, map[string]string{"placements": path}); err == nil {
		t.Fatal("snapshot written to 1 of 3 backends succeeded")
	}
	ms[0].SetOffline(false)
	ms[1].SetOffline(false)
	if ms[2].Len() != 0 {
		t.Fatal("failed snapshot left chunks behind")
	}
}

func TestDeleteSnapshot(t *testing.T) {
	ms, bs := mems(2)
	v := NewVault("p1", bs)
	v.chunkSize = 50
	path, _ := writeFile(t, t.TempDir(), "db", 120)
	ref, _ := v.WriteSnapshot(ctx, 3, map[string]string{"placements": path})
	v.WriteSuperblock(ctx, sample(1))
	v.DeleteSnapshot(ctx, ref)
	for _, m := range ms {
		if objs := m.Objects(); len(objs) != 1 || objs[0] != "td/p1/sb" {
			t.Fatalf("%s holds %v after delete", m.Name(), objs)
		}
	}
}

func TestDiscover(t *testing.T) {
	ms, bs := mems(2)
	NewVault("aaa", bs[:1]).WriteSuperblock(ctx, sample(1))
	NewVault("bbb", bs).WriteSuperblock(ctx, sample(1))
	ms[1].Put(ctx, "td/ccc/b/not-a-superblock", []byte("x"))
	ms[1].Put(ctx, "td/BAD/sb", []byte("x"))
	ms[1].Put(ctx, "elsewhere/sb", []byte("x"))
	ids, err := Discover(ctx, bs)
	if err != nil || len(ids) != 2 || ids[0] != "aaa" || ids[1] != "bbb" {
		t.Fatalf("Discover = %v, %v", ids, err)
	}
	ms[0].SetOffline(true)
	ms[1].SetOffline(true)
	if _, err := Discover(ctx, bs); err == nil {
		t.Fatal("Discover with every backend down reported no error")
	}
}
