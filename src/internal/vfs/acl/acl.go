// Package acl is TritonDrive's permission model (ADR-0026): access control
// lists as Windows and NFSv4.1 have them, with users and groups named by
// their numeric ids.
//
// An ACL is an ordered list of allow and deny entries. Each names who it is
// for -- a user, a group, the file's owner, the file's group, or everyone --
// the rights it allows or denies, and how it is inherited. Entries are read
// in order, and the first that mentions a right for someone decides it; a
// right no entry allows is denied. The owner can always read and change the
// ACL, as on Windows, so nobody locks themselves out.
//
// Inheritance is copied when something is made (Inherit), as Windows and
// NFSv4 do. An entry for the owner or the file's group that applies to the
// file itself is kept as the user or group it named when it was set
// (Normalize), so a new owner does not take over the old one's rights;
// with inheritance, an owner entry is Windows' CREATOR OWNER.
//
// The package encodes ACLs for the namespace (Encode, Decode) and in the
// format Samba's nfs4acl_xattr module keeps them (Samba, FromSamba).
package acl

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// Kind is whom an entry is for.
type Kind uint8

// Kinds of entries.
const (
	// User is a user, by user id.
	User Kind = iota + 1
	// Group is a group, by group id.
	Group
	// Owner is the file's owner (NFSv4's OWNER@). Inherited, it names
	// whoever makes the new file: Windows' CREATOR OWNER.
	Owner
	// OwningGroup is the file's group (GROUP@); inherited, the new file's
	// group: CREATOR GROUP.
	OwningGroup
	// Everyone is everyone, signed in or not (EVERYONE@).
	Everyone
)

func (k Kind) String() string {
	switch k {
	case User:
		return "user"
	case Group:
		return "group"
	case Owner:
		return "owner"
	case OwningGroup:
		return "owning group"
	case Everyone:
		return "everyone"
	}
	return fmt.Sprintf("kind(%d)", uint8(k))
}

// Flags are an entry's inheritance flags, with NFSv4.1's values.
type Flags uint32

// Entry flags.
const (
	// FileInherit passes the entry on to files made in a directory.
	FileInherit Flags = 0x1
	// DirInherit passes the entry on to directories made in a directory.
	DirInherit Flags = 0x2
	// NoPropagate passes the entry on one level only.
	NoPropagate Flags = 0x4
	// InheritOnly keeps the entry from applying to the directory it is on.
	InheritOnly Flags = 0x8
	// Inherited marks an entry that came from the parent.
	Inherited Flags = 0x80

	inheritance = FileInherit | DirInherit | NoPropagate | InheritOnly
	knownFlags  = inheritance | Inherited
)

// Mask is a set of rights, with NFSv4's and Windows' values.
type Mask uint32

// Rights. A directory's ReadData lists it, its WriteData adds files to it
// and its AppendData adds directories; Execute passes through it.
const (
	ReadData        Mask = 0x1
	WriteData       Mask = 0x2
	AppendData      Mask = 0x4
	ReadNamedAttrs  Mask = 0x8
	WriteNamedAttrs Mask = 0x10
	Execute         Mask = 0x20
	DeleteChild     Mask = 0x40
	ReadAttributes  Mask = 0x80
	WriteAttributes Mask = 0x100
	Delete          Mask = 0x10000
	ReadACL         Mask = 0x20000
	WriteACL        Mask = 0x40000
	WriteOwner      Mask = 0x80000
	Synchronize     Mask = 0x100000

	ListDirectory   = ReadData
	AddFile         = WriteData
	AddSubdirectory = AppendData

	// All is every right: Windows' Full control.
	All Mask = 0x1f01ff
	// Read is Windows' Read.
	Read = ReadData | ReadNamedAttrs | ReadAttributes | ReadACL | Synchronize
	// ReadExecute is Windows' Read & execute.
	ReadExecute = Read | Execute
	// Write is Windows' Write.
	Write = WriteData | AppendData | WriteNamedAttrs | WriteAttributes | Synchronize
	// Modify is Windows' Modify.
	Modify = ReadExecute | Write | Delete
)

// Entry is one entry of an ACL.
type Entry struct {
	Deny  bool
	Flags Flags
	Mask  Mask
	Kind  Kind
	// ID is the user's or group's id; 0 for the other kinds.
	ID int64
}

// ACLFlags are an ACL's own flags, with NFSv4.1's values.
type ACLFlags uint32

// ACL flags.
const (
	// AutoInherited marks an ACL whose inherited entries are kept up to
	// date with its parent's: Windows sets it.
	AutoInherited ACLFlags = 0x1
	// Protected stops inheritance from the parent: Windows' "disable
	// inheritance".
	Protected ACLFlags = 0x2
	// Defaulted marks an ACL nobody set.
	Defaulted ACLFlags = 0x4

	knownACLFlags = AutoInherited | Protected | Defaulted
)

// ACL is an access control list. The nil ACL is the absence of one: the
// share's grants alone decide.
type ACL struct {
	Flags   ACLFlags
	Entries []Entry
}

// MaxEntries bounds an ACL, as Windows' 64 KiB bounds its own.
const MaxEntries = 1024

// Errors.
var (
	ErrInvalid = errors.New("acl: invalid")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// Validate checks an ACL's entries.
func (a *ACL) Validate() error {
	if a == nil {
		return nil
	}
	if a.Flags&^knownACLFlags != 0 {
		return invalid("unknown flags %#x", uint32(a.Flags))
	}
	if len(a.Entries) > MaxEntries {
		return invalid("%d entries; at most %d", len(a.Entries), MaxEntries)
	}
	for i, e := range a.Entries {
		switch e.Kind {
		case User, Group:
			if e.ID <= 0 || e.ID > 1<<32-1 {
				return invalid("entry %d: %s id %d", i, e.Kind, e.ID)
			}
		case Owner, OwningGroup, Everyone:
			if e.ID != 0 {
				return invalid("entry %d: an id for %s", i, e.Kind)
			}
		default:
			return invalid("entry %d: unknown kind %d", i, e.Kind)
		}
		if e.Flags&^knownFlags != 0 {
			return invalid("entry %d: unknown flags %#x", i, uint32(e.Flags))
		}
		if e.Mask&^All != 0 {
			return invalid("entry %d: unknown rights %#x", i, uint32(e.Mask))
		}
		if e.Flags&InheritOnly != 0 && e.Flags&(FileInherit|DirInherit) == 0 {
			return invalid("entry %d: inherit-only, but inherited by nothing", i)
		}
	}
	return nil
}

// Equal reports whether two ACLs are the same; nil equals only nil.
func Equal(a, b *ACL) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Flags == b.Flags && slices.Equal(a.Entries, b.Entries)
}

// Clone copies an ACL.
func (a *ACL) Clone() *ACL {
	if a == nil {
		return nil
	}
	return &ACL{Flags: a.Flags, Entries: slices.Clone(a.Entries)}
}

// ---- Access -----------------------------------------------------------------------

// Who is someone asking for access: a user and the groups they are in. The
// zero Who is nobody, whom only entries for everyone let in.
type Who struct {
	User   int64
	Groups []int64
}

func (w Who) in(group int64) bool { return group != 0 && slices.Contains(w.Groups, group) }

// For reports whether the entry is for w, on a file with the owner and
// group given.
func (e Entry) For(w Who, owner, group int64) bool {
	switch e.Kind {
	case User:
		return w.User != 0 && e.ID == w.User
	case Group:
		return w.in(e.ID)
	case Owner:
		return w.User != 0 && w.User == owner
	case OwningGroup:
		return w.in(group)
	case Everyone:
		return true
	}
	return false
}

// Granted returns the rights the ACL gives w on a file with the owner and
// group given: in order, the first entry for w that mentions a right
// decides it. The owner always may read and change the ACL; Synchronize is
// always given.
func (a *ACL) Granted(w Who, owner, group int64) Mask {
	var allowed, decided Mask
	for _, e := range a.Entries {
		if e.Flags&InheritOnly != 0 || !e.For(w, owner, group) {
			continue
		}
		bits := e.Mask &^ decided
		if !e.Deny {
			allowed |= bits
		}
		decided |= bits
	}
	if w.User != 0 && w.User == owner {
		allowed |= ReadACL | WriteACL
	}
	return allowed | Synchronize
}

// Allows reports whether the ACL gives w every right in want.
func (a *ACL) Allows(w Who, owner, group int64, want Mask) bool {
	return a.Granted(w, owner, group)&want == want
}

// Mode is the permission bits the ACL amounts to, for protocols that show
// only those: the owner's, a member of the file's group's, and everyone's
// read, write and execute rights.
func (a *ACL) Mode(owner, group int64) uint32 {
	rwx := func(m Mask) uint32 {
		var bits uint32
		if m&ReadData != 0 {
			bits |= 4
		}
		if m&WriteData != 0 {
			bits |= 2
		}
		if m&Execute != 0 {
			bits |= 1
		}
		return bits
	}
	var groups []int64
	if group != 0 {
		groups = []int64{group}
	}
	o := a.Granted(Who{User: owner, Groups: groups}, owner, group)
	if owner == 0 {
		o = a.Granted(Who{}, owner, group)
	}
	g := a.Granted(Who{Groups: groups}, owner, group)
	e := a.Granted(Who{}, owner, group)
	return rwx(o)<<6 | rwx(g)<<3 | rwx(e)
}

// ---- Owners and inheritance --------------------------------------------------------

// Normalize returns the ACL with every entry for the owner or the file's
// group that applies to the file itself changed to the user or group it
// names now: an explicit entry for whoever owns the file stays theirs
// when the file changes hands, as on Windows. An entry that also passes
// on is split in two: the explicit one, and an inherit-only one that
// passes on. Entries for an owner or group the file lacks (0) stay.
func Normalize(a *ACL, owner, group int64) *ACL {
	if a == nil {
		return nil
	}
	out := &ACL{Flags: a.Flags, Entries: make([]Entry, 0, len(a.Entries))}
	for _, e := range a.Entries {
		id, kind := owner, User
		if e.Kind == OwningGroup {
			id, kind = group, Group
		}
		if (e.Kind != Owner && e.Kind != OwningGroup) || e.Flags&InheritOnly != 0 || id == 0 {
			out.Entries = append(out.Entries, e)
			continue
		}
		x := e
		x.Kind, x.ID, x.Flags = kind, id, e.Flags&Inherited
		out.Entries = append(out.Entries, x)
		if e.Flags&(FileInherit|DirInherit) != 0 {
			e.Flags |= InheritOnly
			out.Entries = append(out.Entries, e)
		}
	}
	return out
}

// Inherit returns the ACL a new file (or directory, with dir) gets in a
// directory with ACL parent, made by owner with the group given: the
// parent's entries for files or directories, marked inherited, as RFC 8881
// section 6.4.3 and Windows have it. CREATOR OWNER and CREATOR GROUP
// entries become entries for the new file's owner and group. With nothing
// to inherit, the owner gets full control, as Windows gives. A nil parent
// gives nil: no ACL, the share's grants alone decide.
func Inherit(parent *ACL, dir bool, owner, group int64) *ACL {
	if parent == nil {
		return nil
	}
	out := &ACL{Flags: parent.Flags & AutoInherited}
	add := func(e Entry) { out.Entries = append(out.Entries, e) }
	// effective is the entry applying to the new file itself.
	effective := func(e Entry) {
		e.Flags = Inherited
		switch e.Kind {
		case Owner:
			if owner == 0 {
				return
			}
			e.Kind, e.ID = User, owner
		case OwningGroup:
			if group == 0 {
				return
			}
			e.Kind, e.ID = Group, group
		}
		add(e)
	}
	for _, e := range parent.Entries {
		switch {
		case !dir:
			if e.Flags&FileInherit != 0 {
				effective(e)
			}
		case e.Flags&DirInherit == 0:
			if e.Flags&FileInherit != 0 && e.Flags&NoPropagate == 0 {
				// Passes through to the files below, without applying here.
				e.Flags = FileInherit | InheritOnly | Inherited
				add(e)
			}
		case e.Flags&NoPropagate != 0:
			effective(e)
		case e.Kind == Owner || e.Kind == OwningGroup:
			effective(e)
			e.Flags = e.Flags&(FileInherit|DirInherit) | InheritOnly | Inherited
			add(e)
		default:
			e.Flags = e.Flags&(FileInherit|DirInherit) | Inherited
			add(e)
		}
	}
	if len(out.Entries) == 0 && owner != 0 {
		add(Entry{Mask: All, Kind: User, ID: owner})
	}
	return out
}

// DropsOnlyInherited reports whether next is cur with the inherited marks
// taken off some entries, and nothing else changed: what Samba writes
// after making a file under an ACL that passes entries on, having worked
// out the inheritance itself without the marks. A protected ACL -- Windows'
// "convert inherited entries to explicit ones" -- is a real change.
func DropsOnlyInherited(cur, next *ACL) bool {
	if cur == nil || next == nil || next.Flags&Protected != 0 || len(cur.Entries) != len(next.Entries) ||
		next.Flags|cur.Flags&AutoInherited != cur.Flags {
		return false
	}
	for i, c := range cur.Entries {
		n := next.Entries[i]
		n.Flags |= c.Flags & Inherited
		if n != c {
			return false
		}
	}
	return true
}

// ---- Encoding ---------------------------------------------------------------------

const version = 1

// Encode encodes an ACL for the namespace; nil encodes as nil.
func Encode(a *ACL) []byte {
	if a == nil {
		return nil
	}
	b := []byte{version}
	b = binary.AppendUvarint(b, uint64(a.Flags))
	b = binary.AppendUvarint(b, uint64(len(a.Entries)))
	for _, e := range a.Entries {
		var deny byte
		if e.Deny {
			deny = 1
		}
		b = append(b, deny, byte(e.Kind))
		b = binary.AppendUvarint(b, uint64(e.Flags))
		b = binary.AppendUvarint(b, uint64(e.Mask))
		b = binary.AppendUvarint(b, uint64(e.ID))
	}
	return b
}

// Decode decodes and validates an encoded ACL; nil or empty decodes as nil.
func Decode(b []byte) (*ACL, error) {
	if len(b) == 0 {
		return nil, nil
	}
	if b[0] != version {
		return nil, invalid("encoding version %d", b[0])
	}
	b = b[1:]
	next := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			b = nil
			return 1 << 63
		}
		b = b[n:]
		return v
	}
	flags, count := next(), next()
	if flags > 1<<32-1 || count > MaxEntries {
		return nil, invalid("damaged ACL")
	}
	a := &ACL{Flags: ACLFlags(flags), Entries: make([]Entry, 0, count)}
	for range count {
		if len(b) < 2 || b[0] > 1 {
			return nil, invalid("damaged ACL")
		}
		e := Entry{Deny: b[0] == 1, Kind: Kind(b[1])}
		b = b[2:]
		f, m, id := next(), next(), next()
		if f > 1<<32-1 || m > 1<<32-1 || id > 1<<32-1 {
			return nil, invalid("damaged ACL")
		}
		e.Flags, e.Mask, e.ID = Flags(f), Mask(m), int64(id)
		a.Entries = append(a.Entries, e)
	}
	if len(b) != 0 {
		return nil, invalid("damaged ACL")
	}
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return a, nil
}
