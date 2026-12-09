package vfs

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// BenchmarkSyncedSmallWrites: four callers, each with its own handle on one
// 64 MiB file, write 4 KiB at random places and sync after each, as a
// database does -- with 4 MiB blocks, the size a node uses. Without the
// write log every sync re-encrypts a block and commits it; with it, it is
// an append and a shared fsync (ADR-0054). Blocks are kept in memory: a
// node's cache would add an fsync of each block stored, to the commits.
func BenchmarkSyncedSmallWrites(b *testing.B) {
	for _, logged := range []bool{false, true} {
		name := "commit"
		if logged {
			name = "write log"
		}
		b.Run(name, func(b *testing.B) {
			ctx := context.Background()
			k, _ := keys.NewLocal("bench", bytes.Repeat([]byte{7}, 32))
			ring, _ := keys.NewRing(k)
			opts := Options{
				MetaPath: filepath.Join(b.TempDir(), "metadata.db"),
				Blocks:   newMemStore(),
				Keys:     ring,
				Crypto:   crypto.Options{},
			}
			if logged {
				opts.WriteLog = &LogOptions{Dir: b.TempDir()}
			}
			f, err := Open(ctx, opts)
			if err != nil {
				b.Fatal(err)
			}
			defer f.Close()
			if _, err := f.CreateVolume(ctx, "bench", "standard", 0); err != nil {
				b.Fatal(err)
			}
			v, _ := f.Volume(ctx, "bench")
			const size, write = 64 << 20, 4 << 10
			if err := v.WriteFile(ctx, "/db", make([]byte, size), 0o644); err != nil {
				b.Fatal(err)
			}
			b.SetParallelism(1) // GOMAXPROCS callers; run with -cpu 4
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				h, err := v.OpenFile(ctx, "/db", os.O_RDWR, 0)
				if err != nil {
					b.Error(err)
					return
				}
				defer h.Close()
				r := rand.New(rand.NewPCG(rand.Uint64(), 5))
				p := make([]byte, write)
				for pb.Next() {
					off := r.Int64N(size/write) * write
					p[0]++
					if _, err := h.WriteAt(p, off); err != nil {
						b.Error(err)
						return
					}
					if err := h.Sync(); err != nil {
						b.Error(err)
						return
					}
				}
			})
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
		})
	}
}
