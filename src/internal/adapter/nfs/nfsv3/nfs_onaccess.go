package nfsv3

import (
	"bytes"
	"context"
	"errors"
	"syscall"

	"github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

func onAccess(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = opAttrErrorFormatter
	roothandle, err := xdr.ReadOpaque(w.req.Body)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	fs, path, err := userHandle.FromHandle(ctx, roothandle)
	if err != nil {
		return handleError(err)
	}
	mask, err := xdr.ReadUint32(w.req.Body)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}

	// TritonDrive: a share whose clients wait while its volume is locked
	// answers JUKEBOX, not ACCESS granting nothing, which Linux takes for
	// "permission denied" (ADR-0046).
	full := fs.Join(path...)
	var post *FileAttribute
	if info, err := fs.Lstat(full); err == nil {
		post = ToFileAttribute(info, full)
	} else if errors.Is(err, syscall.EAGAIN) {
		return &NFSStatusError{NFSStatusJukebox, err}
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, post); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if !billy.CapabilityCheck(fs, billy.WriteCapability) {
		mask = mask & (AccessRead | AccessLookup | AccessExecute)
	}
	// TritonDrive: a filesystem may say what the caller may do (ACLs).
	if a, ok := fs.(Accesser); ok {
		mask = a.Access(fs.Join(path...), mask)
	}

	if err := xdr.Write(writer, mask); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}

// ACCESS rights (RFC 1813, section 3.3.4).
const (
	AccessRead    = 0x1
	AccessLookup  = 0x2
	AccessModify  = 0x4
	AccessExtend  = 0x8
	AccessDelete  = 0x10
	AccessExecute = 0x20
)

// Accesser is a filesystem that says which ACCESS rights a caller has on
// path, given those asked for (TritonDrive: ACLs).
type Accesser interface {
	Access(path string, mask uint32) uint32
}
