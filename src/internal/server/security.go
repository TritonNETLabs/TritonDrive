package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Security levels (ADR-0049). The level decides how the node unlocks its
// master keys after a restart: by itself with its key file (Automatic),
// with a Tang server or else an administrator (Your network), when an
// administrator signs in (Administrator), or only with a recovery key or
// passphrase (Recovery key only). At Your network and Administrator,
// service accounts' tokens and users' passwords may unlock it too.
//
// A level is only a choice of key slots: each way in is a slot sealed for
// its key -- an administrator's key pair, a Tang server's holder key -- so
// it is enforced by which slots exist, not by a setting the node trusts.
// The level chosen comes from the Docker settings (SecurityConfig), which
// win, or from the web app (the securityKey setting). It is brought into
// force while the node is unlocked: at start, after an unlock, and after
// every change of the people or Tang servers it names. A level that would
// leave too few ways in is refused, and one from the Docker settings waits
// until it would not. A way in that goes is followed by a master key
// rotation, so a copy of the slots kept from before opens nothing new.

const (
	// securityKey is the setting holding the level chosen in the web app,
	// as JSON SecurityChoice.
	securityKey = "security_level"
	// rotationWanted is the setting recording that a way in went, so the
	// master key is to be rotated, after the rotation under way if any.
	rotationWanted = "key_rotation_wanted"
	// importedKey is the setting holding the level the machine a pool was
	// imported from had chosen, when it is another level than this one's:
	// shown to administrators until one of them chooses.
	importedKey = "security_level_imported"
)

// ownSettings are the settings that are this node's own: an import does
// not take the old machine's level (ADR-0049), nor what it alerted about
// (ADR-0050).
var ownSettings = []string{securityKey, rotationWanted, importedKey, alertStateKey, alertLogKey}

// lockedEvery is how often a locked node asks its Tang servers. Tests
// shorten it.
var lockedEvery = 10 * time.Second

// ErrLocked means the node waits to be unlocked: its master keys, or since
// they were unlocked its pool, are not open yet.
var ErrLocked = errors.New("TritonDrive is locked")

// SecurityConfig is a level set in the Docker settings, TD_SECURITY_LEVEL,
// TD_UNLOCK_ALSO and TD_TANG. It wins over the web app's.
type SecurityConfig struct {
	Level string
	Also  []string
	// Tang are Tang servers to add, as an administrator would: TD_TANG.
	Tang []TangPin
}

// TangPin is a Tang server TD_TANG names: its address, and its signing
// key's thumbprint as tang-show-keys prints it.
type TangPin struct{ URL, Thumbprint string }

// ParseSecurity reads TD_SECURITY_LEVEL, TD_UNLOCK_ALSO and TD_TANG. Nil
// when no level is set.
func ParseSecurity(level, also, tang string) (*SecurityConfig, error) {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		if strings.TrimSpace(also) != "" || strings.TrimSpace(tang) != "" {
			return nil, errors.New("TD_UNLOCK_ALSO and TD_TANG go with TD_SECURITY_LEVEL")
		}
		return nil, nil
	}
	if !keys.ValidLevel(level) {
		return nil, fmt.Errorf("TD_SECURITY_LEVEL is automatic, network, admin or recovery, not %q", level)
	}
	c := &SecurityConfig{Level: level}
	for _, a := range strings.Split(also, ",") {
		switch a = strings.ToLower(strings.TrimSpace(a)); a {
		case "":
		case keys.AlsoServices, keys.AlsoUsers:
			c.Also = append(c.Also, a)
		default:
			return nil, fmt.Errorf("TD_UNLOCK_ALSO lists services, users or both, not %q", a)
		}
	}
	slices.Sort(c.Also)
	c.Also = slices.Compact(c.Also)
	if len(c.Also) > 0 && level != keys.LevelNetwork && level != keys.LevelAdmin {
		return nil, fmt.Errorf("TD_UNLOCK_ALSO is for the network and admin levels only, not %s", level)
	}
	for _, t := range strings.Split(tang, ",") {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		raw, thp, ok := strings.Cut(t, "#")
		u, err := tangURL(raw)
		if !ok || strings.TrimSpace(thp) == "" || err != nil {
			return nil, fmt.Errorf("TD_TANG lists Tang servers as http://host#thumbprint, not %q", t)
		}
		c.Tang = append(c.Tang, TangPin{URL: u, Thumbprint: strings.TrimSpace(thp)})
	}
	return c, nil
}

// SecurityChoice is a level and who else may unlock the node at it.
type SecurityChoice struct {
	Level string   `json:"level"`
	Also  []string `json:"also"`
}

// normal is c with Also sorted, and empty where the level has no options.
func (c SecurityChoice) normal() SecurityChoice {
	also := slices.Clone(c.Also)
	slices.Sort(also)
	also = slices.Compact(also)
	if c.Level != keys.LevelNetwork && c.Level != keys.LevelAdmin {
		also = nil
	}
	if also == nil {
		also = []string{}
	}
	return SecurityChoice{Level: c.Level, Also: also}
}

// Security is what Settings shows of the security level.
type Security struct {
	// Level is the level in force, and Also who else may unlock the node.
	Level string   `json:"level"`
	Also  []string `json:"also"`
	// Wanted is a level chosen and not yet in force, and Pending why not.
	Wanted  *SecurityChoice `json:"wanted,omitempty"`
	Pending string          `json:"pending,omitempty"`
	// Env is set when the Docker settings choose the level: the web app
	// cannot change it.
	Env bool `json:"env"`
	// Imported is the level the machine this pool was imported from had
	// chosen, while it differs from this one's and no administrator has
	// chosen since.
	Imported *SecurityChoice `json:"imported,omitempty"`
}

// securityState is what the server holds of its level and its unlocking.
type securityState struct {
	mu sync.Mutex // one change of the ways in at a time
	// open is set once the node is unlocked and its pool, if any, open.
	open   atomic.Bool
	openMu sync.Mutex // one opening after an unlock at a time
	// pending says why the level chosen is not in force yet, and openErr
	// why the pool did not open after an unlock.
	stateMu sync.Mutex
	pending string
	openErr error
	// stop stops the loop that asks the Tang servers while locked.
	stop context.CancelFunc
	wg   sync.WaitGroup
	// asked is set once that loop has asked them, and opened the pool if
	// they unlocked it: a lock is not alerted about before (ADR-0050).
	asked atomic.Bool
}

// plainError is an error said in plain words, for the web app to show as
// it is; it is one of the package's errors, kind.
type plainError struct {
	why  string
	kind error
}

func (e plainError) Error() string { return e.why }
func (e plainError) Unwrap() error { return e.kind }

// refused is a change refused, and why: an ErrConflict.
func refused(why string) error { return plainError{why, ErrConflict} }

// Locked says whether the node waits to be unlocked (ADR-0049).
func (s *Server) Locked() bool { return !s.sec.open.Load() }

// UnlockError says why the pool did not open after the node was unlocked;
// "" if nothing went wrong. It is tried again every few seconds.
func (s *Server) UnlockError() string {
	s.sec.stateMu.Lock()
	defer s.sec.stateMu.Unlock()
	if s.sec.openErr == nil {
		return ""
	}
	return s.sec.openErr.Error()
}

// Level is the security level in force: "automatic" for slots from before
// levels, and "" without a keeper.
func (s *Server) Level() string {
	k := s.cfg.Keeper
	if k == nil {
		return ""
	}
	if lvl, _ := k.Level(); lvl != "" {
		return lvl
	}
	return keys.LevelAutomatic
}

func (s *Server) setPending(why string) (changed bool) {
	s.sec.stateMu.Lock()
	defer s.sec.stateMu.Unlock()
	changed, s.sec.pending = s.sec.pending != why, why
	return changed
}

// ---- Locked ------------------------------------------------------------------------

// lockedHow says, for the log, what unlocks a node locked at a level. At
// Automatic the keeper has said already: its key file is missing.
func lockedHow(level string, also []string) string {
	who := "an administrator signs in"
	switch {
	case slices.Contains(also, keys.AlsoUsers) && slices.Contains(also, keys.AlsoServices):
		who = "any user signs in, or a service account connects"
	case slices.Contains(also, keys.AlsoUsers):
		who = "any user signs in"
	case slices.Contains(also, keys.AlsoServices):
		who = "an administrator signs in, or a service account connects"
	}
	switch level {
	case keys.LevelNetwork:
		return "it unlocks when a Tang server answers, or when " + who
	case keys.LevelAdmin:
		return "it unlocks when " + who
	case keys.LevelRecovery:
		return "a recovery key or passphrase unlocks it"
	}
	return ""
}

// startLocked starts, for a node that starts locked, the loop that asks its
// Tang servers to unlock it.
func (s *Server) startLocked() {
	lvl, also := s.cfg.Keeper.Level()
	if why := lockedHow(lvl, also); why != "" {
		s.log.Warn("TritonDrive is locked: "+why, "level", lvl)
	}
	ctx, cancel := context.WithCancel(s.bg)
	s.sec.stop = cancel
	s.sec.wg.Add(1)
	go func() {
		defer s.sec.wg.Done()
		s.lockedLoop(ctx)
	}()
}

// stopLocked stops that loop, for Close.
func (s *Server) stopLocked() {
	if s.sec.stop != nil {
		s.sec.stop()
	}
	s.sec.wg.Wait()
}

// lockedLoop asks the Tang servers to unlock the node, at start and every
// lockedEvery, until it is unlocked; and once unlocked, opens the pool
// again until it opens.
func (s *Server) lockedLoop(ctx context.Context) {
	t := time.NewTicker(lockedEvery)
	defer t.Stop()
	for s.Locked() {
		if by, ok := s.tangUnlock(ctx); ok {
			s.afterUnlock(by)
		} else if !s.cfg.Keeper.Locked() {
			s.afterUnlock("") // unlocked, but the pool did not open
		}
		if !s.sec.asked.Swap(true) {
			s.alertsNow() // a lock is told now, not at the next tick
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// tangUnlock asks each Tang server for its holder key, and unlocks the node
// with the first that opens a slot. by names it.
func (s *Server) tangUnlock(ctx context.Context) (by string, ok bool) {
	k := s.cfg.Keeper
	s.tang.tick.Lock()
	defer s.tang.tick.Unlock()
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		if ctx.Err() == nil {
			s.log.Warn("the Tang servers could not be read", "err", err)
		}
		return "", false
	}
	for _, t := range ts {
		if !k.Locked() || ctx.Err() != nil {
			return "", false
		}
		tctx, cancel := context.WithTimeout(ctx, tangTimeout)
		t, err := s.tangKeys(tctx, t)
		if err == nil && k.Opens(t.Public) {
			var priv []byte
			if priv, err = s.tangClient().Recover(tctx, t.URL, t.Binding, tangAAD(t.ID, t.Public)); err == nil {
				_, err = k.Unlock(priv)
				clear(priv)
				ok = err == nil
			}
		}
		cancel()
		if ctx.Err() != nil {
			return "", false
		}
		s.tangDone(t, err)
		if ok {
			return "the Tang server " + t.URL, true
		}
	}
	return "", false
}

// afterUnlock goes on as a start does, once the master keys are unlocked:
// the pool opens, a rotation under way goes on, and the level chosen comes
// into force. If the pool does not open, the locked loop tries again.
func (s *Server) afterUnlock(by string) {
	s.sec.openMu.Lock()
	defer s.sec.openMu.Unlock()
	if s.sec.open.Load() {
		return
	}
	if by != "" {
		s.log.Info("TritonDrive unlocked", "by", by)
	}
	ctx := s.bg
	s.poolMu.Lock()
	err := s.openPool(ctx)
	s.poolMu.Unlock()
	s.sec.stateMu.Lock()
	before := s.sec.openErr
	s.sec.openErr = err
	s.sec.stateMu.Unlock()
	if err != nil {
		if before == nil || before.Error() != err.Error() {
			s.log.Error("TritonDrive is unlocked, but its pool did not open; trying again", "err", err)
		}
		return
	}
	s.sec.open.Store(true)
	s.poolOpened()
	s.access.changed()
	s.changes.notify() // SMB's users, refused while locked
	s.resumeRotation(ctx)
	s.applySecurity(ctx)
	s.repairAutomatic(ctx)
	s.privateChanged(ctx)
	s.alertsNow() // "Fixed:", if a lock was told
}

// repairAutomatic gives a node at Automatic that started locked -- its key
// file was lost -- a new key file, when no other level is chosen. The lost
// one's slot goes, and the master key is rotated.
func (s *Server) repairAutomatic(ctx context.Context) {
	if lvl := s.Level(); lvl != keys.LevelAutomatic {
		return
	}
	if _, ok, err := s.wantedLevel(ctx); ok || err != nil {
		return
	}
	s.sec.mu.Lock()
	defer s.sec.mu.Unlock()
	if err := s.setWays(ctx, SecurityChoice{Level: keys.LevelAutomatic, Also: []string{}}); err != nil {
		s.log.Warn("making this node a new key file failed", "err", err)
	}
}

// unlockWith unlocks the node with an account's private key, the one priv
// returns, if pub opens a slot. False if it does not.
func (s *Server) unlockWith(name string, pub []byte, priv func() ([]byte, error)) bool {
	k := s.cfg.Keeper
	if k == nil || !s.Locked() {
		return false
	}
	if !k.Locked() { // unlocked already: the pool did not open yet
		s.afterUnlock("")
		return true
	}
	if !k.Opens(pub) {
		return false
	}
	var key []byte
	var err error
	s.kdfRun(func() []byte { key, err = priv(); return nil })
	if err == nil {
		_, err = k.Unlock(key)
		clear(key)
	}
	if err != nil {
		s.log.Warn("unlocking TritonDrive failed", "by", name, "err", err)
		return false
	}
	s.afterUnlock(name)
	return true
}

// unlockAs unlocks the node with a user's password, just checked, if their
// key pair opens a slot.
func (s *Server) unlockAs(ctx context.Context, name, password string) bool {
	var u systemstore.User
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(name); return err }); err != nil {
		return false
	}
	pk, ok := userKey(u.Key)
	return ok && s.unlockWith(name, pk.Public, func() ([]byte, error) { return pk.Private(password) })
}

// UnlockWithPassword unlocks the node with a user's password, if the level
// lets them: an administrator at Your network and Administrator, and with
// those options a service account or any user. With password sign-in on,
// the user is signed in too (ADR-0051): token is their session.
func (s *Server) UnlockWithPassword(ctx context.Context, name, password string) (token string, u *User, err error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if err := s.refuseGuessing(ctx, name, password); err != nil {
		return "", nil, err
	}
	// Where they came from is recorded once they are signed in: after
	// their code, with a second step (ADR-0058).
	_, who, err := s.checkHash(ctx, name, password)
	if err != nil {
		return "", nil, err
	}
	if s.Locked() {
		if !s.unlockAs(ctx, name, password) {
			return "", nil, plainError{name + " can't unlock TritonDrive. Ask an administrator.", ErrDenied}
		}
		s.Record(ctx, Entry{Area: AreaSignIns, Action: "unlock", Text: "Unlocked TritonDrive with their password.", By: who.Name})
	}
	if s.oidc != nil {
		s.unchanged(ctx)
		return "", nil, nil
	}
	token, who, err = s.Login(ctx, name, password)
	if err != nil {
		return "", nil, err
	}
	return token, &who, nil
}

// UnlockWithSecret unlocks the node with a recovery key or a passphrase:
// at every level. Wrong ones count against the address (ADR-0057).
func (s *Server) UnlockWithSecret(ctx context.Context, secret string) error {
	k := s.cfg.Keeper
	if k == nil || !s.Locked() {
		s.unchanged(ctx)
		return nil
	}
	secret = strings.TrimSpace(secret)
	if err := s.refuseGuessing(ctx, "", secret); err != nil {
		return err
	}
	var si keys.SlotInfo
	var err error
	s.kdfRun(func() []byte { si, err = k.UnlockSecret(secret); return nil })
	switch {
	case errors.Is(err, keys.ErrTampered):
		s.log.Error("unlocking TritonDrive: its key slots were changed by someone without its keys", "err", err)
		return fmt.Errorf("%w: %v", ErrDenied, err)
	case err != nil:
		s.wrongPassword(ctx, "", secret)
		return plainError{"That's not one of TritonDrive's recovery keys or passphrases.", ErrDenied}
	}
	by := "a " + si.Kind
	if si.Label != "" {
		by += " (" + si.Label + ")"
	}
	s.afterUnlock(by)
	s.Record(ctx, Entry{Area: AreaSignIns, Action: "unlock", Text: "Unlocked TritonDrive with " + by + "."})
	return nil
}

// lockedGrants is HostGrants while the node is locked: an NFS client of a
// share is told to try again later, as if the node were still starting.
func (s *Server) lockedGrants(ctx context.Context) error {
	var n int
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.NFSGrants()
		n = len(all)
		return err
	})
	if err != nil || n == 0 {
		return err
	}
	return fmt.Errorf("%w: %v", syscall.EAGAIN, ErrLocked)
}

// ---- The level ----------------------------------------------------------------------

// wantedLevel is the level chosen: in the Docker settings, else in the web
// app. False if none is.
func (s *Server) wantedLevel(ctx context.Context) (SecurityChoice, bool, error) {
	if c := s.cfg.Security; c != nil {
		return SecurityChoice{Level: c.Level, Also: c.Also}.normal(), true, nil
	}
	raw, ok, err := s.setting(ctx, securityKey)
	if err != nil || !ok {
		return SecurityChoice{}, false, err
	}
	var c SecurityChoice
	if err := json.Unmarshal(raw, &c); err != nil {
		return SecurityChoice{}, false, fmt.Errorf("the security level chosen: %w", err)
	}
	return c.normal(), true, nil
}

// waysFor lists the ways in a level wants besides recovery keys and
// passphrases: administrators' key pairs at Your network and
// Administrator, and the Tang servers at Your network; service accounts'
// and users' with those options.
func (s *Server) waysFor(ctx context.Context, c SecurityChoice) ([]keys.Way, error) {
	var ways []keys.Way
	admins := c.Level == keys.LevelNetwork || c.Level == keys.LevelAdmin
	err := s.view(ctx, func(tx systemstore.Tx) error {
		users, err := tx.Users()
		if err != nil {
			return err
		}
		for _, u := range users {
			pk, ok := userKey(u.Key)
			switch {
			case !ok:
			case u.Admin && admins:
				ways = append(ways, keys.Way{Kind: keys.SlotAdmin, Label: u.Name, Public: pk.Public})
			case u.Service && slices.Contains(c.Also, keys.AlsoServices):
				ways = append(ways, keys.Way{Kind: keys.SlotService, Label: u.Name, Public: pk.Public})
			case !u.Admin && !u.Service && slices.Contains(c.Also, keys.AlsoUsers):
				ways = append(ways, keys.Way{Kind: keys.SlotUser, Label: u.Name, Public: pk.Public})
			}
		}
		if c.Level != keys.LevelNetwork {
			return nil
		}
		ts, err := tangServers(tx)
		for _, t := range ts {
			ways = append(ways, keys.Way{Kind: keys.SlotTang, Label: t.ID, Public: t.Public})
		}
		return err
	})
	return ways, err
}

// setWays makes the node's slots the ways in c wants. Called with sec.mu
// held.
func (s *Server) setWays(ctx context.Context, c SecurityChoice) error {
	k := s.cfg.Keeper
	ways, err := s.waysFor(ctx, c)
	if err != nil {
		return err
	}
	before, beforeAlso := k.Level()
	removed, err := k.SetWays(c.Level, c.Also, ways)
	if err != nil {
		return err
	}
	if lvl, also := k.Level(); lvl != before || !slices.Equal(also, beforeAlso) {
		s.log.Info("security level in force", "level", lvl, "also", also)
	}
	s.setPending("")
	s.saveKeysLater(ctx) // the pool's copy holds the level
	// Lowering to Automatic needs no rotation: the key file opens
	// everything anyway. A lost key file's slot going does.
	if removed && (c.Level != keys.LevelAutomatic || before == "" || before == keys.LevelAutomatic) {
		s.requestRotation(ctx)
	}
	return nil
}

// syncWays keeps the node's ways in in step with the level chosen and the
// people and Tang servers it names, after a change to any of them. A level
// refused for now waits, with why.
func (s *Server) syncWays(ctx context.Context) {
	k := s.cfg.Keeper
	if k == nil || k.Locked() {
		return
	}
	s.sec.mu.Lock()
	defer s.sec.mu.Unlock()
	c, ok, err := s.wantedLevel(ctx)
	if err != nil || !ok {
		if err != nil {
			s.log.Warn("the security level chosen could not be read", "err", err)
		}
		return
	}
	err = s.setWays(ctx, c)
	var re keys.RuleError
	switch {
	case errors.As(err, &re):
		if s.setPending(re.Why) {
			s.log.Warn("the security level chosen is not in force yet", "level", c.Level, "why", re.Why)
		}
	case err != nil:
		s.setPending(err.Error())
		s.log.Warn("bringing the security level chosen into force failed", "level", c.Level, "err", err)
	}
}

// applySecurity brings the level chosen into force, at start and after an
// unlock: the Tang servers TD_TANG names are added first.
func (s *Server) applySecurity(ctx context.Context) {
	if c := s.cfg.Security; c != nil {
		s.pinTang(ctx, c.Tang)
	}
	s.syncWays(ctx)
}

// pinTang adds the Tang servers TD_TANG names and are not added yet.
// Failures are logged, and tried again with the Tang servers' asking.
func (s *Server) pinTang(ctx context.Context, pins []TangPin) {
	if len(pins) == 0 {
		return
	}
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		s.log.Warn("the Tang servers could not be read", "err", err)
		return
	}
	for _, p := range pins {
		if slices.ContainsFunc(ts, func(t tangServer) bool { return t.URL == p.URL }) {
			continue
		}
		if _, err := s.addTang(ctx, p.URL, p.Thumbprint); err != nil {
			s.log.Warn("adding a Tang server TD_TANG names failed; trying again in a minute", "url", p.URL, "err", err)
			continue
		}
		s.log.Info("Tang server added, as TD_TANG names it", "url", p.URL)
	}
}

// tangPinsMissing says whether a Tang server TD_TANG names is not added
// yet.
func (s *Server) tangPinsMissing(ctx context.Context) bool {
	c := s.cfg.Security
	if c == nil || len(c.Tang) == 0 {
		return false
	}
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		return false
	}
	for _, p := range c.Tang {
		if !slices.ContainsFunc(ts, func(t tangServer) bool { return t.URL == p.URL }) {
			return true
		}
	}
	return false
}

// SecurityStatus says what Settings shows of the level.
func (s *Server) SecurityStatus(ctx context.Context) (Security, error) {
	k, err := s.keeper()
	if err != nil {
		return Security{}, err
	}
	lvl, also := k.Level()
	if lvl == "" {
		lvl = keys.LevelAutomatic
	}
	if also == nil {
		also = []string{}
	}
	out := Security{Level: lvl, Also: also, Env: s.cfg.Security != nil}
	c, ok, err := s.wantedLevel(ctx)
	if err != nil {
		return Security{}, err
	}
	if ok && (c.Level != lvl || !slices.Equal(c.Also, also)) {
		out.Wanted = &c
		s.sec.stateMu.Lock()
		out.Pending = s.sec.pending
		s.sec.stateMu.Unlock()
	}
	if !out.Env {
		raw, ok, err := s.setting(ctx, importedKey)
		if err != nil {
			return Security{}, err
		}
		var imp SecurityChoice
		if ok && json.Unmarshal(raw, &imp) == nil {
			imp = imp.normal()
			out.Imported = &imp
		}
	}
	return out, nil
}

// KeepSecurity keeps this node's level rather than the one the machine the
// pool came from had: the choice is no longer shown.
func (s *Server) KeepSecurity(ctx context.Context) error {
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteSetting(importedKey) }); err != nil {
		return err
	}
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "security.keep", Text: "Kept this node's security level, not the one the pool's old machine had."})
	return nil
}

// mergeSystem merges an imported pool's records (ADR-0016) but keeps this
// node's own settings (ownSettings): how the old machine unlocked is not
// how this one must (ADR-0049). The old machine's level, when it chose one
// above Automatic other than this node's, is kept as importedKey
// for an administrator to choose -- unless the Docker settings choose this
// node's level. sec.mu is held throughout, so no change of the ways in
// sees the old machine's settings in between; were the node to stop there,
// it would bring the old machine's level into force at its next start.
func (s *Server) mergeSystem(ctx context.Context, path string) (users, shares int, err error) {
	s.sec.mu.Lock()
	defer s.sec.mu.Unlock()
	own := map[string][]byte{}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		for _, k := range ownSettings {
			v, ok, err := tx.Setting(k)
			if err != nil {
				return err
			}
			if ok {
				own[k] = v
			}
			if err := tx.DeleteSetting(k); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	users, shares, err = s.sys.Merge(ctx, path)
	var theirs SecurityChoice
	chosen := false
	back := s.update(ctx, func(tx systemstore.Tx) error {
		if raw, ok, err := tx.Setting(securityKey); err != nil {
			return err
		} else if ok && json.Unmarshal(raw, &theirs) == nil {
			theirs, chosen = theirs.normal(), true
		}
		for _, k := range ownSettings {
			if err := tx.DeleteSetting(k); err != nil {
				return err
			}
			if v, ok := own[k]; ok {
				if err := tx.SetSetting(k, v); err != nil {
					return err
				}
			}
		}
		mine := SecurityChoice{Level: keys.LevelAutomatic}
		if raw, ok := own[securityKey]; ok && json.Unmarshal(raw, &mine) != nil {
			mine = SecurityChoice{Level: keys.LevelAutomatic}
		}
		mine = mine.normal()
		// The same level is not asked about, whoever else may unlock it at
		// each: the web app names levels.
		if !chosen || s.cfg.Security != nil || theirs.Level == keys.LevelAutomatic || theirs.Level == mine.Level {
			return nil
		}
		raw, _ := json.Marshal(theirs)
		return tx.SetSetting(importedKey, raw)
	})
	if back != nil {
		s.log.Error("putting this node's own security level back after the import failed", "err", back)
		return users, shares, errors.Join(err, back)
	}
	if chosen && theirs.Level != keys.LevelAutomatic {
		s.log.Info("the pool's old machine had another security level; this node keeps its own until an administrator chooses",
			"old", theirs.Level, "also", theirs.Also)
	}
	return users, shares, err
}

// SetSecurity changes the security level, after proof as for key slot
// changes. It is refused while the Docker settings choose the level, and
// when the level would leave too few ways in: nothing changes then.
func (s *Server) SetSecurity(ctx context.Context, token, password string, c SecurityChoice) (Security, error) {
	k, err := s.keeper()
	if err != nil {
		return Security{}, err
	}
	if s.cfg.Security != nil {
		return Security{}, refused("The level is set by TD_SECURITY_LEVEL in the Docker settings. Change it there.")
	}
	if !keys.ValidLevel(c.Level) || !keys.ValidAlso(slices.Sorted(slices.Values(c.Also))) {
		return Security{}, invalid("a security level is automatic, network, admin or recovery, with services, users or neither")
	}
	if err := s.confirm(ctx, token, password, "change the security level"); err != nil {
		return Security{}, err
	}
	if k.Locked() {
		return Security{}, ErrLocked
	}
	c = c.normal()
	wasLevel, wasAlso := k.Level()
	s.sec.mu.Lock()
	err = s.setWays(ctx, c)
	var re keys.RuleError
	if errors.As(err, &re) {
		s.sec.mu.Unlock()
		return Security{}, refused(fmt.Sprintf("Can't switch to %s: %s.", levelName(c.Level), re.Why))
	}
	if err == nil {
		raw, _ := json.Marshal(c)
		err = s.update(ctx, func(tx systemstore.Tx) error {
			if err := tx.SetSetting(securityKey, raw); err != nil {
				return err
			}
			return tx.DeleteSetting(importedKey) // chosen: the old machine's no longer asks
		})
	}
	s.sec.mu.Unlock()
	if err != nil {
		return Security{}, err
	}
	var ch changes
	ch.add("Security level", levelName(wasLevel), levelName(c.Level))
	ch.add("Who else unlocks", alsoText(wasAlso), alsoText(c.Also))
	if len(ch) == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaSecurity, Action: "security.level", Text: "Changed the security level to " + levelName(c.Level) + ".", Changes: ch})
	}
	return s.SecurityStatus(ctx)
}

// alsoText says who else may unlock the node at a level.
func alsoText(also []string) string {
	var out []string
	for _, a := range also {
		switch a {
		case "services":
			out = append(out, "service accounts")
		default:
			out = append(out, a)
		}
	}
	return list(out)
}

// levelName is a level as the web app names it.
func levelName(level string) string {
	switch level {
	case keys.LevelAutomatic:
		return "Automatic"
	case keys.LevelNetwork:
		return "Your network"
	case keys.LevelAdmin:
		return "Administrator"
	case keys.LevelRecovery:
		return "Recovery key only"
	}
	return level
}

// keepsAdminWay refuses a change of users that would leave no administrator
// with a way in at the Administrator level: the one losing it is the last.
func (s *Server) keepsAdminWay(tx systemstore.Tx, losing string) error {
	k := s.cfg.Keeper
	if k == nil {
		return nil
	}
	if lvl, _ := k.Level(); lvl != keys.LevelAdmin {
		return nil
	}
	users, err := tx.Users()
	if err != nil {
		return err
	}
	for _, u := range users {
		if _, ok := userKey(u.Key); ok && u.Admin && u.Name != losing {
			return nil
		}
	}
	return refused(losing + " is the last administrator who can unlock TritonDrive. Give another administrator a password first, or change the security level.")
}

// ---- Rotation after a way in went ----------------------------------------------------

// requestRotation rotates the master key after a way in went: whoever had
// it may have kept a copy of the slots. If a rotation is under way,
// another follows it.
func (s *Server) requestRotation(ctx context.Context) {
	s.rotMu.Lock()
	defer s.rotMu.Unlock()
	if err := s.setSetting(ctx, rotationWanted, []byte("1")); err != nil {
		s.log.Warn("recording that the master key is to be rotated failed", "err", err)
		return
	}
	if s.rotation != nil && s.rotation.Running {
		return
	}
	if err := s.beginRotation(ctx); err != nil {
		s.log.Warn("rotating the master key after a way in went failed; it is tried again at the next start", "err", err)
	}
}
