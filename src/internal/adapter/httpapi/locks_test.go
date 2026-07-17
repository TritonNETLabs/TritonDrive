package httpapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/TritonNET/TritonDrive/src/internal/vfs"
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
