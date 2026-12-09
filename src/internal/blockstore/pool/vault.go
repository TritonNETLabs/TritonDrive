package pool

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// DefaultChunkSize is how much of a snapshot part goes in one object, before
// compression.
const DefaultChunkSize = 8 << 20

// Vault reads and writes a pool's superblock and metadata snapshots on every
// backend.
type Vault struct {
	poolID    string
	backends  []backend.Backend
	chunkSize int
	now       func() time.Time
}

// NewVault returns the vault of poolID over backends.
func NewVault(poolID string, backends []backend.Backend) *Vault {
	return &Vault{poolID: poolID, backends: backends, chunkSize: DefaultChunkSize, now: time.Now}
}

// quorum is how many backends a write must reach: a majority.
func (v *Vault) quorum() int { return len(v.backends)/2 + 1 }

// putAll writes data to every backend in parallel and returns how many
// succeeded, with the failures.
func (v *Vault) putAll(ctx context.Context, obj backend.ObjectID, data []byte) (int, error) {
	errs := make([]error, len(v.backends))
	var wg sync.WaitGroup
	for i, b := range v.backends {
		wg.Add(1)
		go func(i int, b backend.Backend) {
			defer wg.Done()
			if err := b.Put(ctx, obj, data); err != nil {
				errs[i] = fmt.Errorf("%s: %w", b.Name(), err)
			}
		}(i, b)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	return ok, errors.Join(errs...)
}

// ReadSuperblock returns the newest valid superblock found on any backend.
// Copies that are missing, unreadable or fail their checksum are skipped; if
// none is valid the error wraps ErrNoPool.
func (v *Vault) ReadSuperblock(ctx context.Context) (Superblock, error) {
	var best Superblock
	found := false
	var errs []error
	for _, b := range v.backends {
		raw, err := b.Get(ctx, superblockObject(v.poolID), 0, -1)
		if err != nil {
			if !errors.Is(err, backend.ErrNotFound) {
				errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			}
			continue
		}
		sb, err := parseSuperblock(raw, v.poolID)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			continue
		}
		if !found || sb.Generation > best.Generation {
			best, found = sb, true
		}
	}
	if err := ctx.Err(); err != nil {
		return Superblock{}, err
	}
	if !found {
		return Superblock{}, fmt.Errorf("%w: pool %s: %w", ErrNoPool, v.poolID, errors.Join(errs...))
	}
	return best, nil
}

// WriteSuperblock stamps and checksums sb and writes it to every backend. It
// fails unless a majority of backends accepted it.
func (v *Vault) WriteSuperblock(ctx context.Context, sb Superblock) error {
	sb.Format = FormatVersion
	sb.PoolID = v.poolID
	sb.Updated = v.now().UTC()
	ok, err := v.putAll(ctx, superblockObject(v.poolID), sb.marshal())
	if ok < v.quorum() {
		return fmt.Errorf("pool: superblock generation %d reached %d of %d backends, need %d: %w",
			sb.Generation, ok, len(v.backends), v.quorum(), err)
	}
	return nil
}

// WriteSnapshot stores parts -- name to local file path -- as snapshot
// generation gen. Each part is read in chunks, compressed, checksummed and
// written to every backend; every chunk must reach a majority.
func (v *Vault) WriteSnapshot(ctx context.Context, gen uint64, parts map[string]string) (SnapshotRef, error) {
	ref := SnapshotRef{Generation: gen, Taken: v.now().UTC()}
	names := make([]string, 0, len(parts))
	for name := range parts {
		if !validPartName(name) {
			return SnapshotRef{}, fmt.Errorf("pool: snapshot part name %q: want 1-64 of [a-z0-9-]", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		part, err := v.writePart(ctx, gen, name, parts[name])
		if err != nil {
			v.DeleteSnapshot(context.WithoutCancel(ctx), ref)
			return SnapshotRef{}, err
		}
		ref.Parts = append(ref.Parts, part)
	}
	return ref, nil
}

func (v *Vault) writePart(ctx context.Context, gen uint64, name, path string) (PartRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return PartRef{}, fmt.Errorf("pool: snapshot part %s: %w", name, err)
	}
	defer f.Close()
	part := PartRef{Name: name}
	whole := sha256.New()
	buf := make([]byte, v.chunkSize)
	written := 0 // chunks attempted, for cleanup on failure
	fail := func(err error) (PartRef, error) {
		cctx := context.WithoutCancel(ctx)
		for i := 0; i < written; i++ {
			for _, b := range v.backends {
				b.Delete(cctx, chunkObject(v.poolID, gen, name, i))
			}
		}
		return PartRef{}, err
	}
	for i := 0; ; i++ {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			whole.Write(buf[:n])
			part.Size += int64(n)
			var z bytes.Buffer
			zw := gzip.NewWriter(&z)
			zw.Write(buf[:n])
			zw.Close()
			sum := sha256.Sum256(z.Bytes())
			written++
			ok, err := v.putAll(ctx, chunkObject(v.poolID, gen, name, i), z.Bytes())
			if ok < v.quorum() {
				return fail(fmt.Errorf("pool: snapshot %d part %s chunk %d reached %d of %d backends: %w",
					gen, name, i, ok, len(v.backends), err))
			}
			part.Chunks = append(part.Chunks, hex.EncodeToString(sum[:]))
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return fail(fmt.Errorf("pool: snapshot part %s: %w", name, rerr))
		}
	}
	part.SHA256 = hex.EncodeToString(whole.Sum(nil))
	return part, nil
}

// RestorePart writes snapshot part name to dst, which must not exist. Each
// chunk is taken from the first backend whose copy matches its checksum, and
// the reassembled file is checked against the part's own checksum.
func (v *Vault) RestorePart(ctx context.Context, ref SnapshotRef, name, dst string) error {
	part, ok := ref.Part(name)
	if !ok {
		return fmt.Errorf("pool: snapshot %d has no part %q", ref.Generation, name)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("pool: restore %s: %w", name, err)
	}
	whole := sha256.New()
	fail := func(err error) error {
		out.Close()
		os.Remove(dst)
		return err
	}
	for i, want := range part.Chunks {
		data, err := v.readChunk(ctx, chunkObject(v.poolID, ref.Generation, name, i), want)
		if err != nil {
			return fail(fmt.Errorf("pool: restore %s chunk %d: %w", name, i, err))
		}
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return fail(fmt.Errorf("pool: restore %s chunk %d: %w", name, i, err))
		}
		if _, err := io.Copy(io.MultiWriter(out, whole), zr); err != nil {
			return fail(fmt.Errorf("pool: restore %s chunk %d: %w", name, i, err))
		}
	}
	if got := hex.EncodeToString(whole.Sum(nil)); got != part.SHA256 {
		return fail(fmt.Errorf("pool: restore %s: content checksum mismatch", name))
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	return out.Close()
}

func (v *Vault) readChunk(ctx context.Context, obj backend.ObjectID, want string) ([]byte, error) {
	var errs []error
	for _, b := range v.backends {
		data, err := b.Get(ctx, obj, 0, -1)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			continue
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != want {
			errs = append(errs, fmt.Errorf("%s: checksum mismatch", b.Name()))
			continue
		}
		return data, nil
	}
	return nil, fmt.Errorf("no intact copy: %w", errors.Join(errs...))
}

// DeleteSnapshot removes a snapshot's chunks from every backend, best effort.
func (v *Vault) DeleteSnapshot(ctx context.Context, ref SnapshotRef) {
	for _, p := range ref.Parts {
		for i := range p.Chunks {
			for _, b := range v.backends {
				b.Delete(ctx, chunkObject(v.poolID, ref.Generation, p.Name, i))
			}
		}
	}
}

// Discover lists the ids of the pools whose superblock is on any of the
// backends.
func Discover(ctx context.Context, backends []backend.Backend) ([]string, error) {
	seen := map[string]bool{}
	var errs []error
	for _, b := range backends {
		err := b.List(ctx, "td/", func(info backend.ObjectInfo) error {
			rest := strings.TrimPrefix(string(info.ID), "td/")
			id, tail, ok := strings.Cut(rest, "/")
			if ok && tail == "sb" && redundancy.ValidatePoolID(id) == nil {
				seen[id] = true
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return ids, nil
}
