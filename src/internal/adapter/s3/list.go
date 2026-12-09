package s3

import (
	"context"
	"io/fs"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// shareFS is a share's folder as an fs.FS, for the gateway's walk, which
// lists in S3's order: byte order of whole keys, a folder sorting as its
// name and "/".
type shareFS struct {
	ctx context.Context
	g   adapter.Grant
}

func (s shareFS) path(name string) string {
	if name == "." {
		name = ""
	}
	return s.g.Path(name)
}

func (s shareFS) Open(name string) (fs.File, error) {
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid} // the walk only lists
}

func (s shareFS) Stat(name string) (fs.FileInfo, error) {
	e, err := s.g.Volume.Stat(s.ctx, s.path(name))
	if err != nil {
		return nil, err
	}
	return e.FileInfo(), nil
}

func (s shareFS) ReadDir(name string) ([]fs.DirEntry, error) {
	es, err := s.g.Volume.List(s.ctx, s.path(name))
	if err != nil {
		return nil, err
	}
	out := make([]fs.DirEntry, len(es))
	for i, e := range es {
		out[i] = fs.FileInfoToDirEntry(e.FileInfo())
	}
	return out, nil
}

// object describes a file the walk found. Folders show as objects only
// when made over S3 ("a/"); symbolic links show as what they lead to, if
// that is a file in the share.
func (s shareFS) object(prefix string) backend.GetObjFunc {
	return func(p string, d fs.DirEntry) (s3response.Object, error) {
		vp := s.g.Path(p)
		e, err := s.g.Volume.Stat(s.ctx, vp)
		if err != nil {
			return s3response.Object{}, backend.ErrSkipObj
		}
		if e.IsLink() {
			if vp, err = s.g.Volume.Resolve(s.ctx, s.g.Root, p, true); err != nil {
				return s3response.Object{}, backend.ErrSkipObj
			}
			if e, err = s.g.Volume.Stat(s.ctx, vp); err != nil || e.IsDir {
				return s3response.Object{}, backend.ErrSkipObj
			}
		}
		key := prefix + p
		if e.IsDir {
			if _, ok := readMeta(s.ctx, s.g.Volume, vp, e); !ok {
				return s3response.Object{}, backend.ErrSkipObj
			}
			key, e.Size = strings.TrimSuffix(key, "/")+"/", 0
		}
		m := describe(s.ctx, s.g.Volume, vp, e)
		return s3response.Object{Key: ptr(key), Size: ptr(e.Size), LastModified: ptr(e.ModTime), ETag: ptr(m.ETag),
			StorageClass: types.ObjectStorageClassStandard}, nil
	}
}

// listing is one page of keys.
type listing struct {
	objects  []s3response.Object
	prefixes []types.CommonPrefix
	more     bool
	next     string // the last key or prefix, to go on after
}

// list lists a share's keys after marker, max at most. The snapshots
// folder is left out unless the prefix is in it.
func (b *Backend) list(g adapter.Grant, prefix, delimiter, marker string, max int32) (listing, error) {
	if max <= 0 {
		return listing{}, nil
	}
	snaps := adapter.SnapshotDir + "/"
	if strings.HasPrefix(prefix, snaps) {
		return b.listSnapshots(g, strings.TrimPrefix(prefix, snaps), delimiter, marker, max)
	}
	sf := shareFS{ctx: b.as(g), g: g}
	res, err := backend.Walk(sf.ctx, sf, prefix, delimiter, marker, max, sf.object(""), backend.SkipDirs{})
	if err != nil {
		return listing{}, toS3(err)
	}
	return listing{objects: res.Objects, prefixes: res.CommonPrefixes, more: res.Truncated, next: res.NextMarker}, nil
}

// listSnapshots lists keys in the snapshots folder: the snapshots' folders
// by name, each holding the share as that snapshot saw it.
func (b *Backend) listSnapshots(g adapter.Grant, rest, delimiter, marker string, limit int32) (listing, error) {
	base := adapter.SnapshotDir + "/"
	folders, err := g.SnapshotFolders(b.as(g))
	if err != nil {
		return listing{}, toS3(err)
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].Entry.Name < folders[j].Entry.Name })
	name, inner, one := strings.Cut(rest, "/")
	var out listing
	for _, f := range folders {
		folder := base + f.Entry.Name + "/"
		if one && f.Entry.Name != name || !one && !strings.HasPrefix(f.Entry.Name, name) {
			continue
		}
		if marker >= folder && !strings.HasPrefix(marker, folder) {
			continue // listed already
		}
		if !one && delimiter == "/" {
			if int32(len(out.objects)+len(out.prefixes)) == limit {
				out.more = true
				return out, nil
			}
			out.prefixes = append(out.prefixes, types.CommonPrefix{Prefix: ptr(folder)})
			out.next = folder
			continue
		}
		sg := g
		sg.Volume, sg.Writable = f.View, false
		sf := shareFS{ctx: b.as(sg), g: sg}
		left := limit - int32(len(out.objects)+len(out.prefixes))
		if left == 0 {
			out.more = true
			return out, nil
		}
		after := "" // a marker in an earlier snapshot's folder starts this one at its top
		if strings.HasPrefix(marker, folder) {
			after = strings.TrimPrefix(marker, folder)
		}
		res, err := backend.Walk(sf.ctx, sf, inner, delimiter, after, left, sf.object(folder), backend.SkipDirs{})
		if err != nil {
			return listing{}, toS3(err)
		}
		for _, p := range res.CommonPrefixes {
			p.Prefix = ptr(folder + *p.Prefix)
			out.prefixes = append(out.prefixes, p)
			out.next = max(out.next, *p.Prefix)
		}
		for _, o := range res.Objects {
			out.next = max(out.next, *o.Key)
		}
		out.objects = append(out.objects, res.Objects...)
		if res.Truncated {
			out.more, out.next = true, folder+res.NextMarker
			return out, nil
		}
	}
	return out, nil
}

func maxKeys(n *int32) int32 {
	if n == nil || *n > 1000 || *n < 0 {
		return 1000
	}
	return *n
}

// ListObjectsV2 implements backend.Backend.
func (b *Backend) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (out s3response.ListObjectsV2Result, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "list", err) }()
	marker := str(in.ContinuationToken)
	if marker == "" {
		marker = str(in.StartAfter)
	}
	max := maxKeys(in.MaxKeys)
	l, err := b.list(g, str(in.Prefix), str(in.Delimiter), marker, max)
	if err != nil {
		return out, err
	}
	n := int32(len(l.objects) + len(l.prefixes))
	out = s3response.ListObjectsV2Result{Name: in.Bucket, Prefix: ptr(str(in.Prefix)), Delimiter: in.Delimiter, MaxKeys: ptr(max),
		KeyCount: &n, IsTruncated: ptr(l.more), Contents: l.objects, CommonPrefixes: l.prefixes,
		ContinuationToken: in.ContinuationToken, StartAfter: in.StartAfter}
	if l.more {
		out.NextContinuationToken = ptr(l.next)
	}
	return out, nil
}

// ListObjects implements backend.Backend (version 1).
func (b *Backend) ListObjects(ctx context.Context, in *s3.ListObjectsInput) (out s3response.ListObjectsResult, err error) {
	g, _, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return out, err
	}
	defer func() { b.report(g.Share, "list", err) }()
	max := maxKeys(in.MaxKeys)
	l, err := b.list(g, str(in.Prefix), str(in.Delimiter), str(in.Marker), max)
	if err != nil {
		return out, err
	}
	out = s3response.ListObjectsResult{Name: in.Bucket, Prefix: ptr(str(in.Prefix)), Marker: ptr(str(in.Marker)), Delimiter: in.Delimiter,
		MaxKeys: ptr(max), IsTruncated: ptr(l.more), Contents: l.objects, CommonPrefixes: l.prefixes}
	if l.more {
		out.NextMarker = ptr(l.next)
	}
	return out, nil
}
