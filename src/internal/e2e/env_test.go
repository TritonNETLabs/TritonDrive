package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

var ctx = context.Background()

// Test geometry: 1 KiB frames, 4 frames a block -- 4,032 plaintext bytes per
// block -- so tens of kilobytes span many blocks and shards.
const (
	frameSize   = 1024
	blockFrames = 4
	plainFrame  = frameSize - crypto.TagOverhead
	plainBlock  = plainFrame * blockFrames
)

var (
	standard = redundancy.Profile{Name: "standard", Scheme: redundancy.SchemeReedSolomon, DataShards: 2, ParityShards: 1}
	mirror   = redundancy.Profile{Name: "mirror", Scheme: redundancy.SchemeReplica, Copies: 3}
)

// env is a deployment: mock providers and a KMS that outlive the process,
// local state on disk, and Layer 2 over the assembled Layer 1 stack.
type env struct {
	t         testing.TB
	dir       string
	providers []*memory.Backend
	cfg       stack.Config
	stack     *stack.Stack
	kms       *keys.Mock
	ring      *keys.Ring
	l2        *crypto.Engine
	l2opts    crypto.Options
}

type envOpt func(*env)

func withCache(o cache.Options) envOpt {
	return func(e *env) { o.Dir = filepath.Join(e.dir, "cache"); e.cfg.Cache = &o }
}
func withL2(fn func(*crypto.Options)) envOpt { return func(e *env) { fn(&e.l2opts) } }

func newEnv(t testing.TB, nProviders int, opts ...envOpt) *env {
	t.Helper()
	e := &env{t: t, dir: t.TempDir(), kms: keys.NewMock("kek-a")}
	for i := 0; i < nProviders; i++ {
		e.providers = append(e.providers, memory.New(fmt.Sprintf("acct-%d", i), fmt.Sprintf("provider-%d", i)))
	}
	e.ring, _ = keys.NewRing(e.kms)
	e.cfg = stack.Config{
		PoolName: "e2e", Profiles: []redundancy.Profile{standard, mirror}, DefaultProfile: "standard",
		PlacementDB: filepath.Join(e.dir, "placements.db"),
	}
	for _, p := range e.providers {
		e.cfg.Backends = append(e.cfg.Backends, backend.Config{Name: p.Name(), Provider: memory.Provider, Domain: p.Domain()})
	}
	e.l2opts = crypto.Options{FrameSize: frameSize, BlockFrames: blockFrames}
	for _, o := range opts {
		o(e)
	}
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *env) backends() []backend.Backend {
	bs := make([]backend.Backend, len(e.providers))
	for i, p := range e.providers {
		bs[i] = p
	}
	return bs
}

// start creates the pool the first time and opens it afterwards, then puts
// Layer 2 on top.
func (e *env) start() {
	e.t.Helper()
	open := stack.Open
	if _, err := os.Stat(e.cfg.PlacementDB); err != nil {
		open = stack.Create
	}
	s, err := open(ctx, e.cfg, e.backends())
	if err != nil {
		e.t.Fatalf("start pool: %v", err)
	}
	e.stack = s
	o := e.l2opts
	o.Store, o.Keys = s, e.ring
	if e.l2, err = crypto.New(o); err != nil {
		e.t.Fatalf("start layer 2: %v", err)
	}
}

func (e *env) stop() {
	if e.stack != nil {
		e.stack.Close()
		e.stack = nil
	}
}

func (e *env) restart() {
	e.stop()
	e.start()
}

// dropCache restarts without the local cache's contents, so reads go to
// the providers.
func (e *env) dropCache() {
	e.stop()
	if e.cfg.Cache != nil {
		os.RemoveAll(e.cfg.Cache.Dir)
	}
	e.start()
}

func payload(seed uint64, n int) []byte {
	r := rand.New(rand.NewPCG(seed, 3))
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.IntN(255) + 1)
	}
	return b
}

func (e *env) write(data []byte) crypto.FileMeta {
	e.t.Helper()
	m, _, err := e.l2.Write(ctx, data)
	if err != nil {
		e.t.Fatalf("write %d bytes: %v", len(data), err)
	}
	return m
}

// verify reads the whole file and a spread of ranges, and compares them.
func (e *env) verify(m crypto.FileMeta, want []byte) {
	e.t.Helper()
	got, err := e.l2.Read(ctx, m, 0, -1)
	if err != nil {
		e.t.Fatalf("read file: %v", err)
	}
	if !bytes.Equal(got, want) {
		e.t.Fatalf("file content differs (%d bytes, want %d)", len(got), len(want))
	}
	r := rand.New(rand.NewPCG(uint64(len(want)), 9))
	for i := 0; i < 20 && len(want) > 0; i++ {
		off := r.Int64N(int64(len(want)))
		n := r.Int64N(int64(len(want))-off) + 1
		part, err := e.l2.Read(ctx, m, off, n)
		if err != nil || !bytes.Equal(part, want[off:off+n]) {
			e.t.Fatalf("range [%d, +%d): %v", off, n, err)
		}
	}
}

// provider returns the mock provider named name.
func (e *env) provider(name string) *memory.Backend {
	for _, p := range e.providers {
		if p.Name() == name {
			return p
		}
	}
	e.t.Fatalf("no provider %s", name)
	return nil
}

// shardOf returns where shard idx of a block lives, and its bytes.
func (e *env) shardOf(id blockstore.BlockID, idx int) (*memory.Backend, backend.ObjectID, []byte) {
	e.t.Helper()
	p, err := e.stack.Redundancy.Placement(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	loc := p.Shards[idx]
	m := e.provider(loc.BackendName)
	data, _ := m.Data(loc.ObjectID)
	return m, loc.ObjectID, data
}

// putCalls sums every provider's Put requests.
func (e *env) putCalls() int {
	n := 0
	for _, p := range e.providers {
		n += p.Calls(memory.OpPut)
	}
	return n
}

// scanForPlaintext reports every provider object and local file that
// contains needle.
func (e *env) scanForPlaintext(needle []byte) []string {
	var hits []string
	for _, p := range e.providers {
		for _, obj := range p.Objects() {
			if d, _ := p.Data(obj); bytes.Contains(d, needle) {
				hits = append(hits, p.Name()+":"+string(obj))
			}
		}
	}
	filepath.WalkDir(e.dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if b, _ := os.ReadFile(path); bytes.Contains(b, needle) {
				hits = append(hits, path)
			}
		}
		return nil
	})
	sort.Strings(hits)
	return hits
}
