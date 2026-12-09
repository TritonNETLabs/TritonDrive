package main

import (
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/nfs4client"
)

// TestNFSv4DelegationsServed: with TD_NFS_DELEGATIONS on, an NFSv4 client
// opening a file uploaded in the web app to read gets a read delegation,
// recalled when the file is moved there; off, it gets none (ADR-0043).
func TestNFSv4DelegationsServed(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("delegations %v", on), func(t *testing.T) {
			dir := t.TempDir()
			d := startDaemon(t, dir, func(o *options) { o.nfsListen = "127.0.0.1:0"; o.nfsDelegations = on })
			c := newClient(t, d.http)
			c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)
			for i := 1; i <= 3; i++ {
				c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
					"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
			}
			c.do("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2", "disk3"}}, 200, nil)
			c.do("POST", "/api/volumes", map[string]any{"name": "family", "profile": "parity"}, 201, nil)
			c.do("POST", "/api/shares", map[string]any{"name": "media", "volume": "family", "path": "/media",
				"nfs_clients": []map[string]any{{"network": "127.0.0.1/32", "writable": true}}}, 201, nil)
			c.do("PUT", "/api/files/family/content?path=/media/notes.txt", []byte("notes"), 201, nil)

			nc, err := net.DialTimeout("tcp", d.nfs, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			nfs := nfs4client.New(nc)
			defer nfs.Close()
			nfs.MinorVersion = 2
			calls := nfs4client.NewRecorder()
			nfs.Callback = calls.Handle
			if err := nfs.Setup("laptop", true); err != nil {
				t.Fatal(err)
			}
			// Opened to read.
			b, slot := nfs.Seq()
			b.Op(nfsv4.OpPutRootFH)
			b.Op(nfsv4.OpLookup).String("media")
			e := b.Op(nfsv4.OpOpen)
			e.Uint32(0)
			e.Uint32(1) // to read,
			e.Uint32(0)
			e.Uint64(0)
			e.String("open owner")
			e.Uint32(0) // not made,
			e.Uint32(0) // by name
			e.String("notes.txt")
			r, err := nfs.DoSeq(b, slot)
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range []nfsv4.Op{nfsv4.OpPutRootFH, nfsv4.OpLookup, nfsv4.OpOpen} {
				if st, err := r.Next(op); st != nfsv4.OK || err != nil {
					t.Fatalf("%v: %v, %v", op, st, err)
				}
			}
			r.D.FixedOpaque(16) // the open's stateid,
			r.D.Bool()          // change_info4,
			r.D.Uint64()
			r.D.Uint64()
			r.D.Uint32() // rflags,
			for n := r.D.Uint32(); n > 0; n-- {
				r.D.Uint32() // attrset
			}
			if got := r.D.Uint32(); (got == 1) != on { // OPEN_DELEGATE_READ
				t.Fatalf("delegation type %d", got)
			}
			if !on {
				return
			}
			// The client never returns it: the move waits the 5 s, then it
			// is revoked.
			c.do("POST", "/api/files/family/move", map[string]string{"from": "/media/notes.txt", "to": "/media/moved.txt"}, 204, nil)
			if cb, ok := calls.Next(5 * time.Second); !ok || cb.Op != nfsv4.CBOpRecall {
				t.Errorf("moved in the web app: %+v, %v", cb, ok)
			}
		})
	}
}
