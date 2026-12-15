package vfs

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// S3's kept versions (ADR-0073): the earlier versions of files an S3
// client overwrote or deleted in a bucket that keeps versions, in a hidden
// area of their volume. The S3 adapter decides what to keep and names the
// versions; the volume keeps them.

// VersionArea names the hidden folder at the top of every volume that
// holds kept versions. Like the other areas, no path reaches it:
// Versions, KeptVersions, KeepVersion and PlaceVersion are the ways in.
const VersionArea = ".tritondrive-versions"

// Versions returns the volume's versions area as a volume of its own,
// made on first use. Its folders are the server's: list and change them as
// the System actor. A kept version keeps its file's owner and ACL, so
// reading one as a user takes the rights the file took.
func (v *Volume) Versions(ctx context.Context) (*Volume, error) {
	return v.areaView(ctx, VersionArea)
}

// KeptVersions is Versions for looking: nil if no version was ever kept.
func (v *Volume) KeptVersions(ctx context.Context) (*Volume, error) {
	return v.madeArea(ctx, VersionArea)
}

// VersionsOf returns the folder of the versions area where the versions of
// the file at p are kept. The area's folders mirror the volume's, each
// name with a letter before it -- "d" for a folder, "v" for a file's
// versions -- so a name that was a file and later a folder keeps both.
func VersionsOf(p string) string {
	dir, name := path.Split(path.Clean("/" + p))
	return path.Join(VersionsUnder(dir), "v"+name)
}

// VersionsUnder returns the folder of the versions area that mirrors the
// folder p: the versions of every file below p are below it.
func VersionsUnder(p string) string {
	c := path.Clean("/" + p)
	if c == "/" {
		return "/"
	}
	parts := strings.Split(c[1:], "/")
	for i, part := range parts {
		parts[i] = "d" + part
	}
	return "/" + strings.Join(parts, "/")
}

// MirroredName returns the name an entry of the versions area stands for,
// and whether it is a file's versions rather than a folder; ok is false
// for a name the area doesn't make.
func MirroredName(name string) (orig string, file, ok bool) {
	switch {
	case len(name) < 2:
		return "", false, false
	case name[0] == 'd':
		return name[1:], false, true
	case name[0] == 'v':
		return name[1:], true, true
	}
	return "", false, false
}

// KeepVersion keeps the file at p, as it is now, as name in the versions
// area folder dir, which it makes if needed: a copy sharing the file's
// blocks (ADR-0062) that keeps its owner, group, ACL, mode, times and
// extended attributes, and counts towards the quota. A version already
// kept as name is replaced. It is the server's work: ctx's actor needs no
// rights.
func (v *Volume) KeepVersion(ctx context.Context, p, dir, name string) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && (c == "/" || !validName(name)) {
		err = fs.ErrInvalid
	}
	if err != nil {
		return pathErr("keep version", p, err)
	}
	src, err := v.lookup(ctx, c)
	if err == nil && src.Kind != meta.File {
		err = ErrIsDir
	}
	if err != nil {
		return pathErr("keep version", c, err)
	}
	// What the write log holds goes into blocks first, as for a copy
	// (ADR-0054).
	if err := v.fs.settleFile(ctx, src.ID); err != nil {
		return pathErr("keep version", c, err)
	}
	if src, err = v.lookup(ctx, c); err != nil {
		return pathErr("keep version", c, err)
	}
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	area, err := v.Versions(sys)
	if err != nil {
		return pathErr("keep version", c, err)
	}
	if err := area.MkdirAll(sys, dir, 0o700); err != nil {
		return err
	}
	dc, err := clean(dir)
	if err != nil {
		return pathErr("keep version", dir, err)
	}
	d, err := area.lookup(ctx, dc)
	if err != nil {
		return pathErr("keep version", dc, err)
	}
	if err := area.Remove(sys, path.Join(dc, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	r := &meta.RestoreUpdate{From: meta.Live(v.rec.ID), Sources: []meta.Name{nameOf(src)}, Into: d.ID, Name: name}
	err = v.fs.guarded(ctx, func() error {
		return v.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Restore: r})
	}, d.ID, src.ID)
	if err != nil {
		return pathErr("keep version", c, err)
	}
	v.fs.tell(ctx, Change{Dir: d.ID, Name: name})
	return nil
}

// PlaceVersion puts a kept version -- a path in the versions area -- back
// at p, as Place puts an upload, in one step, replacing a file at p unless
// exclusive; but the version keeps its owner, group and ACL. ctx's actor
// needs the right to replace the file at p.
func (v *Volume) PlaceVersion(ctx context.Context, version, p string, exclusive bool) error {
	if err := v.placeFrom(ctx, VersionArea, version, p, exclusive); err != nil {
		return err
	}
	v.pruneVersions(ctx, version)
	return nil
}

// pruneVersions removes the folders of the versions area that the entry
// that was at version left empty.
func (v *Volume) pruneVersions(ctx context.Context, version string) {
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	area, err := v.Versions(sys)
	if err != nil {
		return
	}
	for d := path.Dir(path.Clean("/" + version)); d != "/"; d = path.Dir(d) {
		if area.Remove(sys, d) != nil {
			return // not empty
		}
	}
}

// RemoveVersion deletes a kept version -- a path in the versions area --
// for good, and the area's folders it leaves empty. ctx's actor needs the
// right to delete the version's file: Delete on it, or DeleteChild on the
// folder p, where it was, if that is there, as for the trash. The System
// actor always may.
func (v *Volume) RemoveVersion(ctx context.Context, version, p string) error {
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	area, err := v.Versions(sys)
	if err != nil {
		return pathErr("remove version", version, err)
	}
	c, err := clean(version)
	if err == nil && c == "/" {
		err = fs.ErrInvalid
	}
	if err != nil {
		return pathErr("remove version", version, err)
	}
	n, err := area.lookup(ctx, c)
	if err != nil {
		return pathErr("remove version", c, err)
	}
	if err := v.allow(ctx, n, acl.Delete); err != nil {
		if !errors.Is(err, fs.ErrPermission) {
			return pathErr("remove version", c, err)
		}
		dc, derr := clean(path.Dir(p))
		var dir meta.Inode
		if derr == nil {
			dir, derr = v.lookup(ctx, dc)
		}
		if derr != nil || dir.Kind != meta.Dir {
			return pathErr("remove version", c, err)
		}
		if err := v.allow(ctx, dir, acl.DeleteChild); err != nil {
			return pathErr("remove version", c, err)
		}
	}
	if err := area.Remove(sys, c); err != nil {
		return err
	}
	v.pruneVersions(ctx, c)
	return nil
}
