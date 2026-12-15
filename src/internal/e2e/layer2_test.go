package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

var deep = redundancy.ScrubOptions{Mode: redundancy.ScrubDeep}

func TestFilesOverFullStack(t *testing.T) {
	e := newEnv(t, 4, withCache(cache.Options{MaxBytes: 1 << 20}))
	type file struct {
		meta crypto.FileMeta
		data []byte
	}
	var files []file
	for _, size := range []int{0, 1, plainFrame - 1, plainFrame, plainFrame + 1, plainBlock - 1, plainBlock,
		plainBlock + 1, 7*plainBlock + 123} {
		data := payload(uint64(size), size)
		files = append(files, file{e.write(data), data})
	}
	for _, f := range files {
		e.verify(f.meta, f.data) // through the cache
	}
	e.dropCache()
	for _, f := range files {
		e.verify(f.meta, f.data) // through the providers
	}
	st, _ := e.stack.Status(ctx)
	if st.DegradedBlocks != 0 || st.Blocks == 0 {
		t.Fatalf("pool status = %+v", st.Status)
	}
}

func TestNoPlaintextBelowLayer2(t *testing.T) {
	marker := []byte("TRITONDRIVE-PLAINTEXT-MARKER-7f3a")
	e := newEnv(t, 4, withCache(cache.Options{MaxBytes: 1 << 20, WritePolicy: cache.WriteBack,
		FlushRetryBase: time.Millisecond, FlushRetryMax: 10 * time.Millisecond}))
	data := bytes.Repeat(marker, 2000) // ~66 KB: many blocks, none all-zero
	m := e.write(data)
	if err := e.stack.Cache.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	// Layer 3's metadata -- file names included -- sealed before snapshotting.
	catalog := filepath.Join(e.dir, "catalog.json")
	os.WriteFile(catalog, append([]byte(`{"name":"secret-plans.txt","note":"`), append(marker, '"', '}')...), 0o600)
	sealed := catalog + ".sealed"
	if err := e.l2.SealFile(ctx, catalog, sealed); err != nil {
		t.Fatal(err)
	}
	os.Remove(catalog) // Layer 3 would keep it encrypted at rest; here it must not count
	if _, err := e.stack.Snapshot(ctx, map[string]string{"namespace": sealed}); err != nil {
		t.Fatal(err)
	}
	if hits := e.scanForPlaintext(marker); len(hits) != 0 {
		t.Fatalf("plaintext found below Layer 2: %v", hits)
	}
	if hits := e.scanForPlaintext([]byte("secret-plans")); len(hits) != 0 {
		t.Fatalf("a file name leaked into the pool: %v", hits)
	}
	e.verify(m, data)
}

func TestReadsSurviveProviderLoss(t *testing.T) {
	e := newEnv(t, 4, withCache(cache.Options{MaxBytes: 1 << 20}))
	data := payload(1, 20*plainBlock+77)
	m := e.write(data)
	lost := e.providers[2]
	lost.Wipe()
	lost.SetOffline(true)
	e.dropCache()
	e.verify(m, data)
}

func TestCorruptShardCaughtAndHealed(t *testing.T) {
	e := newEnv(t, 3) // no cache: range reads reach the redundancy layer unverified
	data := payload(2, 3*plainBlock)
	m := e.write(data)
	// Shard 0 of block 1 holds frames 0 and 1 of that block; rot a byte of
	// frame 1 at the provider.
	holder, obj, _ := e.shardOf(m.Blocks[1].ID, 0)
	holder.Tamper(obj, func(d []byte) []byte { d[frameSize+100] ^= 0x10; return d })

	off := int64(plainBlock + plainFrame + 50)
	got, err := e.l2.Read(ctx, m, off, 100)
	if err != nil || !bytes.Equal(got, data[off:off+100]) {
		t.Fatalf("read over the rotten shard: %v", err)
	}
	l2s, l1s := e.l2.Stats(), e.stack.Redundancy.Stats()
	if l2s.RangeFallbacks != 1 || l2s.AuthFailures != 0 {
		t.Fatalf("Layer 2 did not catch the unverified range: %+v", l2s)
	}
	if l1s.CorruptShards == 0 || l1s.RepairQueueDepth != 1 {
		t.Fatalf("Layer 1 did not notice the corrupt shard: %+v", l1s)
	}
	if err := e.stack.Redundancy.DrainRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if rep, _ := e.stack.Redundancy.Scrub(ctx, deep); len(rep.Degraded)+len(rep.Lost)+rep.Repaired != 0 {
		t.Fatalf("pool not healthy after repair: %+v", rep)
	}
	// Healed: the same range now authenticates on the first try.
	e.l2.Read(ctx, m, off, 100)
	if e.l2.Stats().RangeFallbacks != 1 {
		t.Fatal("range read still falling back after repair")
	}
}

func TestProviderRollbackDetected(t *testing.T) {
	e := newEnv(t, 3) // no cache
	v1Data := payload(3, 2*plainBlock)
	v1 := e.write(v1Data)
	up, err := e.l2.WriteAt(ctx, v1, []byte("version two"), 10)
	if err != nil {
		t.Fatal(err)
	}
	v2 := up.Meta
	v2Data := append(append(bytes.Clone(v1Data[:10]), "version two"...), v1Data[21:]...)

	// A malicious provider answers for the new block with the old block's
	// shard: same position, same length, a genuine old ciphertext.
	_, _, oldShard := e.shardOf(v1.Blocks[0].ID, 0)
	holder, obj, _ := e.shardOf(v2.Blocks[0].ID, 0)
	holder.Tamper(obj, func([]byte) []byte { return bytes.Clone(oldShard) })

	got, err := e.l2.Read(ctx, v2, 0, 40)
	if err != nil || !bytes.Equal(got, v2Data[:40]) {
		t.Fatalf("read of the rolled-back block returned %q, %v", got, err)
	}
	if e.l2.Stats().RangeFallbacks != 1 || e.stack.Redundancy.Stats().CorruptShards == 0 {
		t.Fatalf("rollback not detected: L2 %+v, L1 %+v", e.l2.Stats(), e.stack.Redundancy.Stats())
	}
}

func TestDisasterRecoveryAcrossLayers(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "kek.key") // kept off the machine, like a printed recovery key
	os.WriteFile(keyFile, keys.GenerateKey(), 0o600)
	kek, err := keys.Open(ctx, "local://"+filepath.ToSlash(keyFile))
	if err != nil {
		t.Fatal(err)
	}
	ring, _ := keys.NewRing(kek)
	e := newEnv(t, 4, withCache(cache.Options{MaxBytes: 1 << 20}), func(e *env) { e.ring = ring })

	// Layer 3 stand-in: a catalog of file name -> metadata.
	catalog := map[string][]byte{}
	contents := map[string][]byte{}
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("docs/file-%d.bin", i)
		data := payload(uint64(10+i), (i+1)*plainBlock+i)
		raw, _ := e.write(data).MarshalBinary()
		catalog[name], contents[name] = raw, data
	}
	catPath := filepath.Join(e.dir, "catalog.json")
	raw, _ := json.Marshal(catalog)
	os.WriteFile(catPath, raw, 0o600)
	if err := e.l2.SealFile(ctx, catPath, catPath+".sealed"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.stack.Snapshot(ctx, map[string]string{"namespace": catPath + ".sealed"}); err != nil {
		t.Fatal(err)
	}
	// Written after the snapshot: Layer 3 will not know these after recovery.
	e.write(payload(99, 2*plainBlock))
	e.stop()
	os.RemoveAll(e.dir) // the machine is gone

	// New machine: provider credentials and the KEK file. Nothing else.
	newDir := t.TempDir()
	kek2, _ := keys.Open(ctx, "local://"+filepath.ToSlash(keyFile))
	ring2, _ := keys.NewRing(kek2)
	s, rep, err := stack.Import(ctx, stack.Config{Backends: e.cfg.Backends, PlacementDB: filepath.Join(newDir, "p.db")}, e.backends(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if len(rep.Attachments) != 1 || rep.Recovered.Rebuilt == 0 {
		t.Fatalf("import = %+v", rep)
	}
	l2, err := crypto.New(crypto.Options{Store: s, Keys: ring2, FrameSize: frameSize, BlockFrames: blockFrames})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreAttachment(ctx, "namespace", filepath.Join(newDir, "catalog.sealed")); err != nil {
		t.Fatal(err)
	}
	if err := l2.OpenFile(ctx, filepath.Join(newDir, "catalog.sealed"), filepath.Join(newDir, "catalog.json")); err != nil {
		t.Fatal(err)
	}
	var restored map[string][]byte
	raw, _ = os.ReadFile(filepath.Join(newDir, "catalog.json"))
	if err := json.Unmarshal(raw, &restored); err != nil || len(restored) != 6 {
		t.Fatalf("catalog: %d entries, %v", len(restored), err)
	}
	referenced := map[blockstore.BlockID]bool{}
	for name, mraw := range restored {
		var m crypto.FileMeta
		if err := m.UnmarshalBinary(mraw); err != nil {
			t.Fatal(err)
		}
		got, err := l2.Read(ctx, m, 0, -1)
		if err != nil || !bytes.Equal(got, contents[name]) {
			t.Fatalf("%s after recovery: %v", name, err)
		}
		for _, id := range m.BlockIDs() {
			referenced[id] = true
		}
	}

	// Reconcile (ADR-0009): blocks nobody references are deleted.
	var after blockstore.BlockID
	deleted := 0
	for {
		ids, _ := s.ListBlocks(ctx, after, 100)
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			if !referenced[id] {
				s.Delete(ctx, id)
				deleted++
			}
		}
		after = ids[len(ids)-1]
	}
	if deleted != 2 {
		t.Fatalf("reconciliation deleted %d blocks, want the 2 written after the snapshot", deleted)
	}
	if st, _ := s.Status(ctx); st.Blocks != int64(len(referenced)) {
		t.Fatalf("%d blocks left, %d referenced", st.Blocks, len(referenced))
	}
}

func TestKEKRotationTouchesNoData(t *testing.T) {
	e := newEnv(t, 3)
	var metas []crypto.FileMeta
	var datas [][]byte
	for i := 0; i < 5; i++ {
		d := payload(uint64(20+i), 3*plainBlock)
		metas, datas = append(metas, e.write(d)), append(datas, d)
	}
	newKEK := keys.NewMock("kek-b")
	both, _ := keys.NewRing(newKEK, e.kms)
	l2b, _ := crypto.New(crypto.Options{Store: e.stack, Keys: both, FrameSize: frameSize, BlockFrames: blockFrames, DEKCacheSize: -1})
	puts := e.putCalls()
	rotated := make([]crypto.FileMeta, len(metas))
	for i, m := range metas {
		fk, err := l2b.Rewrap(ctx, m.Key)
		if err != nil {
			t.Fatal(err)
		}
		rotated[i] = m.Clone()
		rotated[i].Key = fk
	}
	if e.putCalls() != puts {
		t.Fatal("KEK rotation wrote to the providers")
	}
	onlyNew, _ := keys.NewRing(newKEK)
	l2c, _ := crypto.New(crypto.Options{Store: e.stack, Keys: onlyNew, FrameSize: frameSize, BlockFrames: blockFrames, DEKCacheSize: -1})
	for i := range rotated {
		if got, err := l2c.Read(ctx, rotated[i], 0, -1); err != nil || !bytes.Equal(got, datas[i]) {
			t.Fatalf("file %d after rotation: %v", i, err)
		}
		if _, err := l2c.Read(ctx, metas[i], 0, -1); !errors.Is(err, keys.ErrUnknownKEK) {
			t.Fatalf("pre-rotation metadata still opens: %v", err)
		}
	}
}

func TestCopyOnWriteBlockLifetime(t *testing.T) {
	var mu sync.Mutex
	pinned := map[blockstore.BlockID]bool{}
	var e *env
	e = newEnv(t, 3, withL2(func(o *crypto.Options) {
		o.BeforePut = func(ctx context.Context, id blockstore.BlockID) error {
			if _, err := e.stack.Stat(ctx, id); !errors.Is(err, blockstore.ErrNotFound) {
				return fmt.Errorf("pin after store: %v", err)
			}
			mu.Lock()
			pinned[id] = true
			mu.Unlock()
			return nil
		}
	}))
	// Layer 3 stand-in: reference counts over file versions.
	refs := map[blockstore.BlockID]int{}
	keep := func(m crypto.FileMeta) {
		for _, id := range m.BlockIDs() {
			if !pinned[id] {
				t.Fatalf("block %s referenced without a pin", id)
			}
			refs[id]++
		}
	}
	drop := func(m crypto.FileMeta) {
		for _, id := range m.BlockIDs() {
			if refs[id]--; refs[id] == 0 {
				delete(refs, id)
				if err := e.stack.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	d1 := payload(30, 4*plainBlock)
	v1 := e.write(d1)
	keep(v1)
	up, err := e.l2.WriteAt(ctx, v1, []byte("edited"), plainBlock+5)
	if err != nil {
		t.Fatal(err)
	}
	v2 := up.Meta
	keep(v2)
	d2 := append(append(bytes.Clone(d1[:plainBlock+5]), "edited"...), d1[plainBlock+11:]...)
	up, err = e.l2.Truncate(ctx, v2, 2*plainBlock+10)
	if err != nil {
		t.Fatal(err)
	}
	v3 := up.Meta
	keep(v3)

	// Snapshots share blocks: all three versions read correctly.
	e.verify(v1, d1)
	e.verify(v2, d2)
	e.verify(v3, d2[:2*plainBlock+10])

	// Dropping the oldest version deletes only blocks no other version uses.
	drop(v1)
	e.verify(v2, d2)
	e.verify(v3, d2[:2*plainBlock+10])
	if _, err := e.l2.Read(ctx, v1, plainBlock, 10); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("a block only v1 used is still readable: %v", err)
	}
	if st, _ := e.stack.Status(ctx); st.Blocks != int64(len(refs)) {
		t.Fatalf("%d blocks in the pool, %d referenced", st.Blocks, len(refs))
	}
	drop(v2)
	drop(v3)
	if st, _ := e.stack.Status(ctx); st.Blocks != 0 {
		t.Fatalf("%d blocks left after every version was dropped", st.Blocks)
	}
}

func TestWriteBackOutageWithEncryption(t *testing.T) {
	marker := []byte("OUTAGE-PLAINTEXT-MARKER-91c2")
	e := newEnv(t, 3, withCache(cache.Options{MaxBytes: 4 << 20, WritePolicy: cache.WriteBack,
		FlushRetryBase: 5 * time.Millisecond, FlushRetryMax: 20 * time.Millisecond}))
	for _, p := range e.providers {
		p.SetOffline(true)
	}
	data := bytes.Repeat(marker, 1500)
	m := e.write(data) // acknowledged by the local cache alone
	if hits := e.scanForPlaintext(marker); len(hits) != 0 {
		t.Fatalf("plaintext in the write-back cache: %v", hits)
	}
	e.restart()
	for _, p := range e.providers {
		p.SetOffline(false)
	}
	fctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := e.stack.Cache.Flush(fctx); err != nil {
		t.Fatal(err)
	}
	e.dropCache()
	e.verify(m, data)
}

func TestProfilesThroughLayer2(t *testing.T) {
	e := newEnv(t, 3)
	std := e.write(payload(40, 2*plainBlock))
	m, _, err := e.l2.Write(blockstore.WithProfile(ctx, "mirror"), payload(41, 2*plainBlock))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range m.BlockIDs() {
		if p, _ := e.stack.Redundancy.Placement(ctx, id); p.Scheme != redundancy.SchemeReplica {
			t.Fatalf("mirror file stored as %s", p.Scheme)
		}
	}
	for _, id := range std.BlockIDs() {
		if p, _ := e.stack.Redundancy.Placement(ctx, id); p.Scheme != redundancy.SchemeReedSolomon {
			t.Fatalf("default file stored as %s", p.Scheme)
		}
	}
}

func TestPoolFullThroughLayer2(t *testing.T) {
	e := newEnv(t, 3, func(e *env) {
		for i := range e.cfg.Backends {
			e.cfg.Backends[i].Quota = 12 * frameSize
		}
	})
	w, err := e.l2.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.Write(payload(50, 40*plainBlock))
	if !errors.Is(err, blockstore.ErrNoSpace) {
		t.Fatalf("writing past the pool's capacity: %v", err)
	}
	if len(w.Added()) == 0 {
		t.Fatal("expected some blocks stored before the pool filled")
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.stack.Status(ctx); st.Blocks != 0 {
		t.Fatalf("%d blocks left after the aborted write", st.Blocks)
	}
	// Space is back: a small file fits again.
	e.verify(e.write(payload(51, plainBlock)), payload(51, plainBlock))
}

func TestSparseFilesOverStack(t *testing.T) {
	e := newEnv(t, 3)
	empty := e.write(nil)
	puts := e.putCalls()
	up, err := e.l2.Truncate(ctx, empty, 1000*plainBlock)
	if err != nil {
		t.Fatal(err)
	}
	if e.putCalls() != puts || len(up.Added) != 0 {
		t.Fatal("a sparse file stored data for its holes")
	}
	up, err = e.l2.WriteAt(ctx, up.Meta, []byte("needle"), 500*plainBlock+7)
	if err != nil {
		t.Fatal(err)
	}
	if len(up.Meta.BlockIDs()) != 1 {
		t.Fatalf("%d blocks stored for one write", len(up.Meta.BlockIDs()))
	}
	want := make([]byte, 1000*plainBlock)
	copy(want[500*plainBlock+7:], "needle")
	got, err := e.l2.Read(ctx, up.Meta, 0, -1)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("sparse read: %v", err)
	}
	if st, _ := e.stack.Status(ctx); st.Blocks != 1 {
		t.Fatalf("pool holds %d blocks", st.Blocks)
	}
}

func TestConcurrentFilesOverStack(t *testing.T) {
	e := newEnv(t, 4, withCache(cache.Options{MaxBytes: 1 << 20}))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			data := payload(uint64(60+w), 5*plainBlock+w)
			m, _, err := e.l2.Write(ctx, data)
			if err != nil {
				errs <- err
				return
			}
			up, err := e.l2.WriteAt(ctx, m, []byte(fmt.Sprintf("writer-%d", w)), int64(w*100))
			if err != nil {
				errs <- err
				return
			}
			want := bytes.Clone(data)
			copy(want[w*100:], fmt.Sprintf("writer-%d", w))
			if got, err := e.l2.Read(ctx, up.Meta, 0, -1); err != nil || !bytes.Equal(got, want) {
				errs <- fmt.Errorf("writer %d: %v", w, err)
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestProductionGeometryOverStack(t *testing.T) {
	e := newEnv(t, 4, withL2(func(o *crypto.Options) { o.FrameSize, o.BlockFrames = 0, 0 }))
	block := 64 * crypto.FramePlaintextSize // 16 MiB on the wire (ADR-0071)
	data := payload(70, 2*block+1000)
	m := e.write(data)
	if m.FrameSize != crypto.FrameSize || len(m.Blocks) != 3 {
		t.Fatalf("geometry %d, %d blocks", m.FrameSize, len(m.Blocks))
	}
	p, _ := e.stack.Redundancy.Placement(ctx, m.Blocks[0].ID)
	if p.Size != 16<<20 || p.ShardSize != 8<<20 {
		t.Fatalf("a full block is %d bytes in %d-byte shards; want 16 MiB in 8 MiB shards", p.Size, p.ShardSize)
	}
	e.providers[1].Wipe()
	for _, r := range [][2]int64{{0, -1}, {int64(crypto.FramePlaintextSize) - 5, 10}, {int64(block) - 5, 10}, {int64(2 * block), 1000}} {
		got, err := e.l2.Read(ctx, m, r[0], r[1])
		end := int64(len(data))
		if r[1] >= 0 {
			end = r[0] + r[1]
		}
		if err != nil || !bytes.Equal(got, data[r[0]:end]) {
			t.Fatalf("Read%v after losing a provider: %v", r, err)
		}
	}
}

// TestSoakFilesWithFaults runs random file operations against a model,
// damaging one provider per round. Every update releases the blocks it
// replaced, so Layer 1's deletes run too. No cache: every read goes through
// the redundancy layer's unverified range path and Layer 2's fallback.
func TestSoakFilesWithFaults(t *testing.T) {
	rounds := 10
	if testing.Short() {
		rounds = 3
	}
	e := newEnv(t, 4)
	r := rand.New(rand.NewPCG(7, 7))
	type file struct {
		meta  crypto.FileMeta
		model []byte
	}
	files := map[int]*file{}
	next := 0
	release := func(ids []blockstore.BlockID) {
		for _, id := range ids {
			if err := e.stack.Delete(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	pick := func() *file {
		keys := make([]int, 0, len(files))
		for k := range files {
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			return nil
		}
		return files[keys[r.IntN(len(keys))]]
	}

	for round := 0; round < rounds; round++ {
		for op := 0; op < 25; op++ {
			f := pick()
			switch k := r.IntN(10); {
			case k < 3 || f == nil:
				data := payload(r.Uint64(), r.IntN(6*plainBlock))
				files[next] = &file{e.write(data), data}
				next++
			case k < 6:
				size := int64(len(f.model))
				off := r.Int64N(size + 2*plainBlock + 1)
				data := payload(r.Uint64(), r.IntN(2*plainBlock+1))
				up, err := e.l2.WriteAt(ctx, f.meta, data, off)
				if err != nil {
					t.Fatalf("round %d WriteAt: %v", round, err)
				}
				release(up.Removed)
				f.meta = up.Meta
				if len(data) > 0 {
					if end := off + int64(len(data)); end > size {
						f.model = append(f.model, make([]byte, end-size)...)
					}
					copy(f.model[off:], data)
				}
			case k < 8:
				newSize := r.Int64N(int64(len(f.model)) + 3*plainBlock + 1)
				up, err := e.l2.Truncate(ctx, f.meta, newSize)
				if err != nil {
					t.Fatalf("round %d Truncate: %v", round, err)
				}
				release(up.Removed)
				f.meta = up.Meta
				if newSize <= int64(len(f.model)) {
					f.model = f.model[:newSize]
				} else {
					f.model = append(f.model, make([]byte, newSize-int64(len(f.model)))...)
				}
			case k < 9:
				for k2, v := range files {
					if v == f {
						release(f.meta.BlockIDs())
						delete(files, k2)
						break
					}
				}
			default:
				e.verify(f.meta, f.model)
			}
		}

		// Damage one provider: each block has at most one shard on it.
		victim := e.providers[r.IntN(len(e.providers))]
		switch r.IntN(3) {
		case 0:
			for _, obj := range victim.Objects() {
				if r.IntN(2) == 0 {
					victim.Corrupt(obj)
				}
			}
		case 1:
			for _, obj := range victim.Objects() {
				if r.IntN(2) == 0 {
					victim.Remove(obj)
				}
			}
		case 2:
			victim.SetOffline(true)
		}
		for _, f := range files {
			e.verify(f.meta, f.model)
		}
		victim.SetOffline(false)
		rep, err := e.stack.Redundancy.Scrub(ctx, deep)
		if err != nil || len(rep.Lost) != 0 || len(rep.Degraded) != 0 {
			t.Fatalf("round %d scrub = %+v, %v", round, rep, err)
		}
	}
	if st := e.l2.Stats(); st.AuthFailures != 0 {
		t.Fatalf("Layer 2 reported %d authentication failures", st.AuthFailures)
	}
	var referenced int
	for _, f := range files {
		referenced += len(f.meta.BlockIDs())
	}
	if st, _ := e.stack.Status(ctx); st.Blocks != int64(referenced) {
		t.Fatalf("pool holds %d blocks, files reference %d", st.Blocks, referenced)
	}
}
