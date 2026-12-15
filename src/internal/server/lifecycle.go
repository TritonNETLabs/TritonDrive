package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// ---- S3 lifecycle rules (ADR-0075) ------------------------------------------------

// lifecycleMax is the most a bucket's lifecycle rules may take, encoded:
// S3 allows 1,000 rules.
const lifecycleMax = 1 << 20

// lifecycleRules counts the rules of a bucket's lifecycle configuration,
// as the S3 adapter encodes it.
func lifecycleRules(raw []byte) int {
	var c struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &c) != nil {
		return 0
	}
	return len(c.Rules)
}

// rulesWord says how many lifecycle rules there are: "2 rules", or "none".
func rulesWord(raw []byte) string {
	if n := lifecycleRules(raw); n > 0 || len(raw) > 0 {
		return count(n, "rule", "rules")
	}
	return "none"
}

// SetBucketLifecycle implements adapter.S3Directory.
func (s *Server) SetBucketLifecycle(ctx context.Context, user, name string, rules []byte) error {
	ctx = Acting(ctx, user)
	if len(rules) > lifecycleMax {
		return invalid("lifecycle rules are at most 1 MiB")
	}
	var was []byte
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		was = sh.Lifecycle
		return tx.SetShareLifecycle(name, rules)
	})
	if err != nil {
		return err
	}
	if string(was) == string(rules) {
		s.unchanged(ctx)
		return nil
	}
	text := "Changed the lifecycle rules of bucket " + name + ": S3 deletes old files and versions by them."
	if len(rules) == 0 {
		text = "Removed the lifecycle rules of bucket " + name + "."
	}
	var c changes
	c.add("Lifecycle rules", rulesWord(was), rulesWord(rules))
	if len(c) == 0 {
		c = append(c, Change{What: "Lifecycle rules"})
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.lifecycle", Text: text, Changes: c})
	return nil
}

// Lifecycles implements adapter.S3Directory.
func (s *Server) Lifecycles(ctx context.Context) ([]adapter.Lifecycle, error) {
	f, err := s.FS()
	if err != nil {
		return nil, nil // no pool, no volumes
	}
	var all []systemstore.Share
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		all, err = tx.Shares()
		return err
	}); err != nil {
		return nil, err
	}
	var out []adapter.Lifecycle
	for _, sh := range all {
		if lifecycleRules(sh.Lifecycle) == 0 {
			continue
		}
		v, err := f.Volume(ctx, sh.Volume)
		if err != nil {
			continue
		}
		out = append(out, adapter.Lifecycle{Rules: sh.Lifecycle, Grant: adapter.Grant{ID: sh.ID, Share: sh.Name, Volume: v, Root: sh.Path,
			Writable: true, Links: sh.Links, Versioning: sh.Versioning, ObjectLock: sh.ObjectLock, Actor: vfs.System}})
	}
	return out, nil
}

// LifecycleRan implements adapter.S3Directory.
func (s *Server) LifecycleRan(ctx context.Context, name string, did adapter.LifecycleReport) {
	if !did.Any() {
		return
	}
	var what []string
	if did.Expired > 0 {
		what = append(what, "deleted "+count(did.Expired, "file", "files"))
	}
	if did.Versions > 0 {
		what = append(what, "deleted "+count(did.Versions, "earlier version", "earlier versions"))
	}
	if did.Markers > 0 {
		what = append(what, "removed "+count(did.Markers, "delete marker", "delete markers"))
	}
	if did.Uploads > 0 {
		what = append(what, "cleared "+count(did.Uploads, "unfinished upload", "unfinished uploads"))
	}
	text := strings.Join(what, ", ")
	if i := strings.LastIndex(text, ", "); i >= 0 {
		text = text[:i] + " and " + text[i+2:]
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.lifecycle-run",
		Text: "The lifecycle rules of bucket " + name + " " + text + "."})
}
