package webdav

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xwebdav "golang.org/x/net/webdav"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// WebDAV locks (ADR-0028, ADR-0030). They follow x/net/webdav's rules --
// tokens, If headers, depth, a lock held by one request at a time -- in a
// lock table of our own, one per volume, by the path in the volume: every
// share of the volume sees the same locks. Each lock on a file is also
// taken in the volume's lock manager, as a write lock on the whole file, so
// the other protocols are held to it; a lock another protocol holds refuses
// it (423 Locked). Locks on folders bind WebDAV clients only.
//
// A lock follows the file it was taken on, as its path names it: when a
// MOVE or a PUT puts another file there, the lock moves to that one.
//
// Locks taken by LOCK requests last across restarts: they are saved with
// the Keeper, and Restore takes them again. The locks x/net/webdav takes
// for the length of one request are not saved.

// protocol names WebDAV's locks.
const protocol = "webdav"

// volumeLocks are a volume's WebDAV locks.
type volumeLocks struct {
	vol *vfs.Volume

	mu    sync.Mutex
	locks map[string]*davLock // by token
}

// davLock is a WebDAV lock, as saved. Volume is its volume's name when it
// was saved; a rename rewrites it (ADR-0052).
type davLock struct {
	token     string
	vol       *vfs.Volume
	Volume    string        `json:"volume"`
	Root      string        `json:"root"` // in the volume
	ZeroDepth bool          `json:"zero_depth"`
	OwnerXML  string        `json:"owner_xml,omitempty"`
	Duration  time.Duration `json:"duration"` // negative: none
	Expires   time.Time     `json:"expires"`  // zero: never
	Owner     uint64        `json:"owner"`    // in the volume's lock manager
	Holder    string        `json:"holder"`
	Since     time.Time     `json:"since"`

	file    int64 // the file locked in the lock manager; 0 for none (yet)
	held    bool  // by a request, which x/net/webdav confirmed it for
	lasting bool  // saved
}

func (lk *davLock) owner() vfs.LockOwner { return vfs.LockOwner{Protocol: protocol, ID: lk.Owner} }

func (lk *davLock) expired(now time.Time) bool {
	return !lk.Expires.IsZero() && !now.Before(lk.Expires)
}

// covers reports whether the lock covers the path p.
func (lk *davLock) covers(p string) bool {
	return p == lk.Root || !lk.ZeroDepth && within(p, lk.Root)
}

// within reports whether p is below dir.
func within(p, dir string) bool {
	return dir == "/" && p != "/" || strings.HasPrefix(p, dir+"/")
}

func (h *Handler) volumeLocks(v *vfs.Volume) *volumeLocks {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[int64]*volumeLocks{}
	}
	l, ok := h.locks[v.ID()] // by id: the volume may be renamed
	if !ok {
		l = &volumeLocks{vol: v, locks: map[string]*davLock{}}
		h.locks[v.ID()] = l
	}
	return l
}

func newToken() string {
	var b [16]byte
	rand.Read(b[:])
	x := hex.EncodeToString(b[:])
	return "opaquelocktoken:" + x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
}

// save records a lasting lock, or forgets it.
func (h *Handler) save(lk *davLock, gone bool) {
	if h.Keeper == nil || !lk.lasting {
		return
	}
	if gone {
		h.Keeper.SaveLock(protocol, lk.token, nil)
		return
	}
	if lk.vol != nil {
		lk.Volume = lk.vol.Name()
	}
	data, _ := json.Marshal(lk)
	h.Keeper.SaveLock(protocol, lk.token, data)
}

// bind takes the lock in the volume's lock manager on the file its root
// names now, if any, moving it from the file it was on. Called with l.mu
// held.
func (l *volumeLocks) bind(ctx context.Context, lk *davLock) error {
	id := int64(0)
	if e, err := l.vol.Stat(ctx, lk.Root); err == nil && !e.IsDir && !e.IsLink() {
		id = e.ID
	}
	if id == lk.file {
		return nil
	}
	if lk.file != 0 {
		l.vol.Unlock(lk.file, lk.owner(), 0, vfs.MaxOffset)
	}
	lk.file = 0
	if id == 0 {
		return nil
	}
	if err := l.vol.Lock(ctx, id, l.managed(lk), false); err != nil {
		return err
	}
	lk.file = id
	return nil
}

// managed is the lock as the volume's lock manager holds it.
func (l *volumeLocks) managed(lk *davLock) vfs.Lock {
	return vfs.Lock{Owner: lk.owner(), Kind: vfs.WriteLock, End: vfs.MaxOffset, Expires: lk.Expires, Holder: lk.Holder, Since: lk.Since}
}

// drop forgets a lock: WebDAV's, the lock manager's and the saved record.
// Called with l.mu held.
func (l *volumeLocks) drop(h *Handler, lk *davLock) {
	if lk.file != 0 {
		l.vol.Unlock(lk.file, lk.owner(), 0, vfs.MaxOffset)
	}
	delete(l.locks, lk.token)
	h.save(lk, true)
}

// expire drops the locks that lapsed. Called with l.mu held.
func (l *volumeLocks) expire(h *Handler, now time.Time) {
	for _, lk := range l.locks {
		if lk.expired(now) {
			l.drop(h, lk)
		}
	}
}

// lookup returns a lock a condition's token names that covers p and no
// other request holds.
func (l *volumeLocks) lookup(p string, conditions []xwebdav.Condition) *davLock {
	for _, c := range conditions {
		if lk := l.locks[c.Token]; lk != nil && !lk.held && lk.covers(p) {
			return lk
		}
	}
	return nil
}

// free reports whether a lock on root, of the depth asked, conflicts with
// none: not one on root itself, one of infinite depth above it, or -- for
// a lock of infinite depth -- one below it.
func (l *volumeLocks) free(root string, zeroDepth bool) bool {
	for _, lk := range l.locks {
		if lk.Root == root || !lk.ZeroDepth && within(root, lk.Root) || !zeroDepth && within(lk.Root, root) {
			return false
		}
	}
	return true
}

// lockSystem is a volume's WebDAV locks as one request through one share
// sees them.
type lockSystem struct {
	h      *Handler
	l      *volumeLocks
	g      adapter.Grant
	ctx    context.Context
	method string
	user   string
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
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(s.h, now)
	var n0, n1 *davLock
	if name0 != "" {
		if n0 = l.lookup(s.path(name0), conditions); n0 == nil {
			return nil, xwebdav.ErrConfirmationFailed
		}
	}
	if name1 != "" {
		if n1 = l.lookup(s.path(name1), conditions); n1 == nil {
			return nil, xwebdav.ErrConfirmationFailed
		}
	}
	if n1 == n0 {
		n1 = nil
	}
	for _, n := range []*davLock{n0, n1} {
		if n != nil {
			n.held = true
		}
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, n := range []*davLock{n0, n1} {
			if n != nil {
				n.held = false
			}
		}
	}, nil
}

func (s *lockSystem) Create(now time.Time, details xwebdav.LockDetails) (string, error) {
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(s.h, now)
	root := s.path(details.Root)
	if !l.free(root, details.ZeroDepth) {
		return "", xwebdav.ErrLocked
	}
	lk := &davLock{token: newToken(), vol: l.vol, Volume: l.vol.Name(), Root: root, ZeroDepth: details.ZeroDepth, OwnerXML: details.OwnerXML,
		Duration: details.Duration, Owner: s.h.owners.Add(1), Holder: s.user + " over WebDAV", Since: now,
		lasting: s.method == "LOCK"}
	if details.Duration >= 0 {
		lk.Expires = now.Add(details.Duration)
	}
	// A lock on nothing yet makes an empty file after this: settle binds
	// it once the request is done.
	if err := l.bind(s.ctx, lk); errors.Is(err, vfs.ErrLockConflict) {
		return "", xwebdav.ErrLocked
	}
	l.locks[lk.token] = lk
	s.h.save(lk, false)
	return lk.token, nil
}

func (s *lockSystem) Refresh(now time.Time, token string, duration time.Duration) (xwebdav.LockDetails, error) {
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(s.h, now)
	lk := l.locks[token]
	switch {
	case lk == nil:
		return xwebdav.LockDetails{}, xwebdav.ErrNoSuchLock
	case lk.held:
		return xwebdav.LockDetails{}, xwebdav.ErrLocked
	}
	lk.Duration, lk.Expires = duration, time.Time{}
	if duration >= 0 {
		lk.Expires = now.Add(duration)
	}
	if lk.file != 0 {
		// The owner's own lock gives way to the longer one.
		l.vol.Lock(s.ctx, lk.file, l.managed(lk), false)
	}
	s.h.save(lk, false)
	return xwebdav.LockDetails{Root: s.name(lk.Root), Duration: lk.Duration, OwnerXML: lk.OwnerXML, ZeroDepth: lk.ZeroDepth}, nil
}

func (s *lockSystem) Unlock(now time.Time, token string) error {
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(s.h, now)
	lk := l.locks[token]
	switch {
	case lk == nil:
		return xwebdav.ErrNoSuchLock
	case lk.held:
		return xwebdav.ErrLocked
	}
	l.drop(s.h, lk)
	return nil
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
	l := s.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.expire(s.h, time.Now())
	for _, lk := range l.locks {
		for _, p := range paths {
			if lk.Root == p || within(lk.Root, p) {
				if err := l.bind(s.ctx, lk); err != nil && s.h.Log != nil {
					s.h.Log(r, err)
				}
				break
			}
		}
	}
}

// ---- Across restarts ----------------------------------------------------------------

// Restore takes the saved locks again (ADR-0030), finding their volumes
// with volume, and lets administrators release WebDAV locks through the
// Keeper. Run it once, when the server starts. Locks whose time ran out or
// whose volume is gone are forgotten. One another protocol has since taken
// a lock against stays WebDAV's, but binds nobody else: those are returned
// as errors, after the rest are restored.
func (h *Handler) Restore(ctx context.Context, volume func(name string) (*vfs.Volume, error)) error {
	if h.Keeper == nil {
		return nil
	}
	h.Keeper.HandleRelease(protocol, h.release)
	saved, err := h.Keeper.SavedLocks(ctx, protocol)
	if err != nil {
		return fmt.Errorf("webdav: restoring locks: %w", err)
	}
	now := time.Now()
	var problems []error
	for token, data := range saved {
		lk := &davLock{token: token, lasting: true}
		if err := json.Unmarshal(data, lk); err != nil || lk.expired(now) {
			h.save(lk, true)
			continue
		}
		v, err := volume(lk.Volume)
		if errors.Is(err, fs.ErrNotExist) {
			h.save(lk, true)
			continue
		}
		if err != nil {
			return fmt.Errorf("webdav: restoring locks: %w", err)
		}
		for {
			n := h.owners.Load()
			if lk.Owner <= n || h.owners.CompareAndSwap(n, lk.Owner) {
				break
			}
		}
		lk.vol = v
		l := h.volumeLocks(v)
		l.mu.Lock()
		l.locks[token] = lk
		if err := l.bind(ctx, lk); err != nil {
			problems = append(problems, fmt.Errorf("webdav: the lock on %s: %w", lk.Root, err))
		}
		l.mu.Unlock()
	}
	return errors.Join(problems...)
}

// release drops a lock, for an administrator.
func (h *Handler) release(ctx context.Context, file int64, owner vfs.LockOwner) error {
	h.mu.Lock()
	vols := make([]*volumeLocks, 0, len(h.locks))
	for _, l := range h.locks {
		vols = append(vols, l)
	}
	h.mu.Unlock()
	for _, l := range vols {
		l.mu.Lock()
		for _, lk := range l.locks {
			if lk.Owner == owner.ID {
				l.drop(h, lk)
				l.mu.Unlock()
				return nil
			}
		}
		l.mu.Unlock()
	}
	return fmt.Errorf("webdav: no lock %d: %w", owner.ID, fs.ErrNotExist)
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

// ReadFrom is how x/net/webdav's COPY fills a file: from another file of
// the same volume, the copy shares its blocks and uploads nothing
// (ADR-0062). Anything else is copied byte by byte.
func (f file) ReadFrom(r io.Reader) (int64, error) {
	if src, ok := r.(file); ok {
		if n, done, err := f.File.Adopt(f.ctx, src.File); done || err != nil {
			return n, noteConflict(f.ctx, err)
		}
	}
	return io.Copy(struct{ io.Writer }{f}, r)
}
