package adapter

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Volume snapshots in shares (ADR-0021, ADR-0029). The top of every share
// has a hidden folder, SnapshotDir, holding one read-only folder per
// snapshot of the share's volume -- the share's folder as that snapshot saw
// it -- named @GMT-YYYY.MM.DD-HH.MM.SS in UTC. Every protocol shows the same
// folder: SMB through the FUSE mount, where Samba offers it as Windows'
// Previous Versions; NFS, WebDAV and SFTP through Route. Anyone who may read
// the share may read its snapshots, with the permissions their files had
// then. Listings never show the folder, so backup and sync tools do not
// walk every snapshot; clients reach it by its path.

// SnapshotFormat names a snapshot's folder: Samba's default shadow:format.
const SnapshotFormat = "@GMT-2006.01.02-15.04.05"

// SnapshotName is the name of a snapshot's folder.
func SnapshotName(s vfs.Snapshot) string { return s.Created.UTC().Format(SnapshotFormat) }

// SnapshotsByName names a volume's snapshots; of several taken in the same
// second, the newest has the name.
func SnapshotsByName(ctx context.Context, v *vfs.Volume) (map[string]vfs.Snapshot, error) {
	list, err := v.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]vfs.Snapshot, len(list))
	for _, s := range list { // newest first
		if name := SnapshotName(s); out[name].ID == 0 {
			out[name] = s
		}
	}
	return out, nil
}

// InSnapshots reports whether a path inside a share is SnapshotDir or
// below it.
func InSnapshots(p string) bool {
	c := path.Clean("/" + p)
	return c == "/"+SnapshotDir || strings.HasPrefix(c, "/"+SnapshotDir+"/")
}

// Place is where a path inside a share leads.
type Place int

const (
	// Live is the share's files.
	Live Place = iota
	// Snapshots is SnapshotDir itself.
	Snapshots
	// InSnapshot is a snapshot's folder or something in it.
	InSnapshot
)

// Routed is where a path inside a share leads.
type Routed struct {
	Place Place
	// Grant is the share's for Live and Snapshots. For InSnapshot it is
	// read-only, with the snapshot's view as its Volume and the same Root.
	Grant Grant
	// Path is the path inside Grant's share: the path itself for Live, "/"
	// for Snapshots, and for InSnapshot the rest below the snapshot's
	// folder, "/" for the folder itself.
	Path string
	// Snapshot and Name are the snapshot, for InSnapshot.
	Snapshot vfs.Snapshot
	Name     string
}

// Route says where a path inside the share leads. A snapshot that is not
// there -- deleted, misnamed, or without the share's folder -- is
// fs.ErrNotExist.
func (g Grant) Route(ctx context.Context, p string) (Routed, error) {
	c := path.Clean("/" + p)
	if !InSnapshots(c) {
		return Routed{Place: Live, Grant: g, Path: c}, nil
	}
	rest := strings.TrimPrefix(c, "/"+SnapshotDir)
	if rest == "" {
		return Routed{Place: Snapshots, Grant: g, Path: "/"}, nil
	}
	name, inner, _ := strings.Cut(rest[1:], "/")
	view, s, err := g.SnapshotView(ctx, name)
	if err != nil {
		return Routed{}, &fs.PathError{Op: "open", Path: c, Err: err}
	}
	sg := g
	sg.Volume, sg.Writable = view, false
	return Routed{Place: InSnapshot, Grant: sg, Path: "/" + inner, Snapshot: s, Name: name}, nil
}

// SnapshotView returns the read-only view of the share's volume as the
// snapshot named name saw it, if that snapshot has the share's folder.
func (g Grant) SnapshotView(ctx context.Context, name string) (*vfs.Volume, vfs.Snapshot, error) {
	snaps, err := SnapshotsByName(g.Context(ctx), g.Volume)
	if err != nil {
		return nil, vfs.Snapshot{}, err
	}
	s, ok := snaps[name]
	if !ok {
		return nil, s, fs.ErrNotExist
	}
	view, err := g.Volume.Snapshot(g.Context(ctx), s.ID)
	if err != nil {
		return nil, s, err
	}
	e, err := view.Stat(g.Context(ctx), g.Root)
	switch {
	case err != nil:
		return nil, s, err
	case !e.IsDir:
		return nil, s, fmt.Errorf("the share's folder was not a folder then: %w", fs.ErrNotExist)
	}
	return view, s, nil
}

// SnapshotFolder is a snapshot's folder in SnapshotDir.
type SnapshotFolder struct {
	Snapshot vfs.Snapshot
	View     *vfs.Volume
	// Entry is the share's folder as the snapshot saw it, named after the
	// snapshot and without write permission.
	Entry vfs.Entry
}

// SnapshotFolders lists SnapshotDir: the snapshots that have the share's
// folder, newest first.
func (g Grant) SnapshotFolders(ctx context.Context) ([]SnapshotFolder, error) {
	snaps, err := SnapshotsByName(g.Context(ctx), g.Volume)
	if err != nil {
		return nil, err
	}
	out := make([]SnapshotFolder, 0, len(snaps))
	for name, s := range snaps {
		view, err := g.Volume.Snapshot(g.Context(ctx), s.ID)
		if err != nil {
			continue // deleted meanwhile
		}
		e, err := view.Stat(g.Context(ctx), g.Root)
		if err != nil || !e.IsDir {
			continue // a share made after the snapshot
		}
		out = append(out, SnapshotFolder{Snapshot: s, View: view, Entry: ReadOnly(e, name)})
	}
	slices.SortFunc(out, func(a, b SnapshotFolder) int { return b.Snapshot.Created.Compare(a.Snapshot.Created) })
	return out, nil
}

// SnapshotsEntry describes SnapshotDir itself: a read-only folder, as new
// as the newest snapshot, so clients that cache listings by time see new
// ones.
func SnapshotsEntry(folders []SnapshotFolder) vfs.Entry {
	t := time.Unix(0, 0)
	if len(folders) > 0 {
		t = folders[0].Snapshot.Created
	}
	return vfs.Entry{Name: SnapshotDir, Mode: fs.ModeDir | 0o555, IsDir: true, ModTime: t, Links: 1}
}

// ReadOnly is an entry under another name, without write permission.
func ReadOnly(e vfs.Entry, name string) vfs.Entry {
	e.Name = name
	e.Mode &^= 0o222
	return e
}
