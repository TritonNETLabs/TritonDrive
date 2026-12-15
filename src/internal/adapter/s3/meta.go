package s3

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"mime"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// metaAttr is the extended attribute that holds an object's S3 metadata.
// It is set on the file before it is put in place, so it exists whatever
// the user's rights on extended attributes, and it travels with copies
// (cp -a, rsync -X) of the same content. Names starting
// "user.tritondrive." are the VFS's own, so not that.
const metaAttr = "user.tritondrive-s3"

// emptyETag is the ETag of no data: an MD5's.
const emptyETag = `"d41d8cd98f00b204e9800998ecf8427e"`

// objectMeta is what S3 keeps about an object beyond its data. ETag is
// S3's: the MD5 of the data, or md5-of-md5s-N for a multipart upload. Size
// and MTime are the file's when the ETag was taken: a file changed since,
// over another protocol, has a different one.
type objectMeta struct {
	ETag  string `json:"etag"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // Unix nanoseconds

	ContentType        string            `json:"content_type,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	ContentLanguage    string            `json:"content_language,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	Expires            string            `json:"expires,omitempty"`
	Meta               map[string]string `json:"meta,omitempty"` // x-amz-meta-*, without the prefix

	// Staged marks a multipart upload's part written into its staging
	// file, at its place (ADR-0035), not a file of its own.
	Staged bool `json:"staged,omitempty"`

	// VersionID is the object's version id, if a write to a bucket with
	// versioning on made it (ADR-0073); otherwise it is the null version.
	VersionID string `json:"version_id,omitempty"`
}

// headers is objectMeta without the ETag: what a request sets. Tags are
// kept apart from the rest (tagsAttr), and so are the retention and legal
// hold it asks for, kept by the volume (ADR-0074).
type headers struct {
	ContentType, ContentEncoding, ContentDisposition, ContentLanguage, CacheControl, Expires string
	Meta                                                                                     map[string]string
	Tags                                                                                     map[string]string `json:",omitempty"`
	LockMode                                                                                 string            `json:",omitempty"`
	LockUntil                                                                                time.Time         `json:",omitzero"`
	LockHold                                                                                 bool              `json:",omitempty"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func ptr[T any](v T) *T { return &v }

func (h headers) meta(etag string, e vfs.Entry) objectMeta {
	return objectMeta{ETag: etag, Size: e.Size, MTime: e.ModTime.UnixNano(),
		ContentType: h.ContentType, ContentEncoding: h.ContentEncoding, ContentDisposition: h.ContentDisposition,
		ContentLanguage: h.ContentLanguage, CacheControl: h.CacheControl, Expires: h.Expires, Meta: h.Meta}
}

func (m objectMeta) headers() headers {
	return headers{ContentType: m.ContentType, ContentEncoding: m.ContentEncoding, ContentDisposition: m.ContentDisposition,
		ContentLanguage: m.ContentLanguage, CacheControl: m.CacheControl, Expires: m.Expires, Meta: m.Meta}
}

// mtime is the modification time rclone sends as x-amz-meta-mtime, in
// seconds since 1970 with a fraction; zero if none.
func (h headers) mtime() time.Time {
	s, ok := h.Meta["mtime"]
	if !ok {
		return time.Time{}
	}
	sec, frac, _ := strings.Cut(s, ".")
	n, err := strconv.ParseInt(sec, 10, 64)
	if err != nil || n < 0 {
		return time.Time{}
	}
	var ns int64
	if frac != "" {
		frac = (frac + "000000000")[:9]
		if ns, err = strconv.ParseInt(frac, 10, 64); err != nil {
			return time.Time{}
		}
	}
	return time.Unix(n, ns).UTC()
}

// readMeta returns a file's S3 metadata, if it has some for its current
// content.
func readMeta(ctx context.Context, v *vfs.Volume, p string, e vfs.Entry) (objectMeta, bool) {
	b, err := v.GetXattr(ctx, p, metaAttr)
	if err != nil {
		return objectMeta{}, false
	}
	var m objectMeta
	if json.Unmarshal(b, &m) != nil || m.ETag == "" {
		return objectMeta{}, false
	}
	if !e.IsDir && (m.Size != e.Size || m.MTime != e.ModTime.UnixNano()) {
		return objectMeta{}, false // changed over another protocol
	}
	return m, true
}

// opaqueETag is the ETag of a file written over another protocol, or
// changed since: from its id and what changes with its content. The "-1"
// makes tools take it for a multipart ETag, so none mistakes it for an
// MD5. Computing MD5s for files written over every protocol would cost
// every write.
func opaqueETag(e vfs.Entry) string {
	var b [32]byte
	binary.BigEndian.PutUint64(b[0:], uint64(e.ID))
	binary.BigEndian.PutUint64(b[8:], uint64(e.Size))
	binary.BigEndian.PutUint64(b[16:], uint64(e.ModTime.UnixNano()))
	binary.BigEndian.PutUint64(b[24:], uint64(e.ChangeTime.UnixNano()))
	sum := sha256.Sum256(b[:])
	return `"` + hex.EncodeToString(sum[:16]) + `-1"`
}

// describe is an object's ETag and headers, for reads.
func describe(ctx context.Context, v *vfs.Volume, p string, e vfs.Entry) objectMeta {
	m, ok := readMeta(ctx, v, p, e)
	switch {
	case e.IsDir && !ok:
		m.ETag = emptyETag
	case !ok:
		m.ETag = opaqueETag(e)
	}
	if m.ContentType == "" && !e.IsDir {
		m.ContentType = mime.TypeByExtension(path.Ext(p))
	}
	if m.ContentType == "" {
		m.ContentType = "binary/octet-stream" // S3's own default
	}
	return m
}

func encodeMeta(m objectMeta) []byte {
	b, _ := json.Marshal(m)
	return b
}
