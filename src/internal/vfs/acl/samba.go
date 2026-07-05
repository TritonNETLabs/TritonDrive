package acl

import "encoding/binary"

// SambaAttr is the extended attribute Samba's nfs4acl_xattr module keeps
// ACLs in, as TritonDrive configures it (encoding xdr, version 41). It is a
// user.* name because Samba writes it as the user, and Linux lets only
// privileged processes write security.* ones. The FUSE mount answers it from
// the namespace's ACL (ADR-0026); no volume stores it.
const SambaAttr = "user.tritondrive.acl"

// Samba's encoding is an XDR nfsacl41i (source3/modules/nfs41acl.x): the
// ACL's flags, then each entry's type, flags, "iflag", rights and who, as
// 32-bit big-endian words. Users and groups are their numeric ids (the
// IDENTIFIER_GROUP flag marks a group); the iflag marks OWNER@, GROUP@ and
// EVERYONE@, whose who is 1, 2 or 3.
const (
	sambaAllow           = 0
	sambaDeny            = 1
	sambaIdentifierGroup = 0x40
	sambaSpecial         = 1
	sambaOwner           = 1
	sambaGroup           = 2
	sambaEveryone        = 3
	sambaFlags           = uint32(knownFlags)
)

// Samba encodes an ACL as Samba's nfs4acl_xattr module reads it.
func Samba(a *ACL) []byte {
	b := make([]byte, 0, 8+20*len(a.Entries))
	b = binary.BigEndian.AppendUint32(b, uint32(a.Flags))
	b = binary.BigEndian.AppendUint32(b, uint32(len(a.Entries)))
	for _, e := range a.Entries {
		typ, flags, iflag, who := uint32(sambaAllow), uint32(e.Flags), uint32(0), uint32(e.ID)
		if e.Deny {
			typ = sambaDeny
		}
		switch e.Kind {
		case Group:
			flags |= sambaIdentifierGroup
		case Owner:
			iflag, who = sambaSpecial, sambaOwner
		case OwningGroup:
			iflag, who, flags = sambaSpecial, sambaGroup, flags|sambaIdentifierGroup
		case Everyone:
			iflag, who = sambaSpecial, sambaEveryone
		}
		for _, w := range []uint32{typ, flags, iflag, uint32(e.Mask), who} {
			b = binary.BigEndian.AppendUint32(b, w)
		}
	}
	return b
}

// FromSamba decodes an ACL Samba's nfs4acl_xattr module wrote. Audit and
// alarm entries, flags and rights TritonDrive does not keep, and entries
// for special ids other than OWNER@, GROUP@ and EVERYONE@ are dropped.
func FromSamba(b []byte) (*ACL, error) {
	word := func() uint32 {
		v := binary.BigEndian.Uint32(b)
		b = b[4:]
		return v
	}
	if len(b) < 8 {
		return nil, invalid("Samba ACL of %d bytes", len(b))
	}
	flags, count := word(), word()
	if uint64(len(b)) != 20*uint64(count) {
		return nil, invalid("Samba ACL of %d entries in %d bytes", count, len(b))
	}
	a := &ACL{Flags: ACLFlags(flags) & knownACLFlags, Entries: []Entry{}}
	for range count {
		typ, eflags, iflag, mask, who := word(), word(), word(), word(), word()
		if typ != sambaAllow && typ != sambaDeny {
			continue
		}
		e := Entry{Deny: typ == sambaDeny, Flags: Flags(eflags & sambaFlags), Mask: Mask(mask) & All}
		switch {
		case iflag&sambaSpecial != 0:
			switch who {
			case sambaOwner:
				e.Kind = Owner
			case sambaGroup:
				e.Kind = OwningGroup
			case sambaEveryone:
				e.Kind = Everyone
			default:
				continue
			}
		case eflags&sambaIdentifierGroup != 0:
			e.Kind, e.ID = Group, int64(who)
		default:
			e.Kind, e.ID = User, int64(who)
		}
		if (e.Kind == User || e.Kind == Group) && e.ID == 0 {
			continue // root: nobody TritonDrive knows
		}
		if e.Flags&InheritOnly != 0 && e.Flags&(FileInherit|DirInherit) == 0 {
			continue
		}
		a.Entries = append(a.Entries, e)
	}
	if len(a.Entries) > MaxEntries {
		return nil, invalid("%d entries; at most %d", len(a.Entries), MaxEntries)
	}
	return a, nil
}
