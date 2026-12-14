package server

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/stack"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

// quiet waits for every change s made to be in its accounts (ADR-0066).
func quiet(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var j *stack.JournalStatus
	for time.Now().Before(deadline) {
		if st := s.store.current(); st != nil {
			if j = st.JournalStatus(); j != nil && j.Active && !j.Pending && j.Waiting == 0 && j.Since.IsZero() {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the journal did not send every change: %+v", j)
}

// TestImportBringsBackRecentChanges (ADR-0066): a machine lost an hour
// before its next snapshot. A new one imports the pool from what the
// accounts held at that moment, and gets back the files, the share and the
// user made since the last snapshot -- though the cache would send their
// blocks, in packs, only after an hour.
func TestImportBringsBackRecentChanges(t *testing.T) {
	journalEvery = 20 * time.Millisecond
	t.Cleanup(func() { journalEvery = 0 })
	ring := vfstest.Keys(t)
	c := &clock{t: time.Now().UTC()}
	packed := func(dir string) Config {
		cfg := testConfig(t, ring, dir, c)
		cfg.CacheBytes, cfg.Pack, cfg.PackLinger = 64<<20, true, time.Hour
		return cfg
	}
	a, err := Open(ctx, packed(t.TempDir()))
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
	if err := v.WriteFile(ctx, "old.jpg", []byte("taken last year"), 0o644); err != nil {
		t.Fatal(err)
	}
	quiet(t, a)
	if ps, _ := a.PoolStatus(ctx); ps.Changes == nil || !ps.Changes.Saving || ps.Changes.Copies != 2 || ps.Changes.Since != nil {
		t.Fatalf("the pool's changes: %+v", ps.Changes)
	}

	// Since the last snapshot: files of one block and of many (the test
	// key makes 256-byte blocks), a delete, a share user and a share.
	small := []byte("a note")
	big := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 4000)
	v.MkdirAll(ctx, "2026", 0o755)
	if err := v.WriteFile(ctx, "2026/note.txt", small, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(ctx, "2026/beach.jpg", big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.Remove(ctx, "old.jpg"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateUser(ctx, "alice", "password1", false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateShare(ctx, ShareRequest{Name: "photos", Volume: "photos", Path: "/", Access: []Access{{User: "alice", Writable: true}}}); err != nil {
		t.Fatal(err)
	}
	quiet(t, a)
	ps, _ := a.PoolStatus(ctx)
	if ps.Changes == nil || ps.Changes.LastSaved == nil {
		t.Fatalf("the pool's changes: %+v", ps.Changes)
	}
	// The machine is lost: what its accounts hold now is all there is.
	var copies []string
	for _, dir := range dirs {
		cp := t.TempDir()
		if err := os.CopyFS(cp, os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		copies = append(copies, cp)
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
	if ch := rep.Changes; ch == nil || ch.Batches == 0 || ch.Stopped != "" || len(ch.Failed) != 0 || ch.Through.IsZero() {
		t.Fatalf("changes after the snapshot: %+v", rep.Changes)
	}
	if rep.Volumes != 1 || rep.Shares != 1 || rep.Users != 2 {
		t.Fatalf("import report = %+v", rep)
	}
	v, err = b.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{"2026/note.txt": small, "2026/beach.jpg": big} {
		if got, err := v.ReadFile(ctx, name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s after the import: %d bytes, %v", name, len(got), err)
		}
	}
	if _, err := v.Stat(ctx, "old.jpg"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("old.jpg after the import: %v; want it deleted", err)
	}
	if err := b.Authenticate(ctx, "alice", "password1"); err != nil {
		t.Fatal("the share user made after the snapshot cannot sign in:", err)
	}
	if g, _ := b.Grants(ctx, "alice"); len(g) != 1 || !g[0].Writable {
		t.Fatalf("imported grants = %+v", g)
	}
}

// TestAlertChanges (ADR-0066): changes kept from the accounts -- here,
// neither account can store anything -- are urgent once they have waited,
// and fixed once they are in.
func TestAlertChanges(t *testing.T) {
	journalEvery, changesLate = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { journalEvery, changesLate = 0, 10*time.Minute })
	x := newFixture(t)
	x.admin()
	dirs := []string{x.folder("disk1"), x.folder("disk2")}
	if err := x.s.CreatePool(ctx, "home", []string{"disk1", "disk2"}); err != nil {
		t.Fatal(err)
	}
	x.s.CreateVolume(ctx, "v", "single", 0)
	quiet(t, x.s)
	h := newAlertHook(t)
	x.hookTo(h, "/all", false)
	x.alertsGot(h, map[string][]string{"/all": nil})

	for _, dir := range dirs {
		if err := os.Rename(dir, dir+".away"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := x.s.CreateUser(ctx, "bob", "password1", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if ps, _ := x.s.PoolStatus(ctx); ps.Changes != nil && ps.Changes.Since != nil && time.Since(*ps.Changes.Since) > changesLate {
			if ps.Changes.Error == "" {
				t.Errorf("waiting changes with no reason: %+v", ps.Changes)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the change did not wait")
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.s.checkAlerts(ctx)
	if got := h.take("/all"); !slices.Contains(got, "Recent changes are only on this machine") {
		t.Fatalf("sent %q", got)
	}
	h.mu.Lock()
	for _, m := range h.all["/all"] {
		if m.Title == "Recent changes are only on this machine" && (!m.Urgent || !strings.Contains(m.Text, "haven't reached your accounts")) {
			t.Errorf("the alert: %+v", m)
		}
	}
	h.mu.Unlock()

	for _, dir := range dirs {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".away", dir); err != nil {
			t.Fatal(err)
		}
	}
	quiet(t, x.s)
	x.s.checkAlerts(ctx)
	if got := h.take("/all"); !slices.Contains(got, "Fixed: Recent changes reach your accounts again") {
		t.Fatalf("sent %q", got)
	}
}
