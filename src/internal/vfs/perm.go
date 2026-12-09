package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Owners and ACLs (ADR-0026). Every file and directory may have an owner, a
// group and an ACL (package acl); one without an ACL lets in everyone the
// share lets in, as before ACLs. The share's grant stays the outer limit:
// adapters refuse writes through read-only grants before asking here.
//
// Every operation is done for an Actor, carried in the context. An
// operation whose context names none is done for nobody, whom only ACL
// entries for everyone let in: forgetting to say who asks never lets
// anyone in. The System actor skips the checks: the administrator in the
// web application, and the server's own work.

// Actor is who asks for an operation: a user and the groups they are in.
// The zero Actor is nobody.
type Actor struct {
	User   int64 // user id; 0 for nobody
	Groups []int64
	// System skips permission checks. User, if set, still owns what a
	// System actor makes.
	System bool
	// Protocol is the protocol the actor comes through: other protocols'
	// locks bind it, its own do not (ADR-0028). An actor without one is
	// held to every lock.
	Protocol string
}

// System is the actor of the server's own work.
var System = Actor{System: true}

type actorKey struct{}

// WithActor returns ctx with the actor operations on it are done for.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorOf returns the actor operations with ctx are done for; nobody if ctx
// names none.
func ActorOf(ctx context.Context) Actor {
	a, _ := ctx.Value(actorKey{}).(Actor)
	return a
}

func (a Actor) who() acl.Who { return acl.Who{User: a.User, Groups: a.Groups} }

// aclCache keeps decoded ACLs by id: an id never names another ACL.
type aclCache struct {
	mu sync.Mutex
	m  map[int64]*acl.ACL
}

const aclCacheSize = 4096

// acl returns the ACL with an id; nil for 0.
func (f *FS) acl(ctx context.Context, id int64) (*acl.ACL, error) {
	if id == 0 {
		return nil, nil
	}
	f.acls.mu.Lock()
	a, ok := f.acls.m[id]
	f.acls.mu.Unlock()
	if ok {
		return a, nil
	}
	b, err := f.meta.ACL(ctx, id)
	if err != nil {
		return nil, err
	}
	if a, err = acl.Decode(b); err != nil {
		return nil, fmt.Errorf("vfs: ACL %d: %w", id, err)
	}
	f.acls.mu.Lock()
	if f.acls.m == nil || len(f.acls.m) >= aclCacheSize {
		f.acls.m = map[int64]*acl.ACL{}
	}
	f.acls.m[id] = a
	f.acls.mu.Unlock()
	return a, nil
}

// granted returns the rights ctx's actor has on n: every right for the
// System actor and on an inode without an ACL.
func (v *Volume) granted(ctx context.Context, n meta.Inode) (acl.Mask, error) {
	a := ActorOf(ctx)
	if a.System || n.ACLID == 0 {
		return acl.All, nil
	}
	l, err := v.fs.acl(ctx, n.ACLID)
	if err != nil {
		return 0, err
	}
	return l.Granted(a.who(), n.Owner, n.Group), nil
}

// allow fails with fs.ErrPermission unless ctx's actor has every right in
// want on n.
func (v *Volume) allow(ctx context.Context, n meta.Inode, want acl.Mask) error {
	g, err := v.granted(ctx, n)
	if err != nil {
		return err
	}
	if g&want != want {
		return fs.ErrPermission
	}
	return nil
}

// mayDelete checks ctx's actor may delete n from the directory dir: with
// Delete on n, or DeleteChild on dir, as Windows and NFSv4 have it.
func (v *Volume) mayDelete(ctx context.Context, dir, n meta.Inode) error {
	if err := v.allow(ctx, n, acl.Delete); err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	return v.allow(ctx, dir, acl.DeleteChild)
}

// adding is the right that puts n (or a new inode of the kind) in a
// directory.
func adding(kind meta.Kind) acl.Mask {
	if kind == meta.Dir {
		return acl.AddSubdirectory
	}
	return acl.AddFile
}

// newInode is what a new inode of kind in the directory dir starts with:
// ctx's actor as its owner, dir's group, and the ACL inherited from dir's.
// Making it needs adding on dir.
func (v *Volume) newInode(ctx context.Context, dir meta.Inode, kind meta.Kind, mode uint32) (meta.New, error) {
	if err := v.allow(ctx, dir, adding(kind)); err != nil {
		return meta.New{}, err
	}
	a := ActorOf(ctx)
	n := meta.New{Kind: kind, Mode: mode, Owner: a.User, Group: dir.Group}
	parent, err := v.fs.acl(ctx, dir.ACLID)
	if err != nil {
		return meta.New{}, err
	}
	n.ACL = acl.Encode(acl.Inherit(parent, kind == meta.Dir, n.Owner, n.Group))
	return n, nil
}

// xattrRight is the right reading or writing an extended attribute needs.
// Samba keeps a file's DOS attributes and its Windows streams in them, which
// Windows guards as attributes and as content.
func xattrRight(name string, write bool) acl.Mask {
	switch {
	case name == "user.DOSATTRIB" && write:
		return acl.WriteAttributes
	case name == "user.DOSATTRIB":
		return acl.ReadAttributes
	case strings.HasPrefix(name, "user.DosStream.") && write:
		return acl.WriteData
	case strings.HasPrefix(name, "user.DosStream."):
		return acl.ReadData
	case write:
		return acl.WriteNamedAttrs
	}
	return acl.ReadNamedAttrs
}

// ---- Reading and changing permissions -----------------------------------------------

// Permissions are an entry's owner, group and ACL.
type Permissions struct {
	Owner, Group int64
	// ACL is nil for none: everyone the share lets in may do anything.
	ACL *acl.ACL
}

// Permissions returns the owner, group and ACL of the entry at p. Reading
// the ACL needs ReadACL, which the owner always has.
func (v *Volume) Permissions(ctx context.Context, p string) (Permissions, error) {
	c, err := clean(p)
	if err != nil {
		return Permissions{}, pathErr("getacl", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.allow(ctx, n, acl.ReadACL)
	}
	if err != nil {
		return Permissions{}, pathErr("getacl", c, err)
	}
	a, err := v.fs.acl(ctx, n.ACLID)
	if err != nil {
		return Permissions{}, pathErr("getacl", c, err)
	}
	return Permissions{Owner: n.Owner, Group: n.Group, ACL: a.Clone()}, nil
}

// SetACL replaces the ACL of the entry at p; nil removes it. It needs
// WriteACL, which the owner always has. Entries for the owner or the
// file's group that apply to it are kept as the user and group they name
// now (acl.Normalize).
func (v *Volume) SetACL(ctx context.Context, p string, a *acl.ACL) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil {
		err = a.Validate()
	}
	if err != nil {
		return pathErr("setacl", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err == nil {
		err = v.allow(ctx, n, acl.WriteACL)
	}
	if err == nil {
		err = v.fs.guarded(ctx, func() error {
			_, err := v.fs.meta.SetACL(ctx, n.ID, acl.Encode(acl.Normalize(a, n.Owner, n.Group)))
			return err
		}, n.ID)
	}
	if err == nil {
		v.fs.tell(ctx, Change{Inode: n.ID})
	}
	return pathErr("setacl", c, err)
}

// SetACLTree gives the directory at p the ACL a, and everything below it
// the ACL it would inherit from a, as if made anew: Windows' "replace all
// child object permission entries". Entries below with ACLs of their own
// lose them. It needs WriteACL on every entry it changes, and is one
// change per entry: a failure part way leaves the entries before it
// changed.
func (v *Volume) SetACLTree(ctx context.Context, p string, a *acl.ACL) error {
	if err := v.SetACL(ctx, p, a); err != nil {
		return err
	}
	c, _ := clean(p)
	n, err := v.lookup(ctx, c)
	if err != nil {
		return pathErr("setacl", c, err)
	}
	if n.Kind != meta.Dir {
		return nil
	}
	type dir struct {
		n meta.Inode
		p string
	}
	queue := []dir{{n, c}}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		parent, err := v.fs.acl(ctx, d.n.ACLID)
		if err != nil {
			return pathErr("setacl", d.p, err)
		}
		kids, err := v.children(ctx, d.n.ID)
		if err != nil {
			return pathErr("setacl", d.p, err)
		}
		for _, k := range kids {
			kp := path.Join(d.p, k.Name)
			if err := v.allow(ctx, k, acl.WriteACL); err != nil {
				return pathErr("setacl", kp, err)
			}
			inh := acl.Inherit(parent, k.Kind == meta.Dir, k.Owner, k.Group)
			var nk meta.Inode
			err = v.fs.guarded(ctx, func() error {
				var err error
				nk, err = v.fs.meta.SetACL(ctx, k.ID, acl.Encode(inh))
				return err
			}, k.ID)
			if err != nil {
				return pathErr("setacl", kp, err)
			}
			v.fs.tell(ctx, Change{Inode: k.ID})
			if k.Kind == meta.Dir {
				queue = append(queue, dir{nk, kp})
			}
		}
	}
	return nil
}

// Chown changes the owner and group of the entry at p. Without the System
// actor, someone may make themselves the owner with WriteOwner -- Windows'
// "take ownership" -- and give no one else a file; and the owner, or
// someone with WriteOwner, may change the group to one they are in.
// Setting what is already set is allowed to anyone.
func (v *Volume) Chown(ctx context.Context, p string, owner, group int64) error {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err != nil {
		return pathErr("chown", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return pathErr("chown", c, err)
	}
	if owner == n.Owner && group == n.Group {
		return nil
	}
	if a := ActorOf(ctx); !a.System {
		g, err := v.granted(ctx, n)
		if err != nil {
			return pathErr("chown", c, err)
		}
		if owner != n.Owner && (owner != a.User || a.User == 0 || g&acl.WriteOwner == 0) {
			return pathErr("chown", c, fs.ErrPermission)
		}
		if group != n.Group && ((a.User != n.Owner || a.User == 0) && g&acl.WriteOwner == 0 || !slices.Contains(a.Groups, group)) {
			return pathErr("chown", c, fs.ErrPermission)
		}
	}
	if err := v.fs.guarded(ctx, func() error { return v.fs.meta.SetOwner(ctx, n.ID, owner, group) }, n.ID); err != nil {
		return pathErr("chown", c, err)
	}
	v.fs.tell(ctx, Change{Inode: n.ID})
	return nil
}

// Access returns the rights ctx's actor has on the entry at p: every right
// on one without an ACL. NFS clients ask before acting.
func (v *Volume) Access(ctx context.Context, p string) (acl.Mask, error) {
	c, err := clean(p)
	if err != nil {
		return 0, pathErr("access", p, err)
	}
	n, err := v.lookup(ctx, c)
	if err != nil {
		return 0, pathErr("access", c, err)
	}
	g, err := v.granted(ctx, n)
	return g, pathErr("access", c, err)
}

// AccessID returns the rights ctx's actor has on the entry with the given
// id, as Access does at its path, without walking the path (StatID).
func (v *Volume) AccessID(ctx context.Context, id int64) (acl.Mask, error) {
	where := fmt.Sprintf("#%d", id)
	n, err := v.inode(ctx, id)
	if err != nil {
		return 0, pathErr("access", where, err)
	}
	g, err := v.granted(ctx, n)
	return g, pathErr("access", where, err)
}
