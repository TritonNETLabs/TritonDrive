package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Private volumes (ADR-0045). A private volume's files' keys are wrapped by
// the volume's own key, which the node does not keep: it is sealed once
// for each holder -- each member of the volume (whoever has access to one
// of its shares, or whom NFS clients of one act as), each administrator,
// and each of this node's recovery keys and passphrases -- and opened when
// one of them signs in with their password, or gives a recovery key or
// passphrase. It then serves every protocol until locked or the node
// stops. Sealing needs only a holder's public key: a person's key pair is
// made from their password, so a volume's key is sealed for them without
// it. Someone who stops being a holder loses their copies, and the volume
// gets a new key the next time it is open.

// volumeKeyChange is the setting, per volume, that its key is to change:
// "volume_key_change:<volume>", whose value names the new key once it is
// made and sealed, empty before.
const volumeKeyChange = "volume_key_change:"

// kdfRuns bounds how many Argon2id runs -- 64 MiB each -- sign-ins make at
// once.
const kdfRuns = 2

// privateVolumes is what the server holds of private volumes.
type privateVolumes struct {
	mu sync.Mutex
	// keys are the open volumes' keys, by volume, then key id: sealed for
	// new holders while open.
	keys map[string]map[string][]byte
	// changing marks volumes whose key change is under way.
	changing map[string]bool
	// anyLocked is set while some private volume is locked: password
	// sign-ins look for volumes to open only then.
	anyLocked atomic.Bool
	kdf       chan struct{}
}

func (p *privateVolumes) init() {
	p.keys, p.changing, p.kdf = map[string]map[string][]byte{}, map[string]bool{}, make(chan struct{}, kdfRuns)
}

func userHolder(name string) string { return "user:" + name }
func slotHolder(id string) string   { return "slot:" + id }

// userKey reads a user's key pair; false if they have none.
func userKey(raw []byte) (keys.PasswordKey, bool) {
	var k keys.PasswordKey
	if len(raw) == 0 || json.Unmarshal(raw, &k) != nil || len(k.Public) != 32 {
		return keys.PasswordKey{}, false
	}
	return k, true
}

// newUserKey makes a user's key pair from their password, encoded for the
// system store.
func newUserKey(password string) []byte {
	raw, _ := json.Marshal(keys.NewPasswordKey(password))
	return raw
}

// volumeKeyAAD binds a copy of a volume's key to the volume, the key and
// the holder, so no copy passes for another.
func volumeKeyAAD(volume, key, holder string) []byte {
	raw, _ := json.Marshal([]string{"TD-VOLUME-KEY-v1", volume, key, holder})
	return raw
}

// seal makes copies of a volume's keys for holders.
func sealVolumeKeys(volume string, ks map[string][]byte, holders map[string][]byte, now func() (t systemstore.VolumeKey)) ([]systemstore.VolumeKey, error) {
	var out []systemstore.VolumeKey
	for id, raw := range ks {
		for h, pub := range holders {
			sealed, err := keys.SealFor(pub, raw, volumeKeyAAD(volume, id, h))
			if err != nil {
				return nil, fmt.Errorf("sealing %s's key for %s: %w", volume, h, err)
			}
			c := now()
			c.Volume, c.Key, c.Holder, c.Public, c.Sealed = volume, id, h, slices.Clone(pub), sealed
			out = append(out, c)
		}
	}
	return out, nil
}

// holdersOf says who should hold a private volume's key, with their public
// keys: its members and the administrators with a key pair, this node's
// recovery keys and passphrases, and the Tang servers that open it
// (ADR-0048). A member without a key pair -- no password yet -- gets a
// copy once they have one.
func (s *Server) holdersOf(tx systemstore.Tx, volume string) (map[string][]byte, error) {
	users, err := tx.Users()
	if err != nil {
		return nil, err
	}
	shares, err := tx.Shares()
	if err != nil {
		return nil, err
	}
	members := map[string]bool{}
	for _, sh := range shares {
		if sh.Volume != volume {
			continue
		}
		for _, m := range membersOf(sh) {
			members[m] = true
		}
	}
	out := map[string][]byte{}
	for _, u := range users {
		if k, ok := userKey(u.Key); ok && (u.Admin || members[u.Name]) {
			out[userHolder(u.Name)] = k.Public
		}
	}
	if k := s.cfg.Keeper; k != nil {
		for _, h := range k.Holders() {
			out[slotHolder(h.Slot.ID)] = h.Public
		}
	}
	if err := tangHoldersOf(tx, volume, out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkProfile returns the durability profile a new volume gets, if the
// pool can provide it.
func (s *Server) checkProfile(ctx context.Context, profile string) (string, error) {
	if profile == "" {
		profile = defaultProfile
	}
	members, err := s.accountRows(ctx, systemstore.AccountFilter{InPool: true, NotDraining: true})
	if err != nil {
		return "", err
	}
	if needs := profileNeeds(profile); needs == 0 {
		return "", invalid("unknown durability profile %q", profile)
	} else if needs > len(members) {
		return "", invalid("profile %s needs %d accounts in the pool; it has %d", profile, needs, len(members))
	}
	return profile, nil
}

// CreatePrivateVolume creates a private volume (ADR-0045). Its key is
// sealed for the administrators and this node's recovery keys and
// passphrases now, and for its members as shares give them access. It is
// open.
func (s *Server) CreatePrivateVolume(ctx context.Context, name, profile string, quota int64) (vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	if profile, err = s.checkProfile(ctx, profile); err != nil {
		return vfs.VolumeInfo{}, err
	}
	if !vfs.ValidVolumeName(name) {
		return vfs.VolumeInfo{}, invalid("invalid volume name %q", name)
	}
	if _, _, err := f.VolumeKey(ctx, name); err == nil {
		return vfs.VolumeInfo{}, fmt.Errorf("%w: volume %s exists", ErrConflict, name)
	}
	raw := keys.GenerateKey()
	w, err := keys.NewLocal("", raw)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	err = s.update(ctx, func(tx systemstore.Tx) error {
		// A deleted volume of the same name is no longer any Tang server's
		// to open.
		if err := forgetTang(tx, name); err != nil {
			return err
		}
		holders, err := s.holdersOf(tx, name)
		if err != nil {
			return err
		}
		if len(holders) == 0 {
			return fmt.Errorf("%w: nobody could open it: no administrator has a password, and this node has no recovery key or passphrase", ErrConflict)
		}
		copies, err := sealVolumeKeys(name, map[string][]byte{w.ID(): raw}, holders, s.newCopy)
		if err != nil {
			return err
		}
		// Copies a deleted volume of the same name left are gone already;
		// these go first, so the volume never exists without them.
		if err := tx.DeleteVolumeKeys(name, "", ""); err != nil {
			return err
		}
		if err := tx.DeleteSetting(volumeKeyChange + name); err != nil {
			return err
		}
		for _, c := range copies {
			if err := tx.PutVolumeKey(c); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	info, err := f.CreatePrivateVolume(ctx, name, profile, quota, w)
	if err != nil {
		s.update(context.WithoutCancel(ctx), func(tx systemstore.Tx) error { return tx.DeleteVolumeKeys(name, w.ID(), "") })
		return vfs.VolumeInfo{}, err
	}
	s.priv.keys[name] = map[string][]byte{w.ID(): raw}
	s.access.changed()
	s.log.Info("private volume created", "volume", name)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.add", Text: "Added private volume " + name + ".", Changes: newVolumeChanges(profile, quota)})
	return info, nil
}

func (s *Server) newCopy() systemstore.VolumeKey { return systemstore.VolumeKey{Created: s.now()} }

// MakeVolumePrivate makes a volume private (ADR-0052): it gets a key of
// its own, sealed as a new private volume's is, and new files' keys are
// wrapped by it at once. In the background, every file key it has --
// snapshots' too -- is wrapped by it again, metadata only, and fresh
// metadata snapshots replace those holding them wrapped by the master
// key: the key change of ADR-0045, which goes on when the volume is next
// open if the node stops meanwhile. Someone with the node's recovery key
// and an older copy of its records can still read what was in it before.
// A private volume stays private.
func (s *Server) MakeVolumePrivate(ctx context.Context, name string) (vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	key, _, err := f.VolumeKey(ctx, name)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	if key != "" {
		return vfs.VolumeInfo{}, fmt.Errorf("%w: volume %s is private already", ErrConflict, name)
	}
	raw := keys.GenerateKey()
	w, err := keys.NewLocal("", raw)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		holders, err := s.holdersOf(tx, name)
		if err != nil {
			return err
		}
		if len(holders) == 0 {
			return fmt.Errorf("%w: nobody could open it: no administrator has a password, and this node has no recovery key or passphrase", ErrConflict)
		}
		copies, err := sealVolumeKeys(name, map[string][]byte{w.ID(): raw}, holders, s.newCopy)
		if err != nil {
			return err
		}
		if err := tx.DeleteVolumeKeys(name, "", ""); err != nil { // a deleted volume's
			return err
		}
		for _, c := range copies {
			if err := tx.PutVolumeKey(c); err != nil {
				return err
			}
		}
		// The re-wrapping is a key change to this key, under way.
		return tx.SetSetting(volumeKeyChange+name, []byte(w.ID()))
	})
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	if err := f.SwitchVolumeKey(ctx, name, w); err != nil {
		s.update(context.WithoutCancel(ctx), func(tx systemstore.Tx) error {
			if err := tx.DeleteVolumeKeys(name, w.ID(), ""); err != nil {
				return err
			}
			return tx.DeleteSetting(volumeKeyChange + name)
		})
		return vfs.VolumeInfo{}, err
	}
	s.priv.keys[name] = map[string][]byte{w.ID(): raw}
	if !s.priv.changing[name] {
		s.priv.changing[name] = true
		go s.changeVolumeKey(context.WithoutCancel(ctx), name)
	}
	s.access.changed()
	s.log.Info("volume made private", "volume", name)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.private", Text: "Made volume " + name + " private. Its files' keys change in the background."})
	return s.volumeInfo(ctx, f, name)
}

// privateChanged keeps every private volume's copies in step with who
// should hold its key, after a change to users, shares or key slots. A
// failure is logged: the next change, or the volume's next opening, tries
// again.
func (s *Server) privateChanged(ctx context.Context) {
	if err := s.syncPrivate(ctx); err != nil && !errors.Is(err, ErrNoPool) {
		s.log.Warn("private volumes' keys are not yet in step with who may open them", "err", err)
	}
	// The same people and Tang servers may unlock the node (ADR-0049).
	s.syncWays(ctx)
}

// syncPrivate syncs every private volume (syncVolume).
func (s *Server) syncPrivate(ctx context.Context) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	vs, err := f.Volumes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range vs {
		if v.Private {
			errs = append(errs, s.syncVolume(ctx, f, v.Name))
		}
	}
	return errors.Join(errs...)
}

// syncVolume brings a private volume's copies in line with holdersOf: a
// copy for someone who should no longer hold the key, or sealed for a key
// pair they no longer have, goes -- and for someone gone, the volume's key
// is due to change. While the volume is open, holders without a copy get
// one, and a change of key that is due starts.
func (s *Server) syncVolume(ctx context.Context, f *vfs.FS, name string) error {
	_, open, err := f.VolumeKey(ctx, name)
	if err != nil {
		return err
	}
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	ks := s.priv.keys[name]
	if !open {
		ks = nil
	}
	due := false
	err = s.update(ctx, func(tx systemstore.Tx) error {
		holders, err := s.holdersOf(tx, name)
		if err != nil {
			return err
		}
		copies, err := tx.VolumeKeys(name)
		if err != nil {
			return err
		}
		has := map[string]bool{} // key id + holder
		gone := false
		for _, c := range copies {
			pub, ok := holders[c.Holder]
			switch {
			case !ok:
				gone = true
				fallthrough
			case !bytes.Equal(pub, c.Public):
				if err := tx.DeleteVolumeKeys(name, c.Key, c.Holder); err != nil {
					return err
				}
			default:
				has[c.Key+" "+c.Holder] = true
			}
		}
		if gone {
			// A key change made before this one may already be sealed
			// for whoever went: start again.
			if err := tx.SetSetting(volumeKeyChange+name, []byte{}); err != nil {
				return err
			}
		}
		for id, raw := range ks {
			missing := map[string][]byte{}
			for h, pub := range holders {
				if !has[id+" "+h] {
					missing[h] = pub
				}
			}
			copies, err := sealVolumeKeys(name, map[string][]byte{id: raw}, missing, s.newCopy)
			if err != nil {
				return err
			}
			for _, c := range copies {
				if err := tx.PutVolumeKey(c); err != nil {
					return err
				}
			}
		}
		_, due, err = tx.Setting(volumeKeyChange + name)
		return err
	})
	if err != nil {
		return err
	}
	if due && ks != nil && !s.priv.changing[name] {
		s.priv.changing[name] = true
		go s.changeVolumeKey(context.WithoutCancel(ctx), name)
	}
	return nil
}

// changeVolumeKey gives a private volume a new key, once someone who held
// it no longer should: the new key is sealed for every holder before
// anything is wrapped by it, the volume switches to it, its files' keys
// are wrapped again -- metadata only -- and fresh metadata snapshots
// replace those holding the old key's copies. Then the old key's copies
// go. It is recorded, and goes on at the volume's next opening if the
// volume is locked or the node stops meanwhile.
func (s *Server) changeVolumeKey(ctx context.Context, name string) {
	defer func() {
		s.priv.mu.Lock()
		delete(s.priv.changing, name)
		s.priv.mu.Unlock()
	}()
	for range 3 { // again if someone else went meanwhile
		again, err := s.changeVolumeKeyOnce(ctx, name)
		if err != nil {
			s.log.Warn("a private volume's key change stopped; it goes on when the volume is next open", "volume", name, "err", err)
			return
		}
		if !again {
			return
		}
	}
}

func (s *Server) changeVolumeKeyOnce(ctx context.Context, name string) (again bool, err error) {
	f, err := s.FS()
	if err != nil {
		return false, err
	}
	cur, open, err := f.VolumeKey(ctx, name)
	if err != nil || !open {
		return false, err
	}

	// The new key: made once, sealed for every holder, and named in the
	// setting, so that a restart goes on with it.
	s.priv.mu.Lock()
	ks := s.priv.keys[name]
	if ks == nil { // locked meanwhile
		s.priv.mu.Unlock()
		return false, nil
	}
	var next string
	var nextRaw []byte
	err = s.update(ctx, func(tx systemstore.Tx) error {
		v, due, err := tx.Setting(volumeKeyChange + name)
		if err != nil || !due {
			return err
		}
		next = string(v)
		if next != "" && ks[next] != nil {
			nextRaw = ks[next]
			return nil
		}
		raw := keys.GenerateKey()
		w, err := keys.NewLocal("", raw)
		if err != nil {
			return err
		}
		holders, err := s.holdersOf(tx, name)
		if err != nil {
			return err
		}
		copies, err := sealVolumeKeys(name, map[string][]byte{w.ID(): raw}, holders, s.newCopy)
		if err != nil {
			return err
		}
		for _, c := range copies {
			if err := tx.PutVolumeKey(c); err != nil {
				return err
			}
		}
		next, nextRaw = w.ID(), raw
		ks[next] = raw
		return tx.SetSetting(volumeKeyChange+name, []byte(next))
	})
	s.priv.mu.Unlock()
	if err != nil || next == "" {
		return false, err
	}
	s.log.Info("changing a private volume's key", "volume", name, "key", next)

	if cur != next {
		w, err := keys.NewLocal(next, nextRaw)
		if err != nil {
			return false, err
		}
		if err := f.SwitchVolumeKey(ctx, name, w); err != nil {
			return false, err
		}
	}
	n, err := f.RewrapVolumeKeys(ctx, name, nil)
	if err != nil {
		return false, err
	}
	for range keepSnapshots {
		if err := s.Snapshot(ctx); err != nil && !errors.Is(err, ErrNoPool) {
			return false, fmt.Errorf("a metadata snapshot: %w", err)
		}
	}

	// The old keys go, unless someone else went meanwhile: then again.
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	err = s.update(ctx, func(tx systemstore.Tx) error {
		v, _, err := tx.Setting(volumeKeyChange + name)
		if err != nil {
			return err
		}
		again = string(v) != next
		for id := range ks {
			if id == next {
				continue
			}
			if err := tx.DeleteVolumeKeys(name, id, ""); err != nil {
				return err
			}
		}
		if again {
			return nil
		}
		return tx.DeleteSetting(volumeKeyChange + name)
	})
	if err != nil {
		return false, err
	}
	for id := range ks {
		if id != next {
			if err := f.RetireVolumeKey(ctx, name, id); err != nil {
				return false, err
			}
			delete(ks, id)
		}
	}
	s.log.Info("a private volume's key changed", "volume", name, "key", next, "rewrapped", n)
	s.recordByNode(Entry{Area: AreaVolumes, Action: "volume.key.done", Text: "Finished changing private volume " + name + "'s key."})
	return again, nil
}

// signedIn opens the locked private volumes a user holds copies of, with
// the private key their password makes: on every password sign-in, to the
// web or to a share. If the node is locked and the level lets the user
// unlock it, it unlocks it first (ADR-0049). A user without a key pair
// gets one from it. Errors are logged: the sign-in stands.
func (s *Server) signedIn(ctx context.Context, name, password string) {
	if s.Locked() {
		s.unlockAs(ctx, name, password)
	}
	if _, err := s.FS(); err != nil {
		return
	}
	var u systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(name); return err }); err != nil {
		return
	}
	pk, ok := userKey(u.Key)
	if !ok {
		// From before private volumes: a key pair from the password just
		// checked, and copies of the open volumes' keys for it.
		raw := s.kdfRun(func() []byte { return newUserKey(password) })
		if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.SetUserKey(u.ID, raw) }); err != nil {
			s.log.Warn("a user's key pair for private volumes was not kept", "user", name, "err", err)
			return
		}
		s.privateChanged(ctx)
		return
	}
	if !s.priv.anyLocked.Load() {
		return
	}
	if _, err := s.openAs(ctx, userHolder(name), pk.Public, "", func() ([]byte, error) { return pk.Private(password) }); err != nil {
		s.log.Warn("private volumes did not open at a sign-in", "user", name, "err", err)
	}
}

// kdfRun runs fn, an Argon2id, when fewer than kdfRuns others run.
func (s *Server) kdfRun(fn func() []byte) []byte {
	s.priv.kdf <- struct{}{}
	defer func() { <-s.priv.kdf }()
	return fn()
}

// openAs opens the locked private volumes holder has copies of, sealed
// for pub -- only volume, if set -- with the private key priv returns,
// asked for only if there is one to open. It returns the volumes opened.
func (s *Server) openAs(ctx context.Context, holder string, pub []byte, volume string, priv func() ([]byte, error)) ([]string, error) {
	f, err := s.FS()
	if err != nil {
		return nil, err
	}
	vs, err := f.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	locked := map[string]bool{}
	for _, v := range vs {
		if v.Private && v.Locked && (volume == "" || v.Name == volume) {
			locked[v.Name] = true
		}
	}
	var mine []systemstore.VolumeKey
	err = s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.VolumeKeys(volume)
		for _, c := range all {
			if c.Holder == holder && bytes.Equal(c.Public, pub) && locked[c.Volume] {
				mine = append(mine, c)
			}
		}
		return err
	})
	if err != nil || len(mine) == 0 {
		return nil, err
	}
	var key []byte
	var kerr error
	s.kdfRun(func() []byte { key, kerr = priv(); return nil })
	if kerr != nil {
		return nil, kerr
	}
	defer clear(key)

	byVolume := map[string]map[string][]byte{}
	for _, c := range mine {
		raw, err := keys.OpenSealed(key, c.Sealed, volumeKeyAAD(c.Volume, c.Key, c.Holder))
		if err != nil {
			s.log.Warn("a copy of a private volume's key does not open", "volume", c.Volume, "key", c.Key, "holder", c.Holder, "err", err)
			continue
		}
		if byVolume[c.Volume] == nil {
			byVolume[c.Volume] = map[string][]byte{}
		}
		byVolume[c.Volume][c.Key] = raw
	}
	var opened []string
	var errs []error
	for vol, ks := range byVolume {
		if err := s.openVolume(ctx, f, vol, ks); err != nil {
			errs = append(errs, err)
			continue
		}
		opened = append(opened, vol)
	}
	slices.Sort(opened)
	for _, vol := range opened {
		errs = append(errs, s.syncVolume(ctx, f, vol))
	}
	s.refreshLocked(ctx)
	if len(opened) > 0 {
		s.log.Info("private volumes opened", "by", holder, "volumes", opened)
	}
	by, _ := strings.CutPrefix(holder, "user:")
	if strings.HasPrefix(holder, "slot:") {
		by = ""
	}
	for _, vol := range opened {
		s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.open", Text: "Opened " + s.volumeFor(ctx, holder, vol) + ".", By: by})
	}
	return opened, errors.Join(errs...)
}

// openVolume gives the filesystem a volume's keys.
func (s *Server) openVolume(ctx context.Context, f *vfs.FS, name string, ks map[string][]byte) error {
	var ws []keys.Wrapper
	for id, raw := range ks {
		w, err := keys.NewLocal(id, raw)
		if err != nil {
			return err
		}
		ws = append(ws, w)
	}
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	if err := f.OpenVolume(ctx, name, ws...); err != nil {
		return err
	}
	if s.priv.keys[name] == nil {
		s.priv.keys[name] = map[string][]byte{}
	}
	for id, raw := range ks {
		s.priv.keys[name][id] = raw
	}
	return nil
}

// refreshLocked records whether some private volume is locked.
func (s *Server) refreshLocked(ctx context.Context) {
	f, err := s.FS()
	if err != nil {
		s.priv.anyLocked.Store(false)
		return
	}
	vs, err := f.Volumes(ctx)
	if err != nil {
		s.priv.anyLocked.Store(true) // look at the next sign-in
		return
	}
	s.priv.anyLocked.Store(slices.ContainsFunc(vs, func(v vfs.VolumeInfo) bool { return v.Private && v.Locked }))
}

// forgetPrivate drops the volumes' keys the server holds: the filesystem
// they were given to is gone.
func (s *Server) forgetPrivate() {
	s.priv.mu.Lock()
	defer s.priv.mu.Unlock()
	clear(s.priv.keys)
}

// OpenVolume opens a private volume for someone signed in: with their
// password -- an identity provider's users, their share password -- or,
// for an administrator, one of this node's recovery keys or passphrases.
func (s *Server) OpenVolume(ctx context.Context, token, name, secret string) (vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	u, _, _, err := s.session(ctx, token)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	key, open, err := f.VolumeKey(ctx, name)
	if err != nil {
		return vfs.VolumeInfo{}, fmt.Errorf("%w: volume %s", ErrNotFound, name)
	}
	if key == "" {
		return vfs.VolumeInfo{}, invalid("volume %s is not private", name)
	}
	if !open {
		if err := s.openWithSecret(ctx, u, name, secret); err != nil {
			return vfs.VolumeInfo{}, err
		}
	} else {
		s.unchanged(ctx)
	}
	return s.volumeInfo(ctx, f, name)
}

// openWithSecret opens a private volume with a password, or a recovery
// key or passphrase. Wrong ones count as wrong passwords (ADR-0057).
func (s *Server) openWithSecret(ctx context.Context, u User, name, secret string) error {
	if err := s.refuseGuessing(ctx, u.Name, secret); err != nil {
		return err
	}
	var rec systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { rec, err = tx.UserByName(u.Name); return err }); err != nil {
		return err
	}
	if pk, ok := userKey(rec.Key); ok {
		var priv []byte
		var perr error
		s.kdfRun(func() []byte { priv, perr = pk.Private(secret); return nil })
		if perr == nil {
			defer clear(priv)
			opened, err := s.openAs(ctx, userHolder(u.Name), pk.Public, name, func() ([]byte, error) { return slices.Clone(priv), nil })
			if err != nil || len(opened) > 0 {
				return err
			}
			return fmt.Errorf("%w: you hold no key to volume %s; one of its members or an administrator can open it", ErrDenied, name)
		}
	}
	if k := s.cfg.Keeper; k != nil && u.Admin {
		var slot keys.SlotInfo
		var priv []byte
		var err error
		s.kdfRun(func() []byte { slot, priv, err = k.SlotKey(secret); return nil })
		if err == nil {
			defer clear(priv)
			var pub []byte
			for _, h := range k.Holders() {
				if h.Slot.ID == slot.ID {
					pub = h.Public
				}
			}
			opened, err := s.openAs(ctx, slotHolder(slot.ID), pub, name, func() ([]byte, error) { return slices.Clone(priv), nil })
			if err != nil || len(opened) > 0 {
				return err
			}
			return fmt.Errorf("%w: that %s was added after volume %s was last open; use a password or another one", ErrDenied, slot.Kind, name)
		}
	}
	s.wrongPassword(ctx, u.Name, secret)
	if u.Admin {
		return fmt.Errorf("%w: neither your password nor one of this node's recovery keys or passphrases", ErrDenied)
	}
	return fmt.Errorf("%w: wrong password", ErrDenied)
}

// LockVolume locks a private volume: its key leaves memory, and every
// protocol refuses its files until someone opens it again. Administrators
// and the volume's members may lock it.
func (s *Server) LockVolume(ctx context.Context, token, name string) (vfs.VolumeInfo, error) {
	f, err := s.FS()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	u, _, _, err := s.session(ctx, token)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	key, _, err := f.VolumeKey(ctx, name)
	if err != nil {
		return vfs.VolumeInfo{}, fmt.Errorf("%w: volume %s", ErrNotFound, name)
	}
	if key == "" {
		return vfs.VolumeInfo{}, invalid("volume %s is not private", name)
	}
	if !u.Admin {
		var holders map[string][]byte
		if err := s.view(ctx, func(tx systemstore.Tx) (err error) { holders, err = s.holdersOf(tx, name); return err }); err != nil {
			return vfs.VolumeInfo{}, err
		}
		if _, ok := holders[userHolder(u.Name)]; !ok {
			return vfs.VolumeInfo{}, fmt.Errorf("%w: only its members and administrators may lock volume %s", ErrDenied, name)
		}
	}
	// Its disks in use are let go first, writing what they hold while
	// they still can; the machines reconnect, and wait while it is locked
	// (ADR-0056).
	s.releaseDisksOn(ctx, name)
	s.priv.mu.Lock()
	err = f.LockVolume(ctx, name)
	if err == nil {
		delete(s.priv.keys, name)
	}
	s.priv.mu.Unlock()
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	s.releaseDisksOn(ctx, name) // any that connected again meanwhile
	s.refreshLocked(ctx)
	s.log.Info("private volume locked", "volume", name, "by", u.Name)
	s.Record(ctx, Entry{Area: AreaVolumes, Action: "volume.lock", Text: "Locked " + s.volumeFor(ctx, userHolder(u.Name), name) + "."})
	return s.volumeInfo(ctx, f, name)
}

func (s *Server) volumeInfo(ctx context.Context, f *vfs.FS, name string) (vfs.VolumeInfo, error) {
	v, err := f.Volume(ctx, name)
	if err != nil {
		return vfs.VolumeInfo{}, err
	}
	return v.Info(ctx)
}

// forgetVolumeKeys removes a deleted volume's copies and records, and
// what was moving of it.
func (s *Server) forgetVolumeKeys(ctx context.Context, name string) error {
	s.priv.mu.Lock()
	delete(s.priv.keys, name)
	s.priv.mu.Unlock()
	s.moves.forget(name)
	return s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.DeleteSetting(volumeMoving + name); err != nil {
			return err
		}
		if err := tx.DeleteVolumeKeys(name, "", ""); err != nil {
			return err
		}
		if err := forgetTang(tx, name); err != nil {
			return err
		}
		return tx.DeleteSetting(volumeKeyChange + name)
	})
}
