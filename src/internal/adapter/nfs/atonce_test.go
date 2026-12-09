package nfs

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	nfsc "github.com/willscott/go-nfs-client/nfs"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// TestNFSv3WritesOfOneConnectionAtOnce: stable WRITEs to one file, sent
// together on one connection, are handled at once (ADR-0055). Each is
// answered FILE_SYNC, without attributes from before it, and every one is
// in the file -- committed, or logged and read through the log. Each
// writes a part of its own block, as a 4 KiB write does of a 4 MiB one:
// the test filesystem's blocks are small.
func TestNFSv3WritesOfOneConnectionAtOnce(t *testing.T) {
	for _, logged := range []bool{false, true} {
		name := "commits"
		if logged {
			name = "write log"
		}
		t.Run(name, func(t *testing.T) {
			var opts func(*vfs.Options)
			if logged {
				dir := t.TempDir()
				opts = func(o *vfs.Options) { o.WriteLog = &vfs.LogOptions{Dir: dir, Tick: time.Hour} }
			}
			e := newEnvOn(t, time.Hour, opts)
			const writes, size, at = 64, 64, 32 // at: where in its block each write starts
			want := make([]byte, writes*vfstest.BlockSize)
			if err := e.vol.WriteFile(ctx, "media/f", want, 0o644); err != nil {
				t.Fatal(err)
			}
			fh := lookup(t, e.target(), "f")
			c, err := net.Dial("tcp", e.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			// Every WRITE in one go, the first last, before reading any
			// reply.
			var out []byte
			for i := writes - 1; i >= 0; i-- {
				var w xdrWriter
				for _, v := range []uint32{uint32(i + 1), 0, 2, nfsc.Nfs3Prog, nfsc.Nfs3Vers, procWrite} {
					w.u32(v)
				}
				w.u32(auth.Flavor)
				w.opaque(auth.Body)
				w.u32(0) // verifier: AUTH_NULL
				w.u32(0)
				off := i*vfstest.BlockSize + at
				copy(want[off:], random(size))
				w.opaque(fh)
				w.u64(uint64(off))
				w.u32(size)
				w.u32(2) // FILE_SYNC
				w.opaque(want[off : off+size])
				out = binary.BigEndian.AppendUint32(out, uint32(len(w.b))|1<<31)
				out = append(out, w.b...)
			}
			if _, err := c.Write(out); err != nil {
				t.Fatal(err)
			}

			c.SetReadDeadline(time.Now().Add(30 * time.Second))
			br := bufio.NewReader(c)
			seen := map[uint32]bool{}
			for range writes {
				msg, err := readRecord(br)
				if err != nil {
					t.Fatal(err)
				}
				r := xdrReader{b: msg}
				xid := r.u32()
				r.take(5 * 4) // a reply, accepted, AUTH_NULL, SUCCESS
				st := r.u32()
				before := r.bool()
				if after := r.bool(); after {
					r.take(84) // fattr3
				}
				count, how := r.u32(), r.u32()
				if r.err != nil || st != stOK || before || count != size || how != 2 {
					t.Fatalf("reply %d: %v, status %d, attributes from before %v, %d bytes, stable %d", xid, r.err, st, before, count, how)
				}
				seen[xid] = true
			}
			if len(seen) != writes {
				t.Fatalf("%d WRITEs answered; want %d", len(seen), writes)
			}

			got, err := e.vol.ReadFile(ctx, "media/f")
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("the file after the writes: %v; same as written: %v", err, bytes.Equal(got, want))
			}
			if st, ok := e.fs.LogStats(); logged {
				if !ok || st.Syncs != writes || st.Merges != 0 {
					t.Fatalf("write log: %+v, %v; want every write logged, none merged", st, ok)
				}
				t.Logf("%d synced writes, %d fsyncs of the log", st.Syncs, st.Stats.Syncs)
			}
		})
	}
}
