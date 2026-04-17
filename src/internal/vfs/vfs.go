// Package vfs defines Layer 3a: the namespace and metadata core.
//
// This is the layer every protocol adapter codes against, and the reason the
// adapters stay thin. It owns paths, directories, sizes, timestamps,
// ownership, copy-on-write, locking and quotas. It talks to Layer 2 for
// content and never touches a backend directly.
//
// Adapters must not reach past this interface to the crypto or block layers.
// If each one invents its own consistency rules, overlapping access through
// SFTP and S3 will corrupt data in ways that are extremely hard to diagnose.
//
// # Mutation
//
// Blocks below are immutable, so an in-place overwrite is copy-on-write:
// rewrite the affected blocks, then atomically swap the metadata pointer. This
// has to be designed in from the start. S3 replaces objects wholesale, but
// SFTP has seek-then-write and WebDAV has partial writes, and retrofitting
// copy-on-write to satisfy them later means rebuilding this layer.
//
// Relationship to io/fs and afero
//
// The interface below is deliberately close in shape to afero.Fs, because
// ftpserverlib, x/net/webdav and pkg/sftp can all be driven from something of
// that shape -- which is what makes three of the four adapters nearly free.
// It is not identical: every call takes a context.Context, so cancellation and
// deadlines propagate all the way down to a provider HTTP request. A thin
// afero shim for the libraries that need one belongs in the adapter packages,
// not here.
package vfs

import (
	"context"
	"io"
	"io/fs"
	"time"
)

// Entry describes one namespace entry.
type Entry struct {
	Name    string
	Size    int64
	Mode    fs.FileMode
	ModTime time.Time
	IsDir   bool
}

// FS is the contract Layer 3a presents to protocol adapters and to the web
// application alike. Implementations must be safe for concurrent use.
type FS interface {
	Open(ctx context.Context, name string) (File, error)
	Create(ctx context.Context, name string) (File, error)
	Stat(ctx context.Context, name string) (Entry, error)
	List(ctx context.Context, name string) ([]Entry, error)
	Mkdir(ctx context.Context, name string) error
	Remove(ctx context.Context, name string) error
	Rename(ctx context.Context, oldPath, newPath string) error
}

// File is an open handle.
//
// ReaderAt and WriterAt are present because they are what random access
// actually needs: they map onto frame-aligned reads and copy-on-write
// rewrites, and they are safe to call concurrently on one handle, which Seek
// is not.
type File interface {
	io.Reader
	io.ReaderAt
	io.Writer
	io.WriterAt
	io.Seeker
	io.Closer

	Stat() (Entry, error)
}
