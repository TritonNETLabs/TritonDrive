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

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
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

// renderConf writes smb.conf. A share is offered to the users who may use
// it and have an SMB password; one nobody can use is left out, since an
// empty "valid users" means everyone. It returns the shares left out, with
// why.
func renderConf(p paths, mount string, port int, users []adapter.SMBUser, shares map[string]map[string]bool) (string, []string) {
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

	# The FUSE mount keeps no Unix permissions, owners or locks: grants
	# decide access, Samba keeps its own locks.
	kernel oplocks = no
	kernel share modes = no
	posix locking = no
	nt acl support = no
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
		// Mac support (ADR-0024), fruit before streams_xattr as it must be;
		// and volume snapshots as Previous Versions (ADR-0021): the mount
		// shows them in a hidden directory at the top of the share, one
		// @GMT-... directory each, in shadow_copy2's default format.
		fmt.Fprintf(&b, "\tvfs objects = catia fruit streams_xattr shadow_copy2\n\tshadow:mountpoint = %s\n\tshadow:snapdir = %s\n\tshadow:sort = desc\n",
			filepath.Join(mount, name), adapter.SnapshotDir)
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

// mergeGroup returns /etc/group with this package's group in it.
func mergeGroup(base []byte) []byte {
	sc := bufio.NewScanner(bytes.NewReader(base))
	for sc.Scan() {
		if f := strings.Split(sc.Text(), ":"); len(f) >= 3 && (f[0] == groupName || f[2] == strconv.Itoa(GID)) {
			return base
		}
	}
	out := append([]byte{}, base...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, fmt.Sprintf("%s:x:%d:\n", groupName, GID)...)
}
