package crypto

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// applyModel applies an operation to the reference model: a plain byte slice.
func modelWriteAt(model []byte, data []byte, off int64) []byte {
	if len(data) == 0 {
		return model
	}
	if end := off + int64(len(data)); end > int64(len(model)) {
		model = append(model, make([]byte, end-int64(len(model)))...)
	}
	copy(model[off:], data)
	return model
}

func modelTruncate(model []byte, size int64) []byte {
	if size <= int64(len(model)) {
		return model[:size]
	}
	return append(model, make([]byte, size-int64(len(model)))...)
}

// checkUpdate verifies an Update's bookkeeping against the previous version:
// Added blocks exist and are referenced, Removed blocks were referenced by
// the old version and are not by the new one, and every stored block is
// either kept or added.
func checkUpdate(t testing.TB, f *fixture, old FileMeta, up Update) {
	t.Helper()
	oldIDs, newIDs := map[blockstore.BlockID]bool{}, map[blockstore.BlockID]bool{}
	for _, id := range old.BlockIDs() {
		oldIDs[id] = true
	}
	for _, id := range up.Meta.BlockIDs() {
		newIDs[id] = true
	}
	added := map[blockstore.BlockID]bool{}
	for _, id := range up.Added {
		if !newIDs[id] || oldIDs[id] || !f.store.has(id) {
			t.Fatalf("added block %s: referenced=%v, was old=%v, stored=%v", id, newIDs[id], oldIDs[id], f.store.has(id))
		}
		added[id] = true
	}
	for _, id := range up.Removed {
		if !oldIDs[id] || newIDs[id] {
			t.Fatalf("removed block %s: old=%v new=%v", id, oldIDs[id], newIDs[id])
		}
	}
	for id := range newIDs {
		if !oldIDs[id] && !added[id] {
			t.Fatalf("block %s appeared without being reported added", id)
		}
	}
	if len(oldIDs)-len(up.Removed)+len(up.Added) != len(newIDs) {
		t.Fatalf("bookkeeping: %d old - %d removed + %d added != %d new", len(oldIDs), len(up.Removed), len(up.Added), len(newIDs))
	}
	// A block is a hole exactly when its content is all zeros.
	for i, b := range up.Meta.Blocks {
		got, err := f.e.Read(ctx, up.Meta, int64(i)*tBlock, min(tBlock, up.Meta.Size-int64(i)*tBlock))
		if err != nil {
			t.Fatal(err)
		}
		if b.IsHole() != allZero(got) {
			t.Fatalf("block %d: hole=%v but all-zero=%v", i, b.IsHole(), allZero(got))
		}
	}
}

func TestCopyOnWriteAgainstModel(t *testing.T) {
	f := newFixture(t)
	r := rand.New(rand.NewPCG(42, 99))
	model := payload(1, 2*tBlock+11)
	meta := f.write(model)
	versions := []struct {
		meta  FileMeta
		model []byte
	}{{meta, bytes.Clone(model)}}

	for step := 0; step < 400; step++ {
		var up Update
		var err error
		size := int64(len(model))
		switch r.IntN(10) {
		case 0, 1, 2, 3, 4, 5: // overwrite or extend
			off := r.Int64N(size + 2*tBlock + 1)
			n := r.IntN(2*tBlock + 1)
			data := payload(uint64(step), n)
			if r.IntN(4) == 0 {
				clear(data) // writing zeros can turn blocks into holes
			}
			up, err = f.e.WriteAt(ctx, meta, data, off)
			model = modelWriteAt(model, data, off)
		default: // truncate down or up
			newSize := r.Int64N(size + 3*tBlock + 1)
			up, err = f.e.Truncate(ctx, meta, newSize)
			model = modelTruncate(model, newSize)
		}
		if err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		checkUpdate(t, f, meta, up)
		meta = up.Meta
		if err := meta.Validate(); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		f.mustEqual(meta, model)
		versions = append(versions, struct {
			meta  FileMeta
			model []byte
		}{meta, bytes.Clone(model)})
	}
	// Copy-on-write: every earlier version is still intact, since nothing
	// was deleted.
	for i, v := range versions {
		if got := f.readAll(v.meta); !bytes.Equal(got, v.model) {
			t.Fatalf("version %d changed after later writes", i)
		}
	}
}

func FuzzCopyOnWrite(f *testing.F) {
	f.Add([]byte{0, 10, 5, 1, 200, 3, 2, 0, 1})
	f.Add(bytes.Repeat([]byte{7, 250, 33}, 20))
	f.Fuzz(func(t *testing.T, ops []byte) {
		fx := newFixture(t)
		model := []byte{}
		meta := fx.write(nil)
		for len(ops) >= 3 {
			kind, a, b := ops[0], int64(ops[1])*3, int(ops[2])*3
			ops = ops[3:]
			var up Update
			var err error
			if kind%3 == 0 {
				up, err = fx.e.Truncate(ctx, meta, a)
				model = modelTruncate(model, a)
			} else {
				data := payload(uint64(kind), b)
				if kind%5 == 0 {
					clear(data)
				}
				up, err = fx.e.WriteAt(ctx, meta, data, a)
				model = modelWriteAt(model, data, a)
			}
			if err != nil {
				t.Fatal(err)
			}
			checkUpdate(t, fx, meta, up)
			meta = up.Meta
			fx.mustEqual(meta, model)
		}
	})
}

func TestWriteAtRewritesOnlyAffectedBlocks(t *testing.T) {
	f := newFixture(t)
	data := payload(2, 5*tBlock)
	m := f.write(data)
	f.store.resetCounts()
	up, err := f.e.WriteAt(ctx, m, []byte("abc"), 2*tBlock+tPlain+1) // inside block 2
	if err != nil {
		t.Fatal(err)
	}
	if len(up.Added) != 1 || len(up.Removed) != 1 || up.Removed[0] != m.Blocks[2].ID || f.store.puts != 1 {
		t.Fatalf("one-block write: %d added, %d removed, %d puts", len(up.Added), len(up.Removed), f.store.puts)
	}
	for _, i := range []int{0, 1, 3, 4} {
		if up.Meta.Blocks[i] != m.Blocks[i] {
			t.Fatalf("untouched block %d changed", i)
		}
	}
	// Only block 2's old content was read back, and only the frames needed.
	if f.store.wholeGets != 0 || f.store.rangeGets != 1 {
		t.Fatalf("read %d ranges, %d whole blocks to rewrite one block", f.store.rangeGets, f.store.wholeGets)
	}

	// A write covering a whole block reads nothing back.
	f.store.resetCounts()
	if _, err := f.e.WriteAt(ctx, m, payload(3, tBlock), tBlock); err != nil {
		t.Fatal(err)
	}
	if f.store.rangeGets+f.store.wholeGets != 0 {
		t.Fatal("a full-block overwrite read the old block")
	}

	// Spanning a boundary rewrites exactly two blocks.
	up, _ = f.e.WriteAt(ctx, m, payload(4, 10), 3*tBlock-5)
	if len(up.Added) != 2 || len(up.Removed) != 2 {
		t.Fatalf("boundary write: %d added, %d removed", len(up.Added), len(up.Removed))
	}
}

func TestRewriteUsesFreshSalt(t *testing.T) {
	f := newFixture(t)
	data := payload(5, tBlock)
	m := f.write(data)
	// Rewrite the same byte with the same value: content identical, but the
	// block must be resealed under a new salt -- never the old key and nonce.
	same := []byte{data[10]}
	up, err := f.e.WriteAt(ctx, m, same, 10)
	if err != nil {
		t.Fatal(err)
	}
	if up.Meta.Blocks[0].Salt == m.Blocks[0].Salt || up.Meta.Blocks[0].ID == m.Blocks[0].ID {
		t.Fatal("a rewrite reused the block's salt")
	}
	f.mustEqual(up.Meta, data)
	salts := map[[SaltSize]byte]bool{m.Blocks[0].Salt: true}
	meta := up.Meta
	for i := 0; i < 50; i++ {
		up, _ := f.e.WriteAt(ctx, meta, same, 10)
		if salts[up.Meta.Blocks[0].Salt] {
			t.Fatalf("salt repeated after %d rewrites", i)
		}
		salts[up.Meta.Blocks[0].Salt] = true
		meta = up.Meta
	}
}

func TestTruncate(t *testing.T) {
	f := newFixture(t)
	data := payload(6, 3*tBlock+20)
	m := f.write(data)
	for _, size := range []int64{3*tBlock + 20, 3 * tBlock, 3*tBlock - 1, 2*tBlock + 5, tBlock, 1, 0} {
		up, err := f.e.Truncate(ctx, m, size)
		if err != nil {
			t.Fatal(err)
		}
		if up.Meta.Size != size {
			t.Fatalf("size %d", up.Meta.Size)
		}
		checkUpdate(t, f, m, up)
		f.mustEqual(up.Meta, data[:size])
		if size == m.Size && (len(up.Added) != 0 || len(up.Removed) != 0) {
			t.Fatal("truncate to the same size changed blocks")
		}
	}
	// Growing: the old last block is resealed longer, new space is holes.
	up, err := f.e.Truncate(ctx, m, 6*tBlock)
	if err != nil {
		t.Fatal(err)
	}
	checkUpdate(t, f, m, up)
	want := append(bytes.Clone(data), make([]byte, 6*tBlock-len(data))...)
	f.mustEqual(up.Meta, want)
	if len(up.Added) != 1 || !up.Meta.Blocks[4].IsHole() || !up.Meta.Blocks[5].IsHole() {
		t.Fatalf("grow: %d added, holes %v %v", len(up.Added), up.Meta.Blocks[4].IsHole(), up.Meta.Blocks[5].IsHole())
	}
	// From an exact block boundary, growing adds only holes.
	exact := f.write(payload(7, 2*tBlock))
	up, _ = f.e.Truncate(ctx, exact, 4*tBlock)
	if len(up.Added) != 0 || len(up.Removed) != 0 || len(up.Meta.BlockIDs()) != 2 {
		t.Fatalf("grow from a boundary: %d added, %d removed", len(up.Added), len(up.Removed))
	}
	// Writing far past the end leaves holes between.
	up, _ = f.e.WriteAt(ctx, exact, []byte("tail"), 10*tBlock)
	if up.Meta.Size != 10*tBlock+4 || len(up.Meta.BlockIDs()) != 3 {
		t.Fatalf("sparse write: size %d, %d stored blocks", up.Meta.Size, len(up.Meta.BlockIDs()))
	}
	if _, err := f.e.Truncate(ctx, m, -1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative size: %v", err)
	}
	if _, err := f.e.WriteAt(ctx, m, []byte("x"), -1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset: %v", err)
	}
	if up, err := f.e.WriteAt(ctx, m, nil, 1000); err != nil || up.Meta.Size != m.Size || len(up.Added) != 0 {
		t.Fatalf("empty write past the end changed the file: %+v %v", up.Meta.Size, err)
	}
}

func TestUpdateFailureReportsAddedBlocks(t *testing.T) {
	f := newFixture(t)
	m := f.write(payload(8, 4*tBlock))
	f.store.set(func(s *memStore) { s.failPutsAfter, s.puts, s.putErr = 2, 0, blockstore.ErrUnavailable })
	up, err := f.e.WriteAt(ctx, m, payload(9, 4*tBlock), 0)
	if !errors.Is(err, blockstore.ErrUnavailable) || len(up.Added) != 2 || len(up.Meta.Blocks) != 0 {
		t.Fatalf("failed WriteAt: %d added, %v", len(up.Added), err)
	}
	f.store.set(func(s *memStore) { s.failPutsAfter = -1 })
	f.mustEqual(m, f.readAll(m)) // the old version is untouched

	f.store.set(func(s *memStore) { s.getErr = blockstore.ErrUnavailable })
	if _, err := f.e.WriteAt(ctx, m, []byte("x"), 5); !errors.Is(err, blockstore.ErrUnavailable) {
		t.Fatalf("WriteAt that cannot read the old block: %v", err)
	}
	f.store.set(func(s *memStore) { s.getErr = nil })
	bad := m.Clone()
	bad.Size = -1
	if _, err := f.e.WriteAt(ctx, bad, []byte("x"), 0); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("invalid metadata: %v", err)
	}
	if _, err := f.e.WriteAt(ctx, bad, nil, 0); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("invalid metadata, empty write: %v", err)
	}
}
