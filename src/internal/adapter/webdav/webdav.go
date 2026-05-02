package webdav

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"

	xwebdav "golang.org/x/net/webdav"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// Handler serves every share under Prefix.
type Handler struct {
	Dir adapter.Directory
	// Prefix is where shares are mounted, such as "/dav".
	Prefix string
	// Log, if set, is told about failed requests.
	Log func(r *http.Request, err error)

	mu    sync.Mutex
	locks map[string]xwebdav.LockSystem
}

// writeMethods change something; they are refused on read-only shares.
var writeMethods = map[string]bool{
	"PUT": true, "DELETE": true, "MKCOL": true, "COPY": true, "MOVE": true,
	"PROPPATCH": true, "LOCK": true, "UNLOCK": true, "POST": true, "PATCH": true,
}

func (h *Handler) lockSystem(share string) xwebdav.LockSystem {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.locks == nil {
		h.locks = map[string]xwebdav.LockSystem{}
	}
	ls, ok := h.locks[share]
	if !ok {
		ls = xwebdav.NewMemLS()
		h.locks[share] = ls
	}
	return ls
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if !ok || h.Dir.Authenticate(r.Context(), user, pass) != nil {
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
	g, ok := adapter.Find(grants, share)
	if !ok {
		http.Error(w, "no such share; connect to "+h.Prefix+"/<share>/", http.StatusNotFound)
		return
	}
	if !g.Writable && writeMethods[r.Method] {
		http.Error(w, "share is read-only", http.StatusForbidden)
		return
	}
	dav := &xwebdav.Handler{
		Prefix:     h.Prefix + "/" + share,
		FileSystem: FileSystem{Grant: g},
		LockSystem: h.lockSystem(share),
		Logger: func(r *http.Request, err error) {
			if err != nil && h.Log != nil {
				h.Log(r, err)
			}
		},
	}
	dav.ServeHTTP(w, r)
}

// FileSystem is webdav.FileSystem over one share's folder.
type FileSystem struct{ Grant adapter.Grant }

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
	if err := s.writable("mkdir", name); err != nil {
		return err
	}
	return s.Grant.Volume.Mkdir(ctx, s.Grant.Path(name), perm)
}

// OpenFile implements webdav.FileSystem.
func (s FileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (xwebdav.File, error) {
	if flag&writeFlags != 0 {
		if err := s.writable("open", name); err != nil {
			return nil, err
		}
	}
	p := s.Grant.Path(name)
	e, err := s.Grant.Volume.Stat(ctx, p)
	if err == nil && e.IsDir {
		if flag&writeFlags != 0 {
			return nil, &fs.PathError{Op: "open", Path: name, Err: vfs.ErrIsDir}
		}
		return &dir{ctx: context.WithoutCancel(ctx), vol: s.Grant.Volume, path: p, info: e.FileInfo()}, nil
	}
	f, err := s.Grant.Volume.OpenFile(ctx, p, flag, perm)
	if err != nil {
		return nil, err
	}
	return file{f}, nil
}

// RemoveAll implements webdav.FileSystem.
func (s FileSystem) RemoveAll(ctx context.Context, name string) error {
	if err := s.writable("remove", name); err != nil {
		return err
	}
	if err := s.root("remove", name); err != nil {
		return err
	}
	return s.Grant.Volume.RemoveAll(ctx, s.Grant.Path(name))
}

// Rename implements webdav.FileSystem.
func (s FileSystem) Rename(ctx context.Context, oldName, newName string) error {
	if err := s.writable("rename", oldName); err != nil {
		return err
	}
	if err := s.root("rename", oldName); err != nil {
		return err
	}
	if err := s.root("rename", newName); err != nil {
		return err
	}
	return s.Grant.Volume.Rename(ctx, s.Grant.Path(oldName), s.Grant.Path(newName))
}

// Stat implements webdav.FileSystem.
func (s FileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	e, err := s.Grant.Volume.Stat(ctx, s.Grant.Path(name))
	if err != nil {
		return nil, err
	}
	return e.FileInfo(), nil
}

// file is an open file.
type file struct{ *vfs.File }

func (f file) Readdir(int) ([]fs.FileInfo, error) {
	return nil, &fs.PathError{Op: "readdir", Path: f.Name(), Err: vfs.ErrNotDir}
}

// dir is an open directory: readable as a listing, not as bytes.
type dir struct {
	ctx     context.Context
	vol     *vfs.Volume
	path    string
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
		list, err := d.vol.List(d.ctx, d.path)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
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
