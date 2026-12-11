//go:build linux

package fuse

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// folders keeps the folders the mount lists, as one read of the volume found
// them (vfs.Folder), for the requests that follow a listing: Samba looks up
// each file it lists and reads its extended attributes, three requests a
// file, and Linux's SMB client makes it do so again for each file it looks
// at afterwards. They are answered from the folder, without finding the
// file's path or reading the volume (ADR-0039).
//
// A folder is kept for whoever it was read for -- the share's grant, as it
// stood, and its actor -- and dropped at the first change the volume tells
// of that spoils it (vfs.Folder.Spoiled): the volume tells of every change
// before the call that makes it returns, the mount's own included. A read
// that a change overtook is not kept. The grants are still checked on every
// request. The most recently used maxFolders are kept, up to
// maxFolderEntries entries in all, each for up to folderIdle without use.
type folders struct {
	// on once the volumes' changes are watched (Config.Changes). Set
	// after the mount answers the kernel, so read while it does.
	on   atomic.Bool
	mu   sync.Mutex
	gen  uint64  // changes told so far
	kept []*kept // least recently used first
}

// The folders kept, and their entries in all (a few hundred bytes each);
// variables for the tests.
var (
	maxFolders       = 64
	maxFolderEntries = 100_000
)

const folderIdle = 30 * time.Second

type kept struct {
	who  reader
	f    *vfs.Folder
	used time.Time
}

// reader is whom a folder was read for: the grant -- its share, folder and
// volume, which a change of share or pool replaces -- and its actor. The
// volume by what it shows: grants open theirs anew whenever the control
// plane reads them again.
type reader struct {
	share int64
	root  string
	vol   vfs.VolumeIdent
	actor string
}

func readerOf(g adapter.Grant) reader {
	a := g.Actor
	return reader{share: g.ID, root: g.Root, vol: g.Volume.Ident(), actor: fmt.Sprint(a.User, a.Groups, a.System, a.Protocol)}
}

// reading returns the changes told so far, for keep: call it before the
// read.
func (fo *folders) reading() uint64 {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	return fo.gen
}

// keep keeps a folder read for who, unless a change was told since gen.
func (fo *folders) keep(who reader, f *vfs.Folder, gen uint64) {
	if !fo.on.Load() || f.Len() > maxFolderEntries {
		return
	}
	fo.mu.Lock()
	defer fo.mu.Unlock()
	if fo.gen != gen {
		return
	}
	fo.kept = slices.DeleteFunc(fo.kept, func(k *kept) bool { return k.who == who && k.f.ID() == f.ID() })
	fo.kept = append(fo.kept, &kept{who: who, f: f, used: time.Now()})
	entries := 0
	for _, k := range fo.kept {
		entries += k.f.Len()
	}
	for len(fo.kept) > maxFolders || entries > maxFolderEntries {
		entries -= fo.kept[0].f.Len()
		fo.kept = fo.kept[1:]
	}
}

// folder returns the folder dir kept for who; nil if none is.
func (fo *folders) folder(who reader, dir int64) *vfs.Folder {
	return fo.find(who, func(f *vfs.Folder) bool { return f.ID() == dir })
}

// holding returns a folder kept for who that holds entry id; nil if none
// does.
func (fo *folders) holding(who reader, id int64) *vfs.Folder {
	return fo.find(who, func(f *vfs.Folder) bool { return f.Holds(id) })
}

func (fo *folders) find(who reader, match func(*vfs.Folder) bool) *vfs.Folder {
	if !fo.on.Load() {
		return nil
	}
	now := time.Now()
	fo.mu.Lock()
	defer fo.mu.Unlock()
	for i := len(fo.kept) - 1; i >= 0; i-- {
		k := fo.kept[i]
		if k.who != who || !match(k.f) {
			continue
		}
		if now.Sub(k.used) > folderIdle {
			fo.kept = slices.Delete(fo.kept, i, i+1)
			return nil
		}
		k.used = now
		fo.kept = append(slices.Delete(fo.kept, i, i+1), k)
		return k.f
	}
	return nil
}

// changed drops the folders a change spoils. The volume calls it before
// the change's call returns.
func (fo *folders) changed(c vfs.Change) {
	fo.mu.Lock()
	defer fo.mu.Unlock()
	fo.gen++
	fo.kept = slices.DeleteFunc(fo.kept, func(k *kept) bool { return k.f.Spoiled(c) })
}
