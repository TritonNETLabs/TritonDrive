package smb

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// What Samba is given is rendered here, as plain functions of the users and
// shares, so it can be checked without Samba.

// GID is the group every SMB user's Unix account belongs to.
const GID = 100000

// groupName is that group's name.
const groupName = "tritondrive"

// gecos marks the Unix accounts this package owns in /etc/passwd.
const gecos = "TritonDrive SMB user"

// UnixName is the Unix account Samba acts as for a TritonDrive user. The
// prefix keeps TritonDrive names from ever meaning a system account: a
// user called root is td-root.
func UnixName(user string) string { return "td-" + user }

// GroupUnixName is the Unix group of a TritonDrive group; its prefix marks
// the groups this package owns in /etc/group.
func GroupUnixName(group string) string { return groupPrefix + group }

const groupPrefix = "tdg-"

// reserved are section names smb.conf gives a meaning of their own.
var reserved = map[string]bool{"global": true, "homes": true, "printers": true, "print$": true, "ipc$": true}

// paths are the files and directories Samba uses, under one directory.
type paths struct {
	dir string // holds everything below
}

func (p paths) conf() string        { return filepath.Join(p.dir, "smb.conf") }
func (p paths) passdb() string      { return filepath.Join(p.dir, "smbpasswd") }
func (p paths) usermap() string     { return filepath.Join(p.dir, "users.map") }
func (p paths) sub(n string) string { return filepath.Join(p.dir, n) }

// pipe is where Samba's RPC servers take the named pipe n.
func (p paths) pipe(n string) string { return filepath.Join(p.dir, "ncalrpc", "np", n) }

// pidDir is the pid directory of the samba-dcerpcd running RPC server prog.
func (p paths) pidDir(prog string) string { return filepath.Join(p.dir, "pid", prog) }

// renderConf writes smb.conf. A share is offered to the users who may use
// it and have an SMB password; one nobody can use is left out, since an
// empty "valid users" means everyone. Clients of the shares in uncached
// cache nothing. It returns the shares left out, with why.
func renderConf(p paths, mount string, port int, users []adapter.SMBUser, shares map[string]map[string]bool, uncached map[string]bool) (string, []string) {
	has := map[string]bool{}
	for _, u := range users {
		has[u.Name] = true
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Written by tritond: changes here are overwritten.
[global]
	server role = standalone server
	server string = TritonDrive
	workgroup = WORKGROUP
	netbios name = TRITONDRIVE
	disable netbios = yes
	smb ports = %d
	security = user
	passdb backend = smbpasswd:%s
	username map = %s
	invalid users = root
	map to guest = Never
	restrict anonymous = 2
	access based share enum = yes

	# SMB3 only, always encrypted; NTLMv2 only.
	server min protocol = SMB3_00
	server smb encrypt = required
	server signing = mandatory
	ntlm auth = ntlmv2-only
	lanman auth = no

	private dir = %s
	lock directory = %s
	state directory = %s
	cache directory = %s
	pid directory = %s
	ncalrpc dir = %s
	# tritond runs Samba's RPC servers, each in a samba-dcerpcd of its own
	# (ADR-0027): smbd must not start them.
	rpc start on demand helpers = no
	usershare path =
	log level = 1

	load printers = no
	printing = bsd
	printcap name = /dev/null
	disable spoolss = yes
	host msdfs = no
	unix password sync = no
	pam password change = no
	obey pam restrictions = no

	# The FUSE mount keeps no Unix permissions: grants and ACLs decide
	# access. ACLs are the volume's (ADR-0026): nfs4acl_xattr, in each
	# share, reads and writes them through an extended attribute the mount
	# answers. Byte-range locks reach the mount as POSIX locks, which bind
	# the other protocols (ADR-0028). Share modes and leases stay Samba's:
	# kernel oplocks would turn SMB2 leases off.
	kernel oplocks = no
	kernel share modes = no
	posix locking = yes
	nt acl support = yes
	map archive = no
	map hidden = no
	map system = no
	map readonly = no
	unix extensions = no
	# It keeps user.* extended attributes (ADR-0024): DOS attributes,
	# Windows extended attributes and streams, and Mac metadata.
	store dos attributes = yes
	ea support = yes
	# Mac clients: Finder info and other streams in extended attributes,
	# resource forks in ._ files Macs never see over SMB, and the empty
	# ones Macs leave behind removed.
	fruit:metadata = stream
	fruit:resource = file
	fruit:wipe_intentionally_left_blank_rfork = yes
	fruit:delete_empty_adfiles = yes
	# A new owner or group sent alone is set. Since Samba 4.22.6, fruit
	# ignores any security descriptor sent without ACL entries -- meant for
	# Macs that send an empty ACL -- and an owner alone has none: taking
	# ownership would report success and change nothing (ADR-0026).
	fruit:ignore_zero_aces = no
	# A client's flush stores its writes; files Samba keeps open are also
	# stored when their writes pause.
	strict sync = yes
	# Symbolic links are followed, but never out of their share.
	follow symlinks = yes
	wide links = no
	allow insecure wide links = no
	create mask = 0666
	directory mask = 0777
`, port, p.passdb(), p.usermap(), p.sub("private"), p.sub("lock"), p.sub("state"), p.sub("cache"), p.sub("pid"), p.sub("ncalrpc"))

	var skipped []string
	names := make([]string, 0, len(shares))
	for n := range shares {
		names = append(names, n)
	}
	sort.Strings(names)
	seen := map[string]string{}
	for _, name := range names {
		low := strings.ToLower(name)
		switch {
		case reserved[low]:
			skipped = append(skipped, name+": the name means something else to Samba")
			continue
		case seen[low] != "":
			skipped = append(skipped, name+": SMB names ignore case, and "+seen[low]+" has it")
			continue
		}
		seen[low] = name
		var read, write []string
		for u, w := range shares[name] {
			switch {
			case !has[u]:
			case w:
				write = append(write, UnixName(u))
			default:
				read = append(read, UnixName(u))
			}
		}
		if len(read)+len(write) == 0 {
			continue // nobody with an SMB password may use it
		}
		sort.Strings(read)
		sort.Strings(write)
		fmt.Fprintf(&b, "\n[%s]\n\tpath = %s\n\tvalid users = %s\n\tread only = yes\n",
			name, filepath.Join(mount, name), strings.Join(append(append([]string{}, write...), read...), " "))
		if len(write) > 0 {
			fmt.Fprintf(&b, "\twrite list = %s\n", strings.Join(write, " "))
		}
		b.WriteString("\tbrowseable = yes\n\tguest ok = no\n")
		if uncached[name] {
			// Edited over other protocols too: clients cache nothing, so
			// they never show old content (ADR-0028).
			b.WriteString("\toplocks = no\n\tlevel2 oplocks = no\n")
		}
		// Mac support (ADR-0024), fruit before streams_xattr as it must be;
		// and volume snapshots as Previous Versions (ADR-0021): the mount
		// shows them in a hidden directory at the top of the share, one
		// @GMT-... directory each, in shadow_copy2's default format.
		// ACLs (ADR-0026): Samba's Windows ACLs as NFSv4.1 ACLs with
		// numeric ids, in the attribute the mount answers from the
		// volume's; owners may be changed, by the mount's rules; the
		// mode is not checked against the ACL, which snapshots' read-only
		// modes would fail.
		// Names in another case (ADR-0033): glusterfs_fuse, last, asks the
		// mount for a name not found as typed -- one extended attribute,
		// answered from an index -- where Samba would read the whole
		// folder, as it does for every file it creates.
		fmt.Fprintf(&b, "\tvfs objects = catia fruit streams_xattr nfs4acl_xattr shadow_copy2 glusterfs_fuse\n"+
			"\tnfs4acl_xattr:encoding = xdr\n\tnfs4acl_xattr:version = 41\n\tnfs4acl_xattr:xattr_name = %s\n"+
			"\tnfs4acl_xattr:validate_mode = no\n\tnfs4acl_xattr:default acl style = everyone\n\tnfs4:chown = yes\n"+
			"\tshadow:mountpoint = %s\n\tshadow:snapdir = %s\n\tshadow:sort = desc\n",
			acl.SambaAttr, filepath.Join(mount, name), adapter.SnapshotDir)
	}
	return b.String(), skipped
}

// renderPassdb writes the smbpasswd file: each user's Unix name, user id
// and NT hash.
func renderPassdb(users []adapter.SMBUser, now time.Time) string {
	var b strings.Builder
	lct := fmt.Sprintf("LCT-%08X", now.Unix())
	for _, u := range users {
		fmt.Fprintf(&b, "%s:%d:%s:%s:[U          ]:%s:\n",
			UnixName(u.Name), u.UID, strings.Repeat("X", 32), strings.ToUpper(hex.EncodeToString(u.NT)), lct)
	}
	return b.String()
}

// renderUserMap maps the names people sign in with to their Unix names.
func renderUserMap(users []adapter.SMBUser) string {
	var b strings.Builder
	for _, u := range users {
		fmt.Fprintf(&b, "!%s = %s\n", UnixName(u.Name), u.Name)
	}
	return b.String()
}

// mergePasswd returns /etc/passwd with this package's accounts replaced by
// one per user.
func mergePasswd(base []byte, users []adapter.SMBUser) []byte {
	var b bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(base))
	for sc.Scan() {
		line := sc.Text()
		if f := strings.Split(line, ":"); len(f) >= 5 && f[4] == gecos {
			continue
		}
		b.WriteString(line + "\n")
	}
	for _, u := range users {
		fmt.Fprintf(&b, "%s:x:%d:%d:%s:/nonexistent:/usr/sbin/nologin\n", UnixName(u.Name), u.UID, GID, gecos)
	}
	return b.Bytes()
}

// mergeGroup returns /etc/group with this package's groups in it: the one
// every SMB user is in, and one for each TritonDrive group, with its
// members, so their SMB sessions are in it (ADR-0026). Groups of the same
// name or id as one of these are replaced.
func mergeGroup(base []byte, groups []adapter.SMBGroup) []byte {
	ours := map[string]bool{groupName: true}
	ids := map[string]bool{strconv.Itoa(GID): true}
	for _, g := range groups {
		ours[GroupUnixName(g.Name)], ids[strconv.FormatInt(g.GID, 10)] = true, true
	}
	var b bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(base))
	for sc.Scan() {
		if f := strings.Split(sc.Text(), ":"); len(f) >= 3 && (ours[f[0]] || ids[f[2]] || strings.HasPrefix(f[0], groupPrefix)) {
			continue
		}
		b.WriteString(sc.Text() + "\n")
	}
	fmt.Fprintf(&b, "%s:x:%d:\n", groupName, GID)
	for _, g := range groups {
		members := make([]string, len(g.Members))
		for i, m := range g.Members {
			members[i] = UnixName(m)
		}
		sort.Strings(members)
		fmt.Fprintf(&b, "%s:x:%d:%s\n", GroupUnixName(g.Name), g.GID, strings.Join(members, ","))
	}
	return b.Bytes()
}
