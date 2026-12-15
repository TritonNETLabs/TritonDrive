package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Buckets made over S3 (ADR-0072): a share made by an S3 client, in a
// place an administrator picks, open to its maker alone.

// settingBuckets holds where new buckets go: a BucketPlace, as JSON.
const settingBuckets = "s3_buckets"

// corsMax caps a bucket's CORS rules.
const corsMax = 64 << 10

// BucketPlace is where buckets made over S3 go: each a new folder of its
// name in Folder of Volume. With no Volume, buckets can't be made.
type BucketPlace struct {
	Volume string `json:"volume"`
	Folder string `json:"folder"`
}

// BucketPlace returns where buckets made over S3 go.
func (s *Server) BucketPlace(ctx context.Context) (BucketPlace, error) {
	var p BucketPlace
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		p, err = bucketPlace(tx)
		return err
	})
	return p, err
}

func bucketPlace(tx systemstore.Tx) (BucketPlace, error) {
	none := BucketPlace{Folder: "/"}
	v, ok, err := tx.Setting(settingBuckets)
	if err != nil || !ok {
		return none, err
	}
	var p BucketPlace
	if json.Unmarshal(v, &p) != nil || p.Volume == "" {
		return none, nil
	}
	return p, nil
}

// SetBucketPlace sets where buckets made over S3 go; no volume stops them
// being made. Buckets made before stay where they are.
func (s *Server) SetBucketPlace(ctx context.Context, p BucketPlace) (BucketPlace, error) {
	if strings.IndexByte(p.Folder, 0) >= 0 {
		return BucketPlace{}, invalid("invalid folder")
	}
	p.Folder = path.Clean("/" + p.Folder)
	if p.Volume != "" {
		if _, err := s.Volume(ctx, p.Volume); err != nil {
			return BucketPlace{}, err
		}
	} else {
		p.Folder = "/"
	}
	var was BucketPlace
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		if was, err = bucketPlace(tx); err != nil || was == p {
			return err
		}
		if p.Volume == "" {
			return tx.DeleteSetting(settingBuckets)
		}
		raw, _ := json.Marshal(p)
		return tx.SetSetting(settingBuckets, raw)
	})
	if err != nil {
		return BucketPlace{}, err
	}
	if was == p {
		s.unchanged(ctx)
		return p, nil
	}
	var c changes
	c.add("Volume", orNone(was.Volume), orNone(p.Volume))
	if was.Volume != "" && p.Volume != "" {
		c.add("Folder", was.Folder, p.Folder)
	}
	text := "Buckets made over S3 go in volume " + p.Volume + ", folder " + p.Folder + "."
	if p.Volume == "" {
		text = "Stopped buckets being made over S3."
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "buckets.place", Text: text, Changes: c})
	return p, nil
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// shareNamed returns the share of a name; ErrNotFound if there is none.
func shareNamed(tx systemstore.Tx, name string) (systemstore.Share, error) {
	all, err := tx.Shares()
	if err != nil {
		return systemstore.Share{}, err
	}
	for _, sh := range all {
		if sh.Name == name {
			return sh, nil
		}
	}
	return systemstore.Share{}, fmt.Errorf("%w: share %s", ErrNotFound, name)
}

// mayManage says whether user may change a bucket's settings and delete
// it: its maker and administrators may.
func mayManage(tx systemstore.Tx, user string, sh systemstore.Share) (bool, error) {
	if sh.Maker != "" && sh.Maker == user {
		return true, nil
	}
	u, err := tx.UserByName(user)
	if errors.Is(err, systemstore.ErrNotFound) {
		return false, nil
	}
	return err == nil && u.Admin, err
}

// MakeBucket implements adapter.S3Directory: a share for a bucket made
// over S3, on a new folder in the place set for buckets, read-write for
// its maker alone; with lock, with Object Lock and versioning on
// (ADR-0074).
func (s *Server) MakeBucket(ctx context.Context, user, name string, lock bool) error {
	ctx = Acting(ctx, user)
	if !shareName.MatchString(name) {
		return invalid("share names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	var place BucketPlace
	var actor vfs.Actor
	err := s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if errors.Is(err, systemstore.ErrNotFound) {
			return adapter.ErrDenied
		}
		if err != nil {
			return err
		}
		if !u.Admin && !u.Buckets {
			return adapter.ErrDenied
		}
		if place, err = bucketPlace(tx); err != nil {
			return err
		}
		if _, err := shareNamed(tx, name); err == nil {
			return adapter.ErrBucketExists
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		actor, err = actorOf(tx, user)
		return err
	})
	if err != nil {
		return err
	}
	if place.Volume == "" {
		return adapter.ErrNoBucketPlace
	}
	vol, err := s.Volume(ctx, place.Volume)
	if err != nil {
		return err
	}
	folder := path.Join(place.Folder, name)
	sys := vfs.WithActor(ctx, vfs.System)
	if err := vol.MkdirAll(sys, place.Folder, 0o755); err != nil {
		return err
	}
	// Made as the server, so the parent's permissions don't stop it, but
	// owned by the maker.
	mine := vfs.WithActor(ctx, vfs.Actor{User: actor.User, Groups: actor.Groups, System: true})
	if err := vol.Mkdir(mine, folder, 0o755); errors.Is(err, fs.ErrExist) {
		return adapter.ErrFolderExists
	} else if err != nil {
		return err
	}
	access := []systemstore.Access{{User: user, Writable: true}}
	made := systemstore.Share{Name: name, Volume: place.Volume, Path: folder, Created: s.now(),
		Access: access, NFS: []systemstore.NFSAccess{}, SMBNoCaching: true, Maker: user}
	if lock {
		made.Versioning, made.ObjectLock = "Enabled", objectLockOn
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(made)
		return err
	})
	if err != nil {
		vol.Remove(sys, folder)
		if errors.Is(err, systemstore.ErrExists) {
			return adapter.ErrBucketExists
		}
		return err
	}
	s.changes.notify()
	s.privateChanged(ctx)
	c := shareChanges(systemstore.Share{}, systemstore.Share{Volume: place.Volume, Path: folder, Access: access, NFS: []systemstore.NFSAccess{}, SMBNoCaching: true})
	for i := range c {
		c[i].From = ""
	}
	text := "Made bucket " + name + " over S3, on volume " + place.Volume + "."
	if lock {
		c = append(c, Change{What: "Versioning", To: "On"}, Change{What: "Object Lock", To: "On"})
		text = "Made bucket " + name + " over S3, on volume " + place.Volume + ", with Object Lock."
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.add", Text: text, Changes: c})
	return nil
}

// DeleteBucket implements adapter.S3Directory: the share goes once its
// folder is empty, and the folder too unless another share needs it.
func (s *Server) DeleteBucket(ctx context.Context, user, name string) error {
	ctx = Acting(ctx, user)
	var sh systemstore.Share
	keep := false
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Shares()
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(o systemstore.Share) bool { return o.Name == name })
		if i < 0 {
			return fmt.Errorf("%w: share %s", ErrNotFound, name)
		}
		sh = all[i]
		if ok, err := mayManage(tx, user, sh); err != nil {
			return err
		} else if !ok {
			return adapter.ErrDenied
		}
		keep = sh.Path == "/"
		for _, o := range all {
			if o.Name != sh.Name && o.Volume == sh.Volume && (o.Path == sh.Path || strings.HasPrefix(o.Path, sh.Path+"/")) {
				keep = true
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	vol, err := s.Volume(ctx, sh.Volume)
	if err != nil {
		return err
	}
	sys := vfs.WithActor(ctx, vfs.System)
	es, err := vol.List(sys, sh.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(es) > 0 {
		return adapter.ErrBucketNotEmpty
	}
	// Nor may kept versions be left behind (ADR-0073).
	if area, err := vol.KeptVersions(sys); err != nil {
		return err
	} else if area != nil {
		es, err := area.List(sys, vfs.VersionsUnder(sh.Path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if len(es) > 0 {
			return adapter.ErrBucketNotEmpty
		}
	}
	if !keep {
		// A file put in since is not lost: the folder isn't empty then.
		if err := vol.Remove(sys, sh.Path); errors.Is(err, vfs.ErrNotEmpty) {
			return adapter.ErrBucketNotEmpty
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteShare(name) }); err != nil {
		return err
	}
	s.changes.notify()
	s.privateChanged(ctx)
	text := "Deleted bucket " + name + " over S3."
	if keep {
		text = "Deleted bucket " + name + " over S3. Its folder stays: another share uses it."
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.delete", Text: text})
	return nil
}

// Bucket implements adapter.S3Directory.
func (s *Server) Bucket(ctx context.Context, user, name string) (adapter.Bucket, error) {
	var out adapter.Bucket
	err := s.view(ctx, func(tx systemstore.Tx) error {
		sh, err := shareNamed(tx, name)
		if err != nil {
			return err
		}
		if out.Manage, err = mayManage(tx, user, sh); err != nil {
			return err
		}
		out.Tags, out.CORS, out.Versioning, out.ObjectLock = decodeTags(sh.Tags), sh.CORS, sh.Versioning, sh.ObjectLock
		out.Lifecycle = sh.Lifecycle
		return nil
	})
	return out, err
}

func decodeTags(b []byte) map[string]string {
	var tags map[string]string
	if len(b) > 0 && json.Unmarshal(b, &tags) != nil {
		return nil
	}
	return tags
}

// describeTags says a tag set, sorted: "a=1, b=2", or "none".
func describeTags(tags map[string]string) string {
	var out []string
	for k, v := range tags {
		out = append(out, k+"="+v)
	}
	return list(out)
}

// setBucket changes a bucket's settings as user, once they may.
func (s *Server) setBucket(ctx context.Context, user, name string, set func(tx systemstore.Tx, sh systemstore.Share) error) error {
	return s.update(ctx, func(tx systemstore.Tx) error {
		sh, err := shareNamed(tx, name)
		if err != nil {
			return err
		}
		if ok, err := mayManage(tx, user, sh); err != nil {
			return err
		} else if !ok {
			return adapter.ErrDenied
		}
		return set(tx, sh)
	})
}

// SetBucketTags implements adapter.S3Directory.
func (s *Server) SetBucketTags(ctx context.Context, user, name string, tags map[string]string) error {
	ctx = Acting(ctx, user)
	var raw []byte
	if len(tags) > 0 {
		raw, _ = json.Marshal(tags)
	}
	var was map[string]string
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		was = decodeTags(sh.Tags)
		return tx.SetShareTags(name, raw)
	})
	if err != nil {
		return err
	}
	var c changes
	c.add("Tags", describeTags(was), describeTags(tags))
	if len(c) == 0 {
		s.unchanged(ctx)
		return nil
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.tags", Text: "Changed the tags of bucket " + name + ".", Changes: c})
	return nil
}

// corsRules says how many CORS rules a configuration has.
func corsRules(cors []byte) string {
	if len(cors) == 0 {
		return "none"
	}
	return count(strings.Count(string(cors), "<CORSRule>"), "rule", "rules")
}

// SetBucketCORS implements adapter.S3Directory.
func (s *Server) SetBucketCORS(ctx context.Context, user, name string, cors []byte) error {
	ctx = Acting(ctx, user)
	if len(cors) > corsMax {
		return invalid("CORS rules are at most 64 KiB")
	}
	var was []byte
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		was = sh.CORS
		return tx.SetShareCORS(name, cors)
	})
	if err != nil {
		return err
	}
	if string(was) == string(cors) {
		s.unchanged(ctx)
		return nil
	}
	text := "Changed the CORS rules of bucket " + name + "."
	if len(cors) == 0 {
		text = "Removed the CORS rules of bucket " + name + "."
	}
	var c changes
	c.add("CORS rules", corsRules(was), corsRules(cors))
	if len(c) == 0 {
		c = append(c, Change{What: "CORS rules"})
	}
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.cors", Text: text, Changes: c})
	return nil
}

// versioningWord says a bucket's versioning in words.
func versioningWord(status string) string {
	switch status {
	case "Enabled":
		return "On"
	case "Suspended":
		return "Suspended"
	}
	return "Off"
}

// SetBucketVersioning implements adapter.S3Directory (ADR-0073). As in S3,
// a bucket that ever kept versions can only suspend them, not go back to
// never having had them.
func (s *Server) SetBucketVersioning(ctx context.Context, user, name, status string) error {
	ctx = Acting(ctx, user)
	if status != "Enabled" && status != "Suspended" {
		return invalid("versioning is Enabled or Suspended")
	}
	var was string
	err := s.setBucket(ctx, user, name, func(tx systemstore.Tx, sh systemstore.Share) error {
		if status != "Enabled" && objectLockOf(sh.ObjectLock) != nil {
			return adapter.ErrObjectLockOn // ADR-0074
		}
		was = sh.Versioning
		return tx.SetShareVersioning(name, status)
	})
	if err != nil {
		return err
	}
	if was == status {
		s.unchanged(ctx)
		return nil
	}
	text := "Turned on versioning for bucket " + name + ": S3 keeps the versions it replaces."
	if status == "Suspended" {
		text = "Suspended versioning for bucket " + name + ": the versions kept stay."
	}
	var c changes
	c.add("Versioning", versioningWord(was), versioningWord(status))
	s.Record(ctx, Entry{Area: AreaShares, Action: "bucket.versioning", Text: text, Changes: c})
	return nil
}

// BucketCORS implements adapter.S3Directory, from memory: browsers ask on
// every request they make from another site.
func (s *Server) BucketCORS(ctx context.Context, name string) ([]byte, error) {
	return remember(&s.access, &s.access.cors, name, func() ([]byte, error) {
		var out []byte
		err := s.view(ctx, func(tx systemstore.Tx) error {
			sh, err := shareNamed(tx, name)
			if err == nil {
				out = sh.CORS
			}
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			return err
		})
		return out, err
	})
}
