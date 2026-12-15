package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

var shareName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Access is one user's access to a share.
type Access struct {
	User     string `json:"user"`
	Writable bool   `json:"writable"`
}

// NFSAccess lets NFS clients in a network use a share. NFS has no user
// sign-in: the server trusts the client's address, and the clients act as
// one user, whatever user ids they send (ADR-0026).
type NFSAccess struct {
	// Network is an address or a CIDR prefix, such as 192.168.1.0/24.
	Network  string `json:"network"`
	Writable bool   `json:"writable"`
	// User is who the clients act as -- the owner of what they make, and
	// whom permissions are checked for; "" for nobody.
	User string `json:"user,omitempty"`
}

// Share exposes a folder of a volume to users over WebDAV, SFTP and SMB,
// and to networks over NFS.
type Share struct {
	Name       string      `json:"name"`
	Volume     string      `json:"volume"`
	Path       string      `json:"path"`
	Access     []Access    `json:"access"`
	NFSClients []NFSAccess `json:"nfs_clients"`
	// SMBNoCaching keeps SMB clients from caching the share's files, so
	// they see changes made over other protocols at once (ADR-0028).
	SMBNoCaching bool `json:"smb_no_caching"`
	// NFSWait has NFS clients wait while the share's volume is locked:
	// they are told to try again later rather than refused (ADR-0046).
	NFSWait bool `json:"nfs_wait"`
	// Links lets the share's users make public links in it (ADR-0061).
	// In a user's own list of shares, it is also false while links are
	// off for the node.
	Links   bool      `json:"links"`
	Created time.Time `json:"created"`
	// Maker is who made the share as a bucket over S3 (ADR-0072); "" for a
	// share made here.
	Maker string `json:"maker,omitempty"`
	// Versioning is the share's S3 versioning (ADR-0073): "Enabled",
	// "Suspended", or "" if it was never turned on.
	Versioning string `json:"versioning,omitempty"`
	// ObjectLock is the share's S3 Object Lock (ADR-0074); nil if it was
	// never turned on.
	ObjectLock *ObjectLock `json:"object_lock,omitempty"`
	// LifecycleRules is how many S3 lifecycle rules the share has
	// (ADR-0075).
	LifecycleRules int `json:"lifecycle_rules,omitempty"`
	// Policy says the share has an S3 bucket policy, and Public that it
	// lets anyone read the share over S3 without a key, while public
	// buckets are on (ADR-0076).
	Policy bool `json:"policy,omitempty"`
	Public bool `json:"public,omitempty"`
	// WebDAV is the address to map as a network drive; SFTP the address
	// for SFTP clients (user@ goes before the host); SMB and NFS are
	// smb:// and nfs:// addresses. Each is empty when the node does not
	// serve that protocol; WebDAV is relative when the public URL is
	// unknown. S3 is the S3 endpoint, where the share is the bucket of its
	// name (ADR-0032).
	WebDAV string `json:"webdav"`
	SFTP   string `json:"sftp,omitempty"`
	SMB    string `json:"smb,omitempty"`
	NFS    string `json:"nfs,omitempty"`
	S3     string `json:"s3,omitempty"`
}

// ShareRequest creates or changes a share.
type ShareRequest struct {
	Name       string      `json:"name"`
	Volume     string      `json:"volume"`
	Path       string      `json:"path"`
	Access     []Access    `json:"access"`
	NFSClients []NFSAccess `json:"nfs_clients"`
	// SMBNoCaching, if set, says whether SMB clients may not cache the
	// share's files. Left out, a new share does not let them -- a share is
	// edited over several protocols unless said otherwise (ADR-0036) -- and
	// a changed one keeps what it had.
	SMBNoCaching *bool `json:"smb_no_caching,omitempty"`
	// NFSWait, if set, says whether NFS clients wait while the share's
	// volume is locked. Left out, a new share's are refused and a changed
	// one keeps what it had (ADR-0046).
	NFSWait *bool `json:"nfs_wait,omitempty"`
	// Links, if set, says whether the share's users may make public links
	// in it. Left out, a new share's may not and a changed one keeps what
	// it had (ADR-0061).
	Links *bool `json:"links,omitempty"`
}

// host is the address network drives connect to: the NAS address, else
// the public URL's host name, else localhost.
func (s *Server) host() string {
	if s.cfg.NASAddress != "" {
		return s.cfg.NASAddress
	}
	if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "localhost"
}

// urlHost is host as an address writes it: an IPv6 address in brackets.
func urlHost(host string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func (s *Server) addresses(sh *Share) {
	sh.WebDAV = "/dav/" + sh.Name + "/"
	if s.cfg.PublicURL != "" {
		sh.WebDAV = strings.TrimRight(s.cfg.PublicURL, "/") + sh.WebDAV
	}
	host := urlHost(s.host())
	if s.cfg.SFTPPort > 0 {
		sh.SFTP = fmt.Sprintf("sftp://%s:%d/%s", host, s.cfg.SFTPPort, sh.Name)
	}
	if s.cfg.SMB {
		sh.SMB = fmt.Sprintf("smb://%s/%s", host, sh.Name)
	}
	if s.cfg.NFSPort > 0 {
		sh.NFS = fmt.Sprintf("nfs://%s:%d/%s", host, s.cfg.NFSPort, sh.Name)
	}
	sh.S3 = s.cfg.S3URL
}

// Shares lists every share.
func (s *Server) Shares(ctx context.Context) ([]Share, error) {
	var out []Share
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Shares()
		for _, r := range all {
			sh := Share{Name: r.Name, Volume: r.Volume, Path: r.Path, Created: r.Created, Access: []Access{}, NFSClients: []NFSAccess{}, SMBNoCaching: r.SMBNoCaching, NFSWait: r.NFSWait,
				Links: r.Links, Maker: r.Maker, Versioning: r.Versioning, ObjectLock: objectLockOf(r.ObjectLock), LifecycleRules: lifecycleRules(r.Lifecycle)}
			if p, ok := decodePolicy(r.Policy); ok {
				sh.Policy, sh.Public = true, p.Public
			}
			for _, a := range r.Access {
				sh.Access = append(sh.Access, Access(a))
			}
			for _, n := range r.NFS {
				sh.NFSClients = append(sh.NFSClients, NFSAccess(n))
			}
			s.addresses(&sh)
			out = append(out, sh)
		}
		return err
	})
	return out, err
}

func toStoreAccess(access []Access) []systemstore.Access {
	out := make([]systemstore.Access, len(access))
	for i, a := range access {
		out[i] = systemstore.Access(a)
	}
	return out
}

// Share returns one share.
func (s *Server) Share(ctx context.Context, name string) (Share, error) {
	all, err := s.Shares(ctx)
	if err != nil {
		return Share{}, err
	}
	for _, sh := range all {
		if sh.Name == name {
			return sh, nil
		}
	}
	return Share{}, fmt.Errorf("%w: share %s", ErrNotFound, name)
}

// prepare validates a share request and creates its folder.
func (s *Server) prepare(ctx context.Context, req *ShareRequest) error {
	if !shareName.MatchString(req.Name) {
		return invalid("share names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	req.Path = path.Clean("/" + req.Path)
	if strings.IndexByte(req.Path, 0) >= 0 {
		return invalid("invalid folder")
	}
	seen := map[string]bool{}
	for _, a := range req.Access {
		if seen[a.User] {
			return invalid("user %s is listed twice", a.User)
		}
		seen[a.User] = true
	}
	nfs, err := cleanNFS(req.NFSClients)
	if err != nil {
		return err
	}
	req.NFSClients = nfs
	vol, err := s.Volume(ctx, req.Volume)
	if err != nil {
		return err
	}
	return vol.MkdirAll(ctx, req.Path, 0o755)
}

// CreateShare creates a share, creating its folder if needed.
func (s *Server) CreateShare(ctx context.Context, req ShareRequest) (Share, error) {
	if err := s.prepare(ctx, &req); err != nil {
		return Share{}, err
	}
	noCaching := true // edited over several protocols unless said otherwise (ADR-0036)
	if req.SMBNoCaching != nil {
		noCaching = *req.SMBNoCaching
	}
	wait := req.NFSWait != nil && *req.NFSWait
	links := req.Links != nil && *req.Links
	err := s.update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: req.Name, Volume: req.Volume, Path: req.Path,
			Created: s.now(), Access: toStoreAccess(req.Access), NFS: toStoreNFS(req.NFSClients), SMBNoCaching: noCaching, NFSWait: wait, Links: links})
		return err
	})
	if errors.Is(err, systemstore.ErrExists) {
		return Share{}, fmt.Errorf("%w: share %s exists", ErrConflict, req.Name)
	}
	if err != nil {
		return Share{}, err
	}
	s.changes.notify()
	s.privateChanged(ctx)
	c := shareChanges(systemstore.Share{}, systemstore.Share{Volume: req.Volume, Path: req.Path, Access: toStoreAccess(req.Access),
		NFS: toStoreNFS(req.NFSClients), SMBNoCaching: noCaching, NFSWait: wait, Links: links})
	for i := range c {
		c[i].From = ""
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "share.add", Text: "Added share " + req.Name + " on volume " + req.Volume + ".", Changes: c})
	return s.Share(ctx, req.Name)
}

// shareChanges says what differs between two versions of a share.
func shareChanges(was, now systemstore.Share) changes {
	access := func(as []systemstore.Access) string {
		var out []string
		for _, a := range as {
			if a.Writable {
				out = append(out, a.User+" (read and write)")
			} else {
				out = append(out, a.User+" (read only)")
			}
		}
		return list(out)
	}
	nfs := func(ns []systemstore.NFSAccess) string {
		var out []string
		for _, n := range ns {
			s := n.Network
			if n.Writable {
				s += " (read and write"
			} else {
				s += " (read only"
			}
			if n.User != "" {
				s += ", as " + n.User
			}
			out = append(out, s+")")
		}
		return list(out)
	}
	var c changes
	c.add("Volume", was.Volume, now.Volume)
	c.add("Folder", was.Path, now.Path)
	c.add("Users", access(was.Access), access(now.Access))
	c.add("NFS clients", nfs(was.NFS), nfs(now.NFS))
	c.add("SMB clients keep no copies", yesNo(was.SMBNoCaching), yesNo(now.SMBNoCaching))
	c.add("NFS clients wait while locked", yesNo(was.NFSWait), yesNo(now.NFSWait))
	c.add("Users may make public links", yesNo(was.Links), yesNo(now.Links))
	return c
}

// UpdateShare changes a share's volume, folder and access list.
func (s *Server) UpdateShare(ctx context.Context, name string, req ShareRequest) (Share, error) {
	req.Name = name
	if err := s.prepare(ctx, &req); err != nil {
		return Share{}, err
	}
	if err := s.keepsLocked(ctx, name, func(sh systemstore.Share) bool { return sh.Volume != req.Volume || sh.Path != req.Path }); err != nil {
		return Share{}, err
	}
	var was, now systemstore.Share
	err := s.update(ctx, func(tx systemstore.Tx) error {
		// Options left out are as they were.
		all, err := tx.Shares()
		if err != nil {
			return err
		}
		var noCaching, wait, links bool
		for _, sh := range all {
			if sh.Name == name {
				was, noCaching, wait, links = sh, sh.SMBNoCaching, sh.NFSWait, sh.Links
			}
		}
		if req.Links != nil {
			links = *req.Links
		}
		if req.SMBNoCaching != nil {
			noCaching = *req.SMBNoCaching
		}
		if req.NFSWait != nil {
			wait = *req.NFSWait
		}
		now = systemstore.Share{Name: name, Volume: req.Volume, Path: req.Path, Access: toStoreAccess(req.Access), NFS: toStoreNFS(req.NFSClients),
			SMBNoCaching: noCaching, NFSWait: wait, Links: links}
		return tx.UpdateShare(now)
	})
	if err != nil {
		return Share{}, err
	}
	s.changes.notify()
	s.privateChanged(ctx)
	if c := shareChanges(was, now); len(c) > 0 {
		s.Record(ctx, Entry{Area: AreaShares, Action: "share.change", Text: "Changed share " + name + ".", Changes: c})
	} else {
		s.unchanged(ctx)
	}
	return s.Share(ctx, name)
}

// DeleteShare removes a share. Its folder and files stay in the volume;
// but a bucket holding files locked in compliance mode stays too
// (ADR-0074).
func (s *Server) DeleteShare(ctx context.Context, name string) error {
	if err := s.keepsLocked(ctx, name, func(systemstore.Share) bool { return true }); err != nil {
		return err
	}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteShare(name) }); err != nil {
		return err
	}
	s.changes.notify()
	s.privateChanged(ctx)
	s.Record(ctx, Entry{Area: AreaShares, Action: "share.delete", Text: "Deleted share " + name + ". Its files stay in the volume."})
	return nil
}

func (s *Server) grants(ctx context.Context, user string) (out []systemstore.Grant, err error) {
	err = s.view(ctx, func(tx systemstore.Tx) error {
		out, err = tx.GrantsFor(user)
		return err
	})
	return out, err
}

// actorOf returns who a user acts as on shares: their user id and their
// groups' ids (ADR-0026). A user without an id -- none, for "" -- is
// nobody.
func actorOf(tx systemstore.Tx, user string) (vfs.Actor, error) {
	if user == "" {
		return vfs.Actor{}, nil
	}
	u, err := tx.UserByName(user)
	if errors.Is(err, systemstore.ErrNotFound) {
		return vfs.Actor{}, nil
	}
	if err != nil {
		return vfs.Actor{}, err
	}
	gs, err := tx.GroupsOf(user)
	if err != nil {
		return vfs.Actor{}, err
	}
	a := vfs.Actor{User: u.UID}
	for _, g := range gs {
		a.Groups = append(a.Groups, g.GID)
	}
	return a, nil
}

// Actor returns who a user acts as on shares.
func (s *Server) Actor(ctx context.Context, user string) (a vfs.Actor, err error) {
	err = s.view(ctx, func(tx systemstore.Tx) error {
		a, err = actorOf(tx, user)
		return err
	})
	return a, err
}

// Grants implements adapter.Directory: the shares a user may access, with
// their volumes opened. Shares whose volume is gone are left out. Kept until
// the next change (accessCache).
func (s *Server) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	gs, err := remember(&s.access, &s.access.grants, user, func() ([]adapter.Grant, error) { return s.readGrants(ctx, user) })
	return slices.Clone(gs), err
}

func (s *Server) readGrants(ctx context.Context, user string) ([]adapter.Grant, error) {
	f, err := s.FS()
	if err != nil {
		return nil, nil // no pool: nothing to share
	}
	var list []systemstore.Grant
	var actor vfs.Actor
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		if list, err = tx.GrantsFor(user); err != nil || len(list) == 0 {
			return err
		}
		actor, err = actorOf(tx, user)
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []adapter.Grant
	for _, g := range list {
		v, err := f.Volume(ctx, g.Volume)
		if err != nil {
			continue
		}
		out = append(out, adapter.Grant{ID: g.ID, Share: g.Share, Volume: v, Root: g.Path, Writable: g.Writable, Links: g.Links,
			Versioning: g.Versioning, ObjectLock: g.ObjectLock, Actor: actor})
	}
	return out, nil
}

// SharesFor lists the shares a user may use, as they see them: the
// addresses and their own access, but not the volume and folder behind
// each or who else has access.
func (s *Server) SharesFor(ctx context.Context, user string) ([]Share, error) {
	list, err := s.grants(ctx, user)
	if err != nil {
		return nil, err
	}
	on, err := s.LinksOn(ctx)
	if err != nil {
		return nil, err
	}
	out := []Share{}
	for _, g := range list {
		sh := Share{Name: g.Share, Created: g.Created, Access: []Access{{User: user, Writable: g.Writable}}, NFSClients: []NFSAccess{}, Links: on && g.Links}
		s.addresses(&sh)
		out = append(out, sh)
	}
	return out, nil
}
