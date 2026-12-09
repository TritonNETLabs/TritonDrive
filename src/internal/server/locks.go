package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Locks kept across restarts, and shown to administrators (ADR-0030).

var _ adapter.LockKeeper = (*Server)(nil)

// keeper writes protocols' lock records in batches: an NFS client may lock
// and unlock many times a second, and each record need not cost a
// transaction of its own.
type keeper struct {
	mu        sync.Mutex
	pending   map[lockKey][]byte // nil data: forget
	kick      chan struct{}
	done      chan struct{}
	releasers map[string]func(ctx context.Context, file int64, owner vfs.LockOwner) error
}

type lockKey struct{ protocol, key string }

// keepDelay is how long records wait to be written with others.
const keepDelay = 200 * time.Millisecond

func (s *Server) startKeeper() {
	s.keep.pending = map[lockKey][]byte{}
	s.keep.kick = make(chan struct{}, 1)
	s.keep.done = make(chan struct{})
	go func() {
		defer close(s.keep.done)
		for {
			select {
			case <-s.bg.Done():
				return
			case <-s.keep.kick:
			}
			select {
			case <-s.bg.Done():
				return
			case <-time.After(keepDelay):
			}
			if err := s.flushLocks(s.bg); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Warn("saving locks failed; they are tried again", "err", err)
				s.kickKeeper()
			}
		}
	}()
}

func (s *Server) kickKeeper() {
	select {
	case s.keep.kick <- struct{}{}:
	default:
	}
}

// SaveLock implements adapter.LockKeeper.
func (s *Server) SaveLock(protocol, key string, data []byte) {
	s.keep.mu.Lock()
	s.keep.pending[lockKey{protocol, key}] = data
	s.keep.mu.Unlock()
	s.kickKeeper()
}

// flushLocks writes the records waiting. On failure they wait again,
// unless newer ones replaced them meanwhile.
func (s *Server) flushLocks(ctx context.Context) error {
	s.keep.mu.Lock()
	batch := s.keep.pending
	s.keep.pending = map[lockKey][]byte{}
	s.keep.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	err := s.update(ctx, func(tx systemstore.Tx) error {
		for k, d := range batch {
			if err := tx.PutLock(k.protocol, k.key, d); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.keep.mu.Lock()
		for k, d := range batch {
			if _, newer := s.keep.pending[k]; !newer {
				s.keep.pending[k] = d
			}
		}
		s.keep.mu.Unlock()
	}
	return err
}

// SavedLocks implements adapter.LockKeeper.
func (s *Server) SavedLocks(ctx context.Context, protocol string) (map[string][]byte, error) {
	if err := s.flushLocks(ctx); err != nil {
		return nil, err
	}
	var out map[string][]byte
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		out, err = tx.Locks(protocol)
		return err
	})
	return out, err
}

// HandleRelease implements adapter.LockKeeper.
func (s *Server) HandleRelease(protocol string, release func(ctx context.Context, file int64, owner vfs.LockOwner) error) {
	s.keep.mu.Lock()
	defer s.keep.mu.Unlock()
	if s.keep.releasers == nil {
		s.keep.releasers = map[string]func(context.Context, int64, vfs.LockOwner) error{}
	}
	s.keep.releasers[protocol] = release
}

// closeKeeper writes what is waiting, once the background work stopped.
func (s *Server) closeKeeper() error {
	if s.keep.done != nil {
		<-s.keep.done
	}
	return s.flushLocks(context.Background())
}

// HeldLock is a lock as administrators see it (ADR-0030).
type HeldLock struct {
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	File     int64  `json:"file"`
	Protocol string `json:"protocol"`
	Owner    uint64 `json:"owner,string"`
	Holder   string `json:"holder"`
	// Kind is shared, exclusive or write (WebDAV's).
	Kind  string `json:"kind"`
	Start int64  `json:"start"`
	// End is the last byte locked; -1 for the end of the file, however far
	// it grows.
	End     int64      `json:"end"`
	Since   time.Time  `json:"since"`
	Expires *time.Time `json:"expires,omitempty"`
	// Releasable says administrators may release it: SMB clients' locks go
	// when the client closes the file, as Samba keeps them too.
	Releasable bool `json:"releasable"`
}

var kindNames = map[vfs.LockKind]string{vfs.SharedLock: "shared", vfs.ExclusiveLock: "exclusive", vfs.WriteLock: "write"}

// Locks lists every lock held on the volumes' files, by volume and path.
func (s *Server) Locks(ctx context.Context) ([]HeldLock, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	held := f.Locks()
	if len(held) == 0 {
		return []HeldLock{}, nil
	}
	vols, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	s.keep.mu.Lock()
	releasable := map[string]bool{}
	for p := range s.keep.releasers {
		releasable[p] = true
	}
	s.keep.mu.Unlock()
	out := []HeldLock{}
	for _, h := range held {
		l := HeldLock{File: h.File, Protocol: h.Owner.Protocol, Owner: h.Owner.ID, Holder: h.Holder, Kind: kindNames[h.Kind],
			Start: h.Start, End: h.End, Since: h.Since, Releasable: releasable[h.Owner.Protocol]}
		if h.End == vfs.MaxOffset {
			l.End = -1
		}
		if !h.Expires.IsZero() {
			e := h.Expires
			l.Expires = &e
		}
		for _, vi := range vols {
			v, err := f.Volume(ctx, vi.Name)
			if err != nil {
				continue
			}
			if ps, err := v.PathsOf(ctx, h.File); err == nil {
				l.Volume, l.Path = vi.Name, ps[0]
				break
			}
		}
		if l.Volume == "" {
			continue // a deleted file's: it goes with its holder
		}
		out = append(out, l)
	}
	slices.SortFunc(out, func(a, b HeldLock) int {
		return strings.Compare(a.Volume+"\x00"+a.Path, b.Volume+"\x00"+b.Path)
	})
	return out, nil
}

// ReleaseLock releases one of a protocol's locks, as an administrator,
// through the protocol that holds it, so the protocol forgets it too.
func (s *Server) ReleaseLock(ctx context.Context, file int64, protocol string, owner uint64) error {
	s.keep.mu.Lock()
	release := s.keep.releasers[protocol]
	s.keep.mu.Unlock()
	if release == nil {
		return fmt.Errorf("%w: %s locks go when their client lets go", ErrInvalid, protocol)
	}
	what := "file " + strconv.FormatInt(file, 10)
	if held, err := s.Locks(ctx); err == nil {
		for _, l := range held {
			if l.File == file && l.Protocol == protocol && l.Owner == owner {
				what = l.Path + " in volume " + l.Volume
				if l.Holder != "" {
					what += ", held by " + l.Holder
				}
			}
		}
	}
	if err := release(ctx, file, vfs.LockOwner{Protocol: protocol, ID: owner}); err != nil {
		return err
	}
	s.log.Info("lock released", "protocol", protocol, "file", file)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "lock.release", Text: "Released a lock on " + what + "."})
	return nil
}
