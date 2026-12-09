// Package backendtest is the contract test suite for backend.Backend.
//
// Every provider driver runs it. The memory driver runs it in unit tests; a
// real driver runs it in an integration test against a real or emulated
// provider. Passing it is what "a backend plugin works" means.
package backendtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Factory builds a fresh, empty backend for one subtest.
type Factory func(t *testing.T) backend.Backend

// Run runs the contract suite against backends built by newBackend.
func Run(t *testing.T, newBackend Factory) {
	t.Helper()
	ctx := context.Background()
	payload := func(n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = seed + byte(i*31)
		}
		return b
	}

	t.Run("Identity", func(t *testing.T) {
		b := newBackend(t)
		if b.Name() == "" {
			t.Error("Name is empty")
		}
		if err := backend.ValidateDomain(b.Domain()); err != nil {
			t.Errorf("Domain: %v", err)
		}
	})

	t.Run("PutGetStat", func(t *testing.T) {
		b := newBackend(t)
		data := payload(10_000, 1)
		if err := b.Put(ctx, "obj", data); err != nil {
			t.Fatal(err)
		}
		got, err := b.Get(ctx, "obj", 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, data) {
			t.Fatal("Get returned different bytes")
		}
		info, err := b.Stat(ctx, "obj")
		if err != nil {
			t.Fatal(err)
		}
		if info.ID != "obj" || info.Size != int64(len(data)) || info.ModTime.IsZero() {
			t.Fatalf("Stat = %+v", info)
		}
	})

	t.Run("PutReplaces", func(t *testing.T) {
		b := newBackend(t)
		if err := b.Put(ctx, "obj", payload(100, 1)); err != nil {
			t.Fatal(err)
		}
		second := payload(40, 2)
		if err := b.Put(ctx, "obj", second); err != nil {
			t.Fatal(err)
		}
		got, err := b.Get(ctx, "obj", 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, second) {
			t.Fatal("second Put did not replace the object")
		}
	})

	t.Run("Ranges", func(t *testing.T) {
		b := newBackend(t)
		data := payload(1000, 3)
		if err := b.Put(ctx, "obj", data); err != nil {
			t.Fatal(err)
		}
		for _, r := range []struct{ off, n int64 }{{0, -1}, {0, 1000}, {10, 20}, {999, 1}, {1000, 0}, {500, -1}, {0, 0}} {
			got, err := b.Get(ctx, "obj", r.off, r.n)
			if err != nil {
				t.Fatalf("Get(%d,%d): %v", r.off, r.n, err)
			}
			end := int64(len(data))
			if r.n >= 0 {
				end = r.off + r.n
			}
			if !bytes.Equal(got, data[r.off:end]) {
				t.Fatalf("Get(%d,%d): wrong bytes", r.off, r.n)
			}
		}
		for _, r := range []struct{ off, n int64 }{{-1, 1}, {1001, 0}, {0, 1001}, {999, 2}, {0, -5}} {
			if _, err := b.Get(ctx, "obj", r.off, r.n); !errors.Is(err, backend.ErrInvalidRange) {
				t.Fatalf("Get(%d,%d): err = %v, want ErrInvalidRange", r.off, r.n, err)
			}
		}
	})

	t.Run("Missing", func(t *testing.T) {
		b := newBackend(t)
		if _, err := b.Get(ctx, "nope", 0, -1); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("Get(missing): %v", err)
		}
		if _, err := b.Stat(ctx, "nope"); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("Stat(missing): %v", err)
		}
		if err := b.Delete(ctx, "nope"); err != nil {
			t.Fatalf("Delete(missing): %v", err)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		b := newBackend(t)
		if err := b.Put(ctx, "a", payload(10, 4)); err != nil {
			t.Fatal(err)
		}
		if err := b.Put(ctx, "b", payload(10, 5)); err != nil {
			t.Fatal(err)
		}
		if err := b.Delete(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Stat(ctx, "a"); !errors.Is(err, backend.ErrNotFound) {
			t.Fatalf("Stat after Delete: %v", err)
		}
		if _, err := b.Stat(ctx, "b"); err != nil {
			t.Fatalf("Delete removed the wrong object: %v", err)
		}
	})

	t.Run("List", func(t *testing.T) {
		b := newBackend(t)
		want := map[backend.ObjectID]int64{"x": 1, "y": 22, "z": 333}
		for id, n := range want {
			if err := b.Put(ctx, id, payload(int(n), 6)); err != nil {
				t.Fatal(err)
			}
		}
		got := map[backend.ObjectID]int64{}
		err := b.List(ctx, "", func(info backend.ObjectInfo) error {
			got[info.ID] = info.Size
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("List = %v, want %v", got, want)
		}
		for id, n := range want {
			if got[id] != n {
				t.Fatalf("List[%s] = %d, want %d", id, got[id], n)
			}
		}

		stop := errors.New("stop")
		calls := 0
		err = b.List(ctx, "", func(backend.ObjectInfo) error { calls++; return stop })
		if !errors.Is(err, stop) || calls != 1 {
			t.Fatalf("List did not stop on callback error: err=%v calls=%d", err, calls)
		}
	})

	t.Run("ListPrefix", func(t *testing.T) {
		b := newBackend(t)
		for _, id := range []backend.ObjectID{"td/p1/b/x", "td/p1/b/y", "td/p1/sb", "td/p2/b/x", "unrelated"} {
			if err := b.Put(ctx, id, payload(3, 9)); err != nil {
				t.Fatal(err)
			}
		}
		got := map[backend.ObjectID]bool{}
		if err := b.List(ctx, "td/p1/b/", func(info backend.ObjectInfo) error {
			got[info.ID] = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || !got["td/p1/b/x"] || !got["td/p1/b/y"] {
			t.Fatalf("List(td/p1/b/) = %v", got)
		}
	})

	t.Run("Usage", func(t *testing.T) {
		b := newBackend(t)
		u, ok, err := backend.UsageOf(ctx, b)
		if err != nil {
			t.Fatalf("UsageOf: %v", err)
		}
		if !ok {
			t.Skip("driver does not report usage")
		}
		if u.Used < 0 || (u.Total != 0 && u.Total < u.Used) {
			t.Fatalf("implausible usage %+v", u)
		}
	})

	t.Run("DataIsolation", func(t *testing.T) {
		b := newBackend(t)
		data := payload(64, 7)
		want := bytes.Clone(data)
		if err := b.Put(ctx, "obj", data); err != nil {
			t.Fatal(err)
		}
		data[0] ^= 0xff
		got, err := b.Get(ctx, "obj", 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatal("backend retained the caller's Put buffer")
		}
		got[0] ^= 0xff
		again, _ := b.Get(ctx, "obj", 0, -1)
		if !bytes.Equal(again, want) {
			t.Fatal("backend returned its internal buffer from Get")
		}
	})

	t.Run("CancelledContext", func(t *testing.T) {
		b := newBackend(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := b.Put(cctx, "obj", payload(8, 8)); !errors.Is(err, context.Canceled) {
			t.Fatalf("Put: %v", err)
		}
		if _, err := b.Get(cctx, "obj", 0, -1); !errors.Is(err, context.Canceled) {
			t.Fatalf("Get: %v", err)
		}
		if _, err := b.Stat(cctx, "obj"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Stat: %v", err)
		}
		if err := b.Delete(cctx, "obj"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Delete: %v", err)
		}
		if err := b.List(cctx, "", func(backend.ObjectInfo) error { return nil }); !errors.Is(err, context.Canceled) {
			t.Fatalf("List: %v", err)
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		b := newBackend(t)
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				id := backend.ObjectID(fmt.Sprintf("obj-%d", w))
				data := payload(1000+w, byte(w))
				for i := 0; i < 20; i++ {
					if err := b.Put(ctx, id, data); err != nil {
						errs <- err
						return
					}
					got, err := b.Get(ctx, id, 0, -1)
					if err != nil {
						errs <- err
						return
					}
					if !bytes.Equal(got, data) {
						errs <- fmt.Errorf("%s: wrong bytes", id)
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
	})
}
