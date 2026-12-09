package nfsv4_test

import (
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
)

// TestDelegationRacesAChange (TritonDrive, ADR-0043): a change made while
// an OPEN is under way -- after it fetched the file's attributes, before it
// grants a delegation -- refuses the grant, whether the change is made by
// then or still being made. Granted, the client would cache the file as it
// was.
func TestDelegationRacesAChange(t *testing.T) {
	fs := newTestTree()
	fs.WriteFile("/c.txt", []byte("c"), 0o644)
	var srv *nfsv4.Server
	var mu sync.Mutex
	var during func(done func()) // the change made during the next OPEN
	fs.DelegatePolicy = func(string, *nfsv4.Attrs) nfsv4.Delegation {
		mu.Lock()
		change := during
		mu.Unlock()
		if change != nil {
			done, ok := srv.QuietChange()
			if !ok {
				t.Error("a change while nothing is delegated is not quiet")
			} else {
				change(done)
			}
		}
		return nfsv4.Delegation{Grant: true}
	}
	srv = &nfsv4.Server{FS: fs.WithDelegator(), LeaseTime: 2 * time.Second}
	rc := newRecallClient(t, srv)
	delegated := func(name string, change func(done func())) bool {
		t.Helper()
		mu.Lock()
		during = change
		mu.Unlock()
		b, slot := rc.Seq()
		b.Op(nfsv4.OpPutRootFH)
		openArgs(b.Op(nfsv4.OpOpen), 1, name)
		r, err := rc.DoSeq(b, slot)
		if err != nil {
			t.Fatal(err)
		}
		must(t, r, nfsv4.OpPutRootFH)
		must(t, r, nfsv4.OpOpen)
		_, d := decodeOpen(t, r.D)
		return d != nil
	}

	if delegated("hello.txt", func(done func()) { done() }) {
		t.Error("a change made during the OPEN: delegated")
	}
	var pending func()
	if delegated("big.bin", func(done func()) { pending = done }) {
		t.Error("a change still being made: delegated")
	}
	pending()
	if !delegated("c.txt", nil) {
		t.Error("no change: not delegated")
	}
}
