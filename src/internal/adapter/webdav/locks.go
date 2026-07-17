package webdav

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xwebdav "golang.org/x/net/webdav"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// Locks across protocols (ADR-0028). WebDAV's own rules -- tokens, If
// headers, depth -- stay x/net/webdav's, in one lock table per volume,
// by the path in the volume: every share of the volume sees the same
// locks. Each lock on a file is also taken in the volume's lock manager,
// as a write lock on the whole file, so the other protocols are held to
// it; a lock another protocol holds refuses it (423 Locked). Locks on
// folders bind WebDAV clients only.
//
// A lock follows the file it was taken on, as its path names it: when a
// MOVE or a PUT puts another file there, the lock moves to that one.

// volumeLocks are a volume's WebDAV locks.
type volumeLocks struct {
	mem xwebdav.LockSystem

	mu    sync.Mutex
	bound map[string]*davLock // by token
}

// davLock is a WebDAV lock as the volume's lock manager has it.
type davLock struct {
	path    string // in the volume
	id      int64  // the file locked; 0 for none (yet)
	owner   vfs.LockOwner
	expires time.Time // zero for never
}

func (h *Handler) volumeLocks(vol string) *volumeLocks {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[string]*volumeLocks{}
	}
	l, ok := h.locks[vol]
	if !ok {
		l = &volumeLocks{mem: xwebdav.NewMemLS(), bound: map[string]*davLock{}}
		h.locks[vol] = l
	}
	return l
}

// lockSystem is a volume's WebDAV locks as one request through one share
// sees them.
type lockSystem struct {
	h   *Handler
	l   *volumeLocks
	g   adapter.Grant
	ctx context.Context
}

var _ xwebdav.LockSystem = (*lockSystem)(nil)

// path is a name in the share as a path in the volume.
func (s *lockSystem) path(name string) string {
	if name == "" {
		return ""
	}
	return s.g.Path(name)
}

// name is a path in the volume as a name in the share; the path itself if
// it is outside the share.
func (s *lockSystem) name(p string) string {
	root := path.Clean("/" + s.g.Root)
	switch {
	case root == "/":
		return p
	case p == root:
		return "/"
	case strings.HasPrefix(p, root+"/"):
		return strings.TrimPrefix(p, root)
	}
	return p
}

func (s *lockSystem) Confirm(now time.Time, name0, name1 string, conditions ...xwebdav.Condition) (func(), error) {
	return s.l.mem.Confirm(now, s.path(name0), s.path(name1), conditions...)
}

func (s *lockSystem) Create(now time.Time, details xwebdav.LockDetails) (string, error) {
	d := details
	d.Root = s.path(details.Root)
	token, err := s.l.mem.Create(now, d)
	if err != nil {
		return "", err
	}
	l := &davLock{path: d.Root, owner: vfs.LockOwner{Protocol: "webdav", ID: s.h.owners.Add(1)}}
	if details.Duration >= 0 {
		l.expires = now.Add(details.Duration)
	}
	s.l.mu.Lock()
	s.l.bound[token] = l
	s.l.mu.Unlock()
	// A lock on nothing yet makes an empty file after this: settle binds
	// it once the request is done.
	if err := s.bind(l); errors.Is(err, vfs.ErrLockConflict) {
		s.drop(now, token)
		return "", xwebdav.ErrLocked
	}
	return token, nil
}

// bind takes the lock in the volume's lock manager on the file its path
// names now, if any, moving it from the file it was on.
func (s *lockSystem) bind(l *davLock) error {
	s.l.mu.Lock()
	defer s.l.mu.Unlock()
	id := int64(0)
	if e, err := s.g.Volume.Stat(s.ctx, l.path); err == nil && !e.IsDir && !e.IsLink() {
		id = e.ID
	}
	if id == l.id {
		return nil
	}
	if l.id != 0 {
		s.g.Volume.Unlock(l.id, l.owner, 0, vfs.MaxOffset)
	}
	l.id = 0
	if id == 0 {
		return nil
	}
	if err := s.g.Volume.Lock(s.ctx, id, vfs.Lock{Owner: l.owner, Kind: vfs.WriteLock, End: vfs.MaxOffset, Expires: l.expires}, false); err != nil {
		return err
	}
	l.id = id
	return nil
}

// drop forgets a lock: WebDAV's, and the volume's.
func (s *lockSystem) drop(now time.Time, token string) {
	s.l.mem.Unlock(now, token)
	s.l.mu.Lock()
	defer s.l.mu.Unlock()
	if l := s.l.bound[token]; l != nil && l.id != 0 {
		s.g.Volume.Unlock(l.id, l.owner, 0, vfs.MaxOffset)
	}
	delete(s.l.bound, token)
}

func (s *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (xwebdav.LockDetails, error) {
	d, err := s.l.mem.Refresh(now, token, duration)
	if err != nil {
		return d, err
	}
	s.l.mu.Lock()
	if l := s.l.bound[token]; l != nil {
		l.expires = time.Time{}
		if duration >= 0 {
			l.expires = now.Add(duration)
		}
		if l.id != 0 {
			// The owner's own lock gives way to the longer one.
			s.g.Volume.Lock(s.ctx, l.id, vfs.Lock{Owner: l.owner, Kind: vfs.WriteLock, End: vfs.MaxOffset, Expires: l.expires}, false)
		}
	}
	s.l.mu.Unlock()
	d.Root = s.name(d.Root)
	return d, nil
}

func (s *lockSystem) Unlock(now time.Time, token string) error {
	err := s.l.mem.Unlock(now, token)
	if err == nil || errors.Is(err, xwebdav.ErrNoSuchLock) {
		s.drop(now, token)
	}
	return err
}

// settle binds the locks on the paths a request may have put another file
// at, or made one at: its own and its Destination's.
func (s *lockSystem) settle(r *http.Request, prefix string) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == "PROPFIND" || r.Method == http.MethodOptions {
		return
	}
	paths := []string{s.path(strings.TrimPrefix(r.URL.Path, prefix))}
	if u, err := url.Parse(r.Header.Get("Destination")); err == nil && u.Path != "" && strings.HasPrefix(u.Path, prefix) {
		paths = append(paths, s.path(strings.TrimPrefix(u.Path, prefix)))
	}
	now := time.Now()
	s.l.mu.Lock()
	var due []*davLock
	for token, l := range s.l.bound {
		if !l.expires.IsZero() && !now.Before(l.expires) {
			delete(s.l.bound, token) // lapsed in both
			continue
		}
		for _, p := range paths {
			if l.path == p || strings.HasPrefix(l.path, p+"/") {
				due = append(due, l)
				break
			}
		}
	}
	s.l.mu.Unlock()
	for _, l := range due {
		if err := s.bind(l); err != nil && s.h.Log != nil {
			s.h.Log(r, err)
		}
	}
}

// ---- Refusals ---------------------------------------------------------------------

type conflictKey struct{}

// noteConflict marks the request's response 423 Locked when err is another
// protocol's lock: x/net/webdav answers other statuses for the errors a
// file system returns.
func noteConflict(ctx context.Context, err error) error {
	if errors.Is(err, vfs.ErrLockConflict) {
		if c, ok := ctx.Value(conflictKey{}).(*atomic.Bool); ok {
			c.Store(true)
		}
	}
	return err
}

// lockedStatus turns a failure into 423 Locked when another protocol's
// lock caused it.
type lockedStatus struct {
	http.ResponseWriter
	conflict *atomic.Bool
}

func (w *lockedStatus) WriteHeader(code int) {
	if code >= 400 && w.conflict.Load() {
		code = http.StatusLocked
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap lets http.ResponseController reach the original writer.
func (w *lockedStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// readable refuses a download another protocol's exclusive lock keeps
// from reading: a download cannot fail once its status is sent.
func (s FileSystem) readable(ctx context.Context, name string) error {
	p, err := s.at(ctx, name, true)
	if err != nil {
		return nil // x/net/webdav answers it
	}
	e, err := s.Grant.Volume.Stat(ctx, p)
	if err != nil || e.IsDir || e.Size == 0 {
		return nil
	}
	return s.Grant.Volume.CheckLocks(ctx, e.ID, 0, e.Size-1, false)
}

// The file system's errors, noted.

func (f file) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	return n, noteConflict(f.ctx, err)
}

func (f file) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	return n, noteConflict(f.ctx, err)
}
