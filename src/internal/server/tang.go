package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Tang servers (ADR-0048) open private volumes with no one signing in. An
// administrator adds a Tang server, comparing its signing key's thumbprint
// with what tang-show-keys prints on it, and TritonDrive makes it a holder
// of private volumes' keys (ADR-0045) like a person: an X25519 key pair,
// whose private key is kept only bound to the server (keys.TangBind). A
// private volume an administrator opts in gets a copy of its key sealed
// for that holder the next time it is open. While it is locked,
// TritonDrive asks the server -- at start and every minute -- and the
// server's answer recovers the private key, which opens it. The server
// learns nothing of either key: what it is sent is blinded afresh each
// time. Nothing of this is on unless an administrator adds a server.

const (
	// tangServersKey is the setting holding the Tang servers, as JSON.
	tangServersKey = "tang_servers"
	// tangEvery is how often the servers are asked.
	tangEvery = time.Minute
	// tangTimeout bounds one server's asking.
	tangTimeout = 10 * time.Second
)

// tangServer is a Tang server, as kept.
type tangServer struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// Trusted are the server's signing keys TritonDrive trusts: those the
	// administrator checked, then those they signed when its keys changed.
	Trusted []keys.TangKey `json:"trusted"`
	// Public is the holder's public key; its private key is bound to the
	// server, in Binding.
	Public  []byte           `json:"public"`
	Binding keys.TangBinding `json:"binding"`
	// Volumes are the private volumes it opens.
	Volumes []string  `json:"volumes"`
	Added   time.Time `json:"added"`
}

func tangHolder(id string) string { return "tang:" + id }

// tangAAD binds a Tang server's binding to the server and its holder's
// public key.
func tangAAD(id string, pub []byte) []byte {
	raw, _ := json.Marshal([]string{"TD-TANG-HOLDER-v1", id, base64.RawURLEncoding.EncodeToString(pub)})
	return raw
}

func tangServers(tx systemstore.Tx) ([]tangServer, error) {
	raw, ok, err := tx.Setting(tangServersKey)
	if err != nil || !ok {
		return nil, err
	}
	var out []tangServer
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("the Tang servers: %w", err)
	}
	return out, nil
}

func setTangServers(tx systemstore.Tx, ts []tangServer) error {
	if len(ts) == 0 {
		return tx.DeleteSetting(tangServersKey)
	}
	raw, err := json.Marshal(ts)
	if err != nil {
		return err
	}
	return tx.SetSetting(tangServersKey, raw)
}

// tangHoldersOf adds to holders the Tang servers that open volume.
func tangHoldersOf(tx systemstore.Tx, volume string, holders map[string][]byte) error {
	ts, err := tangServers(tx)
	for _, t := range ts {
		if slices.Contains(t.Volumes, volume) {
			holders[tangHolder(t.ID)] = t.Public
		}
	}
	return err
}

// tangState is what the server knows of the Tang servers' answers since
// it started.
type tangState struct {
	tick   sync.Mutex // one asking of the servers at a time
	mu     sync.Mutex
	status map[string]*tangStatus // by server id
}

type tangStatus struct {
	checked, answered time.Time
	err               error
}

// errTangUntrusted means a Tang server's keys changed, and no key
// TritonDrive trusted signed the new ones.
var errTangUntrusted = errors.New("its keys changed, and none of the keys TritonDrive trusted signed the new ones: check the new thumbprint with tang-show-keys")

// TangServer is what Settings shows of a Tang server.
type TangServer struct {
	ID  string `json:"id"`
	URL string `json:"url"`
	// Thumbprints are the signing keys trusted.
	Thumbprints []string     `json:"thumbprints"`
	Volumes     []TangVolume `json:"volumes"`
	Added       time.Time    `json:"added"`
	// Checked is when it was last asked since the node started, Answered
	// when it last answered, and Error why the last asking failed.
	Checked  *time.Time `json:"checked,omitempty"`
	Answered *time.Time `json:"answered,omitempty"`
	Error    string     `json:"error,omitempty"`
	// Untrusted is set when its keys changed and none it had signed the
	// new ones: an administrator checks them (TrustTang).
	Untrusted bool `json:"untrusted"`
}

// TangVolume is a private volume a Tang server opens.
type TangVolume struct {
	Volume string `json:"volume"`
	// Bound is false until the volume's key is sealed for the server,
	// which takes the volume being open: after it is opted in, or after
	// the server's keys changed and its old ones were deleted.
	Bound  bool `json:"bound"`
	Locked bool `json:"locked"`
}

// TangCheck is a Tang server's signing keys, for an administrator to
// compare with tang-show-keys before adding it.
type TangCheck struct {
	URL         string   `json:"url"`
	Thumbprints []string `json:"thumbprints"`
}

// tangURL checks a Tang server's address, as clevis takes it.
func tangURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", invalid("a Tang server's address is http://host[:port][/path]")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func (s *Server) tangClient() keys.TangClient {
	return keys.TangClient{HTTP: &http.Client{Timeout: tangTimeout}}
}

// tangAdv fetches a server's advertisement, with errors for an
// administrator.
func (s *Server) tangAdv(ctx context.Context, u string) (*keys.TangAdv, error) {
	adv, err := s.tangClient().Adv(ctx, u, "")
	switch {
	case errors.Is(err, keys.ErrTang):
		return nil, invalid("%s is not a Tang server, or answers as none: %v", u, err)
	case err != nil:
		return nil, fmt.Errorf("%w: %s did not answer: %v", ErrUnavailable, u, err)
	}
	return adv, nil
}

func thumbprints(ks []keys.TangKey) []string {
	out := []string{}
	for _, k := range ks {
		out = append(out, k.Thumbprint())
	}
	return out
}

// CheckTang fetches a Tang server's signing keys' thumbprints, for an
// administrator to compare before adding it.
func (s *Server) CheckTang(ctx context.Context, raw string) (TangCheck, error) {
	u, err := tangURL(raw)
	if err != nil {
		return TangCheck{}, err
	}
	adv, err := s.tangAdv(ctx, u)
	if err != nil {
		return TangCheck{}, err
	}
	return TangCheck{URL: u, Thumbprints: thumbprints(adv.Signing)}, nil
}

// trustedBy returns the advertisement's signing key with thumbprint thp.
func trustedBy(adv *keys.TangAdv, thp string) (keys.TangKey, bool) {
	thp = strings.TrimSpace(thp)
	for _, k := range adv.Signing {
		if thp != "" && k.Thumbprint() == thp {
			return k, true
		}
	}
	return keys.TangKey{}, false
}

// bindTang makes a holder's key pair for a Tang server and binds its
// private key to the exchange key k, checking that the server recovers it.
func (s *Server) bindTang(ctx context.Context, u, id string, k keys.TangKey) ([]byte, keys.TangBinding, error) {
	priv := keys.GenerateKey()
	defer clear(priv)
	pub, err := keys.PublicKey(priv)
	if err != nil {
		return nil, keys.TangBinding{}, err
	}
	b, err := keys.TangBind(k, priv, tangAAD(id, pub))
	if err != nil {
		return nil, keys.TangBinding{}, err
	}
	got, err := s.tangClient().Recover(ctx, u, b, tangAAD(id, pub))
	if err != nil {
		return nil, keys.TangBinding{}, fmt.Errorf("%w: %s did not recover a key bound to it: %v", ErrUnavailable, u, err)
	}
	defer clear(got)
	if !bytes.Equal(got, priv) {
		return nil, keys.TangBinding{}, fmt.Errorf("%w: %s recovered another key", ErrUnavailable, u)
	}
	return pub, b, nil
}

// AddTang adds a Tang server whose signing key has thumbprint thp, as
// tang-show-keys prints it on the server. It opens no volume until one is
// opted in (SetVolumeTang).
func (s *Server) AddTang(ctx context.Context, token, password, raw, thp string) (TangServer, error) {
	if err := s.confirm(ctx, token, password, "add a Tang server"); err != nil {
		return TangServer{}, err
	}
	t, err := s.addTang(ctx, raw, thp)
	if err != nil {
		return TangServer{}, err
	}
	s.syncWays(ctx) // at Your network, it unlocks the node (ADR-0049)
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "tang.add", Text: "Added Tang server " + t.URL + ".",
		Changes: []Change{{What: "Signing keys", To: strings.Join(thumbprints(t.Trusted), ", ")}}})
	return s.tangInfo(ctx, t.ID)
}

// addTang adds a Tang server, for AddTang and for TD_TANG.
func (s *Server) addTang(ctx context.Context, raw, thp string) (tangServer, error) {
	u, err := tangURL(raw)
	if err != nil {
		return tangServer{}, err
	}
	adv, err := s.tangAdv(ctx, u)
	if err != nil {
		return tangServer{}, err
	}
	if _, ok := trustedBy(adv, thp); !ok {
		return tangServer{}, invalid("%s's signing keys are %s, not %q: compare with tang-show-keys on the server", u, strings.Join(thumbprints(adv.Signing), ", "), thp)
	}
	id := make([]byte, 8)
	rand.Read(id)
	t := tangServer{ID: hex.EncodeToString(id), URL: u, Trusted: adv.Signing, Volumes: []string{}, Added: s.now()}
	if t.Public, t.Binding, err = s.bindTang(ctx, u, t.ID, adv.Exchange[0]); err != nil {
		return tangServer{}, err
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		ts, err := tangServers(tx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ts, func(o tangServer) bool { return o.URL == u }) {
			return fmt.Errorf("%w: Tang server %s is added already", ErrConflict, u)
		}
		return setTangServers(tx, append(ts, t))
	})
	if err != nil {
		return tangServer{}, err
	}
	s.tangDone(t, nil)
	s.log.Info("Tang server added", "tang", t.ID, "url", u, "thumbprints", thumbprints(t.Trusted))
	return t, nil
}

// TrustTang trusts a Tang server's signing key with thumbprint thp, once
// its keys changed and none it had signed the new ones.
func (s *Server) TrustTang(ctx context.Context, token, password, id, thp string) (TangServer, error) {
	if err := s.confirm(ctx, token, password, "trust a Tang server's keys"); err != nil {
		return TangServer{}, err
	}
	t, err := s.tangByID(ctx, id)
	if err != nil {
		return TangServer{}, err
	}
	adv, err := s.tangAdv(ctx, t.URL)
	if err != nil {
		return TangServer{}, err
	}
	if _, ok := trustedBy(adv, thp); !ok {
		return TangServer{}, invalid("%s's signing keys are %s, not %q: compare with tang-show-keys on the server", t.URL, strings.Join(thumbprints(adv.Signing), ", "), thp)
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		ts, err := tangServers(tx)
		if err != nil {
			return err
		}
		for i := range ts {
			if ts[i].ID == id {
				ts[i].Trusted = adv.Signing
			}
		}
		return setTangServers(tx, ts)
	})
	if err != nil {
		return TangServer{}, err
	}
	s.log.Info("a Tang server's new keys trusted", "tang", id, "thumbprints", thumbprints(adv.Signing))
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "tang.trust", Text: "Trusted Tang server " + t.URL + "'s new signing keys.",
		Changes: []Change{{What: "Signing keys", From: strings.Join(thumbprints(t.Trusted), ", "), To: strings.Join(thumbprints(adv.Signing), ", ")}}})
	t.Trusted = adv.Signing
	s.tang.tick.Lock()
	s.tangCheck(ctx, t)
	s.tang.tick.Unlock()
	return s.tangInfo(ctx, id)
}

// RemoveTang removes a Tang server that opens no volume, unless it is the
// last one the Your network level unlocks with (ADR-0049).
func (s *Server) RemoveTang(ctx context.Context, token, password, id string) error {
	if err := s.confirm(ctx, token, password, "remove a Tang server"); err != nil {
		return err
	}
	url := id
	err := s.update(ctx, func(tx systemstore.Tx) error {
		ts, err := tangServers(tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(ts, func(t tangServer) bool { return t.ID == id })
		switch {
		case i < 0:
			return fmt.Errorf("%w: no Tang server %s", ErrNotFound, id)
		case len(ts[i].Volumes) > 0:
			return fmt.Errorf("%w: %s opens %s; stop that first", ErrConflict, ts[i].URL, strings.Join(ts[i].Volumes, ", "))
		case len(ts) == 1 && s.Level() == keys.LevelNetwork:
			return refused("It's the only Tang server the Your network level unlocks with. Change the level first.")
		}
		url = ts[i].URL
		return setTangServers(tx, slices.Delete(ts, i, i+1))
	})
	if err != nil {
		return err
	}
	s.tang.mu.Lock()
	delete(s.tang.status, id)
	s.tang.mu.Unlock()
	s.log.Info("Tang server removed", "tang", id)
	s.syncWays(ctx)
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "tang.remove", Text: "Removed Tang server " + url + "."})
	return nil
}

// SetVolumeTang chooses the Tang servers that open a private volume:
// servers, by id, none to stop. A server added gets a copy of the volume's
// key once it is open; one taken away loses its copy, and the volume gets
// a new key the next time it is open.
func (s *Server) SetVolumeTang(ctx context.Context, token, password, volume string, servers []string) error {
	f, err := s.FS()
	if err != nil {
		return err
	}
	if err := s.confirm(ctx, token, password, "choose the Tang servers that open a volume"); err != nil {
		return err
	}
	key, _, err := f.VolumeKey(ctx, volume)
	if err != nil {
		return fmt.Errorf("%w: volume %s", ErrNotFound, volume)
	}
	if key == "" {
		return invalid("volume %s is not private", volume)
	}
	var was, now []string
	err = s.update(ctx, func(tx systemstore.Tx) error {
		was, now = nil, nil
		ts, err := tangServers(tx)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if slices.Contains(t.Volumes, volume) {
				was = append(was, t.URL)
			}
			if slices.Contains(servers, t.ID) {
				now = append(now, t.URL)
			}
		}
		for _, id := range servers {
			if !slices.ContainsFunc(ts, func(t tangServer) bool { return t.ID == id }) {
				return fmt.Errorf("%w: no Tang server %s", ErrNotFound, id)
			}
		}
		for i := range ts {
			ts[i].Volumes = slices.DeleteFunc(ts[i].Volumes, func(v string) bool { return v == volume })
			if slices.Contains(servers, ts[i].ID) {
				ts[i].Volumes = append(ts[i].Volumes, volume)
				slices.Sort(ts[i].Volumes)
			}
		}
		return setTangServers(tx, ts)
	})
	if err != nil {
		return err
	}
	s.log.Info("the Tang servers that open a volume chosen", "volume", volume, "tang", servers)
	var c changes
	c.add("Tang servers", list(was), list(now))
	if len(c) == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaSecurity, Action: "volume.tang", Text: "Changed the Tang servers that open volume " + volume + ".", Changes: c})
	}
	return s.syncVolume(ctx, f, volume)
}

// forgetTang takes a deleted volume from the Tang servers.
func forgetTang(tx systemstore.Tx, volume string) error {
	ts, err := tangServers(tx)
	if err != nil || ts == nil {
		return err
	}
	for i := range ts {
		ts[i].Volumes = slices.DeleteFunc(ts[i].Volumes, func(v string) bool { return v == volume })
	}
	return setTangServers(tx, ts)
}

func (s *Server) tangByID(ctx context.Context, id string) (tangServer, error) {
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		return tangServer{}, err
	}
	i := slices.IndexFunc(ts, func(t tangServer) bool { return t.ID == id })
	if i < 0 {
		return tangServer{}, fmt.Errorf("%w: no Tang server %s", ErrNotFound, id)
	}
	return ts[i], nil
}

// TangServers lists the Tang servers.
func (s *Server) TangServers(ctx context.Context) ([]TangServer, error) {
	var ts []tangServer
	var copies []systemstore.VolumeKey
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		if ts, err = tangServers(tx); err != nil || len(ts) == 0 {
			return err
		}
		copies, err = tx.VolumeKeys("")
		return err
	})
	if err != nil {
		return nil, err
	}
	f, _ := s.FS()
	out := []TangServer{}
	for _, t := range ts {
		info := TangServer{ID: t.ID, URL: t.URL, Thumbprints: thumbprints(t.Trusted), Volumes: []TangVolume{}, Added: t.Added}
		for _, v := range t.Volumes {
			tv := TangVolume{Volume: v}
			if f != nil {
				if key, open, err := f.VolumeKey(ctx, v); err == nil {
					tv.Locked = !open
					tv.Bound = slices.ContainsFunc(copies, func(c systemstore.VolumeKey) bool {
						return c.Volume == v && c.Key == key && c.Holder == tangHolder(t.ID) && bytes.Equal(c.Public, t.Public)
					})
				}
			}
			info.Volumes = append(info.Volumes, tv)
		}
		s.tang.mu.Lock()
		if st := s.tang.status[t.ID]; st != nil {
			checked, answered := st.checked, st.answered // copies: the loop goes on writing st
			info.Checked = &checked
			if !answered.IsZero() {
				info.Answered = &answered
			}
			if st.err != nil {
				info.Error, info.Untrusted = st.err.Error(), errors.Is(st.err, errTangUntrusted)
			}
		}
		s.tang.mu.Unlock()
		out = append(out, info)
	}
	return out, nil
}

func (s *Server) tangInfo(ctx context.Context, id string) (TangServer, error) {
	ts, err := s.TangServers(ctx)
	for _, t := range ts {
		if t.ID == id {
			return t, err
		}
	}
	return TangServer{}, fmt.Errorf("%w: no Tang server %s", ErrNotFound, id)
}

// tangLoop asks the Tang servers at start and every tangEvery.
func (s *Server) tangLoop(ctx context.Context) {
	t := time.NewTicker(tangEvery)
	defer t.Stop()
	for {
		s.tangTick(ctx)
		if s.tangPinsMissing(ctx) {
			s.applySecurity(ctx) // TD_TANG's servers, again (ADR-0049)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tangTick asks each Tang server whether its keys changed, and for the
// volumes it opens that are locked.
func (s *Server) tangTick(ctx context.Context) {
	s.tang.tick.Lock()
	defer s.tang.tick.Unlock()
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("the Tang servers could not be read", "err", err)
		}
		return
	}
	for _, t := range ts {
		if ctx.Err() != nil {
			return
		}
		s.tangCheck(ctx, t)
	}
}

// tangCheck asks a Tang server: its keys, following a change of them, and
// for the volumes it opens if one is locked.
func (s *Server) tangCheck(parent context.Context, t tangServer) {
	ctx, cancel := context.WithTimeout(parent, tangTimeout)
	defer cancel()
	t, err := s.tangKeys(ctx, t)
	if err == nil && s.tangLocked(ctx, t) {
		var priv []byte
		if priv, err = s.tangClient().Recover(ctx, t.URL, t.Binding, tangAAD(t.ID, t.Public)); err == nil {
			_, err = s.openAs(ctx, tangHolder(t.ID), t.Public, "", func() ([]byte, error) { return slices.Clone(priv), nil })
			clear(priv)
		}
	}
	if parent.Err() != nil {
		return // stopping
	}
	s.tangDone(t, err)
}

// tangLocked says whether a volume the server opens is locked and has a
// copy of its key sealed for it.
func (s *Server) tangLocked(ctx context.Context, t tangServer) bool {
	if len(t.Volumes) == 0 || !s.priv.anyLocked.Load() {
		return false
	}
	f, err := s.FS()
	if err != nil {
		return false
	}
	locked := map[string]bool{}
	for _, v := range t.Volumes {
		if _, open, err := f.VolumeKey(ctx, v); err == nil && !open {
			locked[v] = true
		}
	}
	if len(locked) == 0 {
		return false
	}
	found := false
	s.view(ctx, func(tx systemstore.Tx) error {
		cs, err := tx.VolumeKeys("")
		found = slices.ContainsFunc(cs, func(c systemstore.VolumeKey) bool {
			return locked[c.Volume] && c.Holder == tangHolder(t.ID) && bytes.Equal(c.Public, t.Public)
		})
		return err
	})
	return found
}

// tangKeys checks a Tang server's advertisement against the keys trusted,
// and follows a change of its keys: new signing keys are trusted when one
// it had signs them too, and the holder's private key is bound to its new
// exchange key -- recovered with the old one, which a rotation keeps
// hidden, or if that was deleted a new key pair, sealed for as each volume
// is next open.
func (s *Server) tangKeys(ctx context.Context, t tangServer) (tangServer, error) {
	c := s.tangClient()
	adv, err := c.Adv(ctx, t.URL, "")
	if err != nil {
		return t, err
	}
	was := t
	if !slices.ContainsFunc(t.Trusted, adv.SignedBy) {
		ok := false
		for _, k := range t.Trusted {
			if a, err := c.Adv(ctx, t.URL, k.Thumbprint()); err == nil && a.SignedBy(k) {
				adv, ok = a, true
				break
			}
		}
		if !ok {
			return t, errTangUntrusted
		}
		t.Trusted = adv.Signing
		s.log.Info("a Tang server's keys changed; its new signing keys are signed by its old", "tang", t.ID, "thumbprints", thumbprints(t.Trusted))
	}
	if !adv.Exchanges(t.Binding.Exchange) {
		priv, err := c.Recover(ctx, t.URL, t.Binding, tangAAD(t.ID, t.Public))
		switch {
		case errors.Is(err, keys.ErrTangKeyGone):
			s.log.Warn("a Tang server no longer has the key TritonDrive bound to; the volumes it opens are bound again as each is next open", "tang", t.ID)
			priv = keys.GenerateKey()
			if t.Public, err = keys.PublicKey(priv); err != nil {
				return was, err
			}
		case err != nil:
			return was, err
		}
		t.Binding, err = keys.TangBind(adv.Exchange[0], priv, tangAAD(t.ID, t.Public))
		clear(priv)
		if err != nil {
			return was, err
		}
	}
	if slices.EqualFunc(t.Trusted, was.Trusted, sameTangKey) && sameTangKey(t.Binding.Client, was.Binding.Client) {
		return t, nil
	}
	// Kept unless the server changed meanwhile.
	err = s.update(ctx, func(tx systemstore.Tx) error {
		ts, err := tangServers(tx)
		if err != nil {
			return err
		}
		for i := range ts {
			if ts[i].ID == t.ID && sameTangKey(ts[i].Binding.Client, was.Binding.Client) {
				ts[i].Trusted, ts[i].Public, ts[i].Binding = t.Trusted, t.Public, t.Binding
			}
		}
		return setTangServers(tx, ts)
	})
	if err != nil {
		return was, err
	}
	if !sameTangKey(t.Binding.Client, was.Binding.Client) {
		s.log.Info("bound to a Tang server's new exchange key", "tang", t.ID, "exchange", t.Binding.Exchange.Thumbprint())
	}
	if !bytes.Equal(t.Public, was.Public) {
		s.privateChanged(ctx)
	}
	return t, nil
}

func sameTangKey(a, b keys.TangKey) bool { return bytes.Equal(a.X, b.X) && bytes.Equal(a.Y, b.Y) }

// tangDone records how asking a Tang server went, logging when it stops
// or starts answering.
func (s *Server) tangDone(t tangServer, err error) {
	now := s.now()
	s.tang.mu.Lock()
	if s.tang.status == nil {
		s.tang.status = map[string]*tangStatus{}
	}
	st := s.tang.status[t.ID]
	if st == nil {
		st = &tangStatus{}
		s.tang.status[t.ID] = st
	}
	before := st.err
	st.checked, st.err = now, err
	if err == nil {
		st.answered = now
	}
	s.tang.mu.Unlock()
	switch {
	case err != nil && (before == nil || before.Error() != err.Error()):
		s.log.Warn("a Tang server did not open what it opens", "tang", t.ID, "url", t.URL, "err", err)
	case err == nil && before != nil:
		s.log.Info("a Tang server answers again", "tang", t.ID, "url", t.URL)
	}
}
