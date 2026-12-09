package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Service accounts (ADR-0046) are users for unattended clients -- a
// Kubernetes cluster's NFS mounts, a backup job. A service account has no
// password and signs in nowhere. Its token is an X25519 private key whose
// public half is the account's key pair, so private volumes' keys are
// sealed for it like a person's (ADR-0045): a client holding the token
// opens the private volumes of the shares the account is a member of,
// without anyone signing in. The node keeps only the public half.

// NewServiceAccount is a service account just made, with its token: shown
// once.
type NewServiceAccount struct {
	User  User   `json:"user"`
	Token string `json:"token"`
}

// ServiceShare is a share a service account is a member of, and whether
// its volume is private and locked.
type ServiceShare struct {
	Share   string `json:"share"`
	Volume  string `json:"volume"`
	Private bool   `json:"private"`
	Locked  bool   `json:"locked"`
}

// serviceKey is a service account's key pair, encoded for the system
// store: a public key no password makes.
func serviceKey(pub []byte) []byte {
	raw, _ := json.Marshal(keys.PasswordKey{Public: pub})
	return raw
}

// newServiceToken makes a token and the key pair it opens.
func newServiceToken() (token string, key []byte, err error) {
	priv, token := keys.NewServiceToken()
	defer clear(priv)
	pub, err := keys.PublicKey(priv)
	if err != nil {
		return "", nil, err
	}
	return token, serviceKey(pub), nil
}

// notService refuses a sign-in credential for a service account.
func notService(u systemstore.User) error {
	if u.Service {
		return invalid("%s is a service account: it signs in nowhere, and its token is its only credential", u.Name)
	}
	return nil
}

// membersOf lists who may use a share: the users on its access list, and
// whom its NFS clients act as.
func membersOf(sh systemstore.Share) []string {
	var out []string
	for _, a := range sh.Access {
		out = append(out, a.User)
	}
	for _, n := range sh.NFS {
		if n.User != "" {
			out = append(out, n.User)
		}
	}
	return out
}

// CreateServiceAccount makes a service account and returns its token,
// shown once. Give it access to shares, or have their NFS clients act as
// it, and it holds their private volumes' keys from their next opening.
func (s *Server) CreateServiceAccount(ctx context.Context, name string) (NewServiceAccount, error) {
	if err := validUser(name); err != nil {
		return NewServiceAccount{}, err
	}
	token, key, err := newServiceToken()
	if err != nil {
		return NewServiceAccount{}, err
	}
	u := systemstore.User{Name: name, Created: time.Unix(0, s.now().UnixNano()).UTC(), Key: key, Service: true}
	err = s.update(ctx, func(tx systemstore.Tx) (err error) {
		_, u, err = newUser(tx, u)
		return err
	})
	if errors.Is(err, systemstore.ErrExists) {
		return NewServiceAccount{}, fmt.Errorf("%w: user %s exists", ErrConflict, name)
	}
	if err != nil {
		return NewServiceAccount{}, err
	}
	s.log.Info("service account created", "account", name)
	s.syncWays(ctx) // it may unlock the node (ADR-0049)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "service-account.add", Text: "Added service account " + name + ".", About: name})
	return NewServiceAccount{User: toUser(u), Token: token}, nil
}

// NewServiceToken gives a service account a new token, shown once; the
// old one stops working. Whoever had the old one may have kept the keys
// it opened, so each private volume the account held changes key at its
// next opening, as when a member leaves (ADR-0045). The account gets a
// copy for its new token at once if the volume is open, else the next
// time it is.
func (s *Server) NewServiceToken(ctx context.Context, name string) (string, error) {
	token, key, err := newServiceToken()
	if err != nil {
		return "", err
	}
	holder := userHolder(name)
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		if err != nil {
			return err
		}
		if !u.Service {
			return invalid("%s is not a service account", name)
		}
		if err := tx.SetUserKey(u.ID, key); err != nil {
			return err
		}
		copies, err := tx.VolumeKeys("")
		if err != nil {
			return err
		}
		held := map[string]bool{}
		for _, c := range copies {
			if c.Holder == holder {
				held[c.Volume] = true
			}
		}
		for vol := range held {
			if err := tx.DeleteVolumeKeys(vol, "", holder); err != nil {
				return err
			}
			if err := tx.SetSetting(volumeKeyChange+vol, []byte{}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	s.log.Info("service account token replaced", "account", name)
	s.privateChanged(ctx)
	s.Record(ctx, Entry{Area: AreaUsers, Action: "service-account.token", Text: "Made a new token for service account " + name + ". The old one stopped working.",
		About: name, Changes: []Change{{What: "Token"}}})
	return token, nil
}

// serviceAccount finds the service account a token belongs to, and
// returns it with the token's private key; ErrDenied if none.
func (s *Server) serviceAccount(ctx context.Context, token string) (systemstore.User, []byte, error) {
	priv, err := keys.ParseServiceToken(token)
	if err != nil {
		return systemstore.User{}, nil, ErrDenied
	}
	pub, err := keys.PublicKey(priv)
	if err != nil {
		clear(priv)
		return systemstore.User{}, nil, ErrDenied
	}
	var found systemstore.User
	err = s.view(ctx, func(tx systemstore.Tx) error {
		users, err := tx.Users()
		for _, u := range users {
			if k, ok := userKey(u.Key); ok && u.Service && bytes.Equal(k.Public, pub) {
				found = u
			}
		}
		return err
	})
	if err == nil && found.Name == "" {
		err = ErrDenied
	}
	if err != nil {
		clear(priv)
		return systemstore.User{}, nil, err
	}
	return found, priv, nil
}

// ServiceShares lists the shares the service account with token is a
// member of -- only share if it is not "" -- with their volumes' state.
// While the node is locked, the token unlocks it if the level lets service
// accounts do so; else ErrLocked (ADR-0049).
// With open, it first opens those volumes that are locked and that it
// holds a key to; a share whose volume stays locked is then an error
// wrapping vfs.ErrVolumeLocked: the account gets its copy of the key the
// next time someone opens the volume.
func (s *Server) ServiceShares(ctx context.Context, token string, open bool, share string) ([]ServiceShare, error) {
	u, priv, err := s.serviceAccount(ctx, token)
	if err != nil {
		return nil, err
	}
	defer clear(priv)
	if s.Locked() {
		pk, _ := userKey(u.Key)
		if !s.unlockWith(u.Name, pk.Public, func() ([]byte, error) { return slices.Clone(priv), nil }) || s.Locked() {
			return nil, ErrLocked
		}
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "unlock", Text: "Unlocked TritonDrive with service account " + u.Name + "'s token.", By: u.Name})
	}
	if open {
		// Recorded if a volume opens.
		s.unchanged(ctx)
	}
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	var mine []systemstore.Share
	err = s.view(ctx, func(tx systemstore.Tx) error {
		shares, err := tx.Shares()
		for _, sh := range shares {
			if slices.Contains(membersOf(sh), u.Name) && (share == "" || sh.Name == share) {
				mine = append(mine, sh)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if share != "" && len(mine) == 0 {
		return nil, fmt.Errorf("%w: %s is not a member of a share %s", ErrNotFound, u.Name, share)
	}
	if open {
		pk, _ := userKey(u.Key)
		var vols []string
		for _, sh := range mine {
			if !slices.Contains(vols, sh.Volume) {
				vols = append(vols, sh.Volume)
			}
		}
		for _, vol := range vols {
			_, err := s.openAs(ctx, userHolder(u.Name), pk.Public, vol, func() ([]byte, error) { return slices.Clone(priv), nil })
			if err != nil {
				return nil, err
			}
		}
	}
	infos, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	out := []ServiceShare{}
	var locked []string
	for _, sh := range mine {
		ss := ServiceShare{Share: sh.Name, Volume: sh.Volume}
		if i := slices.IndexFunc(infos, func(v vfs.VolumeInfo) bool { return v.Name == sh.Volume }); i >= 0 {
			ss.Private, ss.Locked = infos[i].Private, infos[i].Locked
		}
		if ss.Locked {
			locked = append(locked, sh.Volume)
		}
		out = append(out, ss)
	}
	if open && len(locked) > 0 {
		slices.Sort(locked)
		return out, fmt.Errorf("%w: %s holds no key to %s yet; it gets one the next time a member or an administrator opens it",
			vfs.ErrVolumeLocked, u.Name, strings.Join(slices.Compact(locked), ", "))
	}
	return out, nil
}
