package crypto

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestDEKCache(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	f := newFixture(t, func(o *Options) { o.DEKCacheSize, o.DEKCacheTTL, o.Now = 2, time.Minute, clock.Now })
	a := f.write(payload(1, 100))
	b := f.write(payload(2, 100))

	// Keys made by this engine are cached at creation: no unwrap needed.
	base := f.kms.Calls(keys.OpUnwrap)
	for i := 0; i < 5; i++ {
		f.readAll(a)
		f.readAll(b)
	}
	if got := f.kms.Calls(keys.OpUnwrap) - base; got != 0 {
		t.Fatalf("%d unwraps for cached keys", got)
	}

	// The cache holds two keys: a third evicts the least recently used.
	c := f.write(payload(3, 100)) // cache: c, b (a evicted)
	f.readAll(a)
	if got := f.kms.Calls(keys.OpUnwrap) - base; got != 1 {
		t.Fatalf("%d unwraps after eviction, want 1", got)
	}
	_ = c

	// Entries expire.
	clock.advance(2 * time.Minute)
	f.readAll(a)
	if got := f.kms.Calls(keys.OpUnwrap) - base; got != 2 {
		t.Fatalf("%d unwraps after expiry, want 2", got)
	}
	if st := f.e.Stats(); st.KeyUnwraps != 2 {
		t.Fatalf("Stats.KeyUnwraps = %d", st.KeyUnwraps)
	}

	// A cached key keeps files readable through a KMS outage.
	f.kms.SetOffline(true)
	f.readAll(a)
	f.e.ForgetKeys()
	if _, err := f.e.Read(ctx, a, 0, -1); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("read after the cache was cleared, KMS down: %v", err)
	}
	if f.e.cache.len() != 0 {
		t.Fatal("ForgetKeys left entries")
	}
}

func TestDEKCacheReturnsCopies(t *testing.T) {
	c := newDEKCache(1, time.Hour, time.Now)
	var id [KeyIDSize]byte
	id[0] = 1
	key := bytes.Repeat([]byte{9}, 32)
	c.put(id, key)
	key[0] = 0 // the caller's buffer
	got, _ := c.get(id)
	if got[0] != 9 {
		t.Fatal("cache aliased the caller's key")
	}
	got[1] = 0
	again, _ := c.get(id)
	if again[1] != 9 {
		t.Fatal("cache returned its own buffer")
	}
	// Eviction zeroes the evicted key but never a copy already handed out.
	var id2 [KeyIDSize]byte
	id2[0] = 2
	c.put(id2, bytes.Repeat([]byte{5}, 32))
	if _, ok := c.get(id); ok || again[0] != 9 {
		t.Fatal("eviction wrong")
	}
}

func TestKMSOutage(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.DEKCacheSize = -1 })
	m := f.write(payload(4, 300))
	f.kms.FailNext(keys.OpUnwrap, 1, nil)
	if _, err := f.e.Read(ctx, m, 0, -1); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("transient KMS failure: %v", err)
	}
	f.mustEqual(m, f.readAll(m)) // and it recovers
	f.kms.SetLatency(time.Hour)
	cctx, cancel := contextTimeout(20 * time.Millisecond)
	defer cancel()
	if _, err := f.e.Read(cctx, m, 0, -1); err == nil {
		t.Fatal("a hung KMS did not time out")
	}
}

func TestRewrap(t *testing.T) {
	oldKEK := keys.NewMock("kek-old")
	newKEK := keys.NewMock("kek-new")
	store := newMemStore()
	ringOld, _ := keys.NewRing(oldKEK)
	e1, _ := New(Options{Store: store, Keys: ringOld, FrameSize: tFrame, BlockFrames: tFrames, DEKCacheSize: -1})
	data := payload(5, 2*tBlock)
	m, _, err := e1.Write(ctx, data)
	if err != nil {
		t.Fatal(err)
	}

	// Rotation: the new KEK becomes current, the old one stays for unwrapping.
	ringBoth, _ := keys.NewRing(newKEK, oldKEK)
	e2, _ := New(Options{Store: store, Keys: ringBoth, FrameSize: tFrame, BlockFrames: tFrames, DEKCacheSize: -1})
	puts := store.puts
	fk, err := e2.Rewrap(ctx, m.Key)
	if err != nil {
		t.Fatal(err)
	}
	if fk.KEK != "kek-new" || fk.ID != m.Key.ID || bytes.Equal(fk.Wrapped, m.Key.Wrapped) {
		t.Fatalf("rewrapped key = %s", fk.KEK)
	}
	if store.puts != puts {
		t.Fatal("rewrap touched stored data")
	}
	m2 := m.Clone()
	m2.Key = fk
	// Already current: nothing to do.
	if again, _ := e2.Rewrap(ctx, fk); !bytes.Equal(again.Wrapped, fk.Wrapped) {
		t.Fatal("rewrap of a current key changed it")
	}

	// The old KEK retired: the rewrapped file reads, the old metadata does not.
	ringNew, _ := keys.NewRing(newKEK)
	e3, _ := New(Options{Store: store, Keys: ringNew, FrameSize: tFrame, BlockFrames: tFrames, DEKCacheSize: -1})
	got, err := e3.Read(ctx, m2, 0, -1)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read after rotation: %v", err)
	}
	if _, err := e3.Read(ctx, m, 0, -1); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("old metadata after the KEK retired: %v", err)
	}
	if _, err := e3.Rewrap(ctx, m.Key); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("rewrap without the old KEK: %v", err)
	}
	if _, err := e3.Rewrap(ctx, FileKey{}); !errors.Is(err, ErrInvalidMeta) {
		t.Fatalf("rewrap of an empty key: %v", err)
	}
	newKEK.SetOffline(true)
	if _, err := e2.Rewrap(ctx, m.Key); !errors.Is(err, keys.ErrUnavailable) {
		t.Fatalf("rewrap with the new KEK down: %v", err)
	}
}

// A private volume's files are wrapped by the volume's own key, which the
// ring holds beside the master key without being current (ADR-0045).
func TestWithKEK(t *testing.T) {
	master := keys.NewMock("master")
	vol := keys.NewMock("volume")
	store := newMemStore()
	ring, _ := keys.NewRing(master, vol)
	e, _ := New(Options{Store: store, Keys: ring, FrameSize: tFrame, BlockFrames: tFrames, DEKCacheSize: -1})
	vctx := WithKEK(ctx, "volume")
	data := payload(6, tBlock+7)
	m, _, err := e.Write(vctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if m.Key.KEK != "volume" {
		t.Fatalf("file key wrapped by %s", m.Key.KEK)
	}
	if plain, _, _ := e.Write(ctx, data); plain.Key.KEK != "master" {
		t.Fatalf("without WithKEK, wrapped by %s", plain.Key.KEK)
	}
	if again, err := e.Rewrap(vctx, m.Key); err != nil || !bytes.Equal(again.Wrapped, m.Key.Wrapped) {
		t.Fatalf("rewrap to the key it has: %v", err)
	}
	// To the master key and back: the data key stays.
	toMaster, err := e.Rewrap(ctx, m.Key)
	if err != nil || toMaster.KEK != "master" || toMaster.ID != m.Key.ID {
		t.Fatalf("rewrap to the master: %+v, %v", toMaster, err)
	}
	back, err := e.Rewrap(vctx, toMaster)
	if err != nil || back.KEK != "volume" {
		t.Fatalf("rewrap to the volume key: %+v, %v", back, err)
	}
	m2 := m.Clone()
	m2.Key = back
	if got, err := e.Read(ctx, m2, 0, -1); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read: %v", err)
	}

	// Locked: the volume key leaves the ring, and nothing it wraps opens.
	if err := ring.Remove("volume"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Read(ctx, m, 0, -1); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("read without the volume key: %v", err)
	}
	if _, _, err := e.Write(vctx, data); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("new file without the volume key: %v", err)
	}
	if _, err := e.Rewrap(vctx, toMaster); !errors.Is(err, keys.ErrUnknownKEK) {
		t.Fatalf("rewrap to a key not held: %v", err)
	}
}
