package server

import (
	"bytes"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory" // the "memory" provider
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// slowMemory is the in-memory provider, offered to tests, whose accounts
// answer each request after the "latency" setting, like a distant cloud,
// and refuse requests beyond "rate_limit" (such as 6/1s) for rate. Each
// account it registers is a failure domain of its own.
func slowMemory() Provider {
	var n atomic.Int64
	return Provider{ID: "memory", Label: "Memory", Fields: []Field{{Key: "latency", Kind: "text"}, {Key: "rate_limit", Kind: "text"}},
		Domain: func(map[string]string) (string, error) { return fmt.Sprintf("memory/%d", n.Add(1)), nil }}
}

// TestSmallFilesOverASlowProvider measures packing where it matters: small
// files written one after another to accounts that take 50 ms a request.
// Real block sizes, so each small file is one block. It reports how long
// the writes took, how long until everything was on the providers, and
// how many blocks the pool stored.
//
// Packing helps a volume with faster saves (ADR-0067), and what it checks
// there is counted, not timed, so a busy machine cannot fail it: with
// packing, the writes make no requests to the providers -- a small file is
// acknowledged once journalled -- and the pool stores far fewer blocks.
// Times are only held to packing not being slower. On a volume whose saves
// wait for the accounts, each file goes up before its write returns: the
// test reports what that costs, and checks only that it went up.
func TestSmallFilesOverASlowProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("measures time")
	}
	const files, size = 40, 20 << 10
	run := func(pack, fast bool) (writes, stored time.Duration, requests, blocks int64) {
		c := &clock{t: time.Now().UTC()}
		cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), c)
		cfg.Crypto = crypto.Options{} // the real geometry
		cfg.CacheBytes, cfg.Pack = 256<<20, pack
		cfg.ExtraProviders = []Provider{slowMemory()}
		s, err := Open(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.Setup(ctx, "admin", "correct horse")
		names := []string{"m1", "m2", "m3"}
		for _, n := range names {
			if _, err := s.AddAccount(ctx, AccountRequest{Name: n, Provider: "memory", Settings: map[string]string{"latency": "50ms"}, Quota: 1 << 40}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreatePool(ctx, "slow", names); err != nil {
			t.Fatal(err)
		}
		s.CreateVolume(ctx, "v", "parity", 0)
		if err := s.SetVolumeFastSaves(ctx, "v", fast); err != nil {
			t.Fatal(err)
		}
		v, _ := s.Volume(ctx, "v")
		// The accounts' requests so far; the clock stands still, so one
		// window holds them all.
		sent := func() (n int64) {
			for _, name := range names {
				n += s.Metrics().Accounts.Window(name, 60).Requests
			}
			return n
		}
		before := sent()
		start := time.Now()
		for i := range files {
			if err := v.WriteFile(ctx, fmt.Sprintf("f%02d", i), bytes.Repeat([]byte{byte(i)}, size), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		writes = time.Since(start)
		requests = sent() - before
		waitFor(t, "everything on the providers", func() bool {
			ps, err := s.PoolStatus(ctx)
			return err == nil && ps.Packs != nil && ps.Packs.WaitingBlocks == 0
		})
		stored = time.Since(start)
		ps, _ := s.PoolStatus(ctx)
		return writes, stored, requests, ps.Blocks
	}
	offW, offS, offR, offB := run(false, true)
	onW, onS, onR, onB := run(true, true)
	t.Logf("%d files of %d KiB, 50 ms a request, faster saves: packing off %v to write (%d requests meanwhile), %v stored, %d blocks; on %v to write (%d requests), %v stored, %d blocks",
		files, size>>10, offW.Round(time.Millisecond), offR, offS.Round(time.Millisecond), offB, onW.Round(time.Millisecond), onR, onS.Round(time.Millisecond), onB)
	waitW, waitS, waitR, waitB := run(true, false)
	t.Logf("saves waiting for the accounts, packing on: %v to write (%d requests meanwhile), %v stored, %d blocks",
		waitW.Round(time.Millisecond), waitR, waitS.Round(time.Millisecond), waitB)
	if waitR < files {
		t.Errorf("saves waiting for the accounts made %d requests for %d files", waitR, files)
	}
	// Two round trips a file, not a second (ADR-0068); loose, for a busy
	// machine: 40 files took 39 s with a second between batches.
	if waitW > 25*time.Second {
		t.Errorf("saves waiting for the accounts took %v for %d files", waitW, files)
	}
	if offR < files || onR*4 > offR {
		t.Errorf("the writes waited for the providers: %d requests with packing against %d without", onR, offR)
	}
	if onB*4 > offB {
		t.Errorf("packing stored %d blocks against %d", onB, offB)
	}
	if onW > offW {
		t.Errorf("packing was slower: writes %v against %v", onW, offW)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPackedSmallFiles writes many small files with packing on (ADR-0022):
// they are stored as far fewer objects than blocks, every one reads back,
// and a pool imported on a new machine -- from the snapshot taken at
// shutdown, which waits for the packs -- has them all.
func TestPackedSmallFiles(t *testing.T) {
	ring := vfstest.Keys(t)
	c := &clock{t: time.Now().UTC()}
	packed := func(dir string) Config {
		cfg := testConfig(t, ring, dir, c)
		// Long enough for packs to gather however slowly the writes go:
		// at 20 ms, a slow run (the race detector, a busy machine) sent
		// packs of one or two blocks, more objects than blocks.
		cfg.CacheBytes, cfg.Pack, cfg.PackLinger = 64<<20, true, 500*time.Millisecond
		return cfg
	}
	a, err := Open(ctx, packed(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	a.Setup(ctx, "admin", "correct horse")
	var dirs []string
	for _, n := range []string{"d1", "d2", "d3"} {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		if _, err := a.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreatePool(ctx, "family", []string{"d1", "d2", "d3"}); err != nil {
		t.Fatal(err)
	}
	a.CreateVolume(ctx, "docs", "parity", 0)
	v, _ := a.Volume(ctx, "docs")
	content := map[string][]byte{}
	for i := range 150 {
		name := fmt.Sprintf("notes/%03d.txt", i)
		data := bytes.Repeat([]byte(fmt.Sprintf("note %d ", i)), 20+i*3)
		v.MkdirAll(ctx, "notes", 0o755)
		if err := v.WriteFile(ctx, name, data, 0o644); err != nil {
			t.Fatal(err)
		}
		content[name] = data
	}
	for name, data := range content {
		if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s before upload: %v", name, err)
		}
	}
	waitFor(t, "the packs to go up", func() bool {
		ps, err := a.PoolStatus(ctx)
		return err == nil && ps.Packs != nil && ps.Packs.WaitingBlocks == 0 && ps.Packs.Pieces > 0
	})
	ps, _ := a.PoolStatus(ctx)
	if !ps.Packs.On || ps.Packs.Packs == 0 || ps.Packs.LiveBytes > ps.Packs.Bytes {
		t.Fatalf("pack status = %+v", *ps.Packs)
	}
	objects := 0
	for _, d := range dirs {
		objects += files(t, d)
	}
	// Unpacked, every piece would be three objects (parity 2+1).
	if pieces := ps.Packs.Pieces; int64(objects) >= pieces {
		t.Fatalf("%d objects stored for %d small blocks; packing should store far fewer", objects, pieces)
	}
	t.Logf("%d small blocks in %d packs: %d objects in the accounts", ps.Packs.Pieces, ps.Packs.Packs, objects)
	if err := a.Close(); err != nil { // takes a final snapshot
		t.Fatal(err)
	}

	b, err := Open(ctx, packed(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.Setup(ctx, "newadmin", "correct horse")
	for i, n := range []string{"d1", "d2", "d3"} {
		if _, err := b.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dirs[i]}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.ImportPool(ctx, "", []string{"d1", "d2", "d3"}, ""); err != nil {
		t.Fatal(err)
	}
	v, err = b.Volume(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range content {
		if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s after the import: %v", name, err)
		}
	}
}
