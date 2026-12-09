package webdav

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestWebDAVLocksAcrossRestarts: locks taken by LOCK are saved and taken
// again by a handler started afresh, tokens and all; the locks of one
// request are not saved; administrators release them (ADR-0030).
func TestWebDAVLocksAcrossRestarts(t *testing.T) {
	e := newEnv(t)
	keep := &adaptertest.Keeper{}
	h := e.handler()
	h.Keeper = keep
	if err := h.Restore(ctx, e.volumeByName); err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello"), 0o644)
	e.expect(e.do("alice", "PUT", "/dav/docs/b.txt", []byte("no lock kept")), http.StatusCreated)
	if n := keep.Writes("webdav"); n != 0 {
		t.Fatalf("a PUT wrote %d lock records", n)
	}
	tok := e.lock("alice", "/dav/docs/a.txt", http.StatusOK)
	if n := keep.Count("webdav"); n != 1 {
		t.Fatalf("saved locks = %d", n)
	}
	held := e.fs.Locks()
	if len(held) != 1 || held[0].Holder != "alice over WebDAV" || held[0].Since.IsZero() {
		t.Fatalf("held = %+v", held)
	}

	// A restart: the lock manager starts empty, and a new handler.
	e.vol.Unlock(held[0].File, held[0].Owner, 0, vfs.MaxOffset)
	h = e.handler()
	h.Keeper = keep
	if err := h.Restore(ctx, e.volumeByName); err != nil {
		t.Fatal(err)
	}
	lockConflict(t, "an SFTP write after the restart", e.write("sftp", "docs/a.txt"))
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("no token")), http.StatusLocked)
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("the token"), "If", "(<"+tok+">)"), http.StatusCreated)
	if again := e.fs.Locks(); len(again) != 1 || !again[0].Since.Equal(held[0].Since) || again[0].Owner != held[0].Owner {
		t.Fatalf("restored = %+v, was %+v", again, held)
	}

	// An administrator releases it.
	if err := keep.Release(context.Background(), held[0].File, held[0].Owner); err != nil {
		t.Fatal(err)
	}
	if err := e.write("sftp", "docs/a.txt"); err != nil {
		t.Fatalf("an SFTP write once released: %v", err)
	}
	if n := keep.Count("webdav"); n != 0 {
		t.Fatalf("saved locks after the release = %d", n)
	}
	e.expect(e.do("alice", "UNLOCK", "/dav/docs/a.txt", nil, "Lock-Token", "<"+tok+">"), http.StatusConflict)
}

// TestWebDAVLocksExpiredOrGone: saved locks that expired while the server
// was down, and those of volumes deleted since, are forgotten when it
// starts, and hold nothing (ADR-0030).
func TestWebDAVLocksExpiredOrGone(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello"), 0o644)
	keep := &adaptertest.Keeper{}
	keep.SaveLock("webdav", "urn:uuid:expired", []byte(`{"volume":"`+e.vol.Name()+`","root":"/docs/a.txt","duration":1000000000,`+
		`"expires":"2020-01-01T00:00:00Z","owner":7,"holder":"alice over WebDAV","since":"2020-01-01T00:00:00Z"}`))
	keep.SaveLock("webdav", "urn:uuid:gone", []byte(`{"volume":"deleted","root":"/a.txt","duration":-1,`+
		`"expires":"0001-01-01T00:00:00Z","owner":8,"holder":"bob over WebDAV","since":"2020-01-01T00:00:00Z"}`))
	h := e.handler()
	h.Keeper = keep
	if err := h.Restore(ctx, e.volumeByName); err != nil {
		t.Fatal(err)
	}
	if n := keep.Count("webdav"); n != 0 {
		t.Fatalf("saved locks after the restart = %d", n)
	}
	if held := e.fs.Locks(); len(held) != 0 {
		t.Fatalf("locks held = %+v", held)
	}
	if err := e.write("sftp", "docs/a.txt"); err != nil {
		t.Fatalf("an SFTP write: %v", err)
	}
}

// TestWebDAVLocksAcrossARename: a volume renamed while a file in it is
// locked keeps the lock: the token still writes, a write without it is
// refused, and the lock's record, saved again, names the new name
// (ADR-0052).
func TestWebDAVLocksAcrossARename(t *testing.T) {
	e := newEnv(t)
	keep := &adaptertest.Keeper{}
	h := e.handler()
	h.Keeper = keep
	if err := h.Restore(ctx, e.volumeByName); err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello"), 0o644)
	tok := e.lock("alice", "/dav/docs/a.txt", http.StatusOK)

	// The rename, and the shares' grants made afresh, as the server does.
	if err := e.fs.RenameVolume(ctx, "main", "renamed"); err != nil {
		t.Fatal(err)
	}
	v, err := e.fs.Volume(ctx, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	e.dir.Revoke("alice")
	e.dir.Grant("alice", adapter.Grant{Share: "docs", Volume: v, Root: "/docs", Writable: true})

	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("no token")), http.StatusLocked)
	lockConflict(t, "an SFTP write", e.write("sftp", "docs/a.txt"))
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("the token"), "If", "(<"+tok+">)"), http.StatusCreated)

	// Refreshed, its record names the new name.
	e.expect(e.do("alice", "LOCK", "/dav/docs/a.txt", nil, "If", "(<"+tok+">)", "Timeout", "Second-3600"), http.StatusOK)
	ls, _ := keep.SavedLocks(ctx, "webdav")
	if len(ls) != 1 {
		t.Fatalf("saved locks = %d", len(ls))
	}
	for _, d := range ls {
		var rec struct {
			Volume string `json:"volume"`
		}
		if err := json.Unmarshal(d, &rec); err != nil || rec.Volume != "renamed" {
			t.Fatalf("the record names %q (%v)", rec.Volume, err)
		}
	}
	e.expect(e.do("alice", "UNLOCK", "/dav/docs/a.txt", nil, "Lock-Token", "<"+tok+">"), http.StatusNoContent)
	if err := e.write("sftp", "docs/a.txt"); err != nil {
		t.Fatalf("an SFTP write once unlocked: %v", err)
	}
}
