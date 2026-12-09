package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// underProfile reports how many of a volume's blocks Layer 1 has, and how
// many of those are under profile.
func (x *fixture) underProfile(volume, profile string) (blocks, under int64) {
	x.t.Helper()
	f, err := x.s.FS()
	if err != nil {
		x.t.Fatal(err)
	}
	ids, err := f.VolumeBlocks(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	sh, err := x.s.store.current().Redundancy.Share(ctx, ids, profile)
	if err != nil {
		x.t.Fatal(err)
	}
	return sh.Blocks, sh.UnderBlocks
}

// moving is the volume's move, if one is under way.
func (x *fixture) moving(volume string) (Moving, bool) {
	x.t.Helper()
	ms, err := x.s.Moves(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	m, ok := ms[volume]
	return m, ok
}

func (x *fixture) profileOf(volume string) string {
	x.t.Helper()
	v, err := x.s.Volume(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	info, err := v.Info(ctx)
	if err != nil {
		x.t.Fatal(err)
	}
	return info.Profile
}

// writeFiles writes n files of size bytes to a volume and returns them.
func (x *fixture) writeFiles(volume string, n, size int) map[string][]byte {
	x.t.Helper()
	v, err := x.s.Volume(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	out := map[string][]byte{}
	for i := range n {
		name, data := fmt.Sprintf("f%02d", i), bytes.Repeat([]byte{byte(i + 1)}, size)
		if err := v.WriteFile(ctx, name, data, 0o644); err != nil {
			x.t.Fatal(err)
		}
		out[name] = data
	}
	return out
}

func (x *fixture) readBack(volume string, files map[string][]byte) {
	x.t.Helper()
	v, err := x.s.Volume(ctx, volume)
	if err != nil {
		x.t.Fatal(err)
	}
	for name, want := range files {
		got, err := v.ReadFile(ctx, name)
		if err != nil || !bytes.Equal(got, want) {
			x.t.Fatalf("%s reads back wrong: %d bytes, %v", name, len(got), err)
		}
	}
}

// TestVolumeProtectionChange: a volume's new blocks go under its new
// profile at once, and the blocks it had -- its snapshot's too -- move to
// it in the background. The old copies are kept for the grace.
func TestVolumeProtectionChange(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 4, 3000)
	if _, err := x.s.TakeSnapshot(ctx, "v", "before"); err != nil {
		t.Fatal(err)
	}
	files = x.writeFiles("v", 2, 2000) // f00 and f01 change; the snapshot keeps the old ones

	for _, p := range []string{"nope", "parity2"} {
		if err := x.s.SetVolumeProfile(ctx, "v", p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("profile %s: %v", p, err)
		}
	}
	if err := x.s.SetVolumeProfile(ctx, "ghost", "mirror"); err == nil {
		t.Fatal("a missing volume's protection changed")
	}
	if err := x.s.SetVolumeProfile(ctx, "v", "single"); err != nil {
		t.Fatal(err)
	}
	if _, ok := x.moving("v"); ok {
		t.Fatal("the same protection started a move")
	}

	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	if p := x.profileOf("v"); p != "mirror" {
		t.Fatalf("profile at once = %s", p)
	}
	waitFor(t, "the move to end", func() bool { _, ok := x.moving("v"); return !ok })
	if blocks, under := x.underProfile("v", "mirror"); blocks == 0 || under != blocks {
		t.Fatalf("%d of %d blocks under mirror", under, blocks)
	}
	x.readBack("v", files)
	err := x.s.view(ctx, func(tx systemstore.Tx) error {
		if _, ok, _ := tx.Setting(volumeMoving + "v"); ok {
			t.Fatal("the move's record is left")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := x.s.store.current().Redundancy.Status(ctx); st.FormerShards == 0 {
		t.Fatal("no old copies kept for the grace")
	}

	// Files written now go under mirror straight away.
	x.writeFiles("v", 1, 5000)
	if blocks, under := x.underProfile("v", "mirror"); under != blocks {
		t.Fatalf("after a new write: %d of %d blocks under mirror", under, blocks)
	}
}

// TestVolumeProtectionChangeWithPacks: small files packed together, some
// still in the cache when the change is made, end up under the new
// profile too.
func TestVolumeProtectionChangeWithPacks(t *testing.T) {
	x := newFixture(t, func(c *Config) {
		c.Crypto = crypto.Options{} // the real geometry: small files are packed
		c.CacheBytes, c.Pack = 64<<20, true
	})
	x.admin()
	x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "other", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 12, 20<<10)
	others := x.writeFiles("other", 6, 20<<10)
	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the move to end", func() bool { _, ok := x.moving("v"); return !ok })
	if blocks, under := x.underProfile("v", "mirror"); blocks != 12 || under != blocks {
		t.Fatalf("%d of %d blocks under mirror", under, blocks)
	}
	if blocks, under := x.underProfile("other", "single"); blocks != 6 || under != blocks {
		t.Fatalf("the other volume: %d of %d blocks under single", under, blocks)
	}
	x.readBack("v", files)
	x.readBack("other", others)
}

// TestVolumeProtectionChangeWaitsForDailyLimits: a move is upkeep. Once
// the accounts' daily limits are spent it waits for the next UTC day,
// through a restart too; raising the limits lets it go on.
func TestVolumeProtectionChangeWaitsForDailyLimits(t *testing.T) {
	x := newFixture(t)
	x.admin()
	names := x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 4, 3000)
	limit := func(up int64) {
		for _, n := range names {
			if err := x.s.UpdateAccount(ctx, n, AccountChange{DailyUpload: &up}); err != nil {
				t.Fatal(err)
			}
		}
	}
	limit(1000) // spent already by the writes
	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	now := x.clock.now().UTC()
	tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	paused := func() bool {
		m, ok := x.moving("v")
		return ok && m.Paused == MoveLimits && m.PausedUntil != nil && m.PausedUntil.Equal(tomorrow) && m.Total > 0 && m.Done < m.Total
	}
	waitFor(t, "the move to wait for the limits", paused)
	if m, _ := x.moving("v"); m.From != "single" || m.To != "mirror" {
		t.Fatalf("moving = %+v", m)
	}

	x.reopen()
	if p := x.profileOf("v"); p != "mirror" {
		t.Fatalf("profile after a restart = %s", p)
	}
	waitFor(t, "the move to wait again after a restart", paused)

	limit(0)
	waitFor(t, "the move to end", func() bool { _, ok := x.moving("v"); return !ok })
	if blocks, under := x.underProfile("v", "mirror"); blocks == 0 || under != blocks {
		t.Fatalf("%d of %d blocks under mirror", under, blocks)
	}
	x.readBack("v", files)
}

// TestVolumeProtectionChangeCancelled: choosing the old protection again
// moves back what had moved.
func TestVolumeProtectionChangeCancelled(t *testing.T) {
	x := newFixture(t)
	x.admin()
	names := x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 4, 3000)
	up := int64(1000)
	for _, n := range names {
		if err := x.s.UpdateAccount(ctx, n, AccountChange{DailyUpload: &up}); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the move to wait for the limits", func() bool { m, _ := x.moving("v"); return m.Paused == MoveLimits })
	if err := x.s.SetVolumeProfile(ctx, "v", "single"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cancelled move to end", func() bool { _, ok := x.moving("v"); return !ok })
	if p := x.profileOf("v"); p != "single" {
		t.Fatalf("profile = %s", p)
	}
	if blocks, under := x.underProfile("v", "single"); blocks == 0 || under != blocks {
		t.Fatalf("%d of %d blocks under single", under, blocks)
	}
	x.readBack("v", files)
}

// TestVolumeProtectionChangeRecordedThenRestart: a change recorded when
// the node stopped, before the volume's profile was set, is made when it
// starts again.
func TestVolumeProtectionChangeRecordedThenRestart(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	files := x.writeFiles("v", 3, 3000)
	raw, _ := json.Marshal(moveRecord{From: "single", To: "mirror", Started: x.clock.now().UTC()})
	if err := x.s.update(ctx, func(tx systemstore.Tx) error { return tx.SetSetting(volumeMoving+"v", raw) }); err != nil {
		t.Fatal(err)
	}
	x.reopen()
	waitFor(t, "the move to end", func() bool { _, ok := x.moving("v"); return !ok })
	if p := x.profileOf("v"); p != "mirror" {
		t.Fatalf("profile = %s", p)
	}
	if blocks, under := x.underProfile("v", "mirror"); blocks == 0 || under != blocks {
		t.Fatalf("%d of %d blocks under mirror", under, blocks)
	}
	x.readBack("v", files)
}

// TestVolumeProtectionChangeNeedsRoom: the whole volume must fit at the
// new protection, its old copies being kept a while.
func TestVolumeProtectionChangeNeedsRoom(t *testing.T) {
	x := newFixture(t)
	x.admin()
	names := x.pool(3)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	x.writeFiles("v", 6, 5000)
	v, _ := x.s.Volume(ctx, "v")
	info, _ := v.Info(ctx)
	st, _ := x.s.store.current().Redundancy.Status(ctx)
	room := info.Used / 2 // on each account
	for _, b := range st.Backends {
		q := b.Bytes + room
		if err := x.s.UpdateAccount(ctx, b.Name, AccountChange{Quota: &q}); err != nil {
			t.Fatal(err)
		}
	}
	ps, _ := x.s.Profiles(ctx)
	for _, p := range ps {
		if p.Name == "mirror" && p.FreeData >= info.Used {
			t.Fatalf("mirror has room for %d; the volume holds %d", p.FreeData, info.Used)
		}
	}
	if err := x.s.SetVolumeProfile(ctx, "v", "mirror"); !errors.Is(err, vfs.ErrNoSpace) {
		t.Fatalf("no room: %v", err)
	}
	if p := x.profileOf("v"); p != "single" {
		t.Fatalf("profile = %s", p)
	}
	if _, ok := x.moving("v"); ok {
		t.Fatal("a refused change is moving")
	}
	_ = names
}

// TestVolumeProtectionChangeStoppedAlerts: a move stopped for a problem is
// alerted about once it has lasted a while.
func TestVolumeProtectionChangeStoppedAlerts(t *testing.T) {
	x := newFixture(t)
	rec := moveRecord{From: "single", To: "mirror", Started: x.clock.now()}
	x.s.moves.with("v", rec, func(m *moveState) {})
	if cs := x.s.moveConditions(func(string) bool { return false }); len(cs) != 0 {
		t.Fatalf("a move under way alerts: %+v", cs)
	}
	x.s.moveStopped(ctx, "v", rec, fmt.Errorf("a disk error"))
	cs := x.s.moveConditions(func(string) bool { return false })
	if len(cs) != 1 || cs[0].key != "moving:v" || cs[0].title != "Volume v has stopped moving to Mirror" || cs[0].wait == 0 {
		t.Fatalf("conditions = %+v", cs)
	}
	if m := x.s.moves.state["v"]; m.Paused != MoveError || m.Error != "a disk error" {
		t.Fatalf("state = %+v", m.Moving)
	}
}
