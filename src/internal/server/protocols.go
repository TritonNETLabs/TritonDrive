package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"unicode/utf16"

	"golang.org/x/crypto/md4" //nolint:staticcheck // the NT hash is MD4 by definition; Samba needs it

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/server/systemstore"
)

// This file holds what the NFS and SMB shares need from the control plane
// (ADR-0020): NFS access by client network, SMB passwords and the Unix user
// ids Samba acts as, and a signal when any of it changes.

// ---- Changes --------------------------------------------------------------------

// notifier hands out a channel that is closed at the next change.
type notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
	}
	return n.ch
}

func (n *notifier) notify() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch != nil {
		close(n.ch)
		n.ch = nil
	}
}

// Changed implements adapter.SMBDirectory: the channel is closed at the
// next change to users, shares or SMB passwords.
func (s *Server) Changed() <-chan struct{} { return s.changes.wait() }

// ---- NFS ------------------------------------------------------------------------

// cleanNFS validates a share's NFS networks and puts them in canonical form:
// an address becomes a one-address prefix, a prefix loses its host bits.
func cleanNFS(in []NFSAccess) ([]NFSAccess, error) {
	out := make([]NFSAccess, 0, len(in))
	seen := map[string]bool{}
	for _, n := range in {
		p, err := netip.ParsePrefix(n.Network)
		if err != nil {
			a, aerr := netip.ParseAddr(n.Network)
			if aerr != nil || a.Zone() != "" {
				return nil, invalid("%q is not an address or a network such as 192.168.1.0/24", n.Network)
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if p.Bits() == 0 {
			return nil, invalid("NFS cannot be opened to every address; list the networks of your own computers")
		}
		p = p.Masked()
		key := p.String()
		if seen[key] {
			return nil, invalid("network %s is listed twice", key)
		}
		seen[key] = true
		out = append(out, NFSAccess{Network: key, Writable: n.Writable})
	}
	return out, nil
}

func toStoreNFS(in []NFSAccess) []systemstore.NFSAccess {
	out := make([]systemstore.NFSAccess, len(in))
	for i, n := range in {
		out[i] = systemstore.NFSAccess(n)
	}
	return out
}

// HostGrants implements adapter.HostDirectory: the shares an NFS client at
// addr may use. When several of a share's networks hold the address, the
// most specific one decides, so a single computer can be given more -- or
// less -- than its network.
func (s *Server) HostGrants(ctx context.Context, addr netip.Addr) ([]adapter.Grant, error) {
	f, err := s.FS()
	if err != nil {
		return nil, nil // no pool: nothing to share
	}
	addr = addr.Unmap()
	var all []systemstore.NFSGrant
	err = s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.NFSGrants()
		return err
	})
	if err != nil {
		return nil, err
	}
	best := map[int64]systemstore.NFSGrant{}
	bits := map[int64]int{}
	for _, g := range all {
		p, err := netip.ParsePrefix(g.Network)
		if err != nil || !p.Contains(addr) {
			continue
		}
		if b, ok := bits[g.ID]; !ok || p.Bits() > b {
			best[g.ID], bits[g.ID] = g, p.Bits()
		}
	}
	var out []adapter.Grant
	for _, g := range best {
		v, err := f.Volume(ctx, g.Volume)
		if err != nil {
			continue
		}
		out = append(out, adapter.Grant{ID: g.ID, Share: g.Share, Volume: v, Root: g.Path, Writable: g.Writable})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Share < out[j].Share })
	return out, nil
}

// ---- SMB ------------------------------------------------------------------------

// smbUIDSetting holds the last Unix user id given to an SMB user. Ids are
// never given out twice: a Samba session that outlives its user must not
// become someone else's.
const smbUIDSetting = "smb.last-uid"

// SMBUIDBase is the first Unix user id given to an SMB user, far above the
// ids a container's own accounts use.
const SMBUIDBase = 100000

// ntHash is the NT hash of a password: MD4 of its UTF-16LE encoding.
func ntHash(password string) []byte {
	h := md4.New()
	units := utf16.Encode([]rune(password))
	b := make([]byte, 2*len(units))
	for i, u := range units {
		binary.LittleEndian.PutUint16(b[2*i:], u)
	}
	h.Write(b)
	return h.Sum(nil)
}

// SetSMBPassword makes a new random SMB password for a user and returns
// it; it is shown once. Samba cannot check bcrypt hashes, so SMB has a
// password of its own: random, so the NT hash Samba needs -- unsalted MD4
// -- gives nothing away, and sealed at rest like every secret.
func (s *Server) SetSMBPassword(ctx context.Context, user string) (string, error) {
	if !s.cfg.SMB {
		return "", fmt.Errorf("%w: SMB shares are off on this node", ErrConflict)
	}
	pw := sharePassword()
	sealed, err := s.seal(ctx, ntHash(pw))
	if err != nil {
		return "", err
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if err != nil {
			return err
		}
		uid := u.SMBUID
		if uid == 0 {
			if uid, err = nextSMBUID(tx); err != nil {
				return err
			}
		}
		return tx.SetUserSMB(u.ID, sealed, uid)
	})
	if err != nil {
		return "", err
	}
	s.changes.notify()
	return pw, nil
}

func nextSMBUID(tx systemstore.Tx) (int64, error) {
	last := int64(SMBUIDBase)
	if v, ok, err := tx.Setting(smbUIDSetting); err != nil {
		return 0, err
	} else if ok {
		if last, err = strconv.ParseInt(string(v), 10, 64); err != nil {
			return 0, fmt.Errorf("server: setting %s: %w", smbUIDSetting, err)
		}
	}
	if last >= 1<<31-2 {
		return 0, errors.New("server: no SMB user ids left")
	}
	return last + 1, tx.SetSetting(smbUIDSetting, []byte(strconv.FormatInt(last+1, 10)))
}

// ClearSMBPassword removes a user's SMB password; their SMB sessions end.
func (s *Server) ClearSMBPassword(ctx context.Context, user string) error {
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if err != nil {
			return err
		}
		return tx.SetUserSMB(u.ID, nil, u.SMBUID)
	})
	if err != nil {
		return err
	}
	s.changes.notify()
	return nil
}

// SMBUsers implements adapter.SMBDirectory.
func (s *Server) SMBUsers(ctx context.Context) ([]adapter.SMBUser, error) {
	var all []systemstore.User
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.Users()
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []adapter.SMBUser
	for _, u := range all {
		if len(u.SMB) == 0 || u.SMBUID == 0 {
			continue
		}
		nt, err := s.unseal(ctx, u.SMB)
		if err != nil {
			return nil, err
		}
		out = append(out, adapter.SMBUser{Name: u.Name, UID: u.SMBUID, NT: nt})
	}
	return out, nil
}

// SMBUser implements adapter.SMBDirectory.
func (s *Server) SMBUser(ctx context.Context, uid int64) (string, error) {
	var u systemstore.User
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		u, err = tx.UserBySMBUID(uid)
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) || (err == nil && len(u.SMB) == 0) {
		return "", adapter.ErrDenied
	}
	return u.Name, err
}

// ShareGrant implements adapter.SMBDirectory.
func (s *Server) ShareGrant(ctx context.Context, share string) (adapter.Grant, error) {
	f, err := s.FS()
	if err != nil {
		return adapter.Grant{}, adapter.ErrDenied
	}
	var found *systemstore.Share
	err = s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Shares()
		for i := range all {
			if all[i].Name == share {
				found = &all[i]
			}
		}
		return err
	})
	if err != nil {
		return adapter.Grant{}, err
	}
	if found == nil {
		return adapter.Grant{}, adapter.ErrDenied
	}
	v, err := f.Volume(ctx, found.Volume)
	if err != nil {
		return adapter.Grant{}, adapter.ErrDenied
	}
	return adapter.Grant{ID: found.ID, Share: found.Name, Volume: v, Root: found.Path}, nil
}

// ShareUsers implements adapter.SMBDirectory.
func (s *Server) ShareUsers(ctx context.Context) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Shares()
		for _, sh := range all {
			users := map[string]bool{}
			for _, a := range sh.Access {
				users[a.User] = a.Writable
			}
			out[sh.Name] = users
		}
		return err
	})
	return out, err
}
