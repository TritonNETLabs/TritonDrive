package server

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// download reads a file from the start in pieces of n bytes, as HTTP
// servers and io.Copy do, into w, and returns how many bytes it read.
func download(tb testing.TB, v *vfs.Volume, name string, n int, w io.Writer) int64 {
	tb.Helper()
	f, err := v.Open(ctx, name)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	var total int64
	buf := make([]byte, n)
	for {
		k, err := f.Read(buf)
		w.Write(buf[:k])
		total += int64(k)
		if err == io.EOF {
			return total
		}
		if err != nil {
			tb.Fatal(err)
		}
	}
}

// TestSequentialDownloadReadsEachBlockOnce reads a file in small pieces
// through the whole stack -- read-ahead, the cache, parity over folder
// accounts -- and checks each cached byte is read about once: small reads
// once cost a whole frame from the pool and a whole block from the cache
// each.
func TestSequentialDownloadReadsEachBlockOnce(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.CacheBytes = 64 << 20 })
	x.admin()
	x.pool(3)
	x.s.CreateVolume(ctx, "v", "parity", 0)
	v, _ := x.s.Volume(ctx, "v")
	data := make([]byte, 50_000) // about 260 blocks of 192 bytes
	rand.Read(data)
	if err := v.WriteFile(ctx, "f", data, 0o644); err != nil {
		t.Fatal(err)
	}
	cache := x.s.store.current().Cache
	before, pool := cache.Stats(), x.s.metrics.Pool.Window("pool", 5).BytesDown
	var got bytes.Buffer
	if download(t, v, "f", 16, &got); !bytes.Equal(got.Bytes(), data) {
		t.Fatal("download differs")
	}
	after := cache.Stats()
	read, served := after.ReadBytes-before.ReadBytes, x.s.metrics.Pool.Window("pool", 5).BytesDown-pool
	// Ciphertext is a third larger than plaintext with 64-byte frames.
	if limit := uint64(len(data)) * 3 / 2; read > limit || served > int64(limit) || after.Misses != before.Misses {
		t.Fatalf("a %d-byte download read %d bytes from the cache and %d from the pool (%d misses)", len(data), read, served, after.Misses-before.Misses)
	}
}

// BenchmarkDownload reads a 48 MB file with production geometry (256 KiB
// frames, 4 MiB blocks) from a parity pool of folder accounts, in pieces of
// several sizes, with the cache on and off. It reports the requests to the
// accounts and the bytes the pool and the cache read per byte downloaded.
func BenchmarkDownload(b *testing.B) {
	for _, cache := range []int64{1 << 30, 0} {
		b.Run(fmt.Sprintf("cache=%v", cache > 0), func(b *testing.B) { benchDownload(b, cache) })
	}
}

func benchDownload(b *testing.B, cacheBytes int64) {
	c := &clock{t: time.Now().UTC()}
	s, err := Open(ctx, Config{
		DataDir: b.TempDir(), Keys: vfstest.Keys(b), PasswordCost: bcrypt.MinCost, SnapshotEvery: time.Hour,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: c.now, CacheBytes: cacheBytes,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	s.Setup(ctx, "admin", "correct horse")
	var names []string
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("disk%d", i)
		if _, err := s.AddAccount(ctx, AccountRequest{Name: name, Provider: "folder", Settings: map[string]string{"path": b.TempDir()}}); err != nil {
			b.Fatal(err)
		}
		names = append(names, name)
	}
	if err := s.CreatePool(ctx, "home", names); err != nil {
		b.Fatal(err)
	}
	s.CreateVolume(ctx, "v", "parity", 0)
	v, _ := s.Volume(ctx, "v")
	data := make([]byte, 48_000_000)
	rand.Read(data)
	if err := v.WriteFile(ctx, "big.bin", data, 0o644); err != nil {
		b.Fatal(err)
	}
	requests := func() (n int64) {
		for _, a := range names {
			n += s.metrics.Accounts.Window(a, 60).Requests
		}
		return n
	}
	cacheRead := func() uint64 {
		if st := s.store.current(); st.Cache != nil {
			return st.Cache.Stats().ReadBytes
		}
		return 0
	}
	for _, size := range []int{32 << 10, 256 << 10, 1 << 20, 4 << 20} {
		b.Run(fmt.Sprintf("read=%dKiB", size>>10), func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			r0, p0, c0 := requests(), s.metrics.Pool.Window("pool", 60).BytesDown, cacheRead()
			for range b.N {
				if got := download(b, v, "big.bin", size, io.Discard); got != int64(len(data)) {
					b.Fatalf("read %d bytes", got)
				}
			}
			per := float64(b.N) * float64(len(data))
			b.ReportMetric(float64(requests()-r0)/float64(b.N), "account-reqs/op")
			b.ReportMetric(float64(s.metrics.Pool.Window("pool", 60).BytesDown-p0)/per, "pool-B/B")
			b.ReportMetric(float64(cacheRead()-c0)/per, "cache-read-B/B")
		})
	}
}
