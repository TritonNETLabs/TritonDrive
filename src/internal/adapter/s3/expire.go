package s3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"

	"github.com/versity/versitygw/s3err"
)

// ---- Applying lifecycle rules (ADR-0075) ------------------------------------------

// lifecycleEvery is how often the rules are applied: S3 applies them once
// a day, and counts their days to midnight UTC.
const lifecycleEvery = 24 * time.Hour

// Expire applies every bucket's lifecycle rules once, as of now. It runs
// on the gateway's own backend, so its changes take the locks requests
// take. It acts for each bucket, as S3's rules do, whoever owns its
// files; Object Lock still keeps what it locks.
func (b *Backend) Expire(ctx context.Context, now time.Time) error {
	ls, err := b.dir.Lifecycles(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, l := range ls {
		c, err := decodeLifecycle(l.Rules)
		if err != nil {
			errs = append(errs, fmt.Errorf("bucket %s: %w", l.Grant.Share, err))
			continue
		}
		did, err := b.expire(ctx, l.Grant, c.Rules, now)
		b.dir.LifecycleRan(ctx, l.Grant.Share, did)
		if err != nil && !errors.Is(err, vfs.ErrVolumeLocked) { // a locked private volume waits (ADR-0045)
			errs = append(errs, fmt.Errorf("bucket %s: %w", l.Grant.Share, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

// due says whether something from t is due days after it, now: at the
// first midnight UTC from then, as S3 counts.
func due(t time.Time, days int32, now time.Time) bool {
	at := t.UTC().Add(time.Duration(days) * 24 * time.Hour)
	day := at.Truncate(24 * time.Hour)
	if day.Before(at) {
		day = day.Add(24 * time.Hour)
	}
	return !now.Before(day)
}

// keptAt is when a version was kept, or a delete marker made: their
// place in the order is the time.
func keptAt(k kept) time.Time {
	n, _ := strconv.ParseUint(k.name[:16], 16, 64)
	return time.Unix(0, math.MaxInt64-int64(n))
}

// expire applies one bucket's enabled rules. It goes on past what it
// can't do, and returns the first failure with how many there were.
func (b *Backend) expire(ctx context.Context, g adapter.Grant, all []lifecycleRule, now time.Time) (adapter.LifecycleReport, error) {
	var did adapter.LifecycleReport
	var rules []lifecycleRule
	objects := false
	for _, r := range all {
		if r.Status == "Enabled" {
			rules = append(rules, r)
			objects = objects || r.Expiration != nil || r.NoncurrentVersionExpiration != nil
		}
	}
	var failed []error
	if n, err := b.expireUploads(g, rules, now); err != nil {
		failed = append(failed, err)
	} else {
		did.Uploads = n
	}
	if objects {
		failed = append(failed, b.expireObjects(ctx, g, rules, now, &did)...)
	}
	if len(failed) == 0 {
		return did, nil
	}
	return did, fmt.Errorf("%d failed, the first: %w", len(failed), failed[0])
}

// expireUploads clears the bucket's multipart uploads begun the rules'
// days before.
func (b *Backend) expireUploads(g adapter.Grant, rules []lifecycleRule, now time.Time) (int, error) {
	var abort []lifecycleRule
	for _, r := range rules {
		if r.AbortIncompleteMultipartUpload != nil {
			abort = append(abort, r)
		}
	}
	if len(abort) == 0 {
		return 0, nil
	}
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return 0, err
	}
	es, err := area.List(sctx, "/")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range es {
		id, ok := strings.CutPrefix(e.Name, "mp-")
		if !ok || !e.IsDir || !uploadIDs.MatchString(id) {
			continue
		}
		data, err := area.ReadFile(sctx, uploadDir(id)+"/upload.json")
		var rec uploadRecord
		if err != nil || json.Unmarshal(data, &rec) != nil || rec.Share != g.ID {
			continue
		}
		for _, r := range abort {
			if r.Filter.matches(rec.Key, nil, 0) && due(rec.Created, *r.AbortIncompleteMultipartUpload.Days, now) {
				b.finishStage(sctx, id, true)
				if err := area.RemoveAll(sctx, uploadDir(id)); err != nil {
					return n, err
				}
				n++
				break
			}
		}
	}
	return n, nil
}

// expireObjects walks the bucket's keys -- those of its files, and those
// only kept versions have left -- and applies the rules to each.
func (b *Backend) expireObjects(ctx context.Context, g adapter.Grant, rules []lifecycleRule, now time.Time, did *adapter.LifecycleReport) []error {
	sys := b.server(g)
	area, err := g.Volume.KeptVersions(sys)
	if err != nil {
		return []error{err}
	}
	s := versionFS{shareFS: shareFS{ctx: b.as(g), g: g}, area: area, sys: sys}
	var failed []error
	dirs := []string{"."}
	for len(dirs) > 0 {
		if ctx.Err() != nil {
			return append(failed, ctx.Err())
		}
		d := dirs[0]
		dirs = dirs[1:]
		es, err := s.ReadDir(d)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir) {
			continue
		}
		if err != nil {
			if errors.Is(err, vfs.ErrVolumeLocked) {
				return []error{err}
			}
			failed = append(failed, err)
			continue
		}
		for _, e := range es {
			key := e.Name()
			if d != "." {
				key = d + "/" + key
			} else if key == adapter.SnapshotDir {
				continue
			}
			if e.IsDir() {
				dirs = append(dirs, key)
				continue
			}
			if err := b.expireKey(g, rules, key, e.Type()&fs.ModeSymlink != 0, now, did); err != nil {
				failed = append(failed, fmt.Errorf("%s: %w", key, err))
			}
		}
	}
	return failed
}

// expireKey applies the rules to one key: its current object, the versions
// kept of it, and its delete markers.
func (b *Backend) expireKey(g adapter.Grant, rules []lifecycleRule, key string, link bool, now time.Time, did *adapter.LifecycleReport) error {
	sys, vp := b.server(g), g.Path("/"+key)
	h, err := b.history(g, vp)
	if err != nil {
		return err
	}
	if h.current != nil && b.objectDue(g, rules, key, vp, *h.current, now) {
		// Only the object found due: one written since stays. The
		// condition is compared without the ETag's quotes.
		etag := strings.Trim(describe(sys, g.Volume, vp, *h.current).ETag, `"`)
		if _, err := b.delete(g, key, &etag); errors.Is(err, s3err.GetAPIError(s3err.ErrPreconditionFailed)) {
			return nil
		} else if err != nil {
			return err
		}
		did.Expired++
	}
	expiring := false
	for _, r := range rules {
		expiring = expiring || r.NoncurrentVersionExpiration != nil || r.Expiration != nil && r.Expiration.Marker != nil && *r.Expiration.Marker
	}
	if !expiring {
		return nil
	}
	unlock := b.paths.Lock(fmt.Sprint(g.Volume.ID()) + ":" + vp)
	defer unlock()
	if h, err = b.history(g, vp); err != nil || h.area == nil {
		return err
	}
	vis := h.visible()
	first := 0
	if h.current == nil && !link && len(vis) > 0 && vis[0].marker {
		first = 1 // the delete marker is the current version
		if len(vis) == 1 && markerExpires(rules, key) {
			if err := g.Volume.RemoveVersion(sys, h.path(vis[0]), vp); err != nil {
				return err
			}
			did.Markers++
			return nil
		}
	}
	old := vis[first:]
	drop := make([]bool, len(old))
	for _, r := range rules {
		n := r.NoncurrentVersionExpiration
		if n == nil {
			continue
		}
		keep := 0
		if n.Newer != nil {
			keep = int(*n.Newer)
		}
		for i := keep; i < len(old); i++ {
			if drop[i] || !due(b.noncurrentSince(g, h, vis, first+i), *n.Days, now) {
				continue
			}
			var tags map[string]string
			var size int64
			if k := old[i]; !k.marker && (r.Filter.tagged() || r.Filter.sized()) {
				tags = readTags(sys, h.area, h.path(k))
				if e, err := h.area.Stat(sys, h.path(k)); err == nil {
					size = e.Size
				}
			}
			drop[i] = r.Filter.matches(key, tags, size)
		}
	}
	for i, k := range old {
		if !drop[i] {
			continue
		}
		// Straight from the area: what deleting the newest would put back
		// in place stays where it is.
		if err := g.Volume.RemoveVersion(sys, h.path(k), vp); errors.Is(err, vfs.ErrRetained) {
			continue // Object Lock keeps it (ADR-0074)
		} else if err != nil {
			return err
		}
		if k.marker {
			did.Markers++
		} else {
			did.Versions++
		}
	}
	return nil
}

// objectDue says whether a rule expires the current object at vp. Its
// days count from when it was written, or its file last changed in any
// way, whichever is later: a file copied in over another protocol with an
// old time isn't expired at once.
func (b *Backend) objectDue(g adapter.Grant, rules []lifecycleRule, key, vp string, e vfs.Entry, now time.Time) bool {
	since := e.ModTime
	if e.ChangeTime.After(since) {
		since = e.ChangeTime
	}
	var tags map[string]string
	read := false
	for _, r := range rules {
		x := r.Expiration
		if x == nil || x.Days == nil && x.Date == nil {
			continue
		}
		if r.Filter.tagged() && !read {
			tags, read = readTags(b.server(g), g.Volume, vp), true
		}
		if !r.Filter.matches(key, tags, e.Size) {
			continue
		}
		if x.Days != nil && due(since, *x.Days, now) {
			return true
		}
		if x.Date != nil {
			if d, err := time.Parse(time.RFC3339, *x.Date); err == nil && !now.Before(d) {
				return true
			}
		}
	}
	return false
}

// markerExpires says whether a rule removes a delete marker that is all a
// key has left.
func markerExpires(rules []lifecycleRule, key string) bool {
	for _, r := range rules {
		if x := r.Expiration; x != nil && x.Marker != nil && *x.Marker && r.Filter.matches(key, nil, 0) {
			return true
		}
	}
	return false
}

// noncurrentSince is when vis[i] stopped being the current version: when
// the one after it was made. A version is kept when another replaces it.
func (b *Backend) noncurrentSince(g adapter.Grant, h history, vis []kept, i int) time.Time {
	k := vis[i]
	if !k.marker {
		return keptAt(k)
	}
	if i == 0 {
		if h.current != nil {
			return h.current.ModTime
		}
		return keptAt(k)
	}
	next := vis[i-1]
	if !next.marker {
		if e, err := h.area.Stat(b.server(g), h.path(next)); err == nil {
			return e.ModTime // a version keeps its object's time
		}
	}
	return keptAt(next)
}
