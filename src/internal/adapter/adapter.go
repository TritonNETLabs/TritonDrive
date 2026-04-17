// Package adapter holds Layer 3b: protocol front ends.
//
// Every adapter translates one wire protocol into vfs.FS calls and does
// nothing else. No adapter owns state, consistency rules or storage policy;
// that all belongs to the VFS beneath them.
//
// Most of the work here is done by existing libraries:
//
//	webdav   golang.org/x/net/webdav   implement webdav.FileSystem
//	ftp      fclairamb/ftpserverlib    implement its driver interface
//	sftp     pkg/sftp + x/crypto/ssh   implement its handler interfaces
//	s3       -- no drop-in server --   SigV4 verification and XML by hand
//
// S3 is the outlier because its semantics are object semantics, not file
// semantics: keys are flat, objects are replaced wholesale, and multipart
// upload has no filesystem equivalent.
package adapter

import "context"

// Server is one protocol front end. The daemon starts every configured
// adapter and shuts them down together.
type Server interface {
	// Name identifies the adapter in logs and metrics.
	Name() string

	// Serve blocks until the context is cancelled or the listener fails.
	Serve(ctx context.Context) error

	// Shutdown stops accepting new connections and drains in-flight ones.
	Shutdown(ctx context.Context) error
}
