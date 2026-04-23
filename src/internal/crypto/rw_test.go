package crypto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/crypto/keys"
)

func TestEngineOptions(t *testing.T) {
	ring, _ := keys.NewRing(keys.NewMock("k"))
	store := newMemStore()
	for name, o := range map[string]Options{
		"no store":   {Keys: ring},
		"no keys":    {Store: store},
		"tiny frame": {Store: store, Keys: ring, FrameSize: 10},
		"huge block": {Store: store, Keys: ring, BlockFrames: 300},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	e, err := New(Options{Store: store, Keys: ring})
	if err != nil {
		t.Fatal(err)
	}
	if e.geom.frame != FrameSize || e.geom.frames != DefaultBlockFrames || e.cache == nil {
		t.Fatalf("defaults not applied: %+v", e.geom)
	}
	if e2, _ := New(Options{Store: store, Keys: ring, DEKCacheSize: -1}); e2.cache != nil {
		t.Fatal("negative cache size did not disable the cache")
	}
}

func TestWriteReadSizes(t *testing.T) {
	f := newFixture(t)
	g, _ := newGeometry(tFrame, tFrames)
	for _, size := range []int{0, 1, tPlain - 1, tPlain, tPlain + 1, tBlock - 1, tBlock, tBlock + 1,
		2 * tBlock, 5*tBlock + 33} {
		data := payload(uint64(size), size)
		m := f.write(data)
		if m.Size != int64(size) || int64(len(m.Blocks)) != g.blocks(int64(size)) || len(m.BlockIDs()) != len(m.Blocks) {
			t.Fatalf("size %d: meta size %d, %d blocks", size, m.Size, len(m.Blocks))
		}
		for i, b := range m.Blocks {
			ct, _ := f.store.Get(ctx, b.ID, 0, -1)
			if int64(len(ct)) != g.cipherLen(g.blockPlain(int64(size), int64(i))) {
				t.Fatalf("size %d block %d stored as %d bytes", size, i, len(ct))
			}
			for off := 0; off+16 <= size; off += 16 {
				if bytes.Contains(ct, data[off:off+16]) {
					t.Fatalf("size %d: plaintext visible in block %d", size, i)
				}
			}
		}
		f.mustEqual(m, data)
	}
}

func TestStreamingWriteChunks(t *testing.T) {
	f := newFixture(t)
	data := payload(5, 3*tBlock+50)
	for _, chunk := range []int{1, 7, tPlain, tBlock - 1, tBlock, tBlock + 1, len(data)} {
		w, err := f.e.Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off < len(data); off += chunk {
			p := data[off:min(off+chunk, len(data))]
			if n, err := w.Write(p); err != nil || n != len(p) {
				t.Fatalf("chunk %d: Write = %d, %v", chunk, n, err)
			}
		}
		m, err := w.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(w.Added()) != 4 {
			t.Fatalf("chunk %d: %d blocks added", chunk, len(w.Added()))
		}
		f.mustEqual(m, data)
	}
}

func TestReadEveryRange(t *testing.T) {
	f := newFixture(t)
	size := tBlock + tPlain + 7
	data := payload(6, size)
	m := f.write(data)
	file, err := f.e.Open(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off <= size; off++ {
		for n := 0; off+n <= size; n++ {
			buf := make([]byte, n)
			got, err := file.ReadAtContext(ctx, buf, int64(off))
			if off+n == size && n == 0 && off == size {
				if err != io.EOF {
					t.Fatalf("ReadAt at the end: %v", err)
				}
				continue
			}
			if err != nil || got != n || !bytes.Equal(buf, data[off:off+n]) {
				t.Fatalf("ReadAt(%d, %d) = %d, %v", off, n, got, err)
			}
		}
	}
	for _, r := range [][2]int64{{0, -1}, {5, 0}, {int64(size), 0}, {int64(size) - 1, 1}} {
		got, err := f.e.Read(ctx, m, r[0], r[1])
		end := int64(size)
		if r[1] >= 0 {
			end = r[0] + r[1]
		}
		if err != nil || !bytes.Equal(got, data[r[0]:end]) {
			t.Fatalf("Read%v: %v", r, err)
		}
	}
}

func TestFileReadAtSemantics(t *testing.T) {
	f := newFixture(t)
	data := payload(7, 100)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	if file.Size() != 100 || file.Meta().Size != 100 {
		t.Fatal("Size / Meta wrong")
	}
	buf := make([]byte, 30)
	if n, err := file.ReadAt(buf, 80); n != 20 || err != io.EOF || !bytes.Equal(buf[:20], data[80:]) {
		t.Fatalf("short read at the end = %d, %v", n, err)
	}
	if n, err := file.ReadAt(buf, 70); n != 30 || err != nil {
		t.Fatalf("read ending exactly at EOF = %d, %v", n, err)
	}
	if n, err := file.ReadAt(buf, 100); n != 0 || err != io.EOF {
		t.Fatalf("read at EOF = %d, %v", n, err)
	}
	if n, err := file.ReadAt(buf, 500); n != 0 || err != io.EOF {
		t.Fatalf("read past EOF = %d, %v", n, err)
	}
	if _, err := file.ReadAt(buf, -1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset: %v", err)
	}
	if n, err := file.ReadAt(nil, 10); n != 0 || err != nil {
		t.Fatalf("empty read = %d, %v", n, err)
	}
	if n, err := f.e.ReadAt(ctx, m, buf, 10); n != 30 || err != nil || !bytes.Equal(buf, data[10:40]) {
		t.Fatalf("Engine.ReadAt = %d, %v", n, err)
	}
	for _, r := range [][2]int64{{-1, 1}, {101, 0}, {90, 11}, {0, -2}} {
		if _, err := f.e.Read(ctx, m, r[0], r[1]); !errors.Is(err, ErrInvalidRange) {
			t.Fatalf("strict Read%v: %v", r, err)
		}
	}
}

func TestRangeReadFetchesOnlyNeededFrames(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(8, 4*tBlock))
	f.store.resetCounts()
	check := func(off, n int64, gets int, bytesWanted int64) {
		t.Helper()
		f.store.resetCounts()
		if _, err := f.e.Read(ctx, m, off, n); err != nil {
			t.Fatal(err)
		}
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		if f.store.rangeGets != gets || f.store.bytesRequested != bytesWanted || f.store.wholeGets != 0 {
			t.Fatalf("Read(%d, %d): %d range gets for %d bytes (%d whole); want %d for %d",
				off, n, f.store.rangeGets, f.store.bytesRequested, f.store.wholeGets, gets, bytesWanted)
		}
	}
	check(2*tBlock+tPlain+3, 10, 1, tFrame)     // inside one frame
	check(2*tBlock+tPlain-5, 10, 1, 2*tFrame)   // across two frames
	check(tBlock-5, 10, 2, 2*tFrame)            // across two blocks
	check(0, 4*tBlock, 4, 4*4*tFrame)           // everything
	check(3*tBlock+3*tPlain, tPlain, 1, tFrame) // the last frame
}

func TestZeroBlocksBecomeHoles(t *testing.T) {
	f := newFixture(t)
	data := payload(9, 3*tBlock+10)
	clear(data[tBlock : 2*tBlock])
	clear(data[3*tBlock:])
	m := f.write(data)
	if !m.Blocks[1].IsHole() || !m.Blocks[3].IsHole() || m.Blocks[0].IsHole() || f.store.len() != 2 {
		t.Fatalf("holes not recognised: %+v, %d stored", m.Blocks, f.store.len())
	}
	f.store.resetCounts()
	got, err := f.e.Read(ctx, m, tBlock+5, tBlock)
	if err != nil || !bytes.Equal(got, data[tBlock+5:2*tBlock+5]) {
		t.Fatalf("read across a hole: %v", err)
	}
	if f.store.rangeGets != 1 {
		t.Fatalf("%d store reads; a hole needs none", f.store.rangeGets)
	}
	f.mustEqual(m, data)

	allZero := f.write(make([]byte, 3*tBlock))
	if len(allZero.BlockIDs()) != 0 || f.store.len() != 2 {
		t.Fatal("an all-zero file stored blocks")
	}
	f.mustEqual(allZero, make([]byte, 3*tBlock))
	if st := f.e.Stats(); st.Holes != 5 {
		t.Fatalf("Stats.Holes = %d, want 5", st.Holes)
	}
}

func TestRangeReadFallsBackToVerifiedBlock(t *testing.T) {
	for name, tamper := range map[string]func(blockstore.BlockID, []byte) []byte{
		"flipped bit": func(_ blockstore.BlockID, b []byte) []byte { return flip(b, len(b)/2) },
		"short":       func(_ blockstore.BlockID, b []byte) []byte { return b[:len(b)-1] },
		"long":        func(_ blockstore.BlockID, b []byte) []byte { return append(b, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			data := payload(10, 2*tBlock)
			m := f.write(data)
			f.store.set(func(s *memStore) { s.rangeTamper = tamper })
			got, err := f.e.Read(ctx, m, 10, 100)
			if err != nil || !bytes.Equal(got, data[10:110]) {
				t.Fatalf("read with a bad range: %v", err)
			}
			if st := f.e.Stats(); st.RangeFallbacks != 1 || st.AuthFailures != 0 || f.store.wholeGets != 1 {
				t.Fatalf("stats %+v, whole gets %d", st, f.store.wholeGets)
			}
		})
	}
}

func TestCorruptBlockFailsAuthentication(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(11, 2*tBlock))
	bad := func(_ blockstore.BlockID, b []byte) []byte { return flip(b, 3) }
	f.store.set(func(s *memStore) { s.rangeTamper, s.wholeTamper = bad, bad })
	if _, err := f.e.Read(ctx, m, 0, 10); !errors.Is(err, ErrAuth) {
		t.Fatalf("read of a block corrupt in every copy: %v", err)
	}
	f.store.set(func(s *memStore) {
		s.wholeTamper = func(_ blockstore.BlockID, b []byte) []byte { return b[:len(b)-2] }
	})
	if _, err := f.e.Read(ctx, m, 0, 10); !errors.Is(err, ErrAuth) {
		t.Fatalf("whole block of the wrong length: %v", err)
	}
	if st := f.e.Stats(); st.AuthFailures != 2 {
		t.Fatalf("AuthFailures = %d", st.AuthFailures)
	}
}

func TestSwappedBlocksDetected(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(12, 3*tBlock))
	m.Blocks[0], m.Blocks[1] = m.Blocks[1], m.Blocks[0]
	if _, err := f.e.Read(ctx, m, 0, 10); !errors.Is(err, ErrAuth) {
		t.Fatalf("block 1 read as block 0: %v", err)
	}
	if _, err := f.e.Read(ctx, m, tBlock, 10); !errors.Is(err, ErrAuth) {
		t.Fatalf("block 0 read as block 1: %v", err)
	}
}

func TestForeignBlockDetected(t *testing.T) {
	f := newFixture(t)
	a := f.write(payload(13, 2*tBlock))
	b := f.write(payload(14, 2*tBlock))
	mixed := a.Clone()
	mixed.Blocks[0] = b.Blocks[0] // another file's block, with its own salt
	if _, err := f.e.Read(ctx, mixed, 0, 10); !errors.Is(err, ErrAuth) {
		t.Fatalf("another file's block: %v", err)
	}
}

func TestTamperedSaltDetected(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(15, tBlock))
	m.Blocks[0].Salt[7] ^= 0x80
	if _, err := f.e.Read(ctx, m, 0, -1); !errors.Is(err, ErrAuth) {
		t.Fatalf("tampered salt: %v", err)
	}
}

func TestRollbackDetected(t *testing.T) {
	f := newFixture(t)
	v1Data := payload(16, 2*tBlock)
	v1 := f.write(v1Data)
	up, err := f.e.WriteAt(ctx, v1, []byte("new content"), 5)
	if err != nil {
		t.Fatal(err)
	}
	v2 := up.Meta
	old, _ := f.store.Get(ctx, v1.Blocks[0].ID, 0, -1)
	newID := v2.Blocks[0].ID

	// A provider serves the old version only on range reads: Layer 1's
	// verified whole-block read still has the truth, so the read heals.
	f.store.set(func(s *memStore) {
		s.rangeTamper = func(id blockstore.BlockID, b []byte) []byte {
			if id == newID {
				return old[:len(b)]
			}
			return b
		}
	})
	got, err := f.e.Read(ctx, v2, 0, 20)
	want := append(bytes.Clone(v1Data[:5]), []byte("new content")...)
	want = append(want, v1Data[16:20]...)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("rolled-back range read: %q, %v", got, err)
	}

	// Every copy rolled back: the old frames do not authenticate under the
	// new salt, so the stale content is never returned.
	f.store.set(func(s *memStore) {
		s.rangeTamper = nil
		s.data[newID] = bytes.Clone(old)
	})
	if _, err := f.e.Read(ctx, v2, 0, 20); !errors.Is(err, ErrAuth) {
		t.Fatalf("fully rolled-back block: %v", err)
	}
}

func TestTamperedFileKey(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(17, 50))
	for name, tc := range map[string]struct {
		mutate func(*FileMeta)
		want   error
	}{
		"wrapped key flipped": {func(m *FileMeta) { m.Key.Wrapped = flip(m.Key.Wrapped, 5) }, keys.ErrUnwrap},
		"other key id":        {func(m *FileMeta) { m.Key.ID[0] ^= 1 }, keys.ErrUnwrap},
		"unknown KEK":         {func(m *FileMeta) { m.Key.KEK = "retired" }, keys.ErrUnknownKEK},
	} {
		f.e.ForgetKeys()
		bad := m.Clone()
		tc.mutate(&bad)
		if _, err := f.e.Read(ctx, bad, 0, -1); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	bad := m.Clone()
	bad.Key.Wrapped = nil
	if _, err := f.e.Open(ctx, bad); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("missing wrapped key: %v", err)
	}
}

func TestStoreErrorsPropagate(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(18, 2*tBlock))
	f.store.set(func(s *memStore) { s.getErr = blockstore.ErrUnavailable })
	if _, err := f.e.Read(ctx, m, 0, 10); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("unavailable: %v", err)
	}
	f.store.set(func(s *memStore) { s.getErr = nil })
	f.store.Delete(ctx, m.Blocks[1].ID)
	if _, err := f.e.Read(ctx, m, tBlock, 10); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("missing block: %v", err)
	}
	f.store.set(func(s *memStore) { s.failPutsAfter, s.putErr = 0, blockstore.ErrNoSpace })
	if _, _, err := f.e.Write(ctx, payload(19, 10)); !errors.Is(err, blockstore.ErrNoSpace) {
		t.Fatalf("no space: %v", err)
	}
	f.kms.SetOffline(true)
	if _, err := f.e.Create(ctx); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("KMS offline at create: %v", err)
	}
}

func TestBeforePutHook(t *testing.T) {
	var mu sync.Mutex
	var pinned []blockstore.BlockID
	var store *memStore
	veto := -1
	f := newFixture(t, func(o *Options) {
		store = o.Store.(*memStore)
		o.BeforePut = func(_ context.Context, id blockstore.BlockID) error {
			mu.Lock()
			defer mu.Unlock()
			if store.has(id) {
				return fmt.Errorf("hook ran after the block was stored")
			}
			if len(pinned) == veto {
				return errors.New("pin refused")
			}
			pinned = append(pinned, id)
			return nil
		}
	})
	data := payload(20, 3*tBlock)
	clear(data[tBlock : 2*tBlock]) // a hole: nothing to pin
	m := f.write(data)
	ids := m.BlockIDs()
	if len(pinned) != 2 || pinned[0] != ids[0] || pinned[1] != ids[1] {
		t.Fatalf("pinned %d blocks, want the 2 stored ones in order", len(pinned))
	}

	pinned, veto = nil, 1
	w, _ := f.e.Create(ctx)
	_, err := w.Write(payload(21, 3*tBlock))
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("pin refused")) {
		t.Fatalf("vetoed write: %v", err)
	}
	if len(w.Added()) != 1 {
		t.Fatalf("%d blocks stored before the veto, want 1", len(w.Added()))
	}
}

func TestProfilePassesThrough(t *testing.T) {
	f := newFixture(t)
	pctx := blockstore.WithProfile(ctx, "mirror")
	w, _ := f.e.Create(pctx)
	w.Write(payload(22, 2*tBlock))
	m, _ := w.Close()
	if _, err := f.e.WriteAt(pctx, m, []byte("x"), 3); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.e.Write(blockstore.WithProfile(ctx, "mirror"), payload(23, 10)); err != nil {
		t.Fatal(err)
	}
	for i, p := range f.store.profiles {
		if p != "mirror" {
			t.Fatalf("put %d used profile %q", i, p)
		}
	}
	if len(f.store.profiles) != 4 {
		t.Fatalf("%d puts", len(f.store.profiles))
	}
}

func TestWriterAbort(t *testing.T) {
	f := newFixture(t)
	w, _ := f.e.Create(ctx)
	w.Write(payload(24, 2*tBlock+5))
	if f.store.len() != 2 {
		t.Fatalf("%d blocks stored before close", f.store.len())
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	if f.store.len() != 0 {
		t.Fatal("Abort left blocks behind")
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("Write after Abort: %v", err)
	}
	if err := w.Abort(); !errors.Is(err, ErrClosed) {
		t.Fatalf("second Abort: %v", err)
	}
	w2, _ := f.e.Create(ctx)
	w2.Close()
	if _, err := w2.Close(); !errors.Is(err, ErrClosed) {
		t.Fatalf("second Close: %v", err)
	}
}

func TestFailedWriteReportsBlocks(t *testing.T) {
	f := newFixture(t)
	f.store.set(func(s *memStore) { s.failPutsAfter, s.putErr = 2, blockstore.ErrUnavailable })
	m, added, err := f.e.Write(ctx, payload(25, 4*tBlock))
	if !errors.Is(err, blockstore.ErrUnavailable) || m.Size != 0 || len(added) != 2 {
		t.Fatalf("Write = size %d, %d added, %v", m.Size, len(added), err)
	}
	for _, id := range added {
		if !f.store.has(id) {
			t.Fatal("reported block not stored")
		}
	}
	// The writer stays failed.
	f.store.set(func(s *memStore) { s.failPutsAfter = -1 })
	w, _ := f.e.Create(ctx)
	f.store.set(func(s *memStore) { s.failPutsAfter, s.puts = 0, 0 })
	if _, err := w.Write(payload(26, tBlock)); err == nil {
		t.Fatal("failing put not reported")
	}
	f.store.set(func(s *memStore) { s.failPutsAfter = -1 })
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("writer accepted data after a failure")
	}
	if _, err := w.Close(); err == nil {
		t.Fatal("Close succeeded after a failure")
	}

	// Close's own flush failing.
	w3, _ := f.e.Create(ctx)
	w3.Write(payload(27, 10))
	f.store.set(func(s *memStore) { s.failPutsAfter, s.puts = 0, 0 })
	if _, err := w3.Close(); err == nil {
		t.Fatal("Close hid a failed final block")
	}
}

func TestProductionGeometry(t *testing.T) {
	ring, _ := keys.NewRing(keys.NewMock("k"))
	store := newMemStore()
	e, err := New(Options{Store: store, Keys: ring})
	if err != nil {
		t.Fatal(err)
	}
	g := e.geom
	data := payload(28, int(2*g.block+100))
	m, _, err := e.Write(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if m.FrameSize != FrameSize || m.BlockFrames != DefaultBlockFrames || len(m.Blocks) != 3 {
		t.Fatalf("meta = %d/%d, %d blocks", m.FrameSize, m.BlockFrames, len(m.Blocks))
	}
	first, _ := store.Get(ctx, m.Blocks[0].ID, 0, -1)
	if len(first) != 4<<20 {
		t.Fatalf("a full block is %d bytes on the wire, want exactly 4 MiB", len(first))
	}
	for _, r := range [][2]int64{
		{FramePlaintextSize - 10, 20}, // across a frame boundary
		{g.block - 10, 20},            // across a block boundary
		{2 * g.block, 100},            // the short last block
		{0, int64(len(data))},
	} {
		got, err := e.Read(ctx, m, r[0], r[1])
		if err != nil || !bytes.Equal(got, data[r[0]:r[0]+r[1]]) {
			t.Fatalf("Read%v: %v", r, err)
		}
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	f := newFixture(t)
	shared := payload(29, 5*tBlock)
	sm := f.write(shared)
	file, _ := f.e.Open(ctx, sm)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for w := 0; w < 8; w++ {
		wg.Add(2)
		go func(w int) {
			defer wg.Done()
			data := payload(uint64(100+w), 2*tBlock+w)
			m, _, err := f.e.Write(ctx, data)
			if err != nil {
				errs <- err
				return
			}
			if got, err := f.e.Read(ctx, m, 0, -1); err != nil || !bytes.Equal(got, data) {
				errs <- fmt.Errorf("writer %d: %v", w, err)
			}
		}(w)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(w), 1))
			for i := 0; i < 50; i++ {
				off := r.Int64N(int64(len(shared)))
				buf := make([]byte, r.IntN(len(shared)-int(off))+1)
				if _, err := file.ReadAt(buf, off); err != nil && err != io.EOF {
					errs <- err
					return
				}
				if !bytes.Equal(buf, shared[off:off+int64(len(buf))]) {
					errs <- fmt.Errorf("reader %d: wrong bytes", w)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestCancelledContext(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(30, tBlock))
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.e.Create(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create: %v", err)
	}
	if _, err := f.e.Read(cctx, m, 0, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read: %v", err)
	}
	if _, err := f.e.WriteAt(cctx, m, []byte("x"), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteAt: %v", err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	w, _ := f.e.Create(wctx)
	wcancel()
	if _, err := w.Write(payload(31, tBlock)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Write after cancel: %v", err)
	}
}

// failingRand returns ok bytes of randomness, then fails.
type failingRand struct{ ok int }

func (r *failingRand) Read(p []byte) (int, error) {
	if r.ok <= 0 {
		return 0, errors.New("entropy exhausted")
	}
	n := min(len(p), r.ok)
	r.ok -= n
	return n, nil
}

func TestRandomnessFailure(t *testing.T) {
	for _, ok := range []int{0, KeyIDSize, KeyIDSize + DEKSize} {
		f := newFixture(t, func(o *Options) { o.Rand = &failingRand{ok} })
		if ok < KeyIDSize+DEKSize {
			if _, err := f.e.Create(ctx); err == nil {
				t.Fatalf("Create with %d bytes of randomness succeeded", ok)
			}
			if _, _, err := f.e.Write(ctx, []byte("x")); err == nil {
				t.Fatal("Write without randomness succeeded")
			}
			continue
		}
		// Enough for the file key, none for the block salt.
		if _, _, err := f.e.Write(ctx, payload(1, 10)); err == nil {
			t.Fatal("block stored without a salt")
		}
	}
	f := newFixture(t, func(o *Options) { o.Rand = &failingRand{KeyIDSize + DEKSize} })
	var buf bytes.Buffer
	if err := f.e.Seal(ctx, &buf, bytes.NewReader([]byte("x")), 1); err == nil {
		t.Fatal("blob sealed without a salt")
	}
}

func TestAbortReportsUndeletedBlocks(t *testing.T) {
	f := newFixture(t)
	w, _ := f.e.Create(ctx)
	w.Write(payload(2, 2*tBlock))
	f.store.set(func(s *memStore) { s.deleteErr = blockstore.ErrUnavailable })
	if err := w.Abort(); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("Abort with deletes failing: %v", err)
	}
}

func TestInvalidMetaThroughConvenienceCalls(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(3, 50))
	bad := m.Clone()
	bad.Format = 9
	if _, err := f.e.ReadAt(ctx, bad, make([]byte, 5), 0); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("ReadAt: %v", err)
	}
	if _, err := f.e.Read(ctx, bad, 0, 5); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("Read: %v", err)
	}
	if _, err := f.e.Truncate(ctx, bad, 10); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("Truncate: %v", err)
	}
	f.kms.SetOffline(true)
	if _, _, err := f.e.Write(ctx, []byte("x")); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("Write with KMS down: %v", err)
	}
}

func TestDEKCacheReplacesEntry(t *testing.T) {
	c := newDEKCache(4, time.Hour, time.Now)
	var id [KeyIDSize]byte
	c.put(id, bytes.Repeat([]byte{1}, 32))
	c.put(id, bytes.Repeat([]byte{2}, 32))
	if got, _ := c.get(id); got[0] != 2 || c.len() != 1 {
		t.Fatal("re-putting a key did not replace it")
	}
}
