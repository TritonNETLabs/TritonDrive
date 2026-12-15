package server

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// ---- S3 bucket policies (ADR-0076) ------------------------------------------------

const (
	// settingPublicBuckets is "on" while a bucket policy may let anyone
	// read its bucket without a key.
	settingPublicBuckets = "public_buckets"
	// policyMax is the largest bucket policy, as on S3.
	policyMax = 20 << 10
)

// storedPolicy is a bucket policy as kept with its share: the document
// as the S3 client sent it, who set it, and whether it lets anyone read
// without a key.
type storedPolicy struct {
	By     string `json:"by"`
	Public bool   `json:"public,omitempty"`
	Doc    []byte `json:"doc"`
}

// decodePolicy reads a share's policy; false if it has none.
func decodePolicy(raw []byte) (storedPolicy, bool) {
	var p storedPolicy
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil || len(p.Doc) == 0 {
		return storedPolicy{}, false
	}
	return p, true
}

// PublicBucketsOn says whether bucket policies may let anyone read their
// buckets without a key.
func (s *Server) PublicBucketsOn(ctx context.Context) (bool, error) {
	v, ok, err := s.setting(ctx, settingPublicBuckets)
	return ok && string(v) == "on", err
}

// SetPublicBucketsOn turns public buckets on or off. Off, no bucket can be
// read without a key, but the policies that allow it are kept.
func (s *Server) SetPublicBucketsOn(ctx context.Context, on bool) error {
	was, err := s.PublicBucketsOn(ctx)
	if err != nil {
		return err
	}
	if was == on {
		s.unchanged(ctx)
		return nil
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if on {
			return tx.SetSetting(settingPublicBuckets, []byte("on"))
		}
		return tx.DeleteSetting(settingPublicBuckets)
	})
	if err != nil {
		return err
	}
	if on {
		s.Record(ctx, Entry{Area: AreaShares, Action: "buckets.public-on",
			Text: "Turned public buckets on: a bucket's policy can let anyone read it over S3, without a key."})
	} else {
		s.Record(ctx, Entry{Area: AreaShares, Action: "buckets.public-off",
			Text: "Turned public buckets off: no bucket can be read without a key until they are on again."})
	}
	return nil
}

// SetBucketPolicy implements adapter.S3Directory.
func (s *Server) SetBucketPolicy(ctx context.Context, user, name string, doc []byte, public bool) error {
	ctx = Acting(ctx, user)
	if len(doc) > policyMax {
		return invalid("a bucket policy is at most 20 KiB")
	}
	var raw []byte
	if len(doc) > 0 {
		raw, _ = json.Marshal(storedPolicy{By: user, Public: public, Doc: doc})
	} else {
		public = false
	}
	var was storedPolicy
	var had bool
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		if public {
			if v, ok, err := tx.Setting(settingPublicBuckets); err != nil {
				return err
			} else if !ok || string(v) != "on" {
				return adapter.ErrPublicOff
			}
		}
		was, had = decodePolicy(sh.Policy)
		return tx.SetSharePolicy(name, raw)
	})
	if err != nil {
		return err
	}
	has := len(doc) > 0
	if had == has && string(was.Doc) == string(doc) && (!has || was.By == user) {
		s.unchanged(ctx)
		return nil
	}
	var c changes
	switch {
	case !had:
		c.add("Bucket policy", "none", "set")
	case !has:
		c.add("Bucket policy", "set", "none")
	case string(was.Doc) != string(doc):
		c = append(c, Change{What: "Bucket policy"})
	}
	c.add("Read without a key", yesNo(was.Public), yesNo(public))
	if had && has {
		c.add("Public reads act as", was.By, user)
	}
	text := "Set the policy of bucket " + name + "."
	switch {
	case !has:
		text = "Removed the policy of bucket " + name + "."
	case public:
		text = "Set the policy of bucket " + name + ": anyone can read it over S3, without a key, with " + user + "'s access."
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.policy", Text: text, Changes: c})
	return nil
}

// policyAnswer is what S3 requests ask of a bucket's policy: the document,
// and who reads without a key get the rights of ("" for nobody).
type policyAnswer struct {
	doc    []byte
	reader string
}

// bucketPolicy answers from memory: the gateway asks on every request.
func (s *Server) bucketPolicy(ctx context.Context, name string) (policyAnswer, error) {
	return remember(&s.access, &s.access.policies, name, func() (policyAnswer, error) {
		var out policyAnswer
		err := s.view(ctx, func(tx systemstore.Tx) error {
			sh, err := shareNamed(tx, name)
			if errors.Is(err, ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
			p, ok := decodePolicy(sh.Policy)
			if !ok {
				return nil
			}
			out.doc = p.Doc
			if p.Public {
				v, on, err := tx.Setting(settingPublicBuckets)
				if err != nil {
					return err
				}
				if on && string(v) == "on" {
					out.reader = p.By
				}
			}
			return nil
		})
		return out, err
	})
}

// BucketPolicy implements adapter.S3Directory.
func (s *Server) BucketPolicy(ctx context.Context, name string) ([]byte, error) {
	a, err := s.bucketPolicy(ctx, name)
	return a.doc, err
}

// PublicReader implements adapter.S3Directory.
func (s *Server) PublicReader(ctx context.Context, name string) (string, error) {
	a, err := s.bucketPolicy(ctx, name)
	if err == nil && a.reader == "" {
		err = adapter.ErrDenied
	}
	return a.reader, err
}

// UserExists implements adapter.S3Directory.
func (s *Server) UserExists(ctx context.Context, name string) (bool, error) {
	var ok bool
	err := s.view(ctx, func(tx systemstore.Tx) error {
		_, err := tx.UserByName(name)
		if errors.Is(err, systemstore.ErrNotFound) {
			return nil
		}
		ok = err == nil
		return err
	})
	return ok, err
}
