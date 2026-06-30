package nfsv3

import (
	"bytes"
	"context"
	"os"

	"github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

// Linker is a filesystem that keeps hard links. TritonDrive: upstream read
// LINK's arguments as SYMLINK's and could not work; this follows RFC 1813.
type Linker interface {
	// Link gives the file at oldname another name, newname.
	Link(oldname, newname string) error
}

// linkErrorBody is a failed LINK's body: no file attributes, no
// directory wcc data.
var linkErrorBody = [12]byte{}

// onLink handles LINK: args are the file's handle and the new name's
// directory and name; the reply carries the file's attributes and the
// directory's wcc data.
func onLink(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = errFormatterWithBody(linkErrorBody[:])
	file, err := xdr.ReadOpaque(w.req.Body)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	link := DirOpArg{}
	if err := xdr.Read(w.req.Body, &link); err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}
	fs, filePath, err := userHandle.FromHandle(ctx, file)
	if err != nil {
		return handleError(err)
	}
	dirFS, dirPath, err := userHandle.FromHandle(ctx, link.Handle)
	if err != nil {
		return handleError(err)
	}
	if !sameFS(fs, dirFS) {
		return &NFSStatusError{NFSStatusXDev, os.ErrPermission}
	}
	if !billy.CapabilityCheck(dirFS, billy.WriteCapability) {
		return &NFSStatusError{NFSStatusROFS, os.ErrPermission}
	}
	if len(string(link.Filename)) > PathNameMax {
		return &NFSStatusError{NFSStatusNameTooLong, os.ErrInvalid}
	}
	linker, ok := dirFS.(Linker)
	if !ok {
		return &NFSStatusError{NFSStatusNotSupp, os.ErrInvalid}
	}
	dir := dirFS.Join(dirPath...)
	dirInfo, err := dirFS.Stat(dir)
	if err != nil {
		return &NFSStatusError{statusOf(err, NFSStatusIO), err}
	}
	if !dirInfo.IsDir() {
		return &NFSStatusError{NFSStatusNotDir, nil}
	}
	preCacheData := ToFileAttribute(dirInfo, dir).AsCache()

	if err := linker.Link(fs.Join(filePath...), dirFS.Join(append(dirPath, string(link.Filename))...)); err != nil {
		return &NFSStatusError{statusOf(err, NFSStatusAccess), err}
	}

	writer := bytes.NewBuffer([]byte{})
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, tryStat(fs, filePath)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WriteWcc(writer, preCacheData, tryStat(dirFS, dirPath)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}
