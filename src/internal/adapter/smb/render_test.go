package smb

import (
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

var testUsers = []adapter.SMBUser{
	{Name: "alice", UID: 100001, NT: []byte{0x88, 0x46, 0xf7, 0xea, 0xee, 0x8f, 0xb1, 0x17, 0xad, 0x06, 0xbd, 0xd8, 0x30, 0xb7, 0x58, 0x6c}},
	{Name: "bob", UID: 100002, NT: make([]byte, 16)},
}

func TestRenderConf(t *testing.T) {
	p := paths{dir: "/run/td/smb"}
	conf, skipped := renderConf(p, "/run/td/shares", 4450, testUsers, map[string]map[string]bool{
		"Media":    {"alice": true, "bob": false, "carol": true}, // carol has no SMB password
		"docs":     {"bob": true},
		"nobody":   {"carol": true}, // nobody with an SMB password: left out
		"homes":    {"alice": true}, // a name Samba reserves
		"media":    {"alice": true}, // clashes with Media, which sorts first: SMB names ignore case
		"readonly": {"alice": false},
	}, map[string]bool{"docs": true})
	for _, want := range []string{
		"smb ports = 4450",
		"passdb backend = smbpasswd:/run/td/smb/smbpasswd",
		"username map = /run/td/smb/users.map",
		// tritond runs the RPC servers (ADR-0027).
		"ncalrpc dir = /run/td/smb/ncalrpc\n",
		"rpc start on demand helpers = no",
		"server min protocol = SMB3_00",
		"server smb encrypt = required",
		"ntlm auth = ntlmv2-only",
		"map to guest = Never",
		"invalid users = root",
		"\n[Media]\n\tpath = /run/td/shares/Media\n\tvalid users = td-alice td-bob\n\tread only = yes\n\twrite list = td-alice\n",
		"\n[docs]\n\tpath = /run/td/shares/docs\n\tvalid users = td-bob\n\tread only = yes\n\twrite list = td-bob\n",
		"\n[readonly]\n\tpath = /run/td/shares/readonly\n\tvalid users = td-alice\n\tread only = yes\n\tbrowseable",
		// Mac support (ADR-0024) and Previous Versions (ADR-0021), per share.
		"\tvfs objects = catia fruit streams_xattr nfs4acl_xattr shadow_copy2 glusterfs_fuse\n",
		"\tshadow:mountpoint = /run/td/shares/docs\n\tshadow:snapdir = .tritondrive-snapshots\n\tshadow:sort = desc\n",
		// ACLs (ADR-0026): the volume's, through the attribute the mount answers.
		"nt acl support = yes",
		"\tnfs4acl_xattr:encoding = xdr\n\tnfs4acl_xattr:version = 41\n\tnfs4acl_xattr:xattr_name = user.tritondrive.acl\n",
		"nfs4acl_xattr:validate_mode = no",
		"nfs4:chown = yes",
		// Attributes and links (ADR-0024).
		"store dos attributes = yes",
		"ea support = yes",
		"fruit:metadata = stream",
		"fruit:resource = file",
		"follow symlinks = yes",
		"wide links = no",
		// Locks bind every protocol; leases stay on, but for shares
		// edited over other protocols too (ADR-0028).
		"posix locking = yes",
		"kernel oplocks = no",
		"\tguest ok = no\n\toplocks = no\n\tlevel2 oplocks = no\n\tvfs objects",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("smb.conf lacks %q", want)
		}
	}
	for _, absent := range []string{"[nobody]", "[homes]", "[media]", "carol"} {
		if strings.Contains(conf, absent) {
			t.Errorf("smb.conf has %q", absent)
		}
	}
	if n := strings.Count(conf, "oplocks = no\n"); n != 3 { // the global kernel oplocks, and docs' two
		t.Errorf("oplocks turned off %d times", n)
	}
	if len(skipped) != 2 || !strings.HasPrefix(skipped[0], "homes:") || !strings.HasPrefix(skipped[1], "media: SMB names ignore case, and Media") {
		t.Errorf("skipped = %q", skipped)
	}
	// Nothing but users and shares: the same input, the same file.
	again, _ := renderConf(p, "/run/td/shares", 4450, testUsers, map[string]map[string]bool{
		"Media": {"bob": false, "alice": true, "carol": true}, "docs": {"bob": true}, "nobody": {"carol": true},
		"homes": {"alice": true}, "media": {"alice": true}, "readonly": {"alice": false},
	}, map[string]bool{"docs": true})
	if again != conf {
		t.Error("rendering is not deterministic")
	}
}

func TestRenderAccounts(t *testing.T) {
	when := time.Unix(0x6543210F, 0)
	if got, want := renderPassdb(testUsers, when),
		"td-alice:100001:XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX:8846F7EAEE8FB117AD06BDD830B7586C:[U          ]:LCT-6543210F:\n"+
			"td-bob:100002:XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX:00000000000000000000000000000000:[U          ]:LCT-6543210F:\n"; got != want {
		t.Errorf("smbpasswd =\n%s\nwant\n%s", got, want)
	}
	if got := renderUserMap(testUsers); got != "!td-alice = alice\n!td-bob = bob\n" {
		t.Errorf("user map = %q", got)
	}

	base := "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n" +
		"td-old:x:100009:100000:TritonDrive SMB user:/nonexistent:/usr/sbin/nologin\n"
	got := string(mergePasswd([]byte(base), testUsers))
	want := "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n" +
		"td-alice:x:100001:100000:TritonDrive SMB user:/nonexistent:/usr/sbin/nologin\n" +
		"td-bob:x:100002:100000:TritonDrive SMB user:/nonexistent:/usr/sbin/nologin\n"
	if got != want {
		t.Errorf("passwd =\n%s\nwant\n%s", got, want)
	}
	if again := string(mergePasswd([]byte(got), testUsers)); again != got {
		t.Error("merging twice changed the file")
	}
	if got := string(mergePasswd([]byte(got), nil)); got != "root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n" {
		t.Errorf("without users = %q", got)
	}
	group := "root:x:0:\nusers:x:100:\ntdg-gone:x:200009:td-x\nclash:x:200001:"
	staff := []adapter.SMBGroup{{Name: "staff", GID: 200001, Members: []string{"bob", "alice"}}, {Name: "empty", GID: 200002}}
	g := string(mergeGroup([]byte(group), staff))
	if g != "root:x:0:\nusers:x:100:\ntritondrive:x:100000:\ntdg-staff:x:200001:td-alice,td-bob\ntdg-empty:x:200002:\n" {
		t.Errorf("group = %q", g)
	}
	if string(mergeGroup([]byte(g), staff)) != g {
		t.Error("merging twice changed the file")
	}
	if g := string(mergeGroup([]byte(g), nil)); g != "root:x:0:\nusers:x:100:\ntritondrive:x:100000:\n" {
		t.Errorf("without groups = %q", g)
	}
	// A TritonDrive user called root is never the system's root.
	if UnixName("root") != "td-root" {
		t.Error(UnixName("root"))
	}
}
