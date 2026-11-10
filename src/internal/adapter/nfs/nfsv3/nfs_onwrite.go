package nfsv3

import (
	"bytes"
	"context"
	"io"
	"math"
	"os"

	"github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// writeStability is the level of durability requested with the write
type writeStability uint32

const (
	unstable writeStability = 0
	dataSync writeStability = 1
	fileSync writeStability = 2
)

type writeArgs struct {
	Handle []byte
	Offset uint64
	Count  uint32
	How    uint32
	Data   []byte
}

func onWrite(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = wccDataErrorFormatter
	var req writeArgs
	if err := xdr.Read(w.req.Body, &req); err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}

	fs, path, err := userHandle.FromHandle(ctx, req.Handle)
	if err != nil {
		return handleError(err)
	}
	if !billy.CapabilityCheck(fs, billy.WriteCapability) {
		return &NFSStatusError{NFSStatusROFS, os.ErrPermission}
	}
	if len(req.Data) > math.MaxInt32 || req.Count > math.MaxInt32 {
		return &NFSStatusError{NFSStatusFBig, os.ErrInvalid}
	}
	if req.How != uint32(unstable) && req.How != uint32(dataSync) && req.How != uint32(fileSync) {
		return &NFSStatusError{NFSStatusInval, os.ErrInvalid}
	}

	fullPath := fs.Join(path...)
	info, err := fs.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return &NFSStatusError{NFSStatusNoEnt, err}
		}
		return &NFSStatusError{NFSStatusAccess, err}
	}
	if !info.Mode().IsRegular() {
		return &NFSStatusError{NFSStatusInval, os.ErrInvalid}
	}

	end := req.Count
	if len(req.Data) < int(end) {
		end = uint32(len(req.Data))
	}
	if req.Offset > math.MaxInt64-uint64(end) {
		return &NFSStatusError{NFSStatusFBig, os.ErrInvalid}
	}
	// TritonDrive: a handler with FileIO keeps unstable writes until
	// COMMIT, and says so in the reply; the client resends them if the
	// server restarts first (the write verifier changes).
	stability := fileSync
	var writtenCount int
	if fio, ok := userHandle.(FileIO); ok {
		n, committed, err := fio.WriteAt(ctx, fs, path, req.Data[:end], int64(req.Offset), req.How != uint32(unstable))
		if err != nil {
			Log.Errorf("Error writing: %v", err)
			return &NFSStatusError{statusFromWriteError(err), err}
		}
		writtenCount = n
		if !committed {
			stability = unstable
		}
	} else {
		file, err := fs.OpenFile(fs.Join(path...), os.O_RDWR, info.Mode().Perm())
		if err != nil {
			return &NFSStatusError{NFSStatusAccess, err}
		}
		if req.Offset > 0 {
			if _, err := file.Seek(int64(req.Offset), io.SeekStart); err != nil {
				return &NFSStatusError{NFSStatusIO, err}
			}
		}
		writtenCount, err = file.Write(req.Data[:end])
		if err != nil {
			Log.Errorf("Error writing: %v", err)
			return &NFSStatusError{statusFromWriteError(err), err}
		}
		if err := file.Close(); err != nil {
			Log.Errorf("error closing: %v", err)
			return &NFSStatusError{statusFromWriteError(err), err}
		}
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	// TritonDrive: no attributes from before the write. A client's WRITEs
	// are handled at once (ADR-0055), so the file as it was before this
	// one may already have its other writes in it: the client would take
	// those for another client's, and drop its cache. Linux's own server
	// sends none for WRITE either.
	if err := WriteWcc(writer, nil, tryStat(fs, path)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := xdr.Write(writer, uint32(writtenCount)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := xdr.Write(writer, stability); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := xdr.Write(writer, w.Server.ID); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}
