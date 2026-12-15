package s3

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/versity/versitygw/s3err"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// tagsAttr is the extended attribute that holds an object's tags
// (ADR-0072). Unlike the metadata (metaAttr), it stays when the file is
// changed over another protocol: tags describe the object, not its bytes.
// An S3 write replaces the object, so its tags with it.
const tagsAttr = "user.tritondrive-s3-tags"

func encodeTags(tags map[string]string) []byte {
	b, _ := json.Marshal(tags)
	return b
}

// readTags returns an entry's tags; none if it has none, or they can't be
// read.
func readTags(ctx context.Context, v *vfs.Volume, p string) map[string]string {
	b, err := v.GetXattr(ctx, p, tagsAttr)
	if err != nil {
		return nil
	}
	var tags map[string]string
	if json.Unmarshal(b, &tags) != nil {
		return nil
	}
	return tags
}

// noVersions refuses a version id other than "null": buckets keep no
// versions yet.
func noVersions(versionID string) error {
	if versionID != "" && versionID != "null" {
		return s3err.GetAPIError(s3err.ErrNoSuchVersion)
	}
	return nil
}

// GetObjectTagging implements backend.Backend.
func (b *Backend) GetObjectTagging(ctx context.Context, bucket, object, versionID string) (_ map[string]string, err error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return nil, err
	}
	defer func() { b.report(g.Share, "get-tags", err) }()
	if err := noVersions(versionID); err != nil {
		return nil, err
	}
	o, err := b.find(ctx, g, object)
	if err != nil {
		return nil, err
	}
	tags := readTags(b.as(o.g), o.g.Volume, o.vpath)
	if tags == nil {
		tags = map[string]string{}
	}
	return tags, nil
}

// PutObjectTagging implements backend.Backend. versitygw has checked the
// tags.
func (b *Backend) PutObjectTagging(ctx context.Context, bucket, object, versionID string, tags map[string]string) (err error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "put-tags", err) }()
	return b.setTags(ctx, g, object, versionID, tags)
}

// DeleteObjectTagging implements backend.Backend.
func (b *Backend) DeleteObjectTagging(ctx context.Context, bucket, object, versionID string) (err error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "delete-tags", err) }()
	return b.setTags(ctx, g, object, versionID, nil)
}

// setTags replaces an object's tags, as the caller: it needs write access
// and the right to change attributes.
func (b *Backend) setTags(ctx context.Context, g adapter.Grant, key, versionID string, tags map[string]string) error {
	if err := noVersions(versionID); err != nil {
		return err
	}
	p, _, err := objectPath(key)
	if err != nil {
		return err
	}
	if err := writable(g, p); err != nil {
		return err
	}
	o, err := b.find(ctx, g, key)
	if err != nil {
		return err
	}
	uctx := b.as(o.g)
	if len(tags) == 0 {
		if err := o.g.Volume.RemoveXattr(uctx, o.vpath, tagsAttr); err != nil && !errors.Is(err, vfs.ErrNoAttr) {
			return toS3(err)
		}
		return nil
	}
	return toS3(o.g.Volume.SetXattr(uctx, o.vpath, tagsAttr, encodeTags(tags), vfs.XattrAny))
}
