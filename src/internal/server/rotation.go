package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Master key rotation (ADR-0044). A new master key goes into every key slot
// beside the old, and into the pool's copy; it becomes current; every file
// version's data key and every stored secret is wrapped again under it, and
// fresh metadata snapshots replace those sealed under the old; then the old
// one leaves the slots, here and in the clouds. No data is re-encrypted:
// data keys stay, so whoever already holds the old master key and a copy of
// the old metadata can still read files that have not changed since.
//
// A rotation is recorded until it is done, and goes on after a restart.

// keyRotation is the setting recording a rotation under way.
const keyRotation = "key_rotation"

// keepSnapshots is how many metadata snapshots the pool keeps: a rotation
// takes as many, so none sealed under the old master key stays.
const keepSnapshots = 3

// Rotation stages.
const (
	RotateSaving     = "saving"     // the new master key into the pool's copy of the slots
	RotateSwitching  = "switching"  // making it current
	RotateRewrapping = "rewrapping" // file versions' data keys
	RotateResealing  = "resealing"  // stored secrets
	RotateSnapshots  = "snapshots"  // fresh metadata snapshots
	RotateRetiring   = "retiring"   // the old master keys out of the slots
	RotateDone       = "done"
)

// KeyRotation is a master key rotation, as Settings shows it.
type KeyRotation struct {
	Running  bool       `json:"running"`
	Stage    string     `json:"stage"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished,omitempty"`
	// Done of Of is how far the stage has got, when it counts.
	Done int `json:"done"`
	Of   int `json:"of"`
	// Rewrapped file versions and Resealed secrets, so far.
	Rewrapped int    `json:"rewrapped"`
	Resealed  int    `json:"resealed"`
	Retired   int    `json:"retired"`
	Error     string `json:"error,omitempty"`
}

// rotationRecord is what keyRotation holds.
type rotationRecord struct {
	To      string    `json:"to"`
	Started time.Time `json:"started"`
}

func (s *Server) rotationRecord(ctx context.Context) (rotationRecord, bool, error) {
	var rec rotationRecord
	raw, ok, err := s.setting(ctx, keyRotation)
	if err != nil || !ok {
		return rec, false, err
	}
	return rec, true, json.Unmarshal(raw, &rec)
}

// RotateKeys starts a master key rotation, after proof as for key slot
// changes. A rotation that stopped on an error goes on from where it was.
func (s *Server) RotateKeys(ctx context.Context, token, password string) (KeyRotation, error) {
	k, err := s.keeper()
	if err != nil {
		return KeyRotation{}, err
	}
	if err := s.confirm(ctx, token, password, "rotate the master key"); err != nil {
		return KeyRotation{}, err
	}
	if k.Locked() {
		return KeyRotation{}, ErrLocked
	}
	s.rotMu.Lock()
	defer s.rotMu.Unlock()
	if s.rotation != nil && s.rotation.Running {
		return *s.rotation, fmt.Errorf("%w: the master key is being rotated already", ErrConflict)
	}
	if err := s.beginRotation(ctx); err != nil {
		return KeyRotation{}, err
	}
	s.Record(ctx, Entry{Area: AreaSecurity, Action: "key.rotate", Text: "Started rotating the master key. Everything it seals is sealed again in the background."})
	return *s.rotation, nil
}

// beginRotation starts a rotation, or goes on with the one recorded.
// Called with rotMu held.
func (s *Server) beginRotation(ctx context.Context) error {
	rec, ok, err := s.rotationRecord(ctx)
	if err != nil {
		return err
	}
	if !ok {
		id, err := s.cfg.Keeper.AddMaster()
		if err != nil {
			return err
		}
		rec = rotationRecord{To: id, Started: s.now()}
		raw, _ := json.Marshal(rec)
		err = s.update(ctx, func(tx systemstore.Tx) error {
			if err := tx.SetSetting(keyRotation, raw); err != nil {
				return err
			}
			// Ways in that went before it are covered: the new master key
			// was never sealed for them (ADR-0049).
			return tx.DeleteSetting(rotationWanted)
		})
		if err != nil {
			return err
		}
		s.log.Info("master key rotation started", "new", id)
	} else {
		s.log.Info("master key rotation goes on", "new", rec.To)
	}
	s.startRotation(rec)
	return nil
}

// resumeRotation goes on with a rotation a restart stopped, or starts the
// one a way in that went asked for (ADR-0049).
func (s *Server) resumeRotation(ctx context.Context) {
	if s.cfg.Keeper == nil {
		return
	}
	_, ok, err := s.rotationRecord(ctx)
	var wanted bool
	if err == nil {
		_, wanted, err = s.setting(ctx, rotationWanted)
	}
	if err != nil {
		s.log.Warn("reading the master key rotation under way failed", "err", err)
		return
	}
	if ok || wanted {
		s.rotMu.Lock()
		defer s.rotMu.Unlock()
		if err := s.beginRotation(ctx); err != nil {
			s.log.Warn("the master key rotation did not go on after a restart", "err", err)
		}
	}
}

// startRotation runs rec in the background. Called with rotMu held.
func (s *Server) startRotation(rec rotationRecord) {
	s.rotation = &KeyRotation{Running: true, Stage: RotateSaving, Started: rec.Started}
	ctx, cancel := context.WithCancel(s.bg)
	done := make(chan struct{})
	s.rotStop = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		defer cancel()
		err := s.rotate(ctx, rec)
		s.rotMu.Lock()
		defer s.rotMu.Unlock()
		t := s.now()
		s.rotation.Running, s.rotation.Finished = false, &t
		if err != nil {
			s.rotation.Error = err.Error()
			s.log.Warn("master key rotation stopped; rotating again goes on from here", "stage", s.rotation.Stage, "err", err)
			if s.bg.Err() == nil {
				s.recordByNode(Entry{Area: AreaSecurity, Action: "key.rotate.failed", Text: "Rotating the master key stopped: " + err.Error() + "."})
			}
			return
		}
		s.rotation.Stage = RotateDone
		s.log.Info("master key rotated", "rewrapped", s.rotation.Rewrapped, "resealed", s.rotation.Resealed, "retired", s.rotation.Retired)
		s.recordByNode(Entry{Area: AreaSecurity, Action: "key.rotate.done", Text: "Finished rotating the master key."})
		// A way in went meanwhile: the new master key was sealed for it
		// too, so another rotation follows (ADR-0049).
		if _, wanted, err := s.setting(s.bg, rotationWanted); err == nil && wanted && s.bg.Err() == nil {
			if err := s.beginRotation(s.bg); err != nil {
				s.log.Warn("the master key rotation that follows did not start; it is tried again at the next start", "err", err)
			}
		}
	}()
}

// stopRotation stops a rotation under way, for Close; it goes on at the
// next start.
func (s *Server) stopRotation() {
	s.rotMu.Lock()
	stop := s.rotStop
	s.rotStop = nil
	s.rotMu.Unlock()
	if stop != nil {
		stop()
	}
}

// Rotation reports the last rotation since the node started, if any.
func (s *Server) Rotation() *KeyRotation {
	s.rotMu.Lock()
	defer s.rotMu.Unlock()
	if s.rotation == nil {
		return nil
	}
	r := *s.rotation
	return &r
}

func (s *Server) rotationStage(stage string) {
	s.rotMu.Lock()
	defer s.rotMu.Unlock()
	s.rotation.Stage, s.rotation.Done, s.rotation.Of = stage, 0, 0
}

func (s *Server) rotationProgress(fn func(r *KeyRotation)) {
	s.rotMu.Lock()
	defer s.rotMu.Unlock()
	fn(s.rotation)
}

// rotate runs a rotation's stages; each is safe to run again, so a rotation
// stopped part way goes on from the start.
func (s *Server) rotate(ctx context.Context, rec rotationRecord) error {
	k := s.cfg.Keeper
	// The pool's copy of the slots holds the new master key before anything
	// is wrapped by it: a recovery key opens what the clouds hold.
	if err := s.saveKeys(ctx); err != nil {
		return err
	}
	s.rotationStage(RotateSwitching)
	f, err := s.FS()
	switch {
	case errors.Is(err, ErrNoPool):
		err = k.SetCurrent(rec.To)
	case err == nil:
		err = f.SwitchKey(func() error { return k.SetCurrent(rec.To) })
	}
	if err != nil {
		return err
	}
	s.saveKeysLater(ctx)

	if f != nil {
		s.rotationStage(RotateRewrapping)
		n, err := f.RewrapKeys(ctx, func(done, of int) {
			s.rotationProgress(func(r *KeyRotation) { r.Done, r.Of = done, of })
		})
		s.rotationProgress(func(r *KeyRotation) { r.Rewrapped += n })
		if err != nil {
			return err
		}
	}

	s.rotationStage(RotateResealing)
	n, err := s.resealSecrets(ctx, false)
	s.rotationProgress(func(r *KeyRotation) { r.Resealed += n })
	if err != nil {
		return err
	}

	if f != nil {
		s.rotationStage(RotateSnapshots)
		for i := range keepSnapshots {
			if err := s.Snapshot(ctx); err != nil {
				return fmt.Errorf("a metadata snapshot: %w", err)
			}
			s.rotationProgress(func(r *KeyRotation) { r.Done, r.Of = i+1, keepSnapshots })
		}
	}

	// Nothing may be left under an old master key when it goes.
	s.rotationStage(RotateRetiring)
	if f != nil {
		if n, err := f.StaleKeys(ctx); err != nil || n > 0 {
			return fmt.Errorf("%d file versions are still wrapped by an older master key: %v", n, err)
		}
	}
	if n, err := s.resealSecrets(ctx, true); err != nil || n > 0 {
		return fmt.Errorf("%d stored secrets are still sealed by an older master key: %v", n, err)
	}
	gone, err := k.Retire()
	if err != nil {
		return err
	}
	s.rotationProgress(func(r *KeyRotation) { r.Retired += len(gone) })
	if err := s.saveKeys(ctx); err != nil {
		return err
	}
	return s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteSetting(keyRotation) })
}

// resealSecrets seals again, under the current master key, every stored
// secret sealed under another -- accounts' credentials, the Google client,
// SMB passwords, S3 keys' secrets, public links' codes -- and returns how
// many there were. With
// check, it only counts them.
func (s *Server) resealSecrets(ctx context.Context, check bool) (int, error) {
	current := s.cfg.Keys.Current()
	n := 0
	again := func(sealed []byte) ([]byte, bool, error) {
		if len(sealed) == 0 {
			return nil, false, nil
		}
		kek, err := crypto.SealedKEK(sealed)
		if err != nil || kek == current {
			return nil, false, err
		}
		n++
		if check {
			return nil, false, nil
		}
		plain, err := s.unseal(ctx, sealed)
		if err != nil {
			return nil, false, err
		}
		defer clear(plain)
		out, err := s.seal(ctx, plain)
		return out, err == nil, err
	}
	run := s.update
	if check {
		run = s.view
	}
	err := run(ctx, func(tx systemstore.Tx) error {
		n = 0
		accounts, err := tx.Accounts(systemstore.AccountFilter{})
		if err != nil {
			return err
		}
		for _, a := range accounts {
			if out, ok, err := again(a.Settings); err != nil {
				return fmt.Errorf("account %s: %w", a.Name, err)
			} else if ok {
				if err := tx.SetAccountSettings(a.Name, out); err != nil {
					return err
				}
			}
		}
		for _, p := range []*signIn{googleSignIn, microsoftSignIn} {
			if v, ok, err := tx.Setting(p.setting); err != nil {
				return err
			} else if ok {
				if out, ok, err := again(v); err != nil {
					return fmt.Errorf("the %s: %w", p.client, err)
				} else if ok {
					if err := tx.SetSetting(p.setting, out); err != nil {
						return err
					}
				}
			}
		}
		users, err := tx.Users()
		if err != nil {
			return err
		}
		for _, u := range users {
			if out, ok, err := again(u.SMB); err != nil {
				return fmt.Errorf("%s's SMB password: %w", u.Name, err)
			} else if ok {
				if err := tx.SetUserSMB(u.ID, out); err != nil {
					return err
				}
			}
		}
		keys, err := tx.S3Keys(0)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if out, ok, err := again(key.Secret); err != nil {
				return fmt.Errorf("S3 key %s: %w", key.AccessKey, err)
			} else if ok {
				if err := tx.SetS3KeySecret(key.AccessKey, out); err != nil {
					return err
				}
			}
		}
		links, err := tx.Links(0)
		if err != nil {
			return err
		}
		for _, l := range links {
			if out, ok, err := again(l.Code); err != nil {
				return fmt.Errorf("public link %d: %w", l.ID, err)
			} else if ok {
				if err := tx.SetLinkCode(l.ID, out); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return n, err
}
