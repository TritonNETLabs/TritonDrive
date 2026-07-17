package nfsv3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

type nfsReadArgs struct {
	Handle []byte
	Offset uint64
	Count  uint32
}

type nfsReadResponse struct {
	Count uint32
	EOF   uint32
	Data  []byte
}

// MaxRead is the advertised largest buffer the server is willing to read.
// TritonDrive: 1 MiB, what Linux clients use at most; a READ asking for
// more gets less, so one request cannot make the server allocate 16 MiB.
const MaxRead = 1 << 20

func onRead(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = opAttrErrorFormatter
	var obj nfsReadArgs
	err := xdr.Read(w.req.Body, &obj)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	fs, path, err := userHandle.FromHandle(ctx, obj.Handle)
	if err != nil {
		return handleError(err)
	}

	resp := nfsReadResponse{}
	setEOF := false

	fullPath := fs.Join(path...)
	info, err := fs.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return &NFSStatusError{NFSStatusNoEnt, err}
		}
		return &NFSStatusError{NFSStatusAccess, err}
	}
	if info.IsDir() {
		return &NFSStatusError{NFSStatusIsDir, os.ErrInvalid}
	}
	if obj.Count > MaxRead {
		obj.Count = MaxRead
	}
	if obj.Offset >= uint64(info.Size()) {
		obj.Count = 0
		setEOF = true
	} else if uint64(info.Size())-obj.Offset <= uint64(obj.Count) {
		obj.Count = uint32(uint64(info.Size()) - obj.Offset)
		setEOF = true
	}
	resp.Data = make([]byte, obj.Count)
	var cnt int
	fio, hasIO := userHandle.(FileIO)
	switch {
	case obj.Count == 0: // nothing to read
	case hasIO:
		cnt, err = fio.ReadAt(ctx, fs, path, resp.Data, int64(obj.Offset))
	default:
		fh, oerr := fs.Open(fullPath)
		if oerr != nil {
			if os.IsNotExist(oerr) {
				return &NFSStatusError{NFSStatusNoEnt, oerr}
			}
			return &NFSStatusError{NFSStatusAccess, oerr}
		}
		cnt, err = fh.ReadAt(resp.Data, int64(obj.Offset))
		fh.Close()
	}
	if err != nil && !errors.Is(err, io.EOF) {
		// TritonDrive: not only a missing file -- another protocol's lock
		// refuses reads too (ADR-0028).
		return &NFSStatusError{statusOf(err, NFSStatusIO), err}
	}
	resp.Count = uint32(cnt)
	resp.Data = resp.Data[:resp.Count]
	if errors.Is(err, io.EOF) || setEOF {
		resp.EOF = 1
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, ToFileAttribute(info, fullPath)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := xdr.Write(writer, resp); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}
