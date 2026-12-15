package s3

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// S3 versioning (ADR-0073). A bucket that keeps versions keeps, for each
// object an S3 write replaces or deletes, the object it replaced, in its
// volume's versions area, in the folder vfs.VersionsOf gives for the
// object's path in the volume. An entry's name there is its place in the
// order (newest first), a letter -- "v" for a version, "m" for a delete
// marker -- and its version id. The current object's id is in its
// metadata while that is its content's: a file written or changed over
// another protocol is the null version.

// nullVersion is the id of the version no versioned write made.
const nullVersion = "null"

// kept is an entry of an object's versions folder.
type kept struct {
	name   string // in the folder
	marker bool
	id     string
}

// keptName names a new entry of an object's versions folder.
func keptName(order int64, marker bool, id string) string {
	kind := "v"
	if marker {
		kind = "m"
	}
	return fmt.Sprintf("%016x%s%s", uint64(math.MaxInt64-order), kind, id)
}

func parseKept(name string) (kept, bool) {
	if len(name) < 18 || name[16] != 'v' && name[16] != 'm' {
		return kept{}, false
	}
	if _, err := strconv.ParseUint(name[:16], 16, 64); err != nil {
		return kept{}, false
	}
	return kept{name: name, marker: name[16] == 'm', id: name[17:]}, true
}

// order is a new entry's place: after every earlier one.
func (b *Backend) order() int64 {
	b.vmu.Lock()
	defer b.vmu.Unlock()
	n := time.Now().UnixNano()
	if n <= b.lastOrder {
		n = b.lastOrder + 1
	}
	b.lastOrder = n
	return n
}

// history is what an object at vp, a path in the volume, has: the file
// there now, if it is one, and its kept versions and delete markers,
// newest first.
type history struct {
	area    *vfs.Volume // nil if the volume never kept a version
	dir     string      // the versions folder
	current *vfs.Entry
	id      string // current's version id
	kept    []kept
}

func (b *Backend) history(g adapter.Grant, vp string) (history, error) {
	sys := b.server(g)
	h := history{dir: vfs.VersionsOf(vp)}
	if e, err := g.Volume.Stat(sys, vp); err == nil && !e.IsDir && !e.IsLink() {
		h.current, h.id = &e, currentVersion(sys, g.Volume, vp, e)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, vfs.ErrNotDir) {
		return h, toS3(err)
	}
	area, err := g.Volume.KeptVersions(sys)
	if err != nil || area == nil {
		return h, toS3(err)
	}
	h.area = area
	es, err := area.List(sys, h.dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir) {
		return h, nil
	}
	if err != nil {
		return h, toS3(err)
	}
	for _, e := range es {
		if k, ok := parseKept(e.Name); ok && !e.IsDir {
			h.kept = append(h.kept, k)
		}
	}
	sort.Slice(h.kept, func(i, j int) bool { return h.kept[i].name < h.kept[j].name })
	return h, nil
}

// currentVersion is the version id of the file at vp: from its metadata,
// or null.
func currentVersion(ctx context.Context, v *vfs.Volume, vp string, e vfs.Entry) string {
	if m, ok := readMeta(ctx, v, vp, e); ok && m.VersionID != "" {
		return m.VersionID
	}
	return nullVersion
}

// visible is what S3 sees kept: a null version kept before is gone once
// the current one is null, which replaced it.
func (h history) visible() []kept {
	if h.current == nil || h.id != nullVersion {
		return h.kept
	}
	var out []kept
	for _, k := range h.kept {
		if k.id != nullVersion {
			out = append(out, k)
		}
	}
	return out
}

// path is where k is in the versions area.
func (h history) path(k kept) string { return path.Join(h.dir, k.name) }

// keep keeps the current object before an S3 write replaces or deletes
// it, under its id; a null one only if keepNull, which then replaces the
// null version kept before. It returns what it kept, for undo.
func (b *Backend) keep(g adapter.Grant, h history, vp string, keepNull bool) (string, error) {
	if h.current == nil || h.id == nullVersion && !keepNull {
		return "", nil
	}
	if h.id == nullVersion {
		b.dropNull(g, h)
	}
	name := keptName(b.order(), false, h.id)
	if err := g.Volume.KeepVersion(b.server(g), vp, h.dir, name); err != nil {
		return "", toS3(err)
	}
	return path.Join(h.dir, name), nil
}

// undo removes what keep kept of the object at vp, the write having
// failed: retained or not, the object still holds it (ADR-0074).
func (b *Backend) undo(g adapter.Grant, kept, vp string) {
	if kept != "" {
		g.Volume.UndoKeep(b.server(g), kept, vp)
	}
}

// dropNull removes the null versions kept: a new null version replaces
// them.
func (b *Backend) dropNull(g adapter.Grant, h history) {
	for _, k := range h.kept {
		if k.id == nullVersion {
			g.Volume.RemoveVersion(b.server(g), h.path(k), "")
		}
	}
}

// mark adds a delete marker to an object's versions folder.
func (b *Backend) mark(g adapter.Grant, h history, id string) error {
	sys := b.server(g)
	area, err := g.Volume.Versions(sys)
	if err != nil {
		return toS3(err)
	}
	if err := area.MkdirAll(sys, h.dir, 0o700); err != nil {
		return toS3(err)
	}
	return toS3(area.WriteFile(sys, path.Join(h.dir, keptName(b.order(), true, id)), nil, 0o600))
}

// restore puts back the newest of what is kept, if it is a version and
// nothing is at vp: what deleting the version or delete marker after it
// leaves current.
func (b *Backend) restore(g adapter.Grant, h history, rest []kept, vp string) error {
	if len(rest) == 0 || rest[0].marker {
		return nil
	}
	if dir := path.Dir(vp); dir != g.Path("/") {
		if err := g.Volume.MkdirAll(b.as(g), dir, 0o755); err != nil {
			return toS3(err)
		}
	}
	err := g.Volume.PlaceVersion(b.server(g), h.path(rest[0]), vp, true)
	if errors.Is(err, fs.ErrExist) {
		return nil // put there meanwhile: that is current
	}
	return toS3(err)
}

// deleted is what a delete did, for its answer.
type deleted struct {
	version string // "" if the bucket never kept versions
	marker  bool   // a delete marker was added or deleted
}

// deleteKept deletes the object at p as S3 does in a bucket that keeps
// versions: the object is kept, and a delete marker is current. With
// versioning suspended, the marker is the null version, and a null object
// is not kept. The caller holds vp's lock.
func (b *Backend) deleteKept(g adapter.Grant, p, vp string, ifMatch *string) (deleted, error) {
	uctx := b.as(g)
	h, err := b.history(g, vp)
	if err != nil {
		return deleted{}, err
	}
	e, err := g.Volume.Stat(uctx, vp)
	live := err == nil && !e.IsDir // a file, or a link
	if live && ifMatch != nil {
		if err := backend.EvaluateObjectPutPreconditions(describe(uctx, g.Volume, vp, e).ETag, ifMatch, nil, true); err != nil {
			return deleted{}, err
		}
	}
	enabled := g.Versioning == "Enabled"
	k, err := b.keep(g, h, vp, enabled)
	if err != nil {
		return deleted{}, err
	}
	if live {
		// Kept as a version, a retained object may go (ADR-0074).
		rctx := uctx
		if k != "" {
			rctx = vfs.WithVersionKept(uctx)
		}
		if err := g.Volume.Remove(rctx, vp); err != nil {
			b.undo(g, k, vp)
			return deleted{}, toS3(err)
		}
	}
	id := nullVersion
	if enabled {
		id = newID()
	} else {
		b.dropNull(g, h) // the marker is the null version now
	}
	if err := b.mark(g, h, id); err != nil {
		return deleted{}, err
	}
	b.prune(g, path.Dir(p))
	return deleted{version: id, marker: true}, nil
}

// deleteVersion deletes one version of a key for good. Deleting the
// current one, or the newest delete marker, makes the version before it
// current. Deleting a version that is not there succeeds, as in S3.
func (b *Backend) deleteVersion(g adapter.Grant, key, id string) (deleted, error) {
	p, folder, err := objectPath(key)
	if err != nil {
		return deleted{}, err
	}
	if err := writable(g, p); err != nil {
		return deleted{}, err
	}
	if folder { // folders have the null version alone
		if id != nullVersion {
			return deleted{version: id}, nil
		}
		_, err := b.delete(g, key, nil)
		return deleted{version: id}, err
	}
	uctx, vp := b.as(g), g.Path(p)
	unlock := b.paths.Lock(fmt.Sprint(g.Volume.ID()) + ":" + vp)
	defer unlock()
	h, err := b.history(g, vp)
	if err != nil {
		return deleted{}, err
	}
	vis := h.visible()
	if h.current != nil && h.id == id {
		if err := g.Volume.Remove(uctx, vp); err != nil {
			return deleted{}, toS3(err)
		}
		if err := b.restore(g, h, vis, vp); err != nil {
			return deleted{}, err
		}
		b.prune(g, path.Dir(p))
		return deleted{version: id}, nil
	}
	i := 0
	for i < len(vis) && vis[i].id != id {
		i++
	}
	if i == len(vis) {
		// The null version may be a link: listings show one as that.
		if e, err := g.Volume.Stat(uctx, vp); id == nullVersion && h.current == nil && err == nil && e.IsLink() {
			if err := g.Volume.Remove(uctx, vp); err != nil {
				return deleted{}, toS3(err)
			}
			b.prune(g, path.Dir(p))
		}
		return deleted{version: id}, nil
	}
	k, as := vis[i], uctx
	if k.marker {
		as = b.server(g) // the server made it
	}
	if err := g.Volume.RemoveVersion(as, h.path(k), vp); err != nil {
		return deleted{}, toS3(err)
	}
	if h.current == nil && i == 0 && k.marker {
		if err := b.restore(g, h, vis[1:], vp); err != nil {
			return deleted{}, err
		}
	}
	return deleted{version: id, marker: k.marker}, nil
}

// findVersion looks up the object a key and version id name: the current
// one if id is empty.
func (b *Backend) findVersion(ctx context.Context, g adapter.Grant, key, id string) (object, error) {
	if id == "" {
		return b.find(ctx, g, key)
	}
	p, folder, err := objectPath(key)
	if err != nil {
		return object{}, err
	}
	noVersion := s3err.GetAPIError(s3err.ErrNoSuchVersion)
	if folder || adapter.InSnapshots(p) { // the null version alone
		if id != nullVersion {
			return object{}, noVersion
		}
		return b.find(ctx, g, key)
	}
	uctx, vp := b.as(g), g.Path(p)
	h, err := b.history(g, vp)
	if err != nil {
		return object{}, err
	}
	if h.current != nil && h.id == id {
		o, err := b.find(ctx, g, key)
		o.version = id
		return o, err
	}
	for _, k := range h.visible() {
		if k.id != id {
			continue
		}
		if k.marker {
			return object{}, s3err.GetAPIError(s3err.ErrMethodNotAllowed)
		}
		e, err := h.area.Stat(uctx, h.path(k))
		if err != nil {
			return object{}, toS3(err)
		}
		return object{g: g, vol: h.area, vpath: h.path(k), entry: e, meta: describe(uctx, h.area, h.path(k), e), version: id}, nil
	}
	if id == nullVersion && h.current == nil {
		// A link, or what another protocol put there: the null version.
		o, err := b.find(ctx, g, key)
		if err == nil {
			o.version = id
			return o, nil
		}
	}
	return object{}, noVersion
}

// markerOf is the delete marker a read that failed with err met: the
// latest version, if id is empty and the object isn't there, or the
// version id names. S3 answers with its id and time.
func (b *Backend) markerOf(g adapter.Grant, key, id string, err error) (string, time.Time, bool) {
	want := s3err.ErrNoSuchKey
	if id != "" {
		want = s3err.ErrMethodNotAllowed
	}
	if !errors.Is(err, s3err.GetAPIError(want)) || id == "" && g.Versioning == "" {
		return "", time.Time{}, false
	}
	p, folder, perr := objectPath(key)
	if perr != nil || folder || adapter.InSnapshots(p) {
		return "", time.Time{}, false
	}
	h, herr := b.history(g, g.Path(p))
	if herr != nil {
		return "", time.Time{}, false
	}
	for i, k := range h.visible() {
		if !k.marker || id == "" && (i > 0 || h.current != nil) || id != "" && k.id != id {
			continue
		}
		e, err := h.area.Stat(b.server(g), h.path(k))
		return k.id, e.ModTime, err == nil
	}
	return "", time.Time{}, false
}

// versionOf is the version id to answer with for a current object: none
// for a bucket that never kept versions.
func versionOf(g adapter.Grant, m objectMeta) string {
	switch {
	case g.Versioning == "":
		return ""
	case m.VersionID != "":
		return m.VersionID
	}
	return nullVersion
}

// ---- The bucket's versioning ------------------------------------------------------

// GetBucketVersioning implements backend.Backend. The gateway also asks
// before writes, so it is answered from the grant, not the Directory.
func (b *Backend) GetBucketVersioning(ctx context.Context, bucket string) (s3response.GetBucketVersioningOutput, error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil || g.Versioning == "" {
		return s3response.GetBucketVersioningOutput{}, err
	}
	return s3response.GetBucketVersioningOutput{Status: ptr(types.BucketVersioningStatus(g.Versioning))}, nil
}

// PutBucketVersioning implements backend.Backend: the bucket's maker and
// administrators turn it on or suspend it.
func (b *Backend) PutBucketVersioning(ctx context.Context, bucket string, status types.BucketVersioningStatus) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketVersioning(requester(ctx), user, bucket, string(status)), bucket)
}

// ---- Listing versions -------------------------------------------------------------

// versionFS is a share's folder with the keys only kept versions have
// left: a file deleted with a delete marker is still a key with versions.
type versionFS struct {
	shareFS
	area *vfs.Volume // nil if none
	sys  context.Context
}

func (s versionFS) ReadDir(name string) ([]fs.DirEntry, error) {
	live, err := s.shareFS.ReadDir(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, vfs.ErrNotDir) {
		return nil, err
	}
	if s.area == nil {
		return live, err
	}
	kept, kerr := s.area.List(s.sys, vfs.VersionsUnder(s.path(name)))
	if kerr != nil {
		return live, err
	}
	type entry struct {
		name string
		dir  bool
	}
	seen := map[entry]bool{}
	for _, d := range live {
		seen[entry{d.Name(), d.IsDir()}] = true
	}
	out := live
	for _, e := range kept {
		orig, file, ok := vfs.MirroredName(e.Name)
		if !ok || !e.IsDir || seen[entry{orig, !file}] {
			continue
		}
		seen[entry{orig, !file}] = true
		out = append(out, fs.FileInfoToDirEntry(keyInfo{name: orig, dir: !file}))
	}
	return out, nil
}

// keyInfo is a key the versions area has and the share hasn't.
type keyInfo struct {
	name string
	dir  bool
}

func (k keyInfo) Name() string { return k.name }
func (k keyInfo) Size() int64  { return 0 }
func (k keyInfo) Mode() fs.FileMode {
	if k.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (k keyInfo) ModTime() time.Time { return time.Time{} }
func (k keyInfo) IsDir() bool        { return k.dir }
func (k keyInfo) Sys() any           { return nil }

// versions lists a key's versions after the version id marker.
func (b *Backend) versions(s versionFS) backend.GetVersionsFunc {
	return func(p, marker string, room int, d fs.DirEntry) (*backend.ObjVersionFuncResult, error) {
		vp := s.g.Path(p)
		key := p
		if d.IsDir() {
			// A folder made over S3 has the null version alone.
			o, err := s.object("")(p, d)
			if err != nil {
				return nil, err
			}
			key = *o.Key
			v := s3response.ObjectVersion{Key: &key, VersionId: ptr(nullVersion), IsLatest: ptr(true), ETag: o.ETag,
				Size: o.Size, LastModified: o.LastModified, StorageClass: types.ObjectVersionStorageClassStandard}
			if marker != "" {
				return &backend.ObjVersionFuncResult{}, nil
			}
			return &backend.ObjVersionFuncResult{ObjectVersions: []s3response.ObjectVersion{v}, NextVersionIdMarker: nullVersion}, nil
		}
		h, err := b.history(s.g, vp)
		if err != nil {
			return nil, err
		}
		type item struct {
			v      *s3response.ObjectVersion
			marker *s3response.DeleteMarkerEntry
			id     string
			live   bool // what is at the key's path now
		}
		var all []item
		if h.current != nil {
			m := describe(s.ctx, s.g.Volume, vp, *h.current)
			all = append(all, item{id: h.id, live: true, v: &s3response.ObjectVersion{Key: &key, VersionId: ptr(h.id), ETag: ptr(m.ETag),
				Size: ptr(h.current.Size), LastModified: ptr(h.current.ModTime), StorageClass: types.ObjectVersionStorageClassStandard}})
		} else if e, err := s.g.Volume.Stat(s.ctx, vp); err == nil && e.IsLink() {
			// A link shows as the null version of what it leads to.
			if o, err := s.object("")(p, d); err == nil {
				all = append(all, item{id: nullVersion, live: true, v: &s3response.ObjectVersion{Key: &key, VersionId: ptr(nullVersion), ETag: o.ETag,
					Size: o.Size, LastModified: o.LastModified, StorageClass: types.ObjectVersionStorageClassStandard}})
			}
		}
		for _, k := range h.visible() {
			e, err := h.area.Stat(s.sys, h.path(k))
			if err != nil {
				continue // gone since
			}
			if k.marker {
				all = append(all, item{id: k.id, marker: &s3response.DeleteMarkerEntry{Key: &key, VersionId: ptr(k.id), LastModified: ptr(e.ModTime)}})
				continue
			}
			m := describe(s.ctx, h.area, h.path(k), e)
			all = append(all, item{id: k.id, v: &s3response.ObjectVersion{Key: &key, VersionId: ptr(k.id), ETag: ptr(m.ETag),
				Size: ptr(e.Size), LastModified: ptr(e.ModTime), StorageClass: types.ObjectVersionStorageClassStandard}})
		}
		// The newest is the latest: the current object, or a delete
		// marker. A key whose file went without one has none.
		if len(all) > 0 && (all[0].marker != nil || all[0].live) {
			if all[0].marker != nil {
				all[0].marker.IsLatest = ptr(true)
			} else {
				all[0].v.IsLatest = ptr(true)
			}
		}
		for _, it := range all {
			if it.v != nil && it.v.IsLatest == nil {
				it.v.IsLatest = ptr(false)
			}
			if it.marker != nil && it.marker.IsLatest == nil {
				it.marker.IsLatest = ptr(false)
			}
		}
		if marker != "" {
			i := 0
			for i < len(all) && all[i].id != marker {
				i++
			}
			if i == len(all) {
				return &backend.ObjVersionFuncResult{}, nil // gone since: go on with the next key
			}
			all = all[i+1:]
		}
		out := &backend.ObjVersionFuncResult{}
		for i, it := range all {
			if i == room {
				out.Truncated = true
				break
			}
			if it.v != nil {
				out.ObjectVersions = append(out.ObjectVersions, *it.v)
			} else {
				out.DelMarkers = append(out.DelMarkers, *it.marker)
			}
			out.NextVersionIdMarker = it.id
		}
		return out, nil
	}
}

// ListObjectVersions implements backend.Backend: every key's versions,
// current and kept, in S3's order. A bucket that never kept versions has
// the null version of each object.
func (b *Backend) ListObjectVersions(ctx context.Context, in *s3.ListObjectVersionsInput) (out s3response.ListVersionsResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "list-versions", err) }()
	max := maxKeys(in.MaxKeys)
	prefix, delimiter := str(in.Prefix), str(in.Delimiter)
	out = s3response.ListVersionsResult{Name: in.Bucket, Prefix: ptr(prefix), Delimiter: in.Delimiter, MaxKeys: ptr(max),
		KeyMarker: ptr(str(in.KeyMarker)), VersionIdMarker: ptr(str(in.VersionIdMarker)), IsTruncated: ptr(false)}
	if strings.HasPrefix(prefix, adapter.SnapshotDir+"/") {
		return out, nil // snapshots keep no versions
	}
	sys := b.server(g)
	area, err := g.Volume.KeptVersions(sys)
	if err != nil {
		return out, toS3(err)
	}
	s := versionFS{shareFS: shareFS{ctx: b.as(g), g: g}, area: area, sys: sys}
	res, err := backend.WalkVersions(s.ctx, s, prefix, delimiter, str(in.KeyMarker), str(in.VersionIdMarker), int(max), b.versions(s), backend.SkipDirs{})
	if err != nil {
		return out, toS3(err)
	}
	out.Versions, out.DeleteMarkers, out.CommonPrefixes = res.ObjectVersions, res.DelMarkers, res.CommonPrefixes
	out.IsTruncated = ptr(res.Truncated)
	if res.Truncated {
		out.NextKeyMarker, out.NextVersionIdMarker = ptr(res.NextMarker), ptr(res.NextVersionIdMarker)
	}
	return out, nil
}
