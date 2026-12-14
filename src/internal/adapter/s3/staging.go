package s3

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"

	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3err"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/keylock"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Parts written in place (ADR-0035). Clients send all of an upload's parts
// but the last at one size: the AWS CLI, rclone and the SDKs do. The first
// part of at least the minimum size fixes the upload's part size, and every
// part of that size is written straight into one staging file, at its
// place in the object, through one handle the upload's parts share. Each
// part's own blocks are synced before it is acknowledged, not those of the
// parts still arriving beside it, and the handle keeps those buffered until
// they are complete; the blocks where two parts meet wait on the cache's
// disk until both are written, so nothing goes up twice. Completing parts 1 to n in order then appends the last part, if it
// is of another size, and puts the staging file in place: no copy. Parts of
// other sizes are files of their own, as before, and an upload that is not
// parts 1 to n is copied, as before, from wherever its parts are.

// stageIdle is how long an upload's staging file stays open after its last
// part; closing it stores in the pool what its syncs left waiting.
const stageIdle = 2 * time.Minute

// The staging file has small blocks (vfs.WithSmallBlocks, ADR-0071): parts
// of 8 MiB fill 4 MiB blocks whole, and the blocks kept buffered are 4 MiB
// each, not 16.

// stageWriting is how many blocks still being written the staging file's
// handle keeps buffered: a part in flight holds the block it is filling
// and the one it shares with the part before, so it is room for some 30
// parts at once. Beyond it the handle commits blocks half written, which
// are stored again once complete.
const stageWriting = 64

func stageName(id string) string { return uploadDir(id) + "/staged" }

// stage is an upload's staging file, open across its parts.
type stage struct {
	// Parts write under a read lock; completing, aborting and closing
	// take it whole, waiting for parts in flight.
	mu sync.RWMutex
	// Writes of one part take turns, so a part sent again while the first
	// try is still arriving leaves the bytes of the one that ended last.
	parts keylock.Map[int32]

	open  sync.Mutex // guards what follows
	f     *vfs.File  // the staging file, while open
	size  int64      // the upload's part size; 0 until a part fixes it
	timer *time.Timer
}

type stages struct {
	mu sync.Mutex
	m  map[string]*stage
}

func (s *stages) get(id string) *stage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]*stage{}
	}
	st := s.m[id]
	if st == nil {
		st = &stage{}
		s.m[id] = st
	}
	return st
}

// peek returns the upload's stage, or nil.
func (s *stages) peek(id string) *stage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[id]
}

// drop forgets the upload's stage, if it is st. The caller holds st.mu
// whole, so no part is using it: one staging file must never have two
// handles, each committing the block where two parts meet with only its
// own part's bytes.
func (s *stages) drop(id string, st *stage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[id] == st {
		delete(s.m, id)
	}
}

// use returns the upload's current stage, read-locked for a part.
func (s *stages) use(id string) *stage {
	for {
		st := s.get(id)
		st.mu.RLock()
		if s.peek(id) == st {
			return st
		}
		st.mu.RUnlock() // retired meanwhile
	}
}

// closeLocked closes the staging file, storing what waits. The caller
// holds st.mu whole.
func (st *stage) closeLocked(ctx context.Context) error {
	st.open.Lock()
	f := st.f
	st.f = nil
	if st.timer != nil {
		st.timer.Stop()
	}
	st.open.Unlock()
	if f == nil {
		return nil
	}
	return f.CloseContext(ctx)
}

// atWriter writes to a file from an offset on.
type atWriter struct {
	f   *vfs.File
	ctx context.Context
	off int64
}

func (w *atWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAtContext(w.ctx, p, w.off)
	w.off += int64(n)
	return n, err
}

// stagePart writes part n, of size bytes, into the upload's staging file if
// it is of the upload's part size, fixing that size if no part has. ok is
// false, with nothing done, for a part to be stored as a file of its own.
func (b *Backend) stagePart(g adapter.Grant, area *vfs.Volume, rec uploadRecord, id string, n int32, body io.Reader, size int64) (m objectMeta, ok bool, err error) {
	if size < backend.MinPartSize {
		return objectMeta{}, false, nil
	}
	st := b.stages.use(id)
	defer st.mu.RUnlock()
	sctx := b.server(g)

	st.open.Lock()
	if st.size == 0 {
		st.size = rec.PartSize
	}
	if st.size == 0 {
		rec.PartSize = size
		data, _ := json.Marshal(rec)
		if err := area.WriteFile(sctx, uploadDir(id)+"/upload.json", data, 0o600); err != nil {
			st.open.Unlock()
			return objectMeta{}, true, toS3(err)
		}
		st.size = size
	}
	if size != st.size {
		st.open.Unlock()
		return objectMeta{}, false, nil
	}
	if st.f == nil {
		f, err := area.OpenFile(vfs.WithSmallBlocks(sctx), stageName(id), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			st.open.Unlock()
			return objectMeta{}, true, toS3(err)
		}
		// Each part in flight fills a block or two of its own: the handle
		// keeps them until they are complete.
		f.KeepWriting(stageWriting)
		st.f = f
	}
	f := st.f
	st.open.Unlock()

	unlock := st.parts.Lock(n)
	defer unlock()
	// Whatever happens next, the part's old record no longer describes the
	// bytes at its place.
	area.Remove(sctx, partName(id, n))
	h := md5.New()
	w := &atWriter{f: f, ctx: sctx, off: int64(n-1) * size}
	written, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(body, size+1))
	if err == nil && written != size {
		err = s3err.GetAPIError(s3err.ErrIncompleteBody)
	}
	if err != nil {
		return objectMeta{}, true, err
	}
	if err := f.SyncRangeContext(vfs.WithCommitCause(sctx, "s3-part"), int64(n-1)*size, size); err != nil {
		return objectMeta{}, true, toS3(err)
	}
	m = objectMeta{ETag: `"` + hex.EncodeToString(h.Sum(nil)) + `"`, Size: size, Staged: true}
	tmp := partName(id, n) + "." + newID()
	if err := area.WriteFile(sctx, tmp, nil, 0o600); err != nil {
		return objectMeta{}, true, toS3(err)
	}
	if err := area.SetXattr(sctx, tmp, metaAttr, encodeMeta(m), vfs.XattrAny); err != nil {
		area.Remove(sctx, tmp)
		return objectMeta{}, true, toS3(err)
	}
	if err := area.Rename(sctx, tmp, partName(id, n)); err != nil {
		area.Remove(sctx, tmp)
		return objectMeta{}, true, toS3(err)
	}
	b.idleLater(id, st)
	return m, true, nil
}

// idleLater closes the staging file once the upload has had no part for
// stageIdle.
func (b *Backend) idleLater(id string, st *stage) {
	st.open.Lock()
	defer st.open.Unlock()
	if st.timer != nil {
		st.timer.Reset(stageIdle)
		return
	}
	st.timer = time.AfterFunc(stageIdle, func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		b.stages.drop(id, st)
		st.closeLocked(b.base)
	})
}

// finishStage ends the upload's stage before it completes or aborts:
// parts in flight end first, and the staging file closes -- storing what
// waits -- or, with abort, is let go. The stage is gone after.
func (b *Backend) finishStage(ctx context.Context, id string, abort bool) error {
	st := b.stages.peek(id)
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	b.stages.drop(id, st)
	if abort {
		st.open.Lock()
		if st.f != nil {
			st.f.Abort()
			st.f = nil
		}
		if st.timer != nil {
			st.timer.Stop()
		}
		st.open.Unlock()
		return nil
	}
	return st.closeLocked(ctx)
}
