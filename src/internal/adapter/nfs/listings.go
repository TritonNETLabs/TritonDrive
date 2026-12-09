package nfs

import (
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"time"

	billy "github.com/go-git/go-billy/v5"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs/nfsv3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// listings keeps a directory's listing while a client reads it page by
// page: NFSv3's through nfsv3.CachingHandler, NFSv4's in fs4.listing.
// Linux's client reads a directory a few hundred entries at a time;
// without them each page read the whole directory again, so a listing
// cost as many reads of it as it had pages (ADR-0039).
//
// A listing is kept for whoever it was read for -- the share's grant, as
// it stood, its actor, and the snapshot or folder of snapshots it shows --
// and, over NFSv3, under its cookie verifier, a hash of its names. A
// client paging through it sees the directory as it was on its first
// page. The most recently used maxListings are kept, up to
// maxListingEntries entries in all, each until unused for listingIdle;
// one that is not kept is read again for its next page: over NFSv3 it
// keeps its verifier while it does not change, and NFSv4's cookies are
// the entries' ids.
type listings struct {
	mu   sync.Mutex
	kept []*listing // least recently used first
}

// The listings kept, and their entries in all (a few hundred bytes each);
// variables for the tests.
var (
	maxListings       = 64
	maxListingEntries = 200_000
)

const listingIdle = 10 * time.Second

type listing struct {
	owner    lister
	path     string
	v4       bool
	verifier uint64        // NFSv3's
	contents []fs.FileInfo // NFSv3's
	entries  []entry4      // NFSv4's, in cookie order
	used     time.Time
}

// entry4 is an entry of an NFSv4 listing, with its cookie.
type entry4 struct {
	cookie uint64
	e      vfs.Entry
}

func (k *listing) size() int { return len(k.contents) + len(k.entries) }

var _ nfsv3.CachingHandler = (*handler)(nil)

// lister is whom a filesystem reads for -- the share's grant, its volume by
// what it shows (grants open theirs anew whenever the control plane reads
// them again), its actor, and the snapshot or folder of snapshots -- whose
// listings are theirs alone.
type lister struct {
	share  int64
	root   string
	vol    vfs.VolumeIdent
	actor  string
	snap   int64
	folder bool
}

func listerOf(s *shareFS) lister {
	a := s.g.Actor
	return lister{share: s.g.ID, root: s.g.Root, vol: s.g.Volume.Ident(), actor: fmt.Sprint(a.User, a.Groups, a.System, a.Protocol),
		snap: s.snap, folder: s.folder}
}

// keep keeps k, in place of the listing of the same directory it had for
// the same reader and protocol.
func (l *listings) keep(k *listing) {
	if k.size() > maxListingEntries {
		return
	}
	k.used = time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept = slices.DeleteFunc(l.kept, func(o *listing) bool { return o.owner == k.owner && o.path == k.path && o.v4 == k.v4 })
	l.kept = append(l.kept, k)
	entries := 0
	for _, o := range l.kept {
		entries += o.size()
	}
	for len(l.kept) > maxListings || entries > maxListingEntries {
		entries -= l.kept[0].size()
		l.kept = l.kept[1:]
	}
}

// find returns the listing kept for owner, path, protocol and verifier;
// nil if none is.
func (l *listings) find(owner lister, path string, v4 bool, verifier uint64) *listing {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.kept) - 1; i >= 0; i-- {
		k := l.kept[i]
		if k.owner != owner || k.path != path || k.v4 != v4 || k.verifier != verifier {
			continue
		}
		if now.Sub(k.used) > listingIdle {
			l.kept = slices.Delete(l.kept, i, i+1)
			return nil
		}
		k.used = now
		l.kept = append(slices.Delete(l.kept, i, i+1), k)
		return k
	}
	return nil
}

// KeepListing implements nfsv3.CachingHandler.
func (h *handler) KeepListing(f billy.Filesystem, path string, verifier uint64, contents []fs.FileInfo) {
	if s, ok := f.(*shareFS); ok {
		h.listings.keep(&listing{owner: listerOf(s), path: path, verifier: verifier, contents: contents})
	}
}

// Listing implements nfsv3.CachingHandler.
func (h *handler) Listing(f billy.Filesystem, path string, verifier uint64) []fs.FileInfo {
	s, ok := f.(*shareFS)
	if !ok {
		return nil
	}
	if k := h.listings.find(listerOf(s), path, false, verifier); k != nil {
		return k.contents
	}
	return nil
}
