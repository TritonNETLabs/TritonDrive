package webdav

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	xwebdav "golang.org/x/net/webdav"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// The top level (ADR-0064): the prefix itself, /dav/, lists the shares the
// user may use, each a folder, so one mapped drive reaches all of them.
// Nothing there can be changed. A request inside a share goes to the share,
// as before; the top level answers only for itself.

// topMessage is what a change at the top level is told.
const topMessage = "the top level lists your shares and can't be changed: open a share to change files in it"

// atTop reports whether rest, a request's path after the prefix, names
// the top level itself.
func atTop(rest string) bool { return rest == "" || rest == "/" }

// nameAtTop reports whether rest names something directly in the top
// level, where only shares are.
func nameAtTop(rest string) bool {
	name := strings.Trim(rest, "/")
	return name != "" && !strings.Contains(name, "/")
}

// serveTop answers a request for the top level from grants, the user's
// shares through WebDAV.
func (h *Handler) serveTop(w http.ResponseWriter, r *http.Request, grants []adapter.Grant) {
	if writeMethods[r.Method] {
		http.Error(w, topMessage, http.StatusForbidden)
		return
	}
	// Every share's whole tree in one answer is refused (RFC 4918, 9.1):
	// a missing Depth asks for it too.
	if d := r.Header.Get("Depth"); r.Method == "PROPFIND" && d != "0" && d != "1" {
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>`+"\n"+`<D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`)
		return
	}
	dav := &xwebdav.Handler{
		Prefix:     h.Prefix,
		FileSystem: newTop(r.Context(), grants),
		LockSystem: xwebdav.NewMemLS(), // never used: locks are changes
		Logger: func(r *http.Request, err error) {
			if err != nil && h.Log != nil {
				h.Log(r, err)
			}
		},
	}
	dav.ServeHTTP(w, r)
}

// top is the top level as a webdav.FileSystem: a read-only folder holding
// a folder for each share, described as the share's own folder is.
type top struct {
	shares []fs.FileInfo // by name, in the user's grants' order
	info   fs.FileInfo
}

// newTop describes the shares once for the request. A share whose folder
// is gone is left out, as SFTP's top level leaves it.
func newTop(ctx context.Context, grants []adapter.Grant) top {
	var t top
	var newest time.Time
	for _, g := range grants {
		e, err := g.Volume.Stat(g.Context(ctx), g.Path("/"))
		if err != nil {
			continue
		}
		e.Name = g.Share
		if !g.Writable {
			e.Mode &^= 0o222
		}
		if e.ModTime.After(newest) {
			newest = e.ModTime
		}
		t.shares = append(t.shares, e.FileInfo())
	}
	if newest.IsZero() {
		newest = time.Now()
	}
	t.info = vfs.Entry{Name: "/", Mode: fs.ModeDir | 0o555, IsDir: true, ModTime: newest}.FileInfo()
	return t
}

// find returns what name is: the top level itself, or one of its shares.
func (t top) find(name string) (fs.FileInfo, bool) {
	c := path.Clean("/" + name)
	if c == "/" {
		return t.info, true
	}
	for _, s := range t.shares {
		if "/"+s.Name() == c {
			return s, true
		}
	}
	return nil, false
}

func topRefused(op, name string) error {
	return &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
}

// Mkdir implements webdav.FileSystem.
func (t top) Mkdir(_ context.Context, name string, _ os.FileMode) error {
	return topRefused("mkdir", name)
}

// RemoveAll implements webdav.FileSystem.
func (t top) RemoveAll(_ context.Context, name string) error { return topRefused("remove", name) }

// Rename implements webdav.FileSystem.
func (t top) Rename(_ context.Context, oldName, _ string) error {
	return topRefused("rename", oldName)
}

// Stat implements webdav.FileSystem.
func (t top) Stat(_ context.Context, name string) (os.FileInfo, error) {
	if fi, ok := t.find(name); ok {
		return fi, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

// OpenFile implements webdav.FileSystem: the top level lists the shares;
// a share opened here is only described, never listed -- its contents are
// its own share's to serve.
func (t top) OpenFile(_ context.Context, name string, flag int, _ os.FileMode) (xwebdav.File, error) {
	if flag&writeFlags != 0 {
		return nil, topRefused("open", name)
	}
	fi, ok := t.find(name)
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	c := path.Clean("/" + name)
	d := &dir{name: c, path: c, info: fi, loaded: true}
	if c == "/" {
		d.entries = t.shares
	}
	return d, nil
}
