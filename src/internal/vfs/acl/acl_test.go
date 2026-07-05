package acl

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const (
	alice = 100001
	bob   = 100002
	carol = 100003
	staff = 200001
	ops   = 200002
)

var (
	aliceW = Who{User: alice}
	bobW   = Who{User: bob, Groups: []int64{staff}}
	carolW = Who{User: carol, Groups: []int64{ops}}
)

func allow(k Kind, id int64, m Mask, f Flags) Entry { return Entry{Kind: k, ID: id, Mask: m, Flags: f} }
func deny(k Kind, id int64, m Mask, f Flags) Entry {
	return Entry{Deny: true, Kind: k, ID: id, Mask: m, Flags: f}
}

// TestGranted: entries in order, the first to mention a right deciding it.
func TestGranted(t *testing.T) {
	a := &ACL{Entries: []Entry{
		deny(User, bob, WriteData, 0),
		allow(Group, staff, Modify, 0),
		allow(User, bob, WriteData, 0), // too late: denied above
		allow(Everyone, 0, ReadData, 0),
		deny(Everyone, 0, ReadData, 0), // too late for everyone's read
		allow(Group, ops, WriteData, InheritOnly|FileInherit),
	}}
	for _, c := range []struct {
		name string
		who  Who
		want Mask
		ok   bool
	}{
		{"staff reads", bobW, ReadData | ReadAttributes, true},
		{"denied before allowed", bobW, WriteData, false},
		{"staff appends", bobW, AppendData | Delete, true},
		{"everyone reads", carolW, ReadData, true},
		{"nobody reads", Who{}, ReadData, true},
		{"inherit-only applies to nothing here", carolW, WriteData, false},
		{"one right missing is a refusal", carolW, ReadData | Delete, false},
		{"synchronize always", Who{}, Synchronize, true},
	} {
		if got := a.Allows(c.who, alice, staff, c.want); got != c.ok {
			t.Errorf("%s: Allows = %v (granted %#x)", c.name, got, a.Granted(c.who, alice, staff))
		}
	}
	// The owner may always read and change the ACL, even when denied.
	own := &ACL{Entries: []Entry{deny(Owner, 0, All, 0)}}
	if g := own.Granted(aliceW, alice, 0); g != ReadACL|WriteACL|Synchronize {
		t.Errorf("owner's rights under a deny-all = %#x", g)
	}
	if g := own.Granted(Who{}, 0, 0); g != Synchronize {
		t.Errorf("nobody owns an unowned file: %#x", g)
	}
	// The owning group and the owner entry follow the file.
	og := &ACL{Entries: []Entry{allow(OwningGroup, 0, ReadData, 0), allow(Owner, 0, WriteData, 0)}}
	if !og.Allows(bobW, alice, staff, ReadData) || og.Allows(bobW, alice, ops, ReadData) || og.Allows(carolW, alice, 0, ReadData) {
		t.Error("owning group")
	}
	if !og.Allows(aliceW, alice, 0, WriteData) || og.Allows(aliceW, bob, 0, WriteData) {
		t.Error("owner entry")
	}
	if (&ACL{}).Allows(aliceW, bob, 0, ReadData) {
		t.Error("an empty ACL let someone in")
	}
}

func TestMode(t *testing.T) {
	a := &ACL{Entries: []Entry{
		allow(User, alice, All, 0),
		allow(Group, staff, ReadExecute, 0),
		allow(Everyone, 0, ReadData, 0),
	}}
	if m := a.Mode(alice, staff); m != 0o754 {
		t.Errorf("Mode = %o", m)
	}
	if m := a.Mode(0, 0); m != 0o444 {
		t.Errorf("Mode of an unowned file without a group = %o", m)
	}
}

func TestNormalize(t *testing.T) {
	a := &ACL{Flags: AutoInherited, Entries: []Entry{
		allow(Owner, 0, All, 0),
		allow(OwningGroup, 0, Read, Inherited),
		allow(Owner, 0, Modify, FileInherit|DirInherit),
		allow(Owner, 0, All, FileInherit|InheritOnly), // CREATOR OWNER: stays
		allow(Everyone, 0, Read, 0),
	}}
	n := Normalize(a, alice, staff)
	want := []Entry{
		allow(User, alice, All, 0),
		allow(Group, staff, Read, Inherited),
		allow(User, alice, Modify, 0),
		allow(Owner, 0, Modify, FileInherit|DirInherit|InheritOnly),
		allow(Owner, 0, All, FileInherit|InheritOnly),
		allow(Everyone, 0, Read, 0),
	}
	if fmt.Sprint(n.Entries) != fmt.Sprint(want) || n.Flags != AutoInherited {
		t.Errorf("Normalize =\n%v\nwant\n%v", n.Entries, want)
	}
	// Bob takes the file over: alice keeps what was hers.
	if !n.Allows(aliceW, bob, staff, All) || n.Allows(Who{User: bob}, bob, 0, Delete) {
		t.Error("rights followed the owner")
	}
	if u := Normalize(a, 0, 0); len(u.Entries) != len(a.Entries)+0 || u.Entries[0].Kind != Owner {
		t.Errorf("an unowned file's owner entries = %v", u.Entries)
	}
	if Normalize(nil, alice, staff) != nil {
		t.Error("Normalize(nil)")
	}
}

func TestInherit(t *testing.T) {
	parent := &ACL{Flags: AutoInherited | Protected, Entries: []Entry{
		allow(User, alice, All, FileInherit|DirInherit),                  // this folder, subfolders and files
		allow(Group, staff, Read, DirInherit),                            // subfolders only
		allow(Group, ops, ReadData, FileInherit),                         // files only, all the way down
		allow(Everyone, 0, ReadData, FileInherit|DirInherit|NoPropagate), // one level
		allow(Owner, 0, Modify, FileInherit|DirInherit|InheritOnly),      // CREATOR OWNER
		deny(User, carol, Delete, 0),                                     // this folder only
	}}
	file := Inherit(parent, false, bob, staff)
	wantFile := []Entry{
		allow(User, alice, All, Inherited),
		allow(Group, ops, ReadData, Inherited),
		allow(Everyone, 0, ReadData, Inherited),
		allow(User, bob, Modify, Inherited),
	}
	if fmt.Sprint(file.Entries) != fmt.Sprint(wantFile) || file.Flags != AutoInherited {
		t.Errorf("file =\n%v\nwant\n%v (flags %v)", file.Entries, wantFile, file.Flags)
	}
	dir := Inherit(parent, true, bob, staff)
	wantDir := []Entry{
		allow(User, alice, All, FileInherit|DirInherit|Inherited),
		allow(Group, staff, Read, DirInherit|Inherited),
		allow(Group, ops, ReadData, FileInherit|InheritOnly|Inherited),
		allow(Everyone, 0, ReadData, Inherited),
		allow(User, bob, Modify, Inherited),
		allow(Owner, 0, Modify, FileInherit|DirInherit|InheritOnly|Inherited),
	}
	if fmt.Sprint(dir.Entries) != fmt.Sprint(wantDir) {
		t.Errorf("dir =\n%v\nwant\n%v", dir.Entries, wantDir)
	}
	// Two levels down: the one-level entry is gone, files-only still passes.
	sub := Inherit(dir, false, carol, 0)
	wantSub := []Entry{
		allow(User, alice, All, Inherited),
		allow(Group, ops, ReadData, Inherited),
		allow(User, carol, Modify, Inherited),
	}
	if fmt.Sprint(sub.Entries) != fmt.Sprint(wantSub) {
		t.Errorf("two levels down =\n%v\nwant\n%v", sub.Entries, wantSub)
	}
	// Nothing to inherit: the owner gets full control.
	none := Inherit(&ACL{Entries: []Entry{allow(Everyone, 0, All, 0)}}, false, bob, 0)
	if len(none.Entries) != 1 || none.Entries[0] != allow(User, bob, All, 0) {
		t.Errorf("nothing inheritable = %v", none.Entries)
	}
	if Inherit(nil, true, bob, 0) != nil {
		t.Error("no ACL inherited one")
	}
	for _, a := range []*ACL{file, dir, sub, none} {
		if err := a.Validate(); err != nil {
			t.Error(err)
		}
	}
}

func TestDropsOnlyInherited(t *testing.T) {
	cur := &ACL{Flags: AutoInherited, Entries: []Entry{allow(User, alice, All, Inherited), allow(Group, staff, Read, FileInherit|Inherited)}}
	samba := &ACL{Entries: []Entry{allow(User, alice, All, 0), allow(Group, staff, Read, FileInherit)}}
	if !DropsOnlyInherited(cur, samba) {
		t.Error("Samba's rewrite was taken for a change")
	}
	for name, next := range map[string]*ACL{
		"protected":       {Flags: Protected, Entries: samba.Entries},
		"another right":   {Entries: []Entry{allow(User, alice, Read, 0), allow(Group, staff, Read, FileInherit)}},
		"another entry":   {Entries: []Entry{allow(User, alice, All, 0)}},
		"an added mark":   {Entries: []Entry{allow(User, alice, All, Inherited), allow(Group, staff, Read, FileInherit|Inherited|NoPropagate)}},
		"a new ACL flag":  {Flags: Defaulted, Entries: samba.Entries},
		"nothing current": nil,
	} {
		if DropsOnlyInherited(cur, next) {
			t.Errorf("%s: taken for Samba's rewrite", name)
		}
	}
	if DropsOnlyInherited(nil, samba) {
		t.Error("no current ACL")
	}
}

func TestEncoding(t *testing.T) {
	a := &ACL{Flags: AutoInherited, Entries: []Entry{
		deny(User, 4294967295, Delete, 0),
		allow(Group, staff, Modify, FileInherit|DirInherit|Inherited),
		allow(Owner, 0, All, FileInherit|InheritOnly),
		allow(OwningGroup, 0, Read, 0),
		allow(Everyone, 0, ReadData, 0),
	}}
	b := Encode(a)
	got, err := Decode(b)
	if err != nil || !Equal(a, got) {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	if empty, err := Decode(Encode(&ACL{})); err != nil || empty == nil || len(empty.Entries) != 0 {
		t.Errorf("an empty ACL = %+v, %v; want empty, not nil", empty, err)
	}
	if Encode(nil) != nil {
		t.Error("Encode(nil)")
	}
	if n, err := Decode(nil); n != nil || err != nil {
		t.Error("Decode(nil)")
	}
	// Every truncation and a stray byte are refused, as are bad entries.
	for i := 1; i < len(b); i++ {
		if _, err := Decode(b[:i]); !errors.Is(err, ErrInvalid) {
			t.Errorf("truncated to %d: %v", i, err)
		}
	}
	for name, bad := range map[string][]byte{
		"a stray byte": append(Encode(a), 0),
		"version 2":    append([]byte{2}, b[1:]...),
		"unknown kind": Encode(&ACL{Entries: []Entry{{Kind: 9, Mask: 1}}}),
		"user 0":       Encode(&ACL{Entries: []Entry{allow(User, 0, 1, 0)}}),
		"owner's id":   Encode(&ACL{Entries: []Entry{allow(Owner, 5, 1, 0)}}),
		"rights":       Encode(&ACL{Entries: []Entry{allow(Everyone, 0, 0x200, 0)}}),
		"flags":        Encode(&ACL{Entries: []Entry{allow(Everyone, 0, 1, 0x10)}}),
		"ACL flags":    Encode(&ACL{Flags: 8}),
		"lone IO":      Encode(&ACL{Entries: []Entry{allow(Everyone, 0, 1, InheritOnly)}}),
		"deny 2":       {1, 0, 1, 2, byte(Everyone), 0, 1, 0},
		"too many":     Encode(&ACL{Entries: make([]Entry, MaxEntries+1)}),
	} {
		if _, err := Decode(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSamba decodes ACLs Samba 4.17's nfs4acl_xattr wrote through the FUSE
// mount for smbcacls, and encodes them back byte for byte.
func TestSamba(t *testing.T) {
	for name, c := range map[string]struct {
		blob string
		want []Entry
	}{
		// Alice full control, staff change and CREATOR OWNER full control
		// on this folder, subfolders and files.
		"folder": {
			"0000000000000003000000000000000b00000001001f01ff00000001000000000000004300000000001301ff00030d41000000000000000300000000001f01ff000186a1",
			[]Entry{
				allow(Owner, 0, All, FileInherit|DirInherit|InheritOnly),
				allow(Group, staff, 0x1301ff, FileInherit|DirInherit),
				allow(User, alice, All, FileInherit|DirInherit),
			},
		},
		// Bob's folder under one with CREATOR OWNER: OWNER@ for bob, the
		// inherit-only OWNER@, staff change, alice full.
		"creator owner": {
			"0000000000000004000000000000000000000001001f01ff00000001000000000000000b00000001001f01ff00000001000000000000004300000000001301ff00030d41000000000000000300000000001f01ff000186a1",
			[]Entry{
				allow(Owner, 0, All, 0),
				allow(Owner, 0, All, FileInherit|DirInherit|InheritOnly),
				allow(Group, staff, 0x1301ff, FileInherit|DirInherit),
				allow(User, alice, All, FileInherit|DirInherit),
			},
		},
		// A deny for bob before staff's read and the owner's full control.
		"deny": {
			"0000000000000003000000010000000000000000001200a9000186a2000000000000004000000000001200a900030d41000000000000000000000001001f01ff00000001",
			[]Entry{
				deny(User, bob, ReadExecute, 0),
				allow(Group, staff, ReadExecute, 0),
				allow(Owner, 0, All, 0),
			},
		},
	} {
		raw, _ := hex.DecodeString(strings.ReplaceAll(c.blob, " ", ""))
		a, err := FromSamba(raw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.want != nil && fmt.Sprint(a.Entries) != fmt.Sprint(c.want) {
			t.Errorf("%s =\n%v\nwant\n%v", name, a.Entries, c.want)
		}
		if err := a.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if back := hex.EncodeToString(Samba(a)); back != c.blob {
			t.Errorf("%s: encoded back as\n%s\nnot\n%s", name, back, c.blob)
		}
	}
	// What TritonDrive keeps but Samba never wrote above: GROUP@,
	// EVERYONE@, inherited marks and ACL flags.
	a := &ACL{Flags: AutoInherited | Protected, Entries: []Entry{
		allow(OwningGroup, 0, Read, Inherited), allow(Everyone, 0, ReadData, FileInherit|NoPropagate),
	}}
	if got, err := FromSamba(Samba(a)); err != nil || !Equal(a, got) {
		t.Errorf("round trip = %+v, %v", got, err)
	}
	// Dropped: audit entries, root, unknown special ids, lone inherit-only
	// and unknown bits; refused: damage.
	words := func(w ...uint32) []byte {
		var b []byte
		for _, x := range w {
			b = append(b, byte(x>>24), byte(x>>16), byte(x>>8), byte(x))
		}
		return b
	}
	got, err := FromSamba(words(0x10, 6,
		2, 0, 0, 1, alice, // audit
		0, 0, 0, 1, 0, // root
		0, 0, 1, 1, 9, // special id 9
		0, 8, 0, 1, alice, // inherit-only, inherited by nothing
		0, 0x30|1, 0, 0x10000000|1, bob, // audit flags, a generic right
		1, 0, 0, 2, carol,
	))
	want := []Entry{allow(User, bob, 1, FileInherit), deny(User, carol, 2, 0)}
	if err != nil || fmt.Sprint(got.Entries) != fmt.Sprint(want) || got.Flags != 0 {
		t.Errorf("filtered = %+v, %v; want %v", got, err, want)
	}
	for name, bad := range map[string][]byte{
		"short":     words(0),
		"truncated": words(0, 1, 0, 0, 0, 1),
		"too long":  append(words(0, 0), 0),
	} {
		if _, err := FromSamba(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
