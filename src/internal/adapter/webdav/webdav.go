package webdav

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xwebdav "golang.org/x/net/webdav"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Handler serves every share under Prefix.
type Handler struct {
	Dir adapter.Directory
	// Prefix is where shares are mounted, such as "/dav".
	Prefix string
	// Log, if set, is told about failed requests.
	Log func(r *http.Request, err error)
	// Observe, if set, is told about each request on a share and the bytes
	// it moved.
	Observe adapter.Observer

	// Keeper, if set, keeps WebDAV locks across restarts and lets
	// administrators release them (ADR-0030); run Restore when starting.
	Keeper adapter.LockKeeper

	mu     sync.Mutex
	locks  map[int64]*volumeLocks // by volume id
	owners atomic.Uint64          // numbers WebDAV locks as lock owners
}

// writeMethods change something; they are refused on read-only shares.
var writeMethods = map[string]bool{
	"PUT": true, "DELETE": true, "MKCOL": true, "COPY": true, "MOVE": true,
	"PROPPATCH": true, "LOCK": true, "UNLOCK": true, "POST": true, "PATCH": true,
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	err := adapter.ErrDenied
	if ok {
		err = h.Dir.Authenticate(r.Context(), user, pass)
	}
	// After many wrong passwords (ADR-0057): asking again won't help yet.
	var tooMany *adapter.TooManyError
	if errors.As(err, &tooMany) {
		w.Header().Set("Retry-After", strconv.Itoa(int((tooMany.Wait+time.Second-1)/time.Second)))
		http.Error(w, tooMany.Error(), http.StatusTooManyRequests)
		return
	}
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="TritonDrive", charset="UTF-8"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, h.Prefix)
	if rest == r.URL.Path && h.Prefix != "" {
		http.NotFound(w, r)
		return
	}
	share, _, _ := strings.Cut(strings.TrimPrefix(rest, "/"), "/")
	grants, err := h.Dir.Grants(r.Context(), user)
	if err != nil {
		http.Error(w, "cannot load shares", http.StatusInternalServerError)
		return
	}
	if atTop(rest) {
		h.serveTop(w, r, adapter.Through(grants, "webdav")) // ADR-0064
		return
	}
	g, ok := adapter.Find(adapter.Through(grants, "webdav"), share)
	if !ok {
		if writeMethods[r.Method] && nameAtTop(rest) {
			http.Error(w, topMessage, http.StatusForbidden)
			return
		}
		http.Error(w, "no such share; connect to "+h.Prefix+"/<share>/", http.StatusNotFound)
		return
	}
	if !g.Writable && writeMethods[r.Method] {
		if h.Observe != nil {
			h.Observe.ShareRequest(share, "webdav", strings.ToLower(r.Method), adapter.OutcomeDenied)
		}
		http.Error(w, "share is read-only", http.StatusForbidden)
		return
	}
	// Snapshots are read-only (ADR-0029): nothing is written there, though
	// a file may be copied out of one.
	if writeMethods[r.Method] && (r.Method != "COPY" && adapter.InSnapshots(strings.TrimPrefix(rest, "/"+share)) ||
		(r.Method == "COPY" || r.Method == "MOVE") && adapter.InSnapshots(destination(r, h.Prefix+"/"+share))) {
		if h.Observe != nil {
			h.Observe.ShareRequest(share, "webdav", strings.ToLower(r.Method), adapter.OutcomeDenied)
		}
		http.Error(w, "snapshots are read-only", http.StatusForbidden)
		return
	}
	if h.Observe != nil {
		cw := &counting{ResponseWriter: w, code: http.StatusOK}
		in := &countingBody{ReadCloser: r.Body}
		r.Body, w = in, cw
		defer func() {
			out := outcomeOfStatus(cw.code)
			h.Observe.ShareRequest(share, "webdav", strings.ToLower(r.Method), out)
			// Bytes are file content: uploads and successful downloads, not
			// PROPFIND listings or error pages.
			if n := in.n.Take(); n > 0 && r.Method == http.MethodPut {
				h.Observe.ShareBytes(share, "webdav", "in", n)
			}
			if n := cw.n.Take(); n > 0 && r.Method == http.MethodGet && out == adapter.OutcomeOK {
				h.Observe.ShareBytes(share, "webdav", "out", n)
			}
		}()
	}
	// The share's operations act as the user (ADR-0026); another
	// protocol's lock in their way answers 423 Locked (ADR-0028).
	conflict := new(atomic.Bool)
	r = r.WithContext(context.WithValue(g.Context(r.Context()), conflictKey{}, conflict))
	w = &lockedStatus{ResponseWriter: w, conflict: conflict}
	prefix := h.Prefix + "/" + share
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if err := (FileSystem{Grant: g}).readable(r.Context(), strings.TrimPrefix(r.URL.Path, prefix)); err != nil {
			http.Error(w, "the file is locked by another client", http.StatusLocked)
			return
		}
	}
	locks := &lockSystem{h: h, l: h.volumeLocks(g.Volume), g: g, ctx: r.Context(), method: r.Method, user: user}
	dav := &xwebdav.Handler{
		Prefix:     prefix,
		FileSystem: FileSystem{Grant: g},
		LockSystem: locks,
		Logger: func(r *http.Request, err error) {
			if err != nil && h.Log != nil {
				h.Log(r, err)
			}
		},
	}
	dav.ServeHTTP(w, r)
	locks.settle(r, prefix)
}

// destination is a COPY or MOVE's Destination as a path in the share at
// prefix; "" if it names none.
func destination(r *http.Request, prefix string) string {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || !strings.HasPrefix(u.Path, prefix+"/") {
		return ""
	}
	return strings.TrimPrefix(u.Path, prefix)
}

// counting records a response's status and counts its body.
type counting struct {
	http.ResponseWriter
	code    int
	written bool
	n       adapter.ByteCounter
}

func (c *counting) WriteHeader(code int) {
	if !c.written {
		c.code, c.written = code, true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *counting) Write(p []byte) (int, error) {
	c.written = true
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the original writer.
func (c *counting) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// countingBody counts a request body as it is read.
type countingBody struct {
	io.ReadCloser
	n adapter.ByteCounter
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(n)
	return n, err
}

func outcomeOfStatus(code int) string {
	switch {
	case code < 400:
		return adapter.OutcomeOK
	case code == http.StatusUnauthorized, code == http.StatusForbidden:
		return adapter.OutcomeDenied
	case code == http.StatusNotFound:
		return adapter.OutcomeNotFound
	}
	return adapter.OutcomeError
}

// FileSystem is webdav.FileSystem over one share's folder. WebDAV knows
// nothing of symbolic links, so they are followed (ADR-0024): a link reads,
// lists and is described as what it leads to, and one that leads nowhere
// -- out of the share, or to nothing -- is left out of listings. Deleting
// or moving a link acts on the link.
//
// The share's hidden snapshots folder (ADR-0029) is served from each
// snapshot's read-only view of the volume: names below it are routed there
// (route), and changes there refused.
type FileSystem struct {
	Grant adapter.Grant
	// routed marks a snapshot's view, whose names are not routed again.
	routed bool
}

// route sends a name below the share's snapshots folder to the file system
// of its snapshot's read-only view, with the name inside it.
func (s FileSystem) route(ctx context.Context, name string) (FileSystem, string, adapter.Routed, error) {
	if s.routed {
		return s, name, adapter.Routed{Place: adapter.Live, Grant: s.Grant, Path: name}, nil
	}
	r, err := s.Grant.Route(ctx, name)
	if err != nil {
		return s, name, r, err
	}
	if r.Place == adapter.InSnapshot {
		return FileSystem{Grant: r.Grant, routed: true}, r.Path, r, nil
	}
	return s, name, r, nil
}

func readOnly(op, name string) error {
	return &fs.PathError{Op: op, Path: name, Err: vfs.ErrReadOnly}
}

// snapshots lists the snapshots folder.
func (s FileSystem) snapshots(ctx context.Context, name string) (*dir, error) {
	folders, err := s.Grant.SnapshotFolders(ctx)
	if err != nil {
		return nil, err
	}
	d := &dir{ctx: context.WithoutCancel(ctx), fs: s, name: name, info: adapter.SnapshotsEntry(folders).FileInfo(), loaded: true}
	for _, f := range folders {
		d.entries = append(d.entries, f.Entry.FileInfo())
	}
	return d, nil
}

// at returns where name is in the share's volume, following links inside
// the share; the last element's only if follow.
func (s FileSystem) at(ctx context.Context, name string, follow bool) (string, error) {
	return s.Grant.Volume.Resolve(ctx, s.Grant.Root, name, follow)
}

const writeFlags = os.O_WRONLY | os.O_RDWR | os.O_CREATE | os.O_TRUNC | os.O_APPEND

func (s FileSystem) writable(op, name string) error {
	if !s.Grant.Writable {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
	}
	return nil
}

// root refuses to delete or move the share's own folder.
func (s FileSystem) root(op, name string) error {
	if s.Grant.IsRoot(name) {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
	}
	return nil
}

// Mkdir implements webdav.FileSystem.
func (s FileSystem) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	s, name, r, err := s.route(ctx, name)
	if err != nil {
		return err
	}
	if r.Place == adapter.Snapshots {
		return readOnly("mkdir", name)
	}
	if err := s.writable("mkdir", name); err != nil {
		return err
	}
	p, err := s.at(ctx, name, false)
	if err != nil {
		return err
	}
	return s.Grant.Volume.Mkdir(ctx, p, perm)
}

// OpenFile implements webdav.FileSystem.
func (s FileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (xwebdav.File, error) {
	s, name, r, err := s.route(ctx, name)
	if err != nil {
		return nil, err
	}
	if r.Place == adapter.Snapshots {
		if flag&writeFlags != 0 {
			return nil, readOnly("open", name)
		}
		return s.snapshots(ctx, name)
	}
	if flag&writeFlags != 0 {
		if err := s.writable("open", name); err != nil {
			return nil, err
		}
	}
	p, err := s.at(ctx, name, true)
	if err != nil {
		return nil, err
	}
	e, err := s.Grant.Volume.Stat(ctx, p)
	if err == nil && e.IsDir {
		if flag&writeFlags != 0 {
			return nil, &fs.PathError{Op: "open", Path: name, Err: vfs.ErrIsDir}
		}
		e.Name = path.Base(path.Clean("/" + name))
		if r.Place == adapter.InSnapshot && r.Path == "/" {
			e = adapter.ReadOnly(e, r.Name)
		}
		return &dir{ctx: context.WithoutCancel(ctx), fs: s, name: path.Clean("/" + name), path: p, info: e.FileInfo()}, nil
	}
	f, err := s.Grant.Volume.OpenFile(ctx, p, flag, perm)
	if err != nil {
		return nil, noteConflict(ctx, err)
	}
	return file{File: f, ctx: ctx}, nil
}

// RemoveAll implements webdav.FileSystem.
func (s FileSystem) RemoveAll(ctx context.Context, name string) error {
	s, name, r, err := s.route(ctx, name)
	if err != nil {
		return err
	}
	if r.Place == adapter.Snapshots {
		return readOnly("remove", name)
	}
	if err := s.writable("remove", name); err != nil {
		return err
	}
	if err := s.root("remove", name); err != nil {
		return err
	}
	p, err := s.at(ctx, name, false)
	if err != nil {
		return err
	}
	return noteConflict(ctx, s.Grant.Volume.RemoveAll(ctx, p))
}

// Rename implements webdav.FileSystem.
func (s FileSystem) Rename(ctx context.Context, oldName, newName string) error {
	if !s.routed && (adapter.InSnapshots(oldName) || adapter.InSnapshots(newName)) {
		return readOnly("rename", oldName)
	}
	if err := s.writable("rename", oldName); err != nil {
		return err
	}
	if err := s.root("rename", oldName); err != nil {
		return err
	}
	if err := s.root("rename", newName); err != nil {
		return err
	}
	from, err := s.at(ctx, oldName, false)
	if err != nil {
		return err
	}
	to, err := s.at(ctx, newName, false)
	if err != nil {
		return err
	}
	return noteConflict(ctx, s.Grant.Volume.Rename(ctx, from, to))
}

// Stat implements webdav.FileSystem: a link is described as what it leads
// to, under its own name.
func (s FileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	s, name, r, err := s.route(ctx, name)
	if err != nil {
		return nil, err
	}
	if r.Place == adapter.Snapshots {
		folders, err := s.Grant.SnapshotFolders(ctx)
		if err != nil {
			return nil, err
		}
		return adapter.SnapshotsEntry(folders).FileInfo(), nil
	}
	p, err := s.at(ctx, name, true)
	if err != nil {
		return nil, err
	}
	e, err := s.Grant.Volume.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	switch {
	case r.Place == adapter.InSnapshot && r.Path == "/":
		e = adapter.ReadOnly(e, r.Name)
	case !s.Grant.IsRoot(name):
		e.Name = path.Base(path.Clean("/" + name))
	}
	return e.FileInfo(), nil
}

// file is an open file.
type file struct {
	*vfs.File
	ctx context.Context // the request's, which notes lock conflicts
}

func (f file) Readdir(int) ([]fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "readdir", Path: f.Name(), Err: vfs.ErrNotDir}
}

// dir is an open directory: readable as a listing, not as bytes.
type dir struct {
	ctx     context.Context
	fs      FileSystem
	name    string // in the share
	path    string // in the volume
	info    fs.FileInfo
	entries []fs.FileInfo
	loaded  bool
	pos     int
}

func (d *dir) Close() error                   { return nil }
func (d *dir) Stat() (fs.FileInfo, error)     { return d.info, nil }
func (d *dir) Seek(int64, int) (int64, error) { return 0, nil }
func (d *dir) Read([]byte) (int, error)       { return 0, d.notFile("read") }
func (d *dir) Write([]byte) (int, error)      { return 0, d.notFile("write") }
func (d *dir) notFile(op string) error        { return &fs.PathError{Op: op, Path: d.path, Err: vfs.ErrIsDir} }

// Readdir returns up to count entries, or all remaining ones if count <= 0.
func (d *dir) Readdir(count int) ([]fs.FileInfo, error) {
	if !d.loaded {
		list, err := d.fs.Grant.Volume.List(d.ctx, d.path)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if e.IsLink() {
				fi, err := d.fs.Stat(d.ctx, path.Join(d.name, e.Name))
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrLoop) || errors.Is(err, vfs.ErrNotDir) {
						continue // leads nowhere
					}
					return nil, err
				}
				d.entries = append(d.entries, fi)
				continue
			}
			d.entries = append(d.entries, e.FileInfo())
		}
		d.loaded = true
	}
	rest := d.entries[d.pos:]
	if count <= 0 {
		d.pos = len(d.entries)
		return rest, nil
	}
	if len(rest) == 0 {
		return nil, io.EOF
	}
	n := min(count, len(rest))
	d.pos += n
	return rest[:n], nil
}
