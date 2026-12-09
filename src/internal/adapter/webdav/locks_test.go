package webdav

import (
	"errors"
	"net/http"
	"os"
	"regexp"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Locks across protocols (ADR-0028).

var (
	viaSFTP = vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "sftp"})
	smb1    = vfs.LockOwner{Protocol: "smb", ID: 1}
)

const lockBody = `<?xml version="1.0" encoding="utf-8"?>
<D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype>
<D:owner>alice</D:owner></D:lockinfo>`

var tokenRE = regexp.MustCompile(`<([^>]+)>`)

// lock takes a WebDAV lock and returns its token.
func (e *env) lock(user, path string, status int) string {
	e.t.Helper()
	resp := e.do(user, "LOCK", path, []byte(lockBody), "Timeout", "Second-3600", "Depth", "0")
	e.expect(resp, status)
	m := tokenRE.FindStringSubmatch(resp.Header.Get("Lock-Token"))
	if status >= 300 {
		return ""
	}
	if m == nil {
		e.t.Fatalf("LOCK %s: no token in %q", path, resp.Header.Get("Lock-Token"))
	}
	return m[1]
}

func (e *env) write(c string, p string) error {
	f, err := e.vol.OpenFile(viaSFTP, p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		f.Abort()
		return err
	}
	return f.Close()
}

func lockConflict(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, vfs.ErrLockConflict) {
		t.Fatalf("%s: %v, want a lock conflict", what, err)
	}
}

func TestWebDAVLocksBindOtherProtocols(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello"), 0o644)
	tok := e.lock("alice", "/dav/docs/a.txt", http.StatusOK)
	lockConflict(t, "an SFTP write under a WebDAV lock", e.write("sftp", "docs/a.txt"))
	if _, err := e.vol.ReadFile(viaSFTP, "docs/a.txt"); err != nil {
		t.Fatalf("an SFTP read under a WebDAV lock: %v", err)
	}
	lockConflict(t, "an SFTP delete under a WebDAV lock", e.vol.Remove(viaSFTP, "docs/a.txt"))
	// The lock's holder writes with its token, as WebDAV has it.
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("mine"), "If", "(<"+tok+">)"), http.StatusCreated)
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("no token")), http.StatusLocked)
	// A folder with a file another protocol locked: 423, whatever
	// x/net/webdav makes of the failure.
	e.vol.MkdirAll(ctx, "docs/dir", 0o755)
	e.vol.WriteFile(ctx, "docs/dir/b.txt", []byte("b"), 0o644)
	b, _ := e.vol.Stat(ctx, "docs/dir/b.txt")
	if err := e.vol.Lock(ctx, b.ID, vfs.Lock{Owner: smb1, Kind: vfs.SharedLock, Start: 0, End: 0}, false); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("alice", "DELETE", "/dav/docs/dir/", nil), http.StatusLocked)
	e.expect(e.do("alice", "MOVE", "/dav/docs/dir/", nil, "Destination", e.srv.URL+"/dav/docs/dir2/"), http.StatusLocked)
	e.vol.Unlock(b.ID, smb1, 0, vfs.MaxOffset)
	e.expect(e.do("alice", "UNLOCK", "/dav/docs/a.txt", nil, "Lock-Token", "<"+tok+">"), http.StatusNoContent)
	if err := e.write("sftp", "docs/a.txt"); err != nil {
		t.Fatalf("an SFTP write once unlocked: %v", err)
	}

	// Another protocol's lock refuses a WebDAV lock, and the writes and
	// downloads it forbids.
	a, _ := e.vol.Stat(ctx, "docs/a.txt")
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb1, Kind: vfs.SharedLock, Start: 0, End: 0}, false); err != nil {
		t.Fatal(err)
	}
	e.lock("alice", "/dav/docs/a.txt", http.StatusLocked)
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("over a shared lock")), http.StatusLocked)
	e.expect(e.do("alice", "DELETE", "/dav/docs/a.txt", nil), http.StatusLocked)
	e.expect(e.do("alice", "MOVE", "/dav/docs/a.txt", nil, "Destination", e.srv.URL+"/dav/docs/b.txt"), http.StatusLocked)
	e.expect(e.do("alice", "GET", "/dav/docs/a.txt", nil), http.StatusOK) // shared: reads are fine
	e.vol.Unlock(a.ID, smb1, 0, vfs.MaxOffset)
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb1, Kind: vfs.ExclusiveLock, Start: 1, End: 2}, false); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("alice", "GET", "/dav/docs/a.txt", nil), http.StatusLocked)
	e.expect(e.do("alice", "PROPFIND", "/dav/docs/a.txt", nil, "Depth", "0"), http.StatusMultiStatus)
	e.vol.Unlock(a.ID, smb1, 0, vfs.MaxOffset)
	e.expect(e.do("alice", "GET", "/dav/docs/a.txt", nil), http.StatusOK)
}

func TestWebDAVLocksAcrossShares(t *testing.T) {
	e := newEnv(t)
	e.dir.Grant("alice", adapter.Grant{Share: "all", Volume: e.vol, Root: "/", Writable: true})
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello"), 0o644)
	tok := e.lock("alice", "/dav/docs/a.txt", http.StatusOK)
	// The same file through another share of the volume.
	e.expect(e.do("alice", "PUT", "/dav/all/docs/a.txt", []byte("no token")), http.StatusLocked)
	e.expect(e.do("alice", "PUT", "/dav/all/docs/a.txt", []byte("token"), "If", "(<"+tok+">)"), http.StatusCreated)
	// Refreshing through either share keeps it, and names its root in that
	// share, as x/net/webdav names roots: without the share's address.
	resp := e.do("alice", "LOCK", "/dav/docs/a.txt", nil, "If", "(<"+tok+">)", "Timeout", "Second-60")
	if body := string(e.expect(resp, http.StatusOK)); !regexp.MustCompile(`<D:lockroot><D:href>/a.txt</D:href></D:lockroot>`).MatchString(body) {
		t.Errorf("refresh's lock root: %s", body)
	}
	lockConflict(t, "an SFTP write after a refresh", e.write("sftp", "docs/a.txt"))
}

func TestWebDAVLockFollowsItsPath(t *testing.T) {
	e := newEnv(t)
	// A lock on nothing makes an empty file, locked like any other.
	tok := e.lock("alice", "/dav/docs/new.txt", http.StatusCreated)
	lockConflict(t, "an SFTP write to a locked new file", e.write("sftp", "docs/new.txt"))
	// A file moved onto the locked path takes the lock: the path is what
	// WebDAV locked.
	e.vol.WriteFile(ctx, "docs/draft.txt", []byte("draft"), 0o644)
	e.expect(e.do("alice", "MOVE", "/dav/docs/draft.txt", nil, "Destination", e.srv.URL+"/dav/docs/new.txt", "Overwrite", "T", "If", "<"+e.srv.URL+"/dav/docs/new.txt> (<"+tok+">)"), http.StatusNoContent)
	lockConflict(t, "an SFTP write to the moved file", e.write("sftp", "docs/new.txt"))
	// Unlocked, it is anyone's again.
	e.expect(e.do("alice", "UNLOCK", "/dav/docs/new.txt", nil, "Lock-Token", "<"+tok+">"), http.StatusNoContent)
	if err := e.write("sftp", "docs/new.txt"); err != nil {
		t.Fatalf("an SFTP write once unlocked: %v", err)
	}
	// Folder locks bind WebDAV clients only.
	e.vol.WriteFile(ctx, "docs/in.txt", []byte("x"), 0o644)
	resp := e.do("alice", "LOCK", "/dav/docs/", []byte(lockBody), "Timeout", "Second-60")
	e.expect(resp, http.StatusOK)
	e.expect(e.do("alice", "PUT", "/dav/docs/in.txt", []byte("no token")), http.StatusLocked)
	if err := e.write("sftp", "docs/in.txt"); err != nil {
		t.Fatalf("an SFTP write in a WebDAV-locked folder: %v", err)
	}
}
