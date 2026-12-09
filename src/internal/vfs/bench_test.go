package vfs

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// Benchmarks of metadata-bound work through the whole file layer, with
// blocks in memory so the namespace database is what is measured. Run with
// -cpu 1,4,8 to see how they scale with parallel callers (ADR-0016).

const benchDirs, benchFiles = 10, 30

func benchVolume(b *testing.B) *Volume {
	b.Helper()
	k, _ := keys.NewLocal("bench", bytes.Repeat([]byte{7}, 32))
	ring, _ := keys.NewRing(k)
	f, err := Open(context.Background(), Options{
		MetaPath: filepath.Join(b.TempDir(), "metadata.db"),
		Blocks:   newMemStore(),
		Keys:     ring,
		Crypto:   crypto.Options{FrameSize: 64, BlockFrames: 4},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { f.Close() })
	ctx := context.Background()
	if _, err := f.CreateVolume(ctx, "bench", "standard", 0); err != nil {
		b.Fatal(err)
	}
	v, err := f.Volume(ctx, "bench")
	if err != nil {
		b.Fatal(err)
	}
	for d := range benchDirs {
		for i := range benchFiles {
			if err := v.MkdirAll(ctx, fmt.Sprintf("/d%d", d), 0o755); err != nil {
				b.Fatal(err)
			}
			if err := v.WriteFile(ctx, fmt.Sprintf("/d%d/f%d", d, i), []byte("x"), 0o644); err != nil {
				b.Fatal(err)
			}
		}
	}
	return v
}

// BenchmarkStatParallel: path lookups only.
func BenchmarkStatParallel(b *testing.B) {
	v := benchVolume(b)
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewPCG(rand.Uint64(), 1))
		for pb.Next() {
			if _, err := v.Stat(ctx, fmt.Sprintf("/d%d/f%d", r.IntN(benchDirs), r.IntN(benchFiles))); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkListParallel: directory listings only.
func BenchmarkListParallel(b *testing.B) {
	v := benchVolume(b)
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewPCG(rand.Uint64(), 2))
		for pb.Next() {
			if _, err := v.List(ctx, fmt.Sprintf("/d%d", r.IntN(benchDirs))); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkStatDuringWrites: lookups while another caller keeps writing
// small files, the case a single database connection serialises.
func BenchmarkStatDuringWrites(b *testing.B) {
	v := benchVolume(b)
	ctx := context.Background()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var writes atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := v.WriteFile(ctx, fmt.Sprintf("/d%d/w%d", i%benchDirs, i), []byte("y"), 0o644); err != nil {
				b.Error(err)
				return
			}
			writes.Add(1)
		}
	}()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		r := rand.New(rand.NewPCG(rand.Uint64(), 3))
		for pb.Next() {
			if _, err := v.Stat(ctx, fmt.Sprintf("/d%d/f%d", r.IntN(benchDirs), r.IntN(benchFiles))); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	close(stop)
	wg.Wait()
	b.ReportMetric(float64(writes.Load())/b.Elapsed().Seconds(), "writes/s")
}

// BenchmarkWriteFileParallel: small files written by parallel callers;
// commits are serialised by the database, everything around them is not.
func BenchmarkWriteFileParallel(b *testing.B) {
	v := benchVolume(b)
	ctx := context.Background()
	var n atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := n.Add(1)
			if err := v.WriteFile(ctx, fmt.Sprintf("/d%d/p%d", i%benchDirs, i), []byte("z"), 0o644); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkWriteFileParallelGuarded is WriteFileParallel with a guard as
// the NFS server's is while no file is delegated: a count up and a load
// before each change, a count down after (ADR-0043).
func BenchmarkWriteFileParallelGuarded(b *testing.B) {
	v := benchVolume(b)
	var quiet, delegs atomic.Int64
	done := func() { quiet.Add(-1) }
	defer v.fs.Guard(func(context.Context, []int64) (func(), error) {
		quiet.Add(1)
		if delegs.Load() != 0 {
			b.Error("delegated")
		}
		return done, nil
	})()
	ctx := context.Background()
	var n atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := n.Add(1)
			if err := v.WriteFile(ctx, fmt.Sprintf("/d%d/p%d", i%benchDirs, i), []byte("z"), 0o644); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// BenchmarkOverwrite rewrites existing files one after another: without
// snapshots, and with a snapshot every 50 writes, so most writes are the
// first change to their file since a snapshot and keep its old record in
// the history (ADR-0021) -- the worst case for snapshots.
func BenchmarkOverwrite(b *testing.B) {
	for _, every := range []int{0, 50} {
		name := "no snapshots"
		if every > 0 {
			name = fmt.Sprintf("snapshot every %d", every)
		}
		b.Run(name, func(b *testing.B) {
			v := benchVolume(b)
			ctx := context.Background()
			for i := 0; b.Loop(); i++ {
				if every > 0 && i%every == 0 {
					if _, err := v.fs.TakeSnapshot(ctx, "bench", ""); err != nil {
						b.Fatal(err)
					}
				}
				p := fmt.Sprintf("/d%d/f%d", i%benchDirs, (i/benchDirs)%benchFiles)
				if err := v.WriteFile(ctx, p, []byte("y"), 0o644); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
