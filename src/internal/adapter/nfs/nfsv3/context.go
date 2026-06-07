package nfsv3

// TritonDrive: this file is an addition to go-nfs.

import (
	"bytes"
	"context"
	"io"
	"net/netip"

	"github.com/willscott/go-nfs-client/nfs/rpc"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// maxRequest bounds an RPC record: the largest WRITE plus room for its
// arguments. A larger one closes the connection before anything is
// allocated for it.
const maxRequest = MaxRead + 64<<10

type clientAddrKey struct{}
type credKey struct{}

// ClientAddr returns the address of the client a request came from.
func ClientAddr(ctx context.Context) (netip.Addr, bool) {
	a, ok := ctx.Value(clientAddrKey{}).(netip.Addr)
	return a, ok
}

// UnixCred is a request's AUTH_UNIX credential: the user and group the
// client says it acts for. Nothing proves it; use it only for display.
type UnixCred struct {
	UID, GID uint32
}

// Cred returns a request's AUTH_UNIX credential, if it has one.
func Cred(ctx context.Context) (UnixCred, bool) {
	c, ok := ctx.Value(credKey{}).(UnixCred)
	return c, ok
}

// WithClient returns a context as a request from addr carries; for tests
// of handlers.
func WithClient(ctx context.Context, addr netip.Addr) context.Context {
	return context.WithValue(ctx, clientAddrKey{}, addr)
}

// unixCred decodes an AUTH_UNIX credential (RFC 5531, appendix A).
func unixCred(a rpc.Auth) (UnixCred, bool) {
	if a.Flavor != uint32(AuthFlavorUnix) || len(a.Body) > 400 {
		return UnixCred{}, false
	}
	r := bytes.NewReader(a.Body)
	if _, err := xdr.ReadUint32(r); err != nil { // stamp
		return UnixCred{}, false
	}
	// The machine name, with its padding: xdr.ReadOpaque leaves that.
	n, err := xdr.ReadUint32(r)
	if err != nil || n > 255 {
		return UnixCred{}, false
	}
	if _, err := r.Seek(int64(n+(4-n%4)%4), io.SeekCurrent); err != nil {
		return UnixCred{}, false
	}
	uid, err := xdr.ReadUint32(r)
	if err != nil {
		return UnixCred{}, false
	}
	gid, err := xdr.ReadUint32(r)
	if err != nil {
		return UnixCred{}, false
	}
	return UnixCred{UID: uid, GID: gid}, true
}
