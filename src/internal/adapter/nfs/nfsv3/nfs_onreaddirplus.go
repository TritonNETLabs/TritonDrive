package nfsv3

import (
	"bytes"
	"context"
	"path"

	"github.com/willscott/go-nfs-client/nfs/xdr"
)

type readDirPlusArgs struct {
	Handle      []byte
	Cookie      uint64
	CookieVerif uint64
	DirCount    uint32
	MaxCount    uint32
}

type readDirPlusEntity struct {
	FileID     uint64
	Name       []byte
	Cookie     uint64
	Attributes *FileAttribute `xdr:"optional"`
	Handle     *[]byte        `xdr:"optional"`
	Next       bool
}

// size is the entry's size, encoded: its id, name and cookie, its
// attributes and handle if it has them, and whether another follows.
func (e readDirPlusEntity) size() uint32 {
	n := 8 + xdrOpaque(len(e.Name)) + 8 + 4 + 4 + 4
	if e.Attributes != nil {
		n += fattr3Size
	}
	if e.Handle != nil {
		n += xdrOpaque(len(*e.Handle))
	}
	return n
}

// dirSize is the part of the entry dircount counts: what READDIR would
// return of it, without the attributes and handle.
func (e readDirPlusEntity) dirSize() uint32 { return 8 + xdrOpaque(len(e.Name)) + 8 }

// FirstPagePlus is the most entries, "." and ".." among them, the first
// READDIRPLUS reply of a listing holds (TritonDrive). Linux's client ends
// a listing's first getdents call after 19 entries if its first reply
// holds more; its later calls use READDIRPLUS only once the process has
// looked entries up, which find does not, and READDIR gives no file
// types, so find then looks every file up. With a first reply of 19, the
// first call goes on with READDIRPLUS until its buffer is full. With a
// first reply of 20, find over a folder of 500 files looked 483 of them
// up (TestKernelFindNFS3; ADR-0039).
const FirstPagePlus = 19

func joinPath(parent []string, elements ...string) []string {
	joinedPath := make([]string, 0, len(parent)+len(elements))
	joinedPath = append(joinedPath, parent...)
	joinedPath = append(joinedPath, elements...)
	return joinedPath
}

func onReadDirPlus(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = opAttrErrorFormatter
	obj := readDirPlusArgs{}
	if err := xdr.Read(w.req.Body, &obj); err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}

	// in case of test, nfs-client send:
	// DirCount = 512
	// MaxCount = 4096
	if obj.DirCount < 512 || obj.MaxCount < 4096 {
		return &NFSStatusError{NFSStatusTooSmall, nil}
	}

	fs, p, err := userHandle.FromHandle(ctx, obj.Handle)
	if err != nil {
		return handleError(err)
	}

	contents, verifier, err := getDirListingWithVerifier(userHandle, fs, p, obj.CookieVerif)
	if err != nil {
		return err
	}
	if obj.Cookie > 0 && obj.CookieVerif > 0 && verifier != obj.CookieVerif {
		return &NFSStatusError{NFSStatusBadCookie, nil}
	}

	dir := tryStat(fs, p)
	size, dirBytes := replyHead(dir), uint32(0)
	entities := make([]readDirPlusEntity, 0)
	if obj.Cookie == 0 {
		// add '.' and '..' to entities
		dotdotFileID := uint64(0)
		if len(p) > 0 {
			dda := tryStat(fs, p[0:len(p)-1])
			if dda != nil {
				dotdotFileID = dda.Fileid
			}
		}
		dotFileID := uint64(0)
		if dir != nil {
			dotFileID = dir.Fileid
		}
		entities = append(entities,
			readDirPlusEntity{Name: []byte("."), Cookie: 0, Next: true, FileID: dotFileID, Attributes: dir},
			readDirPlusEntity{Name: []byte(".."), Cookie: 1, Next: true, FileID: dotdotFileID},
		)
		for _, e := range entities {
			size, dirBytes = size+e.size(), dirBytes+e.dirSize()
		}
	}

	eof := true
	maxEntities := userHandle.HandleLimit() / 2
	listed := 0
	for i := startAt(obj.Cookie); i < len(contents); i++ {
		c := contents[i]
		filePath := joinPath(p, c.Name())
		var handle []byte
		if eh, ok := userHandle.(EntryHandler); ok {
			handle = eh.EntryHandle(fs, filePath, c)
		} else {
			handle = userHandle.ToHandle(fs, filePath)
		}
		attrs := ToFileAttribute(c, path.Join(filePath...))
		e := readDirPlusEntity{
			FileID:     attrs.Fileid,
			Name:       []byte(c.Name()),
			Cookie:     uint64(i + 2),
			Attributes: attrs,
			Handle:     &handle,
			Next:       true,
		}
		if obj.Cookie == 0 && len(entities) == FirstPagePlus {
			eof = false
			break
		}
		if size+e.size() > obj.MaxCount || dirBytes+e.dirSize() > obj.DirCount || len(entities) >= maxEntities {
			if listed == 0 {
				return &NFSStatusError{NFSStatusTooSmall, nil}
			}
			eof = false
			break
		}
		size, dirBytes = size+e.size(), dirBytes+e.dirSize()
		entities = append(entities, e)
		listed++
	}

	writer := bytes.NewBuffer(make([]byte, 0, size))
	if err := xdr.Write(writer, uint32(NFSStatusOk)); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := WritePostOpAttrs(writer, dir); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if err := xdr.Write(writer, verifier); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := xdr.Write(writer, len(entities) > 0); err != nil { // next
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	if len(entities) > 0 {
		entities[len(entities)-1].Next = false
		// no next for last entity

		for _, e := range entities {
			if err := xdr.Write(writer, e); err != nil {
				return &NFSStatusError{NFSStatusServerFault, err}
			}
		}
	}
	if err := xdr.Write(writer, eof); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}

	if err := w.Write(writer.Bytes()); err != nil {
		return &NFSStatusError{NFSStatusServerFault, err}
	}
	return nil
}
