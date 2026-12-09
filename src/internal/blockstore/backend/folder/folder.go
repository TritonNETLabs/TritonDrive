// Package folder is a storage provider backed by a directory on the server:
// an attached disk, a mounted network share, or a test directory. It is a
// real provider, not a mock: objects are files, written atomically.
//
//	backend "usb-disk" {
//	  provider = "folder"
//	  domain   = "local/usb-disk"
//	  path     = "/mnt/usb/tritondrive"
//	}
package folder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Provider is the name the driver registers under.
const Provider = "folder"

// suffix marks object files, so an object "a" and an object "a/b" can both
// exist: "a.obj" is a file, "a" a directory.
const suffix = ".obj"

func init() {
	backend.Register(Provider, func(_ context.Context, cfg backend.Config) (backend.Backend, error) {
		for k := range cfg.Settings {
			if k != "path" {
				return nil, fmt.Errorf("unknown setting %q", k)
			}
		}
		return New(cfg.Name, cfg.Domain, cfg.Settings["path"])
	})
}

// Backend stores objects as files under a root directory.
type Backend struct {
	name, domain, root string
}

// New returns a folder backend rooted at root, creating it if needed.
func New(name, domain, root string) (*Backend, error) {
	if root == "" {
		return nil, fmt.Errorf("setting path is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	return &Backend{name: name, domain: domain, root: abs}, nil
}

// Name implements backend.Backend.
func (b *Backend) Name() string { return b.name }

// Domain implements backend.Backend.
func (b *Backend) Domain() string { return b.domain }

// Root returns the directory objects are stored under.
func (b *Backend) Root() string { return b.root }

func (b *Backend) path(id backend.ObjectID) (string, error) {
	s := string(id)
	if s == "" || strings.ContainsRune(s, 0) || strings.Contains(s, "\\") {
		return "", fmt.Errorf("%s: invalid object id %q", b.name, s)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".tmp-") {
			return "", fmt.Errorf("%s: invalid object id %q", b.name, s)
		}
	}
	return filepath.Join(b.root, filepath.FromSlash(s)+suffix), nil
}

func (b *Backend) wrap(op string, id backend.ObjectID, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s %s %s: %w", b.name, op, id, backend.ErrNotFound)
	case errors.Is(err, syscall.ENOSPC):
		return fmt.Errorf("%s %s %s: %w: %v", b.name, op, id, backend.ErrCapacity, err)
	default:
		return fmt.Errorf("%s %s %s: %w", b.name, op, id, err)
	}
}

// Put implements backend.Backend: the object is written to a temporary file,
// synced, and renamed into place.
func (b *Backend) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := b.path(id)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return b.wrap("put", id, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return b.wrap("put", id, err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return b.wrap("put", id, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return b.wrap("put", id, err)
	}
	if err := tmp.Close(); err != nil {
		return b.wrap("put", id, err)
	}
	return b.wrap("put", id, os.Rename(tmp.Name(), p))
}

// Get implements backend.Backend.
func (b *Backend) Get(ctx context.Context, id backend.ObjectID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := b.path(id)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, b.wrap("get", id, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, b.wrap("get", id, err)
	}
	size := st.Size()
	end := size
	switch {
	case offset < 0 || offset > size:
		return nil, fmt.Errorf("%s get %s: %w: offset %d of %d", b.name, id, backend.ErrInvalidRange, offset, size)
	case length == -1:
	case length < 0 || length > size-offset:
		return nil, fmt.Errorf("%s get %s: %w: %d bytes at %d of %d", b.name, id, backend.ErrInvalidRange, length, offset, size)
	default:
		end = offset + length
	}
	out := make([]byte, end-offset)
	if _, err := f.ReadAt(out, offset); err != nil && !errors.Is(err, io.EOF) {
		return nil, b.wrap("get", id, err)
	}
	return out, nil
}

// Delete implements backend.Backend.
func (b *Backend) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := b.path(id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return b.wrap("delete", id, err)
	}
	return nil
}

// Stat implements backend.Backend.
func (b *Backend) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return backend.ObjectInfo{}, err
	}
	p, err := b.path(id)
	if err != nil {
		return backend.ObjectInfo{}, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return backend.ObjectInfo{}, b.wrap("stat", id, err)
	}
	return backend.ObjectInfo{ID: id, Size: st.Size(), ModTime: st.ModTime()}, nil
}

// List implements backend.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Walk only the directory the prefix names, and below it only the
	// branches that can match: listing "td/" must not crawl the rest of a
	// disk that also holds other files.
	start := b.root
	if i := strings.LastIndex(prefix, "/"); i > 0 && !strings.Contains(prefix, "..") {
		start = filepath.Join(b.root, filepath.FromSlash(prefix[:i]))
	}
	var infos []backend.ObjectInfo
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // the start does not exist, or an entry vanished
			}
			return err
		}
		rel, err := filepath.Rel(b.root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if p != start && !strings.HasPrefix(rel+"/", prefix) && !strings.HasPrefix(prefix, rel+"/") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), suffix) || strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		id := strings.TrimSuffix(rel, suffix)
		if !strings.HasPrefix(id, prefix) {
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return nil // removed while listing
		}
		infos = append(infos, backend.ObjectInfo{ID: backend.ObjectID(id), Size: st.Size(), ModTime: st.ModTime()})
		return nil
	})
	if err != nil {
		return fmt.Errorf("%s list: %w", b.name, err)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].ID < infos[j].ID })
	for _, info := range infos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}

// Usage implements backend.UsageReporter from the filesystem holding the
// root: Total is its size, Used everything not available to us.
func (b *Backend) Usage(ctx context.Context) (backend.Usage, error) {
	if err := ctx.Err(); err != nil {
		return backend.Usage{}, err
	}
	total, avail, err := diskSpace(b.root)
	if err != nil {
		return backend.Usage{}, err
	}
	return backend.Usage{Total: total, Used: total - avail}, nil
}

var (
	_ backend.Backend       = (*Backend)(nil)
	_ backend.UsageReporter = (*Backend)(nil)
)
