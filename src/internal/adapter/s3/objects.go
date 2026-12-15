package s3

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3api/middlewares"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// verified checks a body against the checksum its headers name, failing
// its last read if it differs. The gateway leaves that to the backend; a
// trailing checksum it checks itself, in the body it passes.
func verified(body io.Reader, sums map[utils.HashType]*string) (io.Reader, error) {
	if cr, ok := body.(middlewares.ChecksumReader); ok && cr.Algorithm() != "" {
		return body, nil
	}
	for ht, s := range sums {
		if s != nil && *s != "" {
			return utils.NewHashReader(body, *s, ht)
		}
	}
	return body, nil
}

// counted counts a body's bytes for the observer.
type counted struct {
	r io.Reader
	n adapter.ByteCounter
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(n)
	return n, err
}

// conditions are a write's If-Match and If-None-Match.
type conditions struct{ ifMatch, ifNoneMatch *string }

// stored is an object just put in place.
type stored struct {
	etag    string
	size    int64
	entry   vfs.Entry
	version string // its version id; "" if the bucket never kept versions
}

// write copies body into a new file in g's volume's upload area, with its
// MD5, and returns the file's name there. sums add the MD5 of each part
// for multipart ETags.
func (b *Backend) write(g adapter.Grant, body io.Reader) (name string, size int64, sum []byte, err error) {
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return "", 0, nil, toS3(err)
	}
	name = "put-" + newID()
	f, err := area.Create(sctx, name)
	if err != nil {
		return "", 0, nil, toS3(err)
	}
	h := md5.New()
	size, err = io.Copy(io.MultiWriter(f, h), body)
	if err != nil {
		f.Abort()
		area.Remove(sctx, name)
		return "", 0, nil, err
	}
	// Not a save: place saves the object once it is where it goes.
	if err := f.CloseUnsaved(sctx); err != nil {
		area.Remove(sctx, name)
		return "", 0, nil, toS3(err)
	}
	return name, size, h.Sum(nil), nil
}

// shared copies src into a new file of g's upload area by sharing its
// blocks, when src is in the same volume: nothing is read or uploaded
// (ADR-0062). ok is false when it cannot, and the bytes must be copied.
func (b *Backend) shared(g adapter.Grant, src *vfs.File) (name string, ok bool, err error) {
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return "", false, toS3(err)
	}
	name = "put-" + newID()
	f, err := area.Create(sctx, name)
	if err != nil {
		return "", false, toS3(err)
	}
	_, ok, err = f.Adopt(sctx, src)
	if err == nil && ok {
		err = f.CloseUnsaved(sctx) // place saves it
	} else {
		f.Abort()
	}
	if err != nil || !ok {
		area.Remove(sctx, name)
		return "", false, toS3(err)
	}
	return name, true, nil
}

// place puts a file of the upload area at p in g's share, with its
// metadata, once cond holds: the end of every write.
func (b *Backend) place(g adapter.Grant, name, p string, etag string, h headers, cond conditions) (stored, error) {
	return b.placeOr(g, name, p, etag, h, cond, false)
}

// placeOr is place, keeping the file where it is if it fails, with keep:
// a multipart upload's staging file, which a later try may complete.
func (b *Backend) placeOr(g adapter.Grant, name, p string, etag string, h headers, cond conditions, keep bool) (stored, error) {
	sctx, uctx := b.server(g), b.as(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return stored{}, toS3(err)
	}
	fail := func(err error) (stored, error) {
		if !keep {
			area.Remove(sctx, name)
		}
		return stored{}, err
	}
	if t := h.mtime(); !t.IsZero() {
		if err := area.Chtimes(sctx, name, t); err != nil {
			return fail(toS3(err))
		}
	}
	e, err := area.Stat(sctx, name)
	if err != nil {
		return fail(toS3(err))
	}
	// A bucket with versioning on gives the object an id; suspended, it is
	// the null version (ADR-0073).
	m, version := h.meta(etag, e), ""
	switch g.Versioning {
	case "Enabled":
		m.VersionID = newID()
		version = m.VersionID
	case "Suspended":
		version = nullVersion
	}
	if err := area.SetXattr(sctx, name, metaAttr, encodeMeta(m), vfs.XattrAny); err != nil {
		return fail(toS3(err))
	}
	if len(h.Tags) > 0 {
		if err := area.SetXattr(sctx, name, tagsAttr, encodeTags(h.Tags), vfs.XattrAny); err != nil {
			return fail(toS3(err))
		}
	}
	if err := b.retain(g, area, name, h); err != nil {
		return fail(err)
	}
	vp := g.Path(p)
	if dir := path.Dir(vp); dir != g.Path("/") {
		if err := g.Volume.MkdirAll(uctx, dir, 0o755); err != nil {
			return fail(toS3(err))
		}
	}
	unlock := b.paths.Lock(fmt.Sprint(g.Volume.ID()) + ":" + vp)
	if cond.ifMatch != nil || cond.ifNoneMatch != nil {
		cur, err := g.Volume.Stat(uctx, vp)
		exists := err == nil && !cur.IsDir
		tag := ""
		if exists {
			tag = describe(uctx, g.Volume, vp, cur).ETag
		}
		if err := backend.EvaluateObjectPutPreconditions(tag, cond.ifMatch, cond.ifNoneMatch, exists); err != nil {
			unlock()
			return fail(err)
		}
	}
	// The object replaced is kept first, in a bucket that keeps versions.
	var h0 history
	var kept string
	if g.Versioning != "" {
		if h0, err = b.history(g, vp); err == nil {
			kept, err = b.keep(g, h0, vp, g.Versioning == "Enabled")
		}
		if err != nil {
			unlock()
			return fail(err)
		}
	}
	// What replaces a file kept as a version may replace a retained one
	// (ADR-0074).
	pctx := uctx
	if kept != "" {
		pctx = vfs.WithVersionKept(uctx)
	}
	err = g.Volume.Place(pctx, name, vp, cond.ifNoneMatch != nil)
	if err != nil {
		b.undo(g, kept, vp)
	} else if g.Versioning == "Suspended" {
		b.dropNull(g, h0) // the new object is the null version
	}
	unlock()
	if errors.Is(err, fs.ErrExist) {
		return fail(s3err.GetPreconditionFailedErr(s3err.ConditionIfNoneMatch))
	}
	if err != nil {
		return fail(toS3(err))
	}
	// The object, its data and its name, is in the clouds before the
	// request returns (ADR-0067).
	if err := g.Volume.SaveFile(uctx, vp); err != nil {
		return stored{}, toS3(err)
	}
	return stored{etag: etag, size: e.Size, entry: e, version: version}, nil
}

// store writes body as the object at p.
func (b *Backend) store(g adapter.Grant, p string, body io.Reader, h headers, cond conditions) (stored, error) {
	name, _, sum, err := b.write(g, body)
	if err != nil {
		return stored{}, err
	}
	return b.place(g, name, p, `"`+hex.EncodeToString(sum)+`"`, h, cond)
}

// writable checks g may be written at p: never in snapshots.
func writable(g adapter.Grant, p string) error {
	if !g.Writable || adapter.InSnapshots(p) {
		return denied()
	}
	return nil
}

// PutObject implements backend.Backend.
func (b *Backend) PutObject(ctx context.Context, in s3response.PutObjectInput) (out s3response.PutObjectOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "put", err) }()
	p, folder, err := objectPath(str(in.Key))
	if err != nil {
		return out, err
	}
	if err := writable(g, p); err != nil {
		return out, err
	}
	h := headers{ContentType: str(in.ContentType), ContentEncoding: str(in.ContentEncoding), ContentDisposition: str(in.ContentDisposition),
		ContentLanguage: str(in.ContentLanguage), CacheControl: str(in.CacheControl), Expires: str(in.Expires), Meta: in.Metadata}
	if h.Tags, err = backend.ParseObjectTags(str(in.Tagging)); err != nil {
		return out, err
	}
	h = lockHeaders(h, in.ObjectLockMode, in.ObjectLockRetainUntilDate, in.ObjectLockLegalHoldStatus)
	if folder {
		if h.LockMode != "" || h.LockHold {
			return out, errFolderLock
		}
		return b.putFolder(g, p, in.Body, h)
	}
	body, err := verified(in.Body, map[utils.HashType]*string{utils.HashTypeCRC32: in.ChecksumCRC32, utils.HashTypeCRC32C: in.ChecksumCRC32C,
		utils.HashTypeCRC64NVME: in.ChecksumCRC64NVME, utils.HashTypeSha1: in.ChecksumSHA1, utils.HashTypeSha256: in.ChecksumSHA256})
	if err != nil {
		return out, err
	}
	c := &counted{r: body}
	s, err := b.store(g, p, c, h, conditions{in.IfMatch, in.IfNoneMatch})
	if n := c.n.Take(); n > 0 && err == nil && b.observe != nil {
		b.observe.ShareBytes(g.Share, Protocol, "in", n)
	}
	if err != nil {
		return out, err
	}
	return s3response.PutObjectOutput{ETag: s.etag, Size: ptr(s.size), VersionID: s.version}, nil
}

// putFolder makes the folder a key ending in "/" names: what S3 consoles
// make for "Create folder". It holds no data.
func (b *Backend) putFolder(g adapter.Grant, p string, body io.Reader, h headers) (s3response.PutObjectOutput, error) {
	if body != nil {
		if n, _ := io.Copy(io.Discard, io.LimitReader(body, 1)); n > 0 {
			return s3response.PutObjectOutput{}, s3err.GetAPIError(s3err.ErrDirectoryObjectContainsData)
		}
	}
	vp := g.Path(p)
	if err := g.Volume.MkdirAll(b.as(g), vp, 0o755); err != nil {
		return s3response.PutObjectOutput{}, toS3(err)
	}
	e, err := g.Volume.Stat(b.as(g), vp)
	if err != nil {
		return s3response.PutObjectOutput{}, toS3(err)
	}
	// Marked as made over S3, so listings show it as an object too.
	g.Volume.SetXattr(b.server(g), vp, metaAttr, encodeMeta(h.meta(emptyETag, e)), vfs.XattrAny)
	if len(h.Tags) > 0 {
		if err := g.Volume.SetXattr(b.server(g), vp, tagsAttr, encodeTags(h.Tags), vfs.XattrAny); err != nil {
			return s3response.PutObjectOutput{}, toS3(err)
		}
	}
	return s3response.PutObjectOutput{ETag: emptyETag, Size: ptr(int64(0))}, nil
}

// object is an object to read: its share (a snapshot's, read-only, for
// keys in the snapshots folder), its path in the volume, and its entry,
// symbolic links followed within the share.
type object struct {
	g     adapter.Grant
	vol   *vfs.Volume // g's, or its versions area for a kept version
	vpath string
	entry vfs.Entry
	meta  objectMeta
	// version is its version id: "" for the current object of a bucket
	// that never kept versions.
	version string
}

// find looks up the object a key names.
func (b *Backend) find(ctx context.Context, g adapter.Grant, key string) (object, error) {
	p, folder, err := objectPath(key)
	if err != nil {
		return object{}, err
	}
	r, err := g.Route(b.as(g), p)
	if err != nil || r.Place != adapter.Live && r.Place != adapter.InSnapshot {
		return object{}, s3err.GetAPIError(s3err.ErrNoSuchKey)
	}
	rg := r.Grant
	uctx := b.as(rg)
	vp, err := rg.Volume.Resolve(uctx, rg.Root, r.Path, true)
	if err != nil {
		return object{}, missing(err)
	}
	e, err := rg.Volume.Stat(uctx, vp)
	if err != nil {
		return object{}, missing(err)
	}
	if e.IsDir != folder {
		return object{}, s3err.GetAPIError(s3err.ErrNoSuchKey)
	}
	if e.IsDir {
		e.Size = 0 // a folder is an object of no data
	}
	m := describe(uctx, rg.Volume, vp, e)
	return object{g: rg, vol: rg.Volume, vpath: vp, entry: e, meta: m, version: versionOf(rg, m)}, nil
}

// missing is a lookup's error for a read: a path through a file, or links
// that lead nowhere, name nothing there is.
func missing(err error) error {
	if errors.Is(err, vfs.ErrNotDir) || errors.Is(err, vfs.ErrLoop) || errors.Is(err, vfs.ErrSymlink) {
		return s3err.GetAPIError(s3err.ErrNoSuchKey)
	}
	return toS3(err)
}

// HeadObject implements backend.Backend.
func (b *Backend) HeadObject(ctx context.Context, in *s3.HeadObjectInput) (out *s3.HeadObjectOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return nil, err
	}
	defer func() { b.report(g.Share, "head", err) }()
	o, err := b.findVersion(ctx, g, str(in.Key), str(in.VersionId))
	if err != nil {
		if id, at, ok := b.markerOf(g, str(in.Key), str(in.VersionId), err); ok {
			return &s3.HeadObjectOutput{DeleteMarker: ptr(true), LastModified: ptr(at), VersionId: ptr(id)}, err
		}
		return nil, err
	}
	m, e := o.meta, o.entry
	out = &s3.HeadObjectOutput{ContentLength: ptr(e.Size), ETag: ptr(m.ETag), LastModified: ptr(e.ModTime), Metadata: m.Meta,
		ContentType: ptr(m.ContentType), ContentEncoding: nonEmpty(m.ContentEncoding), ContentDisposition: nonEmpty(m.ContentDisposition),
		ContentLanguage: nonEmpty(m.ContentLanguage), CacheControl: nonEmpty(m.CacheControl), ExpiresString: nonEmpty(m.Expires),
		AcceptRanges: ptr("bytes"), StorageClass: types.StorageClassStandard, VersionId: nonEmpty(o.version)}
	out.ObjectLockMode, out.ObjectLockRetainUntilDate, out.ObjectLockLegalHoldStatus = lockAnswer(e.Retention)
	cond := backend.PreConditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch, IfModSince: in.IfModifiedSince, IfUnmodeSince: in.IfUnmodifiedSince}
	if err := backend.EvaluatePreconditions(m.ETag, e.ModTime, cond); err != nil {
		return out, err
	}
	if rng := str(in.Range); rng != "" {
		start, length, partial, err := backend.ParseObjectRange(e.Size, rng)
		if err != nil {
			return nil, err
		}
		if partial {
			out.ContentLength = ptr(length)
			out.ContentRange = ptr(fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, e.Size))
		}
	}
	return out, nil
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// GetObject implements backend.Backend. The data is read as the client
// takes it, not first into memory.
func (b *Backend) GetObject(ctx context.Context, in *s3.GetObjectInput) (out *s3.GetObjectOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return nil, err
	}
	defer func() { b.report(g.Share, "get", err) }()
	o, err := b.findVersion(ctx, g, str(in.Key), str(in.VersionId))
	if err != nil {
		if id, at, ok := b.markerOf(g, str(in.Key), str(in.VersionId), err); ok {
			return &s3.GetObjectOutput{DeleteMarker: ptr(true), LastModified: ptr(at), VersionId: ptr(id)}, err
		}
		return nil, err
	}
	m, e := o.meta, o.entry
	out = &s3.GetObjectOutput{ETag: ptr(m.ETag), LastModified: ptr(e.ModTime), Metadata: m.Meta,
		ContentType: ptr(m.ContentType), ContentEncoding: nonEmpty(m.ContentEncoding), ContentDisposition: nonEmpty(m.ContentDisposition),
		ContentLanguage: nonEmpty(m.ContentLanguage), CacheControl: nonEmpty(m.CacheControl), ExpiresString: nonEmpty(m.Expires),
		AcceptRanges: ptr("bytes"), StorageClass: types.StorageClassStandard, VersionId: nonEmpty(o.version)}
	out.ObjectLockMode, out.ObjectLockRetainUntilDate, out.ObjectLockLegalHoldStatus = lockAnswer(e.Retention)
	cond := backend.PreConditions{IfMatch: in.IfMatch, IfNoneMatch: in.IfNoneMatch, IfModSince: in.IfModifiedSince, IfUnmodeSince: in.IfUnmodifiedSince}
	if err := backend.EvaluatePreconditions(m.ETag, e.ModTime, cond); err != nil {
		return out, err
	}
	start, length, partial, err := backend.ParseObjectRange(e.Size, str(in.Range))
	if err != nil {
		return nil, err
	}
	out.ContentLength = ptr(length)
	if partial {
		out.ContentRange = ptr(fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, e.Size))
	}
	if e.IsDir {
		out.ContentLength = ptr(int64(0))
		out.Body = io.NopCloser(io.LimitReader(nil, 0))
		return out, nil
	}
	uctx := b.as(o.g)
	if n := len(readTags(uctx, o.vol, o.vpath)); n > 0 {
		out.TagCount = ptr(int32(n))
	}
	if length > 0 {
		if err := o.vol.CheckLocks(uctx, e.ID, start, start+length-1, false); err != nil {
			return nil, toS3(err)
		}
	}
	f, err := o.vol.OpenFile(uctx, o.vpath, os.O_RDONLY, 0)
	if err != nil {
		return nil, toS3(err)
	}
	out.Body = &reader{f: f, ctx: uctx, off: start, end: start + length, done: func(n int64) {
		if n > 0 && b.observe != nil {
			b.observe.ShareBytes(g.Share, Protocol, "out", n)
		}
	}}
	return out, nil
}

// reader is an object's bytes from off to end, read as asked.
type reader struct {
	f        *vfs.File
	ctx      context.Context
	off, end int64
	n        int64
	done     func(n int64)
}

func (r *reader) Read(p []byte) (int, error) {
	if r.off >= r.end {
		return 0, io.EOF
	}
	if rest := r.end - r.off; int64(len(p)) > rest {
		p = p[:rest]
	}
	n, err := r.f.ReadAtContext(r.ctx, p, r.off)
	r.off += int64(n)
	r.n += int64(n)
	if errors.Is(err, io.EOF) && r.off < r.end {
		err = io.ErrUnexpectedEOF // the file shrank meanwhile
	} else if errors.Is(err, io.EOF) {
		err = nil
	}
	return n, toS3(err)
}

func (r *reader) Close() error {
	if r.done != nil {
		r.done(r.n)
		r.done = nil
	}
	return r.f.Close()
}

// DeleteObject implements backend.Backend. Deleting what is not there
// succeeds, as in S3; folders the delete leaves empty go too, as S3
// clients expect prefixes to vanish, but not one made over S3 itself. In
// a bucket that keeps versions, the object is kept and a delete marker
// added; a version id deletes that version for good (ADR-0073).
func (b *Backend) DeleteObject(ctx context.Context, in *s3.DeleteObjectInput) (out *s3.DeleteObjectOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return nil, err
	}
	defer func() { b.report(g.Share, "delete", err) }()
	var d deleted
	if id := str(in.VersionId); id != "" {
		d, err = b.deleteVersion(g, str(in.Key), id)
	} else {
		d, err = b.delete(g, str(in.Key), in.IfMatch)
	}
	if err != nil {
		return nil, err
	}
	out = &s3.DeleteObjectOutput{VersionId: nonEmpty(d.version)}
	if d.marker {
		out.DeleteMarker = ptr(true)
	}
	return out, nil
}

func (b *Backend) delete(g adapter.Grant, key string, ifMatch *string) (deleted, error) {
	p, folder, err := objectPath(key)
	if err != nil {
		return deleted{}, err
	}
	if err := writable(g, p); err != nil {
		return deleted{}, err
	}
	uctx, vp := b.as(g), g.Path(p)
	unlock := b.paths.Lock(fmt.Sprint(g.Volume.ID()) + ":" + vp)
	defer unlock()
	if g.Versioning != "" && !folder {
		return b.deleteKept(g, p, vp, ifMatch)
	}
	e, err := g.Volume.Stat(uctx, vp)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir) || err == nil && e.IsDir != folder {
		return deleted{}, nil
	}
	if err != nil {
		return deleted{}, toS3(err)
	}
	if ifMatch != nil {
		if err := backend.EvaluateObjectPutPreconditions(describe(uctx, g.Volume, vp, e).ETag, ifMatch, nil, true); err != nil {
			return deleted{}, err
		}
	}
	if err := g.Volume.Remove(uctx, vp); err != nil {
		if errors.Is(err, vfs.ErrNotEmpty) {
			return deleted{}, s3err.GetAPIError(s3err.ErrDirectoryNotEmpty)
		}
		return deleted{}, toS3(err)
	}
	b.prune(g, path.Dir(p))
	return deleted{}, nil
}

// prune removes the folders a delete left empty, from p up to the share's
// top, stopping at the first that holds anything or that S3 made.
func (b *Backend) prune(g adapter.Grant, p string) {
	uctx := b.as(g)
	for ; p != "/" && p != "."; p = path.Dir(p) {
		vp := g.Path(p)
		e, err := g.Volume.Stat(uctx, vp)
		if err != nil || !e.IsDir {
			return
		}
		if _, ok := readMeta(uctx, g.Volume, vp, e); ok {
			return // a folder made over S3 stays until deleted
		}
		if g.Volume.Remove(uctx, vp) != nil {
			return // not empty, or not ours to delete
		}
	}
}

// DeleteObjects implements backend.Backend: each key on its own.
func (b *Backend) DeleteObjects(ctx context.Context, in *s3.DeleteObjectsInput) (s3response.DeleteResult, error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return s3response.DeleteResult{}, err
	}
	var out s3response.DeleteResult
	if in.Delete == nil {
		return out, nil
	}
	for _, o := range in.Delete.Objects {
		key := str(o.Key)
		var d deleted
		var err error
		if id := str(o.VersionId); id != "" {
			d, err = b.deleteVersion(g, key, id)
		} else {
			d, err = b.delete(g, key, o.ETag)
		}
		b.report(g.Share, "delete", err)
		var ae s3err.APIError
		switch {
		case err == nil && d.marker:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: ptr(key), VersionId: o.VersionId,
				DeleteMarker: ptr(true), DeleteMarkerVersionId: ptr(d.version)})
		case err == nil:
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: ptr(key), VersionId: o.VersionId})
		case errors.As(err, &ae):
			out.Error = append(out.Error, types.Error{Key: ptr(key), Code: ptr(ae.Code), Message: ptr(ae.Description)})
		default:
			out.Error = append(out.Error, types.Error{Key: ptr(key), Code: ptr("InternalError"), Message: ptr(err.Error())})
		}
	}
	return out, nil
}

// source is a copy's source object, which the caller must be able to read.
func (b *Backend) source(ctx context.Context, copySource string) (object, error) {
	bucket, key, version, err := backend.ParseCopySource(copySource)
	if err != nil {
		return object{}, err
	}
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return object{}, err
	}
	o, err := b.findVersion(ctx, g, key, version)
	if err == nil && o.entry.IsDir {
		err = s3err.GetAPIError(s3err.ErrNoSuchKey)
	}
	return o, err
}

// CopyObject implements backend.Backend. Within a volume the copy shares
// the source's blocks, keeping its ETag (ADR-0062); between volumes the
// data is copied through.
func (b *Backend) CopyObject(ctx context.Context, in s3response.CopyObjectInput) (out s3response.CopyObjectOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "copy", err) }()
	p, folder, err := objectPath(str(in.Key))
	if err != nil {
		return out, err
	}
	if folder {
		return out, errKeyName
	}
	if err := writable(g, p); err != nil {
		return out, err
	}
	src, err := b.source(ctx, str(in.CopySource))
	if err != nil {
		return out, err
	}
	cond := backend.PreConditions{IfMatch: in.CopySourceIfMatch, IfNoneMatch: in.CopySourceIfNoneMatch,
		IfModSince: in.CopySourceIfModifiedSince, IfUnmodeSince: in.CopySourceIfUnmodifiedSince}
	if err := backend.EvaluateCopySourcePreconditions(src.meta.ETag, src.entry.ModTime, cond); err != nil {
		return out, err
	}
	h := src.meta.headers()
	if in.MetadataDirective == types.MetadataDirectiveReplace {
		h = headers{ContentType: str(in.ContentType), ContentEncoding: str(in.ContentEncoding), ContentDisposition: str(in.ContentDisposition),
			ContentLanguage: str(in.ContentLanguage), CacheControl: str(in.CacheControl), Expires: str(in.Expires), Meta: in.Metadata}
	}
	sctx := b.as(src.g)
	// The tags are the source's unless the request replaces them (ADR-0072).
	if in.TaggingDirective == types.TaggingDirectiveReplace {
		if h.Tags, err = backend.ParseObjectTags(str(in.Tagging)); err != nil {
			return out, err
		}
	} else {
		h.Tags = readTags(sctx, src.vol, src.vpath)
	}
	// A copy is retained as asked, or as its bucket would, never as its
	// source is.
	h = lockHeaders(h, in.ObjectLockMode, in.ObjectLockRetainUntilDate, in.ObjectLockLegalHoldStatus)
	if err := src.vol.CheckLocks(sctx, src.entry.ID, 0, src.entry.Size-1, false); err != nil && src.entry.Size > 0 {
		return out, toS3(err)
	}
	f, err := src.vol.OpenFile(sctx, src.vpath, os.O_RDONLY, 0)
	if err != nil {
		return out, toS3(err)
	}
	defer f.Close()
	onto := conditions{in.IfMatch, in.IfNoneMatch}
	name, ok, err := b.shared(g, f)
	if err != nil {
		return out, err
	}
	var s stored
	if ok {
		s, err = b.place(g, name, p, src.meta.ETag, h, onto)
	} else {
		s, err = b.store(g, p, &reader{f: f, ctx: sctx, end: src.entry.Size}, h, onto)
	}
	if err != nil {
		return out, err
	}
	return s3response.CopyObjectOutput{CopyObjectResult: &s3response.CopyObjectResult{ETag: ptr(s.etag), LastModified: ptr(s.entry.ModTime)},
		VersionId: nonEmpty(s.version), CopySourceVersionId: nonEmpty(src.version)}, nil
}
