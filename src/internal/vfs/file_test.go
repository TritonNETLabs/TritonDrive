package vfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

func mustOpen(t *testing.T, v *Volume, p string, flag int) *File {
	t.Helper()
	f, err := v.OpenFile(ctx, p, flag, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func mustRead(t *testing.T, v *Volume, p string) []byte {
	t.Helper()
	b, err := v.ReadFile(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWriteReadRoundTrip(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	for _, n := range []int{0, 1, tBlock - 1, tBlock, tBlock + 1, 5*tBlock + 17} {
		name := fmt.Sprintf("f%d", n)
		want := pattern(n, byte(n))
		if err := v.WriteFile(ctx, name, want, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := mustRead(t, v, name); !bytes.Equal(got, want) {
			t.Fatalf("size %d: read back %d bytes, differs", n, len(got))
		}
		if e, _ := v.Stat(ctx, name); e.Size != int64(n) {
			t.Fatalf("size %d: stat says %d", n, e.Size)
		}
	}
	if info, _ := v.Info(ctx); info.Used != int64(0+1+tBlock-1+tBlock+tBlock+1+5*tBlock+17) {
		t.Fatalf("used = %d", info.Used)
	}
}

func TestPartialWriteRewritesOneBlock(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	want := pattern(10*tBlock, 1)
	v.WriteFile(ctx, "f", want, 0o644)
	puts := x.store.putCount()

	f := mustOpen(t, v, "f", os.O_RDWR)
	// Many small writes inside one block, as a client sends them.
	for i := 0; i < 20; i++ {
		off := int64(3*tBlock + 5 + i*3)
		if _, err := f.WriteAt([]byte("abc"), off); err != nil {
			t.Fatal(err)
		}
		copy(want[off:], "abc")
	}
	// The handle sees its own writes before they are committed.
	got := make([]byte, len(want))
	if n, err := f.ReadAt(got, 0); err != nil || n != len(want) || !bytes.Equal(got, want) {
		t.Fatalf("read own writes: %d %v", n, err)
	}
	// Another handle does not, until the commit.
	if other := mustRead(t, v, "f"); bytes.Equal(other, want) {
		t.Fatal("uncommitted writes visible to another handle")
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if x.store.putCount() != puts+1 {
		t.Fatalf("committing a one-block change stored %d blocks", x.store.putCount()-puts)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("committed content differs")
	}
	if _, _, rel := x.counts(); rel != 1 {
		t.Fatalf("released %d blocks, want the one replaced", rel)
	}
}

// TestRandomOperationsMatchModel drives handles with random writes,
// truncates, syncs and reopens and checks every read against a plain byte
// slice, then checks block bookkeeping.
func TestRandomOperationsMatchModel(t *testing.T) {
	for seed := uint64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 3 })
			v := x.volume("v", 0)
			r := rand.New(rand.NewPCG(seed, seed*7))
			var model []byte
			f := mustOpen(t, v, "f", os.O_RDWR|os.O_CREATE)
			check := func(stage string) {
				t.Helper()
				got := make([]byte, len(model)+10)
				n, err := f.ReadAt(got, 0)
				if n != len(model) || err != io.EOF || !bytes.Equal(got[:n], model) {
					t.Fatalf("%s: read %d bytes (%v), model has %d", stage, n, err, len(model))
				}
				if f.Size() != int64(len(model)) {
					t.Fatalf("%s: size %d, model %d", stage, f.Size(), len(model))
				}
			}
			for op := 0; op < 120; op++ {
				switch k := r.IntN(10); {
				case k < 5: // write
					off := r.IntN(len(model) + 3*tBlock)
					data := make([]byte, r.IntN(2*tBlock)+1)
					for i := range data {
						data[i] = byte(r.IntN(256))
					}
					if r.IntN(4) == 0 {
						clear(data) // zero runs become holes
					}
					if _, err := f.WriteAt(data, int64(off)); err != nil {
						t.Fatal(err)
					}
					if end := off + len(data); end > len(model) {
						model = append(model, make([]byte, end-len(model))...)
					}
					copy(model[off:], data)
				case k < 7: // truncate
					size := r.IntN(len(model) + 2*tBlock)
					if err := f.Truncate(int64(size)); err != nil {
						t.Fatal(err)
					}
					if size < len(model) {
						model = model[:size]
					} else {
						model = append(model, make([]byte, size-len(model))...)
					}
				case k < 8:
					if err := f.Sync(); err != nil {
						t.Fatal(err)
					}
				case k < 9: // reopen
					if err := f.Close(); err != nil {
						t.Fatal(err)
					}
					f = mustOpen(t, v, "f", os.O_RDWR)
				default: // ranged read
					if len(model) > 0 {
						off := r.IntN(len(model))
						n := r.IntN(len(model)-off) + 1
						got := make([]byte, n)
						if _, err := f.ReadAt(got, int64(off)); err != nil && err != io.EOF {
							t.Fatal(err)
						}
						if !bytes.Equal(got, model[off:off+n]) {
							t.Fatalf("op %d: range [%d,%d) differs", op, off, off+n)
						}
					}
				}
				check(fmt.Sprintf("op %d", op))
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if got := mustRead(t, v, "f"); !bytes.Equal(got, model) {
				t.Fatal("final content differs from the model")
			}
		})
	}
}

func TestSparseFiles(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "sparse", os.O_RDWR|os.O_CREATE)
	if _, err := f.WriteAt([]byte("end"), 10*tBlock); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(20 * tBlock); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if x.store.putCount() != 1 {
		t.Fatalf("a sparse file stored %d blocks, want 1", x.store.putCount())
	}
	got := mustRead(t, v, "sparse")
	want := make([]byte, 20*tBlock)
	copy(want[10*tBlock:], "end")
	if !bytes.Equal(got, want) {
		t.Fatal("sparse content differs")
	}
}

func TestTruncateThenExtendInOneHandle(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(4*tBlock, 5), 0o644)
	f := mustOpen(t, v, "f", os.O_RDWR)
	f.Truncate(100)
	f.Truncate(50)
	f.Truncate(3 * tBlock) // the old bytes past 50 must not come back
	f.WriteAt([]byte("Z"), 2*tBlock)
	want := append(pattern(4*tBlock, 5)[:50], make([]byte, 3*tBlock-50)...)
	want[2*tBlock] = 'Z'
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("before commit: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("after commit: differs")
	}
	// Shrink a buffered block, then grow it again: the tail reads as zeros.
	f = mustOpen(t, v, "f", os.O_RDWR)
	f.WriteAt(pattern(tBlock, 9), 0)
	f.Truncate(10)
	f.Truncate(tBlock)
	want = append(pattern(tBlock, 9)[:10], make([]byte, tBlock-10)...)
	f.Close()
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("regrown block kept stale bytes")
	}
}

func TestOpenFlags(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", []byte("original"), 0o644)
	v.Mkdir(ctx, "dir", 0o755)

	if _, err := v.OpenFile(ctx, "f", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644); !os.IsExist(err) {
		t.Fatalf("O_EXCL on an existing file: %v", err)
	}
	f := mustOpen(t, v, "new", os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	f.Close()
	if e, err := v.Stat(ctx, "new"); err != nil || e.Size != 0 || e.Mode != 0o644 {
		t.Fatalf("O_EXCL create: %+v %v", e, err)
	}
	for name, flag := range map[string]int{"read": os.O_RDONLY, "write": os.O_WRONLY} {
		if _, err := v.OpenFile(ctx, "dir", flag, 0); !errors.Is(err, ErrIsDir) {
			t.Errorf("open a directory for %s: %v", name, err)
		}
	}
	if _, err := v.OpenFile(ctx, "missing/f", os.O_CREATE|os.O_WRONLY, 0o644); !os.IsNotExist(err) {
		t.Fatalf("create under a missing directory: %v", err)
	}
	if _, err := v.OpenFile(ctx, "f/child", os.O_CREATE|os.O_WRONLY, 0o644); !errors.Is(err, ErrNotDir) {
		t.Fatalf("create under a file: %v", err)
	}
	if _, err := v.OpenFile(ctx, "/", os.O_CREATE|os.O_WRONLY, 0o644); !errors.Is(err, ErrIsDir) {
		t.Fatalf("open the root: %v", err)
	}

	// O_TRUNC replaces the content when the handle commits.
	w := mustOpen(t, v, "f", os.O_WRONLY|os.O_TRUNC)
	if string(mustRead(t, v, "f")) != "original" {
		t.Fatal("O_TRUNC visible before the commit")
	}
	w.Write([]byte("new"))
	w.Close()
	if got := string(mustRead(t, v, "f")); got != "new" {
		t.Fatalf("after O_TRUNC: %q", got)
	}
	// O_TRUNC on a read-only handle does nothing.
	mustOpen(t, v, "f", os.O_RDONLY|os.O_TRUNC).Close()
	if got := string(mustRead(t, v, "f")); got != "new" {
		t.Fatalf("read-only O_TRUNC truncated: %q", got)
	}

	// O_APPEND: every Write goes to the end.
	a := mustOpen(t, v, "f", os.O_WRONLY|os.O_APPEND)
	a.Seek(0, io.SeekStart)
	a.Write([]byte("+1"))
	a.Write([]byte("+2"))
	a.Close()
	if got := string(mustRead(t, v, "f")); got != "new+1+2" {
		t.Fatalf("after O_APPEND: %q", got)
	}

	// Access modes.
	r := mustOpen(t, v, "f", os.O_RDONLY)
	if _, err := r.Write([]byte("x")); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("write on a read-only handle: %v", err)
	}
	if err := r.Truncate(0); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("truncate on a read-only handle: %v", err)
	}
	r.Close()
	wo := mustOpen(t, v, "f", os.O_WRONLY)
	if _, err := wo.Read(make([]byte, 1)); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read on a write-only handle: %v", err)
	}
	wo.Close()
}

func TestHandleBasics(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", []byte("0123456789"), 0o640)
	f := mustOpen(t, v, "/f", os.O_RDWR)
	if f.Name() != "/f" {
		t.Fatalf("Name = %q", f.Name())
	}
	fi, err := f.Stat()
	if err != nil || fi.Name() != "f" || fi.Size() != 10 || fi.Mode() != 0o640 || fi.IsDir() {
		t.Fatalf("Stat = %+v, %v", fi, err)
	}
	for _, tc := range []struct {
		off    int64
		whence int
		want   int64
	}{{3, io.SeekStart, 3}, {2, io.SeekCurrent, 5}, {-1, io.SeekEnd, 9}} {
		if got, err := f.Seek(tc.off, tc.whence); err != nil || got != tc.want {
			t.Fatalf("Seek(%d, %d) = %d, %v", tc.off, tc.whence, got, err)
		}
	}
	if _, err := f.Seek(-100, io.SeekCurrent); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Seek before the start: %v", err)
	}
	if _, err := f.Seek(0, 42); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Seek with a bad whence: %v", err)
	}
	f.Seek(0, io.SeekStart)
	all, err := io.ReadAll(f)
	if err != nil || string(all) != "0123456789" {
		t.Fatalf("ReadAll = %q, %v", all, err)
	}
	if n, err := f.Read(make([]byte, 4)); n != 0 || err != io.EOF {
		t.Fatalf("Read at the end = %d, %v", n, err)
	}
	if n, err := f.ReadAt(nil, 100); n != 0 || err != nil {
		t.Fatalf("empty ReadAt past the end = %d, %v", n, err)
	}
	if _, err := f.ReadAt(make([]byte, 1), -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadAt negative: %v", err)
	}
	if _, err := f.WriteAt([]byte("x"), -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("WriteAt negative: %v", err)
	}
	if n, err := f.WriteAt(nil, 3); n != 0 || err != nil {
		t.Fatalf("empty WriteAt = %d, %v", n, err)
	}
	if err := f.Truncate(-1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("negative Truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Everything fails on a closed handle.
	errs := []error{f.Close(), f.Sync(), f.Truncate(1)}
	_, err = f.Stat()
	errs = append(errs, err)
	_, err = f.ReadAt(make([]byte, 1), 0)
	errs = append(errs, err)
	_, err = f.WriteAt([]byte("x"), 0)
	errs = append(errs, err)
	for i, err := range errs {
		if !errors.Is(err, fs.ErrClosed) {
			t.Errorf("closed case %d: %v", i, err)
		}
	}

	// Abort discards buffered writes.
	g := mustOpen(t, v, "f", os.O_RDWR)
	g.WriteAt([]byte("XXXX"), 0)
	g.Abort()
	if got := string(mustRead(t, v, "f")); got != "0123456789" {
		t.Fatalf("Abort kept writes: %q", got)
	}
	// Chtimes after a write keeps the explicit time; a write sets mtime.
	x.clock.advance(1e9)
	h := mustOpen(t, v, "f", os.O_RDWR)
	h.WriteAt([]byte("!"), 0)
	h.Close()
	if e, _ := v.Stat(ctx, "f"); !e.ModTime.Equal(x.clock.now()) {
		t.Fatalf("write did not set mtime: %v", e.ModTime)
	}
}

func TestConcurrentHandles(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", make([]byte, 4*tBlock), 0o644)
	a := mustOpen(t, v, "f", os.O_RDWR)
	b := mustOpen(t, v, "f", os.O_RDWR)
	a.WriteAt([]byte("AAAA"), 0)
	b.WriteAt([]byte("BBBB"), 3*tBlock)
	b.WriteAt([]byte("bbbb"), tBlock+10) // block 1: b only
	a.WriteAt([]byte("aaaa"), tBlock+10) // and a, which commits last
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	got := mustRead(t, v, "f")
	if string(got[:4]) != "AAAA" || string(got[3*tBlock:3*tBlock+4]) != "BBBB" {
		t.Fatal("a commit lost another handle's block")
	}
	if string(got[tBlock+10:tBlock+14]) != "aaaa" {
		t.Fatal("the last commit of a block should win")
	}
	// A handle that extended the file and one that wrote earlier blocks.
	c := mustOpen(t, v, "f", os.O_RDWR)
	d := mustOpen(t, v, "f", os.O_RDWR)
	d.WriteAt([]byte("tail"), 6*tBlock)
	d.Close()
	c.WriteAt([]byte("head"), 0)
	c.Close()
	if got := mustRead(t, v, "f"); len(got) != 6*tBlock+4 || string(got[:4]) != "head" {
		t.Fatalf("concurrent extend: size %d", len(got))
	}
}

func TestParallelIO(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 2 })
	v := x.volume("v", 0)
	want := pattern(12*tBlock, 3)
	v.WriteFile(ctx, "shared", want, 0o644)
	r := mustOpen(t, v, "shared", os.O_RDONLY)
	defer r.Close()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(2)
		go func(g int) { // readers on one handle
			defer wg.Done()
			buf := make([]byte, 100)
			for i := 0; i < 30; i++ {
				off := int64((g*31 + i*17) % (len(want) - 100))
				if _, err := r.ReadAt(buf, off); err != nil || !bytes.Equal(buf, want[off:off+100]) {
					t.Errorf("parallel read at %d: %v", off, err)
					return
				}
			}
		}(g)
		go func(g int) { // writers, each on its own file
			defer wg.Done()
			name := fmt.Sprintf("w%d", g)
			data := pattern(5*tBlock+g, byte(g))
			if err := v.WriteFile(ctx, name, data, 0o644); err != nil {
				t.Error(err)
				return
			}
			if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, data) {
				t.Errorf("%s: %v", name, err)
			}
		}(g)
	}
	wg.Wait()
}

func TestDirtyLimitCommitsInStages(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 2 })
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	for i := 0; i < 3; i++ {
		f.Write(pattern(tBlock, byte(i)))
	}
	if e, _ := v.Stat(ctx, "f"); e.Size != 3*tBlock {
		t.Fatalf("after exceeding the dirty limit, committed size %d", e.Size)
	}
	f.Write([]byte("more"))
	f.Close()
	if e, _ := v.Stat(ctx, "f"); e.Size != 3*tBlock+4 {
		t.Fatalf("final size %d", e.Size)
	}
}

func TestQuota(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 2*tBlock)
	if err := v.WriteFile(ctx, "f", pattern(tBlock, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	// Rewriting in place does not grow usage.
	if err := v.WriteFile(ctx, "f", pattern(tBlock, 2), 0o644); err != nil {
		t.Fatal(err)
	}
	puts := x.store.putCount()
	err := v.WriteFile(ctx, "g", pattern(tBlock+1, 3), 0o644)
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("over quota: %v", err)
	}
	if x.store.putCount() != puts {
		t.Fatal("blocks uploaded for a write the quota refuses")
	}
	if e, _ := v.Stat(ctx, "g"); e.Size != 0 {
		t.Fatalf("refused write left %d bytes", e.Size)
	}
	if err := v.WriteFile(ctx, "g", pattern(tBlock, 3), 0o644); err != nil {
		t.Fatal("exactly filling the quota:", err)
	}
	if info, _ := v.Info(ctx); info.Used != 2*tBlock || info.Free != 0 {
		t.Fatalf("info = %+v", info)
	}
	// Shrinking always works; a lowered quota only stops growth.
	x.fs.SetQuota(ctx, "v", 10)
	if err := v.Truncate(ctx, "g", 5); err != nil {
		t.Fatal(err)
	}
	if err := v.Truncate(ctx, "g", 6); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("growth under a lowered quota: %v", err)
	}
}

func TestQuotaCheckedAgainAtPublish(t *testing.T) {
	// The early check passes, then usage changes while the commit uploads:
	// the publish transaction refuses it and the uploaded blocks are given up.
	x := newFixture(t)
	v := x.volume("v", 10*tBlock)
	x.store.onPut = func() { x.fs.SetQuota(ctx, "v", 1) }
	err := v.WriteFile(ctx, "f", pattern(tBlock, 1), 0o644)
	x.store.onPut = nil
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("over quota at publish: %v", err)
	}
	if r, _, rel := x.counts(); r != 0 || rel != 1 {
		t.Fatalf("refused commit: %d referenced, %d released", r, rel)
	}
}

func TestPoolFullAndStoreFailures(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(3*tBlock, 1), 0o644)
	f := mustOpen(t, v, "f", os.O_RDWR)
	f.WriteAt(pattern(3*tBlock, 2), 0)
	x.store.failPuts(fmt.Errorf("pool: %w", blockstore.ErrNoSpace), 1)
	if err := f.Sync(); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("pool full: %v", err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, pattern(3*tBlock, 1)) {
		t.Fatal("failed commit changed the file")
	}
	if _, _, rel := x.counts(); rel != 1 {
		t.Fatalf("the block stored before the failure was not given up (released %d)", rel)
	}
	// The writes stay buffered; once space returns the commit succeeds.
	x.store.failPuts(nil, 0)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, pattern(3*tBlock, 2)) {
		t.Fatal("retried commit lost data")
	}

	// Any other store error surfaces as itself; WriteFile leaves the old
	// content in place.
	x.store.failPuts(errInjected, 0)
	if err := v.WriteFile(ctx, "f", pattern(10, 3), 0o644); !errors.Is(err, errInjected) {
		t.Fatalf("store failure: %v", err)
	}
	x.store.failPuts(nil, 0)
	if got := mustRead(t, v, "f"); !bytes.Equal(got, pattern(3*tBlock, 2)) {
		t.Fatal("failed WriteFile changed the file")
	}
	if err := v.WriteFile(ctx, "missing/f", nil, 0o644); !os.IsNotExist(err) {
		t.Fatalf("WriteFile into a missing directory: %v", err)
	}
	if err := v.Truncate(ctx, "missing", 1); !os.IsNotExist(err) {
		t.Fatalf("Truncate missing: %v", err)
	}
	if err := v.Truncate(ctx, "f", -1); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("Truncate negative: %v", err)
	}
	x.store.failPuts(errInjected, 0)
	if err := v.Truncate(ctx, "f", 1); !errors.Is(err, errInjected) {
		t.Fatalf("Truncate with failing store: %v", err)
	}
	x.store.failPuts(nil, 0)
}

func TestWriteAfterLimitFailureReportsError(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.MaxDirtyBlocks = 1 })
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	x.store.failPuts(errInjected, 0)
	if _, err := f.Write(pattern(3*tBlock, 1)); !errors.Is(err, errInjected) {
		t.Fatalf("write that triggers a failing commit: %v", err)
	}
	x.store.failPuts(nil, 0)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, pattern(3*tBlock, 1)) {
		t.Fatal("buffered data lost after a failed commit")
	}
}

func TestDeletedWhileOpen(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	want := pattern(3*tBlock, 7)
	v.WriteFile(ctx, "f", want, 0o644)
	f := mustOpen(t, v, "f", os.O_RDWR)
	if err := v.Remove(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	// Like an unlinked POSIX file: still readable until the blocks are
	// purged, and writes go nowhere.
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read after unlink: %v", err)
	}
	f.WriteAt([]byte("lost"), 0)
	if err := f.Close(); err != nil {
		t.Fatalf("close after unlink: %v", err)
	}
	if _, err := v.Stat(ctx, "f"); !os.IsNotExist(err) {
		t.Fatal("unlinked file came back")
	}
}

func TestReadAndLoadFailures(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(2*tBlock, 7), 0o644)
	f := mustOpen(t, v, "f", os.O_RDWR)
	for _, id := range x.store.ids() { // lose every block behind Layer 3's back
		x.store.Delete(ctx, id)
	}
	if _, err := f.ReadAt(make([]byte, 10), 0); !errors.Is(err, blockstore.ErrNotFound) {
		t.Fatalf("read of a lost block: %v", err)
	}
	_, err := f.WriteAt([]byte("x"), 5)
	switch {
	case x.fs.wlog != nil && err != nil:
		// A patch: the block is not loaded until a merge (ADR-0054).
		t.Fatalf("partial write, kept as a patch: %v", err)
	case x.fs.wlog == nil && !errors.Is(err, blockstore.ErrNotFound):
		t.Fatalf("partial write needing a lost block: %v", err)
	}
	// A whole-block write needs nothing from the old block.
	if _, err := f.WriteAt(pattern(tBlock, 1), 0); err != nil {
		t.Fatal(err)
	}
	f.Abort()
	// Repair bookkeeping for the invariant check: forget the lost blocks.
	v.RemoveAll(ctx, "/")
	x.clock.advance(1 << 62)
	x.fs.Purge(ctx)
}

func TestCorruptContentRefusedAtOpen(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	f := mustOpen(t, v, "f", os.O_WRONLY|os.O_CREATE)
	f.Close()
	n, _ := x.fs.meta.Lookup(ctx, v.rec.Root, "f")
	x.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Content: &meta.ContentUpdate{Inode: n.ID, Size: 0, Content: []byte("junk")}})
	if _, err := v.Open(ctx, "f"); err == nil {
		t.Fatal("opened a file with undecodable metadata")
	}
	if err := v.Remove(ctx, "f"); err == nil {
		t.Fatal("removed a file whose blocks cannot be determined")
	}
	x.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Content: &meta.ContentUpdate{Inode: n.ID, Old: []byte("junk"), Size: 0}})
}

func TestProfileTravelsWithWrites(t *testing.T) {
	x := newFixture(t)
	if _, err := x.fs.CreateVolume(ctx, "m", "mirror", 0); err != nil {
		t.Fatal(err)
	}
	v, _ := x.fs.Volume(ctx, "m")
	v.WriteFile(ctx, "f", pattern(2*tBlock, 1), 0o644)
	if x.store.profiles["mirror"] != 2 || len(x.store.profiles) != 1 {
		t.Fatalf("profiles used: %v", x.store.profiles)
	}
}

// readInPieces reads f from the start with Read calls of n bytes, as
// io.Copy and HTTP servers do.
func readInPieces(t *testing.T, f *File, n int) []byte {
	t.Helper()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var out []byte
	buf := make([]byte, n)
	for {
		k, err := f.Read(buf)
		out = append(out, buf[:k]...)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSequentialReadsFetchAhead(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	want := pattern(40*tBlock+11, 3)
	v.WriteFile(ctx, "f", want, 0o644)

	f := mustOpen(t, v, "f", os.O_RDWR)
	defer f.Close()
	x.store.takeGets()
	if got := readInPieces(t, f, 16); !bytes.Equal(got, want) {
		t.Fatal("sequential read differs")
	}
	// About one request per block, not one per read.
	if gets := x.store.takeGets(); gets > 41+3 {
		t.Fatalf("%d requests to read 41 blocks in %d reads", gets, len(want)/16)
	}

	// The handle's own writes, not yet committed, win over what was
	// fetched ahead.
	f.WriteAt([]byte("hello"), 5*tBlock+7)
	copy(want[5*tBlock+7:], "hello")
	if got := readInPieces(t, f, 16); !bytes.Equal(got, want) {
		t.Fatal("read of own writes differs")
	}
	// After a commit the handle reads the new version.
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte("again"), 30*tBlock)
	copy(want[30*tBlock:], "again")
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if got := readInPieces(t, f, 100); !bytes.Equal(got, want) {
		t.Fatal("read after commits differs")
	}
	if got := mustRead(t, v, "f"); !bytes.Equal(got, want) {
		t.Fatal("committed content differs")
	}
}
