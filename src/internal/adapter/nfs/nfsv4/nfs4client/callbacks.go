// TritonDrive: a backchannel for tests outside the fork, which cannot
// decode XDR themselves.

package nfs4client

import (
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv4/internal/xdr"
)

// Callback is an operation the server called back with.
type Callback struct {
	Op nfsv4.CBOp
	// FH is CB_RECALL's file, or CB_NOTIFY_LOCK's.
	FH []byte
	// StateID is CB_RECALL's delegation.
	StateID [16]byte
	// ClientID and Owner are CB_NOTIFY_LOCK's lock owner.
	ClientID uint64
	Owner    []byte
}

// Recorder answers the server's callbacks and records them: CB_SEQUENCE,
// CB_RECALL and CB_NOTIFY_LOCK are answered OK, others NFS4ERR_NOTSUPP.
// Set its Handle as a Client's Callback before the session is created.
type Recorder struct {
	// OnRecall, if set, is called on a goroutine of its own for each
	// CB_RECALL, as a client returns the delegation.
	OnRecall func(Callback)

	mu  sync.Mutex
	got []Callback
	ch  chan Callback
}

// NewRecorder returns a Recorder.
func NewRecorder() *Recorder { return &Recorder{ch: make(chan Callback, 1024)} }

// Handle answers one CB_COMPOUND.
func (r *Recorder) Handle(args []byte) []byte {
	d := xdr.NewDecoder(args)
	d.String(1024) // tag
	d.Uint32()     // minor version
	d.Uint32()     // callback ident
	n := d.Uint32()
	var e xdr.Encoder
	e.Uint32(0) // status
	e.String("")
	e.Uint32(n)
	for range n {
		op := nfsv4.CBOp(d.Uint32())
		e.Uint32(uint32(op))
		switch op {
		case nfsv4.CBOpSequence:
			sid := d.FixedOpaque(16)
			seq := d.Uint32()
			slot := d.Uint32()
			d.Uint32() // highest slot
			d.Bool()   // cache this
			for nl := d.Uint32(); nl > 0 && d.Err() == nil; nl-- {
				d.FixedOpaque(16)
				for nc := d.Uint32(); nc > 0 && d.Err() == nil; nc-- {
					d.Uint32()
					d.Uint32()
				}
			}
			e.Uint32(0)
			e.FixedOpaque(sid)
			e.Uint32(seq)
			e.Uint32(slot)
			e.Uint32(0)
			e.Uint32(0)
		case nfsv4.CBOpRecall:
			var c Callback
			c.Op = op
			copy(c.StateID[:], d.FixedOpaque(16))
			d.Bool() // truncate
			c.FH = d.Opaque(128)
			r.record(c)
			if f := r.OnRecall; f != nil {
				go f(c)
			}
			e.Uint32(0)
		case nfsv4.CBOpNotifyLock:
			c := Callback{Op: op, FH: d.Opaque(128), ClientID: d.Uint64(), Owner: d.Opaque(1024)}
			r.record(c)
			e.Uint32(0)
		default:
			e.Uint32(uint32(nfsv4.ErrNotSupp))
			return e.Bytes()
		}
	}
	return e.Bytes()
}

func (r *Recorder) record(c Callback) {
	r.mu.Lock()
	r.got = append(r.got, c)
	r.mu.Unlock()
	select {
	case r.ch <- c:
	default:
	}
}

// Next returns the next callback recorded, waiting up to timeout; false if
// none came.
func (r *Recorder) Next(timeout time.Duration) (Callback, bool) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case c := <-r.ch:
		return c, true
	case <-t.C:
		return Callback{}, false
	}
}

// All returns every callback recorded.
func (r *Recorder) All() []Callback {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Callback(nil), r.got...)
}
