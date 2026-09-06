package nfsv3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"

	billy "github.com/go-git/go-billy/v5"
	"github.com/willscott/go-nfs-client/nfs/xdr"
)

type readDirArgs struct {
	Handle      []byte
	Cookie      uint64
	CookieVerif uint64
	Count       uint32
}

type readDirEntity struct {
	FileID uint64
	Name   []byte
	Cookie uint64
	Next   bool
}

// TritonDrive: a page of a listing starts at its cookie instead of looking
// for it from the top, and holds as many entries as the client's limits
// allow, counted as they are encoded (the sizes below), where upstream
// counted 512 bytes for each. With the listing kept while a client reads
// it page by page (CachingHandler), a listing costs one read of the
// directory, not one for each page.

// DirPref is the size of READDIR and READDIRPLUS replies FSINFO says the
// server prefers, which Linux's client asks for (TritonDrive: 8 KiB
// upstream).
const DirPref = 64 << 10

// xdrOpaque is the size of variable-length opaque data of n bytes, as XDR
// encodes it: its length, then the bytes padded to four.
func xdrOpaque(n int) uint32 { return uint32(4 + (n+3)&^3) }

// fattr3Size is the size of a FileAttribute, encoded.
const fattr3Size = 84

// postOpAttrSize is the size of post-op attributes, encoded.
func postOpAttrSize(a *FileAttribute) uint32 {
	if a == nil {
		return 4
	}
	return 4 + fattr3Size
}

// replyHead is the size of a READDIR or READDIRPLUS reply without its
// entries: the status, the directory's attributes, the verifier, whether
// an entry follows, and the end-of-directory flag.
func replyHead(dir *FileAttribute) uint32 { return 4 + postOpAttrSize(dir) + 8 + 4 + 4 }

// size is the entry's size, encoded: its id, name and cookie, and whether
// another follows.
func (e readDirEntity) size() uint32 { return 8 + xdrOpaque(len(e.Name)) + 8 + 4 }

// startAt returns the index in a listing of the first entry after cookie.
// An entry's cookie is its index plus two, after "." (0) and ".." (1).
func startAt(cookie uint64) int {
	if cookie == 0 {
		return 0
	}
	return int(min(cookie-1, uint64(maxInt)))
}

const maxInt = int(^uint(0) >> 1)

func onReadDir(ctx context.Context, w *response, userHandle Handler) error {
	w.errorFmt = opAttrErrorFormatter
	obj := readDirArgs{}
	err := xdr.Read(w.req.Body, &obj)
	if err != nil {
		return &NFSStatusError{NFSStatusInval, err}
	}

	if obj.Count < 1024 {
		return &NFSStatusError{NFSStatusTooSmall, io.ErrShortBuffer}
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
	size := replyHead(dir)
	entities := make([]readDirEntity, 0)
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
			readDirEntity{Name: []byte("."), Cookie: 0, Next: true, FileID: dotFileID},
			readDirEntity{Name: []byte(".."), Cookie: 1, Next: true, FileID: dotdotFileID},
		)
		size += entities[0].size() + entities[1].size()
	}

	eof := true
	maxEntities := userHandle.HandleLimit() / 2
	listed := 0
	for i := startAt(obj.Cookie); i < len(contents); i++ {
		c := contents[i]
		attrs := ToFileAttribute(c, path.Join(append(p, c.Name())...))
		e := readDirEntity{FileID: attrs.Fileid, Name: []byte(c.Name()), Cookie: uint64(i + 2), Next: true}
		if size+e.size() > obj.Count || len(entities) >= maxEntities {
			if listed == 0 {
				return &NFSStatusError{NFSStatusTooSmall, io.ErrShortBuffer}
			}
			eof = false
			break
		}
		size += e.size()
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

// getDirListingWithVerifier returns the listing of the directory at p in
// fs, sorted by name, and its cookie verifier: from the handler, if it
// keeps listings and has the one the verifier names (TritonDrive: for this
// filesystem and path), or read now. The verifier is a hash of the
// listing, so a listing read again unchanged has the one it had: a client
// part way through it carries on, whatever the handler kept.
func getDirListingWithVerifier(userHandle Handler, fs billy.Filesystem, p []string, verifier uint64) ([]fs.FileInfo, uint64, error) {
	path := fs.Join(p...)
	vh, caching := userHandle.(CachingHandler)
	if caching && verifier != 0 {
		if entries := vh.Listing(fs, path, verifier); entries != nil {
			return entries, verifier, nil
		}
	}
	// load the entries.
	contents, err := fs.ReadDir(path)
	if err != nil {
		if os.IsPermission(err) {
			return nil, 0, &NFSStatusError{NFSStatusAccess, err}
		}
		return nil, 0, &NFSStatusError{NFSStatusNotDir, err}
	}

	sort.Slice(contents, func(i, j int) bool {
		return contents[i].Name() < contents[j].Name()
	})

	id := hashPathAndContents(path, contents)
	if caching {
		vh.KeepListing(fs, path, id, contents)
	}
	return contents, id, nil
}

func hashPathAndContents(path string, contents []fs.FileInfo) uint64 {
	//calculate a cookie-verifier.
	vHash := sha256.New()

	// Add the path to avoid collisions of directories with the same content
	vHash.Write([]byte(path))

	for _, c := range contents {
		vHash.Write([]byte(c.Name())) // Never fails according to the docs
	}

	verify := vHash.Sum(nil)[0:8]
	if v := binary.BigEndian.Uint64(verify); v != 0 {
		return v
	}
	return 1 // TritonDrive: a client sends 0 for none
}
