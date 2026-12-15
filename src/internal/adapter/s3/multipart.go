package s3

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Multipart uploads live in the volume's upload area, a folder each
// ("mp-" and the upload id), holding the upload's record and its parts. So
// they survive a restart and are encrypted like everything else. Parts of
// the upload's common size are written in place in one staging file, which
// Complete puts in place (staging.go, ADR-0035); other parts are files of
// their own, which Complete copies: each file has a key of its own, and
// every encrypted frame is bound to its place in the file (Layer 2), so
// files cannot be joined without copying.

// maxParts is S3's limit on a multipart upload's parts.
const maxParts = 10000

// uploadRecord is a multipart upload: where it will land, and how.
type uploadRecord struct {
	Share   int64     `json:"share"` // the share's id: a share made again is another bucket
	Key     string    `json:"key"`
	User    string    `json:"user"`
	Created time.Time `json:"created"`
	Headers headers   `json:"headers"`
	// PartSize is the size parts are staged at (ADR-0035); 0 until a part
	// fixes it.
	PartSize int64 `json:"part_size,omitempty"`
}

var uploadIDs = regexp.MustCompile(`^[0-9a-f]{32}$`)

func uploadDir(id string) string         { return "mp-" + id }
func partName(id string, n int32) string { return fmt.Sprintf("%s/part-%05d", uploadDir(id), n) }

// ValidateUploadID implements backend.Backend.
func (b *Backend) ValidateUploadID(id string) error {
	if !uploadIDs.MatchString(id) {
		return s3err.GetAPIError(s3err.ErrNoSuchUpload)
	}
	return nil
}

// upload finds an upload of the share for key.
func (b *Backend) upload(g adapter.Grant, id, key string) (*vfs.Volume, uploadRecord, error) {
	var rec uploadRecord
	if err := b.ValidateUploadID(id); err != nil {
		return nil, rec, err
	}
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return nil, rec, toS3(err)
	}
	data, err := area.ReadFile(sctx, uploadDir(id)+"/upload.json")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, rec, s3err.GetAPIError(s3err.ErrNoSuchUpload)
	}
	if err != nil {
		return nil, rec, toS3(err)
	}
	if json.Unmarshal(data, &rec) != nil || rec.Share != g.ID || rec.Key != key {
		return nil, rec, s3err.GetAPIError(s3err.ErrNoSuchUpload)
	}
	return area, rec, nil
}

// CreateMultipartUpload implements backend.Backend.
func (b *Backend) CreateMultipartUpload(ctx context.Context, in s3response.CreateMultipartUploadInput) (out s3response.InitiateMultipartUploadResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	key := str(in.Key)
	p, folder, err := objectPath(key)
	if err == nil && folder {
		err = errKeyName
	}
	if err != nil {
		return out, err
	}
	if err := writable(g, p); err != nil {
		return out, err
	}
	_, user, err := b.caller(ctx)
	if err != nil {
		return out, err
	}
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return out, toS3(err)
	}
	tags, err := backend.ParseObjectTags(str(in.Tagging))
	if err != nil {
		return out, err
	}
	id := newID()
	rec := uploadRecord{Share: g.ID, Key: key, User: user, Created: time.Now().UTC(),
		Headers: headers{ContentType: str(in.ContentType), ContentEncoding: str(in.ContentEncoding), ContentDisposition: str(in.ContentDisposition),
			ContentLanguage: str(in.ContentLanguage), CacheControl: str(in.CacheControl), Expires: str(in.Expires), Meta: in.Metadata, Tags: tags}}
	// The retention and legal hold asked for go on the object at the end.
	rec.Headers = lockHeaders(rec.Headers, in.ObjectLockMode, in.ObjectLockRetainUntilDate, in.ObjectLockLegalHoldStatus)
	data, _ := json.Marshal(rec)
	if err := area.Mkdir(sctx, uploadDir(id), 0o700); err != nil {
		return out, toS3(err)
	}
	if err := area.WriteFile(sctx, uploadDir(id)+"/upload.json", data, 0o600); err != nil {
		area.RemoveAll(sctx, uploadDir(id))
		return out, toS3(err)
	}
	return s3response.InitiateMultipartUploadResult{Bucket: g.Share, Key: key, UploadId: id}, nil
}

// savePart writes a part of size bytes (-1 if unknown) from body: into the
// upload's staging file if it is of the upload's part size (staging.go);
// otherwise to a name of its own, then over the part's, so a part sent
// again replaces the first whole.
func (b *Backend) savePart(g adapter.Grant, area *vfs.Volume, rec uploadRecord, id string, n int32, body io.Reader, size int64) (objectMeta, error) {
	if n < 1 || n > maxParts {
		return objectMeta{}, s3err.GetAPIError(s3err.ErrInvalidPartNumberRange)
	}
	if m, ok, err := b.stagePart(g, area, rec, id, n, body, size); ok {
		return m, err
	}
	sctx := b.server(g)
	tmp := partName(id, n) + "." + newID()
	f, err := area.Create(sctx, tmp)
	if err != nil {
		return objectMeta{}, toS3(err)
	}
	h := md5.New()
	size, err = io.Copy(io.MultiWriter(f, h), body)
	if err != nil {
		f.Abort()
		area.Remove(sctx, tmp)
		return objectMeta{}, err
	}
	if err := f.Close(); err != nil {
		area.Remove(sctx, tmp)
		return objectMeta{}, toS3(err)
	}
	m := objectMeta{ETag: `"` + hex.EncodeToString(h.Sum(nil)) + `"`, Size: size}
	if err := area.SetXattr(sctx, tmp, metaAttr, encodeMeta(m), vfs.XattrAny); err != nil {
		area.Remove(sctx, tmp)
		return objectMeta{}, toS3(err)
	}
	if err := area.Rename(sctx, tmp, partName(id, n)); err != nil {
		area.Remove(sctx, tmp)
		return objectMeta{}, toS3(err)
	}
	return m, nil
}

// UploadPart implements backend.Backend.
func (b *Backend) UploadPart(ctx context.Context, in *s3.UploadPartInput) (out *s3.UploadPartOutput, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return nil, err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	if !g.Writable {
		return nil, denied()
	}
	area, rec, err := b.upload(g, str(in.UploadId), str(in.Key))
	if err != nil {
		return nil, err
	}
	body, err := verified(in.Body, map[utils.HashType]*string{utils.HashTypeCRC32: in.ChecksumCRC32, utils.HashTypeCRC32C: in.ChecksumCRC32C,
		utils.HashTypeCRC64NVME: in.ChecksumCRC64NVME, utils.HashTypeSha1: in.ChecksumSHA1, utils.HashTypeSha256: in.ChecksumSHA256})
	if err != nil {
		return nil, err
	}
	size := int64(-1)
	if in.ContentLength != nil {
		size = *in.ContentLength
	}
	c := &counted{r: body}
	m, err := b.savePart(g, area, rec, str(in.UploadId), deref(in.PartNumber), c, size)
	if n := c.n.Take(); n > 0 && err == nil && b.observe != nil {
		b.observe.ShareBytes(g.Share, Protocol, "in", n)
	}
	if err != nil {
		return nil, err
	}
	return &s3.UploadPartOutput{ETag: ptr(m.ETag)}, nil
}

func deref(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

// UploadPartCopy implements backend.Backend: a part from another object.
func (b *Backend) UploadPartCopy(ctx context.Context, in *s3.UploadPartCopyInput) (out s3response.CopyPartResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	if !g.Writable {
		return out, denied()
	}
	area, rec, err := b.upload(g, str(in.UploadId), str(in.Key))
	if err != nil {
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
	start, length, err := backend.ParseCopySourceRange(src.entry.Size, str(in.CopySourceRange))
	if err != nil {
		return out, err
	}
	sctx := b.as(src.g)
	if length > 0 {
		if err := src.vol.CheckLocks(sctx, src.entry.ID, start, start+length-1, false); err != nil {
			return out, toS3(err)
		}
	}
	f, err := src.vol.OpenFile(sctx, src.vpath, os.O_RDONLY, 0)
	if err != nil {
		return out, toS3(err)
	}
	defer f.Close()
	m, err := b.savePart(g, area, rec, str(in.UploadId), deref(in.PartNumber), &reader{f: f, ctx: sctx, off: start, end: start + length}, length)
	if err != nil {
		return out, err
	}
	return s3response.CopyPartResult{LastModified: time.Now().UTC(), ETag: ptr(m.ETag)}, nil
}

// part is a stored part.
type part struct {
	n    int32
	meta objectMeta
	mod  time.Time
}

// parts lists an upload's parts by number.
func (b *Backend) parts(g adapter.Grant, area *vfs.Volume, id string) ([]part, error) {
	sctx := b.server(g)
	es, err := area.List(sctx, uploadDir(id))
	if err != nil {
		return nil, toS3(err)
	}
	var out []part
	for _, e := range es {
		num, ok := strings.CutPrefix(e.Name, "part-")
		if !ok || strings.Contains(num, ".") {
			continue // the record, or a part being written
		}
		n, err := strconv.Atoi(num)
		if err != nil {
			continue
		}
		raw, err := area.GetXattr(sctx, uploadDir(id)+"/"+e.Name, metaAttr)
		var m objectMeta
		if err != nil || json.Unmarshal(raw, &m) != nil {
			continue
		}
		out = append(out, part{n: int32(n), meta: m, mod: e.ModTime})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].n < out[j].n })
	return out, nil
}

// ListParts implements backend.Backend.
func (b *Backend) ListParts(ctx context.Context, in *s3.ListPartsInput) (out s3response.ListPartsResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	area, _, err := b.upload(g, str(in.UploadId), str(in.Key))
	if err != nil {
		return out, err
	}
	all, err := b.parts(g, area, str(in.UploadId))
	if err != nil {
		return out, err
	}
	marker, _ := strconv.Atoi(str(in.PartNumberMarker))
	max := int(maxKeys(in.MaxParts))
	out = s3response.ListPartsResult{Bucket: g.Share, Key: str(in.Key), UploadID: str(in.UploadId), PartNumberMarker: marker,
		MaxParts: max, StorageClass: types.StorageClassStandard}
	for _, p := range all {
		if int(p.n) <= marker {
			continue
		}
		if len(out.Parts) == max {
			out.IsTruncated = true
			break
		}
		out.Parts = append(out.Parts, s3response.Part{PartNumber: int(p.n), LastModified: p.mod, ETag: p.meta.ETag, Size: p.meta.Size})
		out.NextPartNumberMarker = int(p.n)
	}
	return out, nil
}

// sameETag compares ETags with or without their quotes.
func sameETag(a, b string) bool { return strings.Trim(a, `"`) == strings.Trim(b, `"`) }

// CompleteMultipartUpload implements backend.Backend: the parts asked for,
// in order, copied into one file and put in place.
func (b *Backend) CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput) (out s3response.CompleteMultipartUploadResult, version string, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, "", err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	id, key := str(in.UploadId), str(in.Key)
	p, _, err := objectPath(key)
	if err != nil {
		return out, "", err
	}
	if err := writable(g, p); err != nil {
		return out, "", err
	}
	area, rec, err := b.upload(g, id, key)
	if err != nil {
		return out, "", err
	}
	have, err := b.parts(g, area, id)
	if err != nil {
		return out, "", err
	}
	byNum := map[int32]part{}
	for _, p := range have {
		byNum[p.n] = p
	}
	var asked []types.CompletedPart
	if in.MultipartUpload != nil {
		asked = in.MultipartUpload.Parts
	}
	if len(asked) == 0 {
		return out, "", s3err.GetAPIError(s3err.ErrMalformedXML)
	}
	var last int32
	for _, a := range asked {
		if a.PartNumber == nil || a.ETag == nil {
			return out, "", s3err.GetAPIError(s3err.ErrMalformedXML)
		}
		if *a.PartNumber <= last {
			return out, "", s3err.GetAPIError(s3err.ErrInvalidPartOrder)
		}
		last = *a.PartNumber
	}
	sums := md5.New()
	for i, a := range asked {
		n := *a.PartNumber
		have, ok := byNum[n]
		if !ok || !sameETag(have.meta.ETag, *a.ETag) {
			return out, "", s3err.GetInvalidPartErr(id, n, *a.ETag)
		}
		if i < len(asked)-1 && have.meta.Size < backend.MinPartSize {
			return out, "", s3err.GetEntityTooSmallErr(have.meta.Size, backend.MinPartSize)
		}
		raw, err := hex.DecodeString(strings.Trim(have.meta.ETag, `"`))
		if err != nil {
			return out, "", s3err.GetInvalidPartErr(id, n, *a.ETag)
		}
		sums.Write(raw)
	}
	// Join the parts, in the order asked.
	sctx := b.server(g)
	// Parts still arriving end first; the staging file is closed, its
	// blocks stored.
	if err := b.finishStage(sctx, id, false); err != nil {
		return out, "", toS3(err)
	}
	etag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(sums.Sum(nil)), len(asked))
	cond := conditions{in.IfMatch, in.IfNoneMatch}
	var s stored
	if inPlace(asked, byNum, rec.PartSize) {
		s, err = b.completeInPlace(g, area, rec, id, p, etag, asked, byNum, cond)
	} else {
		s, err = b.completeByCopy(g, area, rec, id, p, etag, asked, byNum, cond)
	}
	if err != nil {
		return out, "", err
	}
	area.RemoveAll(sctx, uploadDir(id))
	return s3response.CompleteMultipartUploadResult{Bucket: ptr(g.Share), Key: ptr(key), ETag: ptr(s.etag)}, s.version, nil
}

// inPlace reports whether the parts asked for are the staging file as it
// stands (ADR-0035): parts 1 to n in order, every one staged but perhaps
// the last.
func inPlace(asked []types.CompletedPart, byNum map[int32]part, size int64) bool {
	if size <= 0 {
		return false
	}
	for i, a := range asked {
		if *a.PartNumber != int32(i+1) || i < len(asked)-1 && !byNum[*a.PartNumber].meta.Staged {
			return false
		}
	}
	return true
}

// completeInPlace makes the staging file the object: the last part
// appended if it is a file of its own, the rest cut off, and the file put
// in place. No part is copied but the last.
func (b *Backend) completeInPlace(g adapter.Grant, area *vfs.Volume, rec uploadRecord, id, p, etag string,
	asked []types.CompletedPart, byNum map[int32]part, cond conditions) (stored, error) {
	sctx := b.server(g)
	n := int32(len(asked))
	last := byNum[n]
	off := int64(n-1) * rec.PartSize
	f, err := area.OpenFile(vfs.WithSmallBlocks(sctx), stageName(id), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return stored{}, toS3(err)
	}
	if !last.meta.Staged {
		src, err := area.Open(sctx, partName(id, n))
		if err == nil {
			_, err = io.Copy(&atWriter{f: f, ctx: sctx, off: off}, src)
			src.Close()
		}
		if err != nil {
			f.Abort()
			return stored{}, toS3(err)
		}
	}
	if err := f.Truncate(off + last.meta.Size); err != nil {
		f.Abort()
		return stored{}, toS3(err)
	}
	if err := f.CloseUnsaved(sctx); err != nil { // placeOr saves it
		return stored{}, toS3(err)
	}
	return b.placeOr(g, stageName(id), p, etag, rec.Headers, cond, true)
}

// completeByCopy writes the parts asked for, in order, into a new file and
// puts it in place: each file has a key of its own, and every encrypted
// frame is bound to its place in the file (Layer 2), so parts elsewhere
// cannot be joined without copying. Staged parts are read from the staging
// file.
func (b *Backend) completeByCopy(g adapter.Grant, area *vfs.Volume, rec uploadRecord, id, p, etag string,
	asked []types.CompletedPart, byNum map[int32]part, cond conditions) (stored, error) {
	sctx := b.server(g)
	readers := make([]io.Reader, 0, len(asked))
	var files []*vfs.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	var staged *vfs.File
	for _, a := range asked {
		pt := byNum[*a.PartNumber]
		if pt.meta.Staged {
			if staged == nil {
				f, err := area.Open(sctx, stageName(id))
				if err != nil {
					return stored{}, toS3(err)
				}
				staged = f
				files = append(files, f)
			}
			readers = append(readers, io.NewSectionReader(staged, int64(pt.n-1)*rec.PartSize, pt.meta.Size))
			continue
		}
		f, err := area.Open(sctx, partName(id, *a.PartNumber))
		if err != nil {
			return stored{}, toS3(err)
		}
		files = append(files, f)
		readers = append(readers, f)
	}
	name, _, _, err := b.write(g, io.MultiReader(readers...))
	if err != nil {
		return stored{}, err
	}
	return b.place(g, name, p, etag, rec.Headers, cond)
}

// AbortMultipartUpload implements backend.Backend.
func (b *Backend) AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput) (err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	if !g.Writable {
		return denied()
	}
	area, _, err := b.upload(g, str(in.UploadId), str(in.Key))
	if err != nil {
		return err
	}
	b.finishStage(b.server(g), str(in.UploadId), true)
	return toS3(area.RemoveAll(b.server(g), uploadDir(str(in.UploadId))))
}

// ListMultipartUploads implements backend.Backend: the share's uploads
// under way, by key and id.
func (b *Backend) ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput) (out s3response.ListMultipartUploadsResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "multipart", err) }()
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return out, toS3(err)
	}
	es, err := area.List(sctx, "/")
	if err != nil {
		return out, toS3(err)
	}
	prefix, keyMarker, idMarker := str(in.Prefix), str(in.KeyMarker), str(in.UploadIdMarker)
	var all []s3response.Upload
	for _, e := range es {
		id, ok := strings.CutPrefix(e.Name, "mp-")
		if !ok || !e.IsDir {
			continue
		}
		data, err := area.ReadFile(sctx, e.Name+"/upload.json")
		var rec uploadRecord
		if err != nil || json.Unmarshal(data, &rec) != nil || rec.Share != g.ID || !strings.HasPrefix(rec.Key, prefix) {
			continue
		}
		if rec.Key < keyMarker || rec.Key == keyMarker && (idMarker == "" || id <= idMarker) {
			continue
		}
		all = append(all, s3response.Upload{Key: rec.Key, UploadID: id, Initiated: rec.Created, StorageClass: types.StorageClassStandard})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Key != all[j].Key {
			return all[i].Key < all[j].Key
		}
		return all[i].UploadID < all[j].UploadID
	})
	max := int(maxKeys(in.MaxUploads))
	out = s3response.ListMultipartUploadsResult{Bucket: g.Share, Prefix: prefix, KeyMarker: keyMarker, UploadIDMarker: idMarker, MaxUploads: max}
	if len(all) > max {
		all, out.IsTruncated = all[:max], true
		out.NextKeyMarker, out.NextUploadIDMarker = all[max-1].Key, all[max-1].UploadID
	}
	out.Uploads = all
	return out, nil
}
