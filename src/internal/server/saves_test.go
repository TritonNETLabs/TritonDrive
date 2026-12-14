package server

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// TestSavedFilesOutliveTheMachine (ADR-0067): a file is in the accounts
// once its close returns. The machine is lost the moment the last close
// returns -- its cache would send the small files' pack only after an
// hour, and the journal's own timer only after another -- and a new one
// imports every file from what the accounts held then: the last of them
// sent as the web app and S3 send one, written aside and put in place.
func TestSavedFilesOutliveTheMachine(t *testing.T) {
	journalEvery, journalGap = time.Hour, 20*time.Millisecond
	t.Cleanup(func() { journalEvery, journalGap = 0, 0 })
	ring := vfstest.Keys(t)
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, ring, t.TempDir(), c)
	cfg.CacheBytes, cfg.Pack, cfg.PackLinger = 64<<20, true, time.Hour
	a, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	a.Setup(ctx, "admin", "correct horse")
	names := []string{"d1", "d2", "d3"}
	var dirs []string
	for _, n := range names {
		dir := t.TempDir()
		dirs = append(dirs, dir)
		if _, err := a.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.CreatePool(ctx, "family", names); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateVolume(ctx, "photos", "parity", 0); err != nil {
		t.Fatal(err)
	}
	v, _ := a.Volume(ctx, "photos")
	want := map[string][]byte{}
	for i := range 5 {
		name := fmt.Sprintf("note%d.txt", i)
		want[name] = []byte(fmt.Sprintf("note number %d", i))
		start := time.Now()
		if err := v.WriteFile(ctx, name, want[name], 0o644); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("saving %s took %v", name, d)
		}
	}
	want["beach.jpg"] = bytes.Repeat([]byte{1, 2, 3, 4, 5}, 2000)
	if err := v.WriteFile(ctx, "beach.jpg", want["beach.jpg"], 0o644); err != nil {
		t.Fatal(err)
	}
	// The last as the web app and S3 send a file: written aside, then
	// put in place.
	want["uploaded.png"] = bytes.Repeat([]byte{9, 8, 7}, 700)
	u, err := v.StartUpload(ctx, "uploaded.png", int64(len(want["uploaded.png"])), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteUpload(ctx, u.ID, 0, bytes.NewReader(want["uploaded.png"])); err != nil {
		t.Fatal(err)
	}
	if _, err := v.FinishUpload(ctx, u.ID, vfs.ExistsFail, "admin"); err != nil {
		t.Fatal(err)
	}
	// The machine is lost now.
	var copies []string
	for _, dir := range dirs {
		cp := t.TempDir()
		if err := os.CopyFS(cp, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		copies = append(copies, cp)
	}
	info, err := v.Info(ctx)
	if err != nil || info.Saves.Saves < 7 || info.Saves.Failed != 0 {
		t.Errorf("save waits: %+v, %v", info.Saves, err)
	}

	b, err := Open(ctx, testConfig(t, ring, t.TempDir(), c))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.Setup(ctx, "newadmin", "correct horse")
	for i, n := range names {
		if _, err := b.AddAccount(ctx, AccountRequest{Name: n, Provider: "folder", Settings: map[string]string{"path": copies[i]}}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := b.ImportPool(ctx, "", names, "")
	if err != nil {
		t.Fatal(err)
	}
	if ch := rep.Changes; ch == nil || ch.Stopped != "" || len(ch.Failed) != 0 {
		t.Fatalf("changes after the snapshot: %+v", rep.Changes)
	}
	v, err = b.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range want {
		if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, data) {
			t.Errorf("%s after the import: %d bytes, %v", name, len(got), err)
		}
	}
}

// TestVolumeFastSaves: faster saves are turned on and off, logged when
// they change and not when they stay, shown on the volume and the pool,
// and kept with the volume in the pool.
func TestVolumeFastSaves(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	x.admin()
	for _, n := range accounts3 {
		x.folder(n)
	}
	if err := x.s.CreatePool(ctx, "abyss", accounts3); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"db", "photos"} {
		if _, err := x.s.CreateVolume(ctx, v, "parity", 0); err != nil {
			t.Fatal(err)
		}
	}
	fast := func(want ...string) {
		t.Helper()
		ps, err := x.s.PoolStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ps.FastSaves, want) {
			t.Errorf("the pool's volumes with faster saves: %v, want %v", ps.FastSaves, want)
		}
		vs, err := x.s.Volumes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vs {
			if v.FastSaves != slices.Contains(want, v.Name) {
				t.Errorf("volume %s: faster saves %v", v.Name, v.FastSaves)
			}
		}
	}
	fast()
	if err := x.s.SetVolumeFastSaves(ctx, "nope", true); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a volume that isn't there: %v", err)
	}

	if err := x.s.SetVolumeFastSaves(ctx, "db", true); err != nil {
		t.Fatal(err)
	}
	e := x.latest()
	if e.Area != AreaVolumes || e.Action != "volume.saves" ||
		e.Text != "Turned on faster saves for volume db: its saves return before they are in the accounts." ||
		!slices.Equal(e.Changes, []Change{{What: "Faster saves", From: "off", To: "on"}}) {
		t.Fatalf("activity = %+v", e)
	}
	fast("db")
	if err := x.s.SetVolumeFastSaves(ctx, "db", true); err != nil {
		t.Fatal(err)
	}
	if again := x.latest(); again.ID != e.ID {
		t.Errorf("turning faster saves on again was logged: %+v", again)
	}
	if err := x.s.SetVolumeFastSaves(ctx, "db", false); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Turned off faster saves for volume db: its saves wait until they are in the accounts." {
		t.Errorf("activity = %+v", e)
	}
	fast()
}

// TestJournalOffShows: while the journal should run and does not, the
// pool's changes say since when, and why.
func TestJournalOffShows(t *testing.T) {
	var o journalOff
	if o.status() != nil {
		t.Fatal("a journal never meant to run has a status")
	}
	o.stopped(nil)
	st := o.status()
	if st == nil || st.Saving || st.Since == nil || time.Since(*st.Since) > time.Minute || st.Error != "" {
		t.Fatalf("before the journal runs: %+v", st)
	}
	o.stopped(errors.New("watching metadata: broken"))
	if st := o.status(); st.Error != "watching metadata: broken" {
		t.Fatalf("after the journal stopped: %+v", st)
	}
}

// TestSavesEaseOffForBusyAccounts (ADR-0068): files saved one after
// another, each waiting for the accounts, which take a few requests a
// second and refuse the rest for rate. Once they refuse some, batches go
// less often and the pool says saves are slowed; after ten quiet seconds
// they speed up again. Every save succeeds.
// Four accounts for Parity, as the operations guide advises: one that
// rests after a burst -- the pool's first snapshot -- is not needed.
func TestSavesEaseOffForBusyAccounts(t *testing.T) {
	journalEvery = time.Hour
	t.Cleanup(func() { journalEvery = 0 })
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), c)
	cfg.CacheBytes, cfg.Pack = 64<<20, true
	cfg.ExtraProviders = []Provider{slowMemory()}
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.Setup(ctx, "admin", "correct horse")
	names := []string{"m1", "m2", "m3", "m4"}
	for _, n := range names {
		if _, err := s.AddAccount(ctx, AccountRequest{Name: n, Provider: "memory",
			Settings: map[string]string{"latency": "5ms", "rate_limit": "6/1s"}, Quota: 1 << 40}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreatePool(ctx, "busy", names); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	v, _ := s.Volume(ctx, "v")
	start := time.Now()
	var took []string
	var each []time.Duration
	slowed := 0.0 // the longest the pool said changes were slowed to
	for i := range 12 {
		at := time.Now()
		if err := v.WriteFile(ctx, fmt.Sprintf("note%02d.txt", i), []byte(fmt.Sprintf("note %d", i)), 0o644); err != nil {
			accounts, _ := s.Accounts(ctx)
			for _, a := range accounts {
				t.Logf("account %s: rest %+v, problem %+v, %v", a.Name, a.Rest, a.Problem, a.Healthy)
			}
			t.Fatalf("saving note %d after %v: %v", i, took, err)
		}
		each = append(each, time.Since(at))
		took = append(took, fmt.Sprintf("%.2fs/%d", each[i].Seconds(), s.metrics.UploadRefusals()))
		if ps, err := s.PoolStatus(ctx); err == nil && ps.Changes != nil {
			slowed = max(slowed, ps.Changes.SlowedTo)
		}
	}
	t.Logf("12 saves in %v; each took (and the refusals so far): %v", time.Since(start).Round(time.Millisecond), took)
	if s.metrics.UploadRefusals() == 0 {
		t.Fatal("the accounts refused nothing: nothing came fast enough to ease off from")
	}
	if slowed < 1 {
		t.Errorf("the pool never said its changes were slowed: at most %v s", slowed)
	}
	// A new refusal and its retries may slow one; not three.
	if quickest := slices.Min(each[len(each)-3:]); quickest >= time.Second {
		t.Errorf("the last saves took %v at least: saves did not speed up again", quickest)
	}
	if info, err := v.Info(ctx); err != nil || info.Saves.Failed != 0 {
		t.Errorf("save waits: %+v, %v", info.Saves, err)
	}
}
