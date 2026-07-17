package vfs

import (
	"bytes"
	"context"
	"testing"
)

// Benchmarks of the lock checks on reads (ADR-0028): none anywhere (one
// atomic load), locks on other files (the table is consulted), and a lock
// in the same file away from the bytes read.

const benchReadSize = 4096

func benchReadFile(b *testing.B, v *Volume) int64 {
	b.Helper()
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	if err := v.WriteFile(context.Background(), "/big", data, 0o644); err != nil {
		b.Fatal(err)
	}
	return int64(len(data))
}

func benchReads(b *testing.B, v *Volume, ctx context.Context, size int64) {
	b.SetBytes(benchReadSize)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		f, err := v.Open(ctx, "/big")
		if err != nil {
			b.Error(err)
			return
		}
		defer f.Close()
		buf := make([]byte, benchReadSize)
		var off int64
		for pb.Next() {
			if _, err := f.ReadAt(buf, off); err != nil {
				b.Error(err)
				return
			}
			off = (off + benchReadSize) % size
		}
	})
}

// BenchmarkReadAtParallel: 4 KiB reads by parallel handles of one file.
func BenchmarkReadAtParallel(b *testing.B) {
	v := benchVolume(b)
	benchReads(b, v, context.Background(), benchReadFile(b, v))
}

// BenchmarkReadAtWithLocks: the same, as another protocol, while SMB
// clients hold locks.
func BenchmarkReadAtWithLocks(b *testing.B) {
	viaWebDAV := WithActor(context.Background(), Actor{Protocol: "webdav"})
	for _, where := range []string{"on other files", "in the same file"} {
		b.Run(where, func(b *testing.B) {
			v := benchVolume(b)
			size := benchReadFile(b, v)
			target := "/d0/f0"
			if where == "in the same file" {
				target = "/big"
			}
			e, _ := v.Stat(context.Background(), target)
			// Office's way: a lock far beyond the end.
			l := Lock{Owner: LockOwner{Protocol: "smb", ID: 1}, Kind: ExclusiveLock, Start: 1 << 40, End: 1<<40 + 100}
			if err := v.Lock(context.Background(), e.ID, l, false); err != nil {
				b.Fatal(err)
			}
			benchReads(b, v, viaWebDAV, size)
		})
	}
}

// BenchmarkLockUnlock: one lock taken and released, as a mount client's
// fcntl calls do.
func BenchmarkLockUnlock(b *testing.B) {
	v := benchVolume(b)
	e, _ := v.Stat(context.Background(), "/d0/f0")
	o := LockOwner{Protocol: "smb", ID: 1}
	ctx := context.Background()
	for b.Loop() {
		if err := v.Lock(ctx, e.ID, Lock{Owner: o, Kind: ExclusiveLock, Start: 0, End: 9}, false); err != nil {
			b.Fatal(err)
		}
		v.Unlock(e.ID, o, 0, MaxOffset)
	}
}
