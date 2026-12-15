package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// ---- S3 Object Lock (ADR-0074) ----------------------------------------------------

// objectLockOn is the configuration of a bucket made with Object Lock.
var objectLockOn = []byte(`{"Enabled":true}`)

// ObjectLock is a bucket's Object Lock, as the web app shows it: on, with
// the retention new objects get unless they ask for another.
type ObjectLock struct {
	// Mode is the default retention's: "GOVERNANCE" or "COMPLIANCE"; ""
	// if objects get none.
	Mode  string `json:"mode,omitempty"`
	Days  int32  `json:"days,omitempty"`
	Years int32  `json:"years,omitempty"`
}

// lockConfig is a bucket's Object Lock configuration as the S3 gateway
// encodes it.
type lockConfig struct {
	Enabled          bool
	DefaultRetention *struct {
		Mode        string
		Days, Years *int32
	}
}

// objectLockOf decodes a share's Object Lock configuration; nil if it has
// none.
func objectLockOf(raw []byte) *ObjectLock {
	var c lockConfig
	if len(raw) == 0 || json.Unmarshal(raw, &c) != nil || !c.Enabled {
		return nil
	}
	out := &ObjectLock{}
	if r := c.DefaultRetention; r != nil {
		out.Mode = r.Mode
		if r.Days != nil {
			out.Days = *r.Days
		}
		if r.Years != nil {
			out.Years = *r.Years
		}
	}
	return out
}

// defaultRetention says a bucket's default retention in words: "30 days,
// compliance", or "none".
func defaultRetention(l *ObjectLock) string {
	if l == nil || l.Mode == "" {
		return "none"
	}
	n := count(int(l.Days), "day", "days")
	if l.Years > 0 {
		n = count(int(l.Years), "year", "years")
	}
	mode := "governance"
	if l.Mode == vfs.Compliance {
		mode = "compliance"
	}
	return n + ", " + mode
}

// SetBucketObjectLock implements adapter.S3Directory. Object Lock needs
// the bucket to keep versions, and once on it stays on.
func (s *Server) SetBucketObjectLock(ctx context.Context, user, name string, config []byte) error {
	ctx = Acting(ctx, user)
	now := objectLockOf(config)
	if now == nil {
		return invalid("Object Lock can only be turned on")
	}
	var was *ObjectLock
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		if sh.Versioning != "Enabled" {
			return adapter.ErrVersioningOff
		}
		was = objectLockOf(sh.ObjectLock)
		return tx.SetShareObjectLock(name, config)
	})
	if err != nil {
		return err
	}
	var c changes
	if was == nil {
		c.add("Object Lock", "Off", "On")
	}
	c.add("Default retention", defaultRetention(was), defaultRetention(now))
	if len(c) == 0 {
		s.unchanged(ctx)
		return nil
	}
	text := "Changed the default retention of bucket " + name + "."
	if was == nil {
		text = "Turned on Object Lock for bucket " + name + ": S3 can keep its files from being changed or deleted."
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.object-lock", Text: text, Changes: c})
	return nil
}

// retainedIn fails with ErrConflict if files at or below the folder p of
// volume, or versions kept of them, are locked in compliance mode, which
// what -- a share or a volume -- holds: deleting or moving it would lose
// them, or the way to them.
func (s *Server) retainedIn(ctx context.Context, volume, p, what string) error {
	vol, err := s.Volume(ctx, volume)
	if err != nil {
		return err
	}
	until, err := vol.RetainedUntil(vfs.WithActor(ctx, vfs.System), p)
	if err != nil || until.IsZero() {
		return err
	}
	return fmt.Errorf("%w: %s holds files locked in compliance mode until %s", ErrConflict, what, until.In(time.UTC).Format("2 January 2006"))
}

// keepsLocked fails with ErrConflict if the share name is a bucket with
// Object Lock whose files, locked in compliance mode, a change that moves
// it -- for which leaves returns true -- would lose the way to.
func (s *Server) keepsLocked(ctx context.Context, name string, leaves func(systemstore.Share) bool) error {
	var sh systemstore.Share
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		sh, err = shareNamed(tx, name)
		return err
	})
	if errors.Is(err, ErrNotFound) || err == nil && (objectLockOf(sh.ObjectLock) == nil || !leaves(sh)) {
		return nil // as it was: the change says what is missing
	}
	if err != nil {
		return err
	}
	return s.retainedIn(ctx, sh.Volume, sh.Path, "bucket "+name)
}

// LiftGovernance ends the governance-mode retentions of a bucket's files
// and of the versions kept of them, so they can be changed and deleted
// again: an administrator's (ADR-0074). Legal holds and compliance-mode
// retentions stay. It returns how many it ended.
func (s *Server) LiftGovernance(ctx context.Context, name string) (int, error) {
	var sh systemstore.Share
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		sh, err = shareNamed(tx, name)
		return err
	})
	if err != nil {
		return 0, err
	}
	if objectLockOf(sh.ObjectLock) == nil {
		return 0, invalid("share %s has no Object Lock", name)
	}
	vol, err := s.Volume(ctx, sh.Volume)
	if err != nil {
		return 0, err
	}
	n, err := vol.EndGovernance(vfs.WithActor(ctx, vfs.System), sh.Path)
	if n == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.lift-governance",
			Text: "Lifted the governance-mode retention of " + count(n, "file", "files") + " in bucket " + name + ": they can be changed and deleted again."})
	}
	return n, err
}
