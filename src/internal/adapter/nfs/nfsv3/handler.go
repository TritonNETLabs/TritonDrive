package nfsv3

import (
	"context"
	"errors"
	"io/fs"
	"net"

	billy "github.com/go-git/go-billy/v5"
)

// Handler represents the interface of the file system / vfs being exposed over NFS
type Handler interface {
	// Required methods

	Mount(context.Context, net.Conn, MountRequest) (MountStatus, billy.Filesystem, []AuthFlavor)

	// Change can return 'nil' if filesystem is read-only
	// If the returned value can be cast to `UnixChange`, mknod RPCs will be available; LINK needs a `Linker`.
	Change(billy.Filesystem) billy.Change

	// Optional methods - generic helpers or trivial implementations can be sufficient depending on use case.

	// Fill in information about a file system's free space.
	FSStat(context.Context, billy.Filesystem, *FSStat) error

	// represent file objects as opaque references
	//
	// TritonDrive: FromHandle takes the request's context, which carries
	// the client's address (ClientAddr), so a handler can check access on
	// every request. An *NFSStatusError it returns is sent as it is;
	// anything else is a stale handle.
	ToHandle(fs billy.Filesystem, path []string) []byte
	FromHandle(ctx context.Context, fh []byte) (billy.Filesystem, []string, error)
	InvalidateHandle(billy.Filesystem, []byte) error

	// How many handles can be safely maintained by the handler.
	HandleLimit() int
}

// TritonDrive: the interfaces below are additions to go-nfs.

// FileIO is an optional Handler extension that takes over READ, WRITE and
// COMMIT, so a handler can keep files open between requests: read ahead
// across READs, and gather WRITEs into whole blocks. Without it, every
// request opens and closes the file, and every write is stable.
type FileIO interface {
	// ReadAt reads from the file at path into p.
	ReadAt(ctx context.Context, fs billy.Filesystem, path []string, p []byte, off int64) (int, error)
	// WriteAt writes p to the file at path. With stable false the handler
	// may keep the data in memory until Commit; it reports whether the
	// data is already stable.
	WriteAt(ctx context.Context, fs billy.Filesystem, path []string, p []byte, off int64, stable bool) (n int, committed bool, err error)
	// Commit makes the file's earlier unstable writes stable.
	Commit(ctx context.Context, fs billy.Filesystem, path []string) error
}

// SameFS is an optional billy.Filesystem extension: RENAME is allowed only
// between directories of the same filesystem.
type SameFS interface {
	SameFS(other billy.Filesystem) bool
}

func sameFS(a, b billy.Filesystem) bool {
	if s, ok := a.(SameFS); ok {
		return s.SameFS(b)
	}
	return a == b
}

// handleError turns a FromHandle failure into the status to send.
func handleError(err error) error {
	var se *NFSStatusError
	if errors.As(err, &se) {
		return se
	}
	return &NFSStatusError{NFSStatusStale, err}
}

// UnixChange extends the billy `Change` interface with support for special files.
type UnixChange interface {
	billy.Change
	Mknod(path string, mode uint32, major uint32, minor uint32) error
	Mkfifo(path string, mode uint32) error
	Socket(path string) error
	Link(path string, link string) error
}

// CachingHandler represents the optional caching work that a user may wish to over-ride with
// their own implementations, but which can be otherwise provided through defaults.
type CachingHandler interface {
	VerifierFor(path string, contents []fs.FileInfo) uint64

	// fs.FileInfo needs to be sorted by Name(), nil in case of a cache-miss
	DataForVerifier(path string, verifier uint64) []fs.FileInfo
}
