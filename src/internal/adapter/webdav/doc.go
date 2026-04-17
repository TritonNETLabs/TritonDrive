// Package webdav serves WebDAV via golang.org/x/net/webdav.
//
// The library supplies the protocol handler and asks only for an
// implementation of webdav.FileSystem, which is a thin translation of vfs.FS.
package webdav
