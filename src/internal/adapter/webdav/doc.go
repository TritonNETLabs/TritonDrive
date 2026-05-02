// Package webdav serves file shares over WebDAV via golang.org/x/net/webdav,
// so a share can be mapped as a network drive by Windows Explorer, macOS
// Finder ("Connect to Server") and Linux davfs2.
//
// Each share is served at <prefix>/<share>/ with HTTP Basic authentication
// checked against the control plane on every request. The library supplies
// the protocol; this package supplies webdav.FileSystem over a share's
// folder, refuses writes to read-only shares before they reach it, and keeps
// one lock table per share so clients' WebDAV locks see each other.
package webdav
