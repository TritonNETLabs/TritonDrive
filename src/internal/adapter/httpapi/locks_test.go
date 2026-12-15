package httpapi

import (
	"context"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestFilesInUse: another protocol's lock refuses the file browser's
// downloads, uploads, moves and deletes with 423 and says the file is in
// use (ADR-0028).
func TestFilesInUse(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/a.txt", "hello world", http.StatusCreated, nil)
	fsys, err := e.s.FS()
	if err != nil {
		t.Fatal(err)
	}
	v, _ := fsys.Volume(ctx, "v")
	a, _ := v.Stat(ctx, "/a.txt")
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := v.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 4}, false); err != nil {
		t.Fatal(err)
	}
	var p problem
	e.call("GET", "/api/files/v/content?path=/a.txt", nil, http.StatusLocked, &p)
	if p.Code != "in_use" || !strings.Contains(p.Error, "/a.txt is in use") {
		t.Fatalf("download of a locked file = %+v", p)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt", "over it", http.StatusLocked, nil)
	e.call("POST", "/api/files/v/move", map[string]string{"from": "/a.txt", "to": "/b.txt"}, http.StatusLocked, nil)
	e.call("DELETE", "/api/files/v?path=/a.txt", nil, http.StatusLocked, nil)
	// A shared lock lets it be read.
	v.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	if err := v.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.SharedLock, Start: 0, End: 4}, false); err != nil {
		t.Fatal(err)
	}
	var got []byte
	e.call("GET", "/api/files/v/content?path=/a.txt", nil, http.StatusOK, &got)
	if string(got) != "hello world" {
		t.Fatalf("download under a shared lock = %q", got)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt", "over it", http.StatusLocked, nil)
	v.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	e.call("DELETE", "/api/files/v?path=/a.txt", nil, http.StatusNoContent, nil)
}

// TestLocksList: administrators see every protocol's locks on files, with
// the file's path and who holds it, and release a WebDAV or NFS client's
// lock through its protocol; SMB clients' locks are Samba's to drop, and
// other users see none of it (ADR-0030).
func TestLocksList(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/docs"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/a.txt", "hello world", http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/b.txt", "hello", http.StatusCreated, nil)
	var empty []server.HeldLock
	e.call("GET", "/api/locks", nil, http.StatusOK, &empty)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("locks with none held = %#v", empty)
	}

	fsys, _ := e.s.FS()
	v, _ := fsys.Volume(ctx, "v")
	a, _ := v.Stat(ctx, "/docs/a.txt")
	b, _ := v.Stat(ctx, "/b.txt")
	smb := vfs.LockOwner{Protocol: "smb", ID: 7}
	nfs := vfs.LockOwner{Protocol: "nfs", ID: 1 << 63}
	if err := v.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.SharedLock, Start: 0, End: vfs.MaxOffset}, false); err != nil {
		t.Fatal(err)
	}
	if err := v.Lock(ctx, b.ID, vfs.Lock{Owner: nfs, Holder: "laptop over NFS", Kind: vfs.ExclusiveLock, Start: 2, End: 3}, false); err != nil {
		t.Fatal(err)
	}
	var released []vfs.LockOwner
	e.s.HandleRelease("nfs", func(ctx context.Context, file int64, owner vfs.LockOwner) error {
		if file != b.ID || owner != nfs {
			return fs.ErrNotExist
		}
		released = append(released, owner)
		v.Unlock(file, owner, 0, vfs.MaxOffset)
		return nil
	})

	var held []server.HeldLock
	e.call("GET", "/api/locks", nil, http.StatusOK, &held)
	if len(held) != 2 {
		t.Fatalf("locks = %+v", held)
	}
	if l := held[0]; l.Volume != "v" || l.Path != "/b.txt" || l.File != b.ID || l.Protocol != "nfs" || l.Owner != nfs.ID ||
		l.Holder != "laptop over NFS" || l.Kind != "exclusive" || l.Start != 2 || l.End != 3 || l.Since.IsZero() || !l.Releasable {
		t.Errorf("NFS lock = %+v", l)
	}
	if l := held[1]; l.Path != "/docs/a.txt" || l.Protocol != "smb" || l.Kind != "shared" || l.End != -1 || l.Releasable {
		t.Errorf("SMB lock = %+v", l)
	}
	// The owner travels as a string: it is 64 bits, beyond JavaScript's numbers.
	var raw []map[string]any
	e.call("GET", "/api/locks", nil, http.StatusOK, &raw)
	if raw[0]["owner"] != "9223372036854775808" {
		t.Errorf("owner in JSON = %#v", raw[0]["owner"])
	}

	// Others may not look or release.
	e.browser().call("GET", "/api/locks", nil, http.StatusUnauthorized, nil)
	sso, provider, _ := newSSOEnv(t)
	bob := sso.browser()
	bob.sso(provider, "/api/auth/oidc/start", ssoBob)
	bob.call("GET", "/api/locks", nil, http.StatusForbidden, nil)
	bob.call("POST", "/api/locks/release", map[string]any{"file": b.ID, "protocol": "nfs", "owner": "9223372036854775808"}, http.StatusForbidden, nil)

	e.call("POST", "/api/locks/release", map[string]any{"file": a.ID, "protocol": "smb", "owner": "7"}, http.StatusBadRequest, nil)
	e.call("POST", "/api/locks/release", map[string]any{"file": a.ID, "protocol": "nfs", "owner": "1"}, http.StatusNotFound, nil)
	e.call("POST", "/api/locks/release", map[string]any{"file": b.ID, "protocol": "nfs", "owner": "9223372036854775808"}, http.StatusNoContent, nil)
	if len(released) != 1 {
		t.Fatalf("released %v", released)
	}
	e.call("GET", "/api/locks", nil, http.StatusOK, &held)
	if len(held) != 1 || held[0].Protocol != "smb" {
		t.Fatalf("locks after release = %+v", held)
	}
}

// TestRetainedFiles: a file S3 Object Lock keeps can't be changed, moved
// or deleted in the file browser, which says why (ADR-0074); it can be
// read and copied.
func TestRetainedFiles(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/a.txt", "hello world", http.StatusCreated, nil)
	fsys, err := e.s.FS()
	if err != nil {
		t.Fatal(err)
	}
	v, _ := fsys.Volume(ctx, "v")
	if err := v.SetLegalHold(vfs.WithActor(ctx, vfs.System), "/a.txt", true); err != nil {
		t.Fatal(err)
	}
	var p problem
	e.call("DELETE", "/api/files/v?path=/a.txt", nil, http.StatusForbidden, &p)
	if p.Code != "retained" || !strings.Contains(p.Error, "/a.txt is locked: a retention or a legal hold") {
		t.Fatalf("delete of a retained file = %+v", p)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt", "over it", http.StatusForbidden, nil)
	e.call("POST", "/api/files/v/move", map[string]string{"from": "/a.txt", "to": "/b.txt"}, http.StatusForbidden, nil)
	var got []byte
	e.call("GET", "/api/files/v/content?path=/a.txt", nil, http.StatusOK, &got)
	if string(got) != "hello world" {
		t.Fatalf("download = %q", got)
	}
}
