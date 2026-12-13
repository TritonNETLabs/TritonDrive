package webdav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

type env struct {
	t     *testing.T
	srv   *httptest.Server
	dir   *adaptertest.Directory
	fs    *vfs.FS
	store *vfstest.MemStore
	vol   *vfs.Volume
	log   []string
	obs   *adaptertest.Recorder

	mu sync.Mutex
	h  *Handler // the handler serving; handler starts another
}

// newEnv serves two shares of one volume: "docs" (read-write for alice,
// read-only for bob) over /docs, and "pub" over /public.
func newEnv(t *testing.T) *env {
	t.Helper()
	f, store := vfstest.New(t)
	vol := vfstest.Volume(t, f, "main")
	vol.MkdirAll(ctx, "docs", 0o755)
	vol.MkdirAll(ctx, "public", 0o755)
	vol.WriteFile(ctx, "secret.txt", []byte("outside every share"), 0o600)
	d := adaptertest.New()
	d.AddUser("alice", "pw-a")
	d.AddUser("bob", "pw-b")
	d.Grant("alice", adapter.Grant{Share: "docs", Volume: vol, Root: "/docs", Writable: true})
	d.Grant("alice", adapter.Grant{Share: "pub", Volume: vol, Root: "/public", Writable: true})
	d.Grant("bob", adapter.Grant{Share: "docs", Volume: vol, Root: "/docs"})
	e := &env{t: t, dir: d, fs: f, store: store, vol: vol, obs: &adaptertest.Recorder{}}
	e.handler()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		h := e.h
		e.mu.Unlock()
		h.ServeHTTP(w, r)
	})
	mux := http.NewServeMux()
	mux.Handle("/dav/", h)
	mux.Handle("/elsewhere", h) // mounted where its prefix does not match
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

// handler starts a handler afresh, as a restart would, and serves with it.
func (e *env) handler() *Handler {
	h := &Handler{Dir: e.dir, Prefix: "/dav", Observe: e.obs, Log: func(r *http.Request, err error) { e.log = append(e.log, err.Error()) }}
	e.mu.Lock()
	e.h = h
	e.mu.Unlock()
	return h
}

func (e *env) volumeByName(name string) (*vfs.Volume, error) { return e.fs.Volume(ctx, name) }

func (e *env) do(user, method, path string, body []byte, hdr ...string) *http.Response {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if user != "" {
		pw := map[string]string{"alice": "pw-a", "bob": "pw-b"}[user]
		if pw == "" {
			pw = "wrong"
		}
		req.SetBasicAuth(user, pw)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (e *env) expect(resp *http.Response, status int) []byte {
	e.t.Helper()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != status {
		e.t.Fatalf("%s %s: status %d, want %d: %s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, status, body)
	}
	return body
}

// propfindNames returns the hrefs a Depth: 1 PROPFIND lists.
func (e *env) propfindNames(user, path string) []string {
	e.t.Helper()
	body := e.expect(e.do(user, "PROPFIND", path, nil, "Depth", "1"), http.StatusMultiStatus)
	var ms struct {
		Responses []struct {
			Href string `xml:"href"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(body, &ms); err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, r := range ms.Responses {
		names = append(names, r.Href)
	}
	sort.Strings(names)
	return names
}

func TestAuthenticationAndShares(t *testing.T) {
	e := newEnv(t)
	resp := e.do("", "PROPFIND", "/dav/docs/", nil)
	e.expect(resp, http.StatusUnauthorized)
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatal("no Basic challenge")
	}
	e.expect(e.do("mallory", "PROPFIND", "/dav/docs/", nil), http.StatusUnauthorized)
	e.expect(e.do("bob", "PROPFIND", "/dav/pub/", nil), http.StatusNotFound)    // not granted
	e.expect(e.do("alice", "PROPFIND", "/dav/nope/", nil), http.StatusNotFound) // no such share
	e.expect(e.do("alice", "PROPFIND", "/dav/", nil), http.StatusForbidden)     // the top level, to no depth (top_test.go)
	e.expect(e.do("alice", "GET", "/elsewhere", nil), http.StatusNotFound)
	e.dir.GrantsErr = adaptertest.ErrInjected
	e.expect(e.do("alice", "PROPFIND", "/dav/docs/", nil), http.StatusInternalServerError)
}

// TestCopySharesBlocks: a COPY in a share stores no block: the copies
// share the originals' (ADR-0062).
func TestCopySharesBlocks(t *testing.T) {
	e := newEnv(t)
	content := bytes.Repeat([]byte("0123456789"), 100) // many blocks
	e.expect(e.do("alice", "MKCOL", "/dav/docs/a", nil), http.StatusCreated)
	e.expect(e.do("alice", "PUT", "/dav/docs/a/big.bin", content), http.StatusCreated)
	e.expect(e.do("alice", "PUT", "/dav/docs/a/small.txt", []byte("small")), http.StatusCreated)
	e.expect(e.do("alice", "PUT", "/dav/docs/a/empty", nil), http.StatusCreated)
	blocks := e.store.Len()
	e.expect(e.do("alice", "COPY", "/dav/docs/a/big.bin", nil, "Destination", e.srv.URL+"/dav/docs/big2.bin"), http.StatusCreated)
	e.expect(e.do("alice", "COPY", "/dav/docs/a/", nil, "Destination", e.srv.URL+"/dav/docs/b/"), http.StatusCreated)
	if n := e.store.Len() - blocks; n != 0 {
		t.Fatalf("copies stored %d blocks", n)
	}
	for p, want := range map[string][]byte{"/docs/big2.bin": content, "/docs/b/big.bin": content, "/docs/b/small.txt": []byte("small"), "/docs/b/empty": {}} {
		if got, err := e.vol.ReadFile(ctx, p); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s = %d bytes, %v", p, len(got), err)
		}
	}
	// Over a file, and then changed: the original stays as it was.
	e.expect(e.do("alice", "COPY", "/dav/docs/a/small.txt", nil, "Destination", e.srv.URL+"/dav/docs/big2.bin"), http.StatusNoContent)
	e.expect(e.do("alice", "PUT", "/dav/docs/b/big.bin", []byte("changed")), http.StatusCreated)
	for p, want := range map[string][]byte{"/docs/big2.bin": []byte("small"), "/docs/a/big.bin": content} {
		if got, _ := e.vol.ReadFile(ctx, p); !bytes.Equal(got, want) {
			t.Errorf("%s = %q", p, got)
		}
	}
	e.expect(e.do("bob", "COPY", "/dav/docs/a/big.bin", nil, "Destination", e.srv.URL+"/dav/docs/c.bin"), http.StatusForbidden)
}

func TestReadWriteShare(t *testing.T) {
	e := newEnv(t)
	content := bytes.Repeat([]byte("0123456789"), 100) // many blocks
	e.expect(e.do("alice", "PUT", "/dav/docs/report.txt", content), http.StatusCreated)
	e.expect(e.do("alice", "PUT", "/dav/docs/report.txt", []byte("v2")), http.StatusCreated)
	if got, _ := e.vol.ReadFile(ctx, "/docs/report.txt"); string(got) != "v2" {
		t.Fatalf("stored %q", got)
	}
	e.expect(e.do("alice", "PUT", "/dav/docs/big.bin", content), http.StatusCreated)
	if got := e.expect(e.do("bob", "GET", "/dav/docs/big.bin", nil), http.StatusOK); !bytes.Equal(got, content) {
		t.Fatal("GET content differs")
	}
	if got := e.expect(e.do("bob", "GET", "/dav/docs/big.bin", nil, "Range", "bytes=195-204"), http.StatusPartialContent); string(got) != "5678901234" {
		t.Fatalf("range GET = %q", got)
	}
	e.expect(e.do("alice", "MKCOL", "/dav/docs/sub", nil), http.StatusCreated)
	e.expect(e.do("alice", "MKCOL", "/dav/docs/sub", nil), http.StatusMethodNotAllowed)
	e.expect(e.do("alice", "MOVE", "/dav/docs/report.txt", nil, "Destination", e.srv.URL+"/dav/docs/sub/moved.txt"), http.StatusCreated)
	e.expect(e.do("alice", "COPY", "/dav/docs/big.bin", nil, "Destination", e.srv.URL+"/dav/docs/sub/copy.bin"), http.StatusCreated)
	if got, _ := e.vol.ReadFile(ctx, "/docs/sub/copy.bin"); !bytes.Equal(got, content) {
		t.Fatal("COPY content differs")
	}
	names := e.propfindNames("alice", "/dav/docs/sub/")
	want := []string{"/dav/docs/sub/", "/dav/docs/sub/copy.bin", "/dav/docs/sub/moved.txt"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("PROPFIND = %v", names)
	}
	// Copying a folder walks it with Readdir.
	e.expect(e.do("alice", "COPY", "/dav/docs/sub/", nil, "Destination", e.srv.URL+"/dav/docs/sub2/"), http.StatusCreated)
	if got := e.propfindNames("alice", "/dav/docs/sub2/"); len(got) != 3 {
		t.Fatalf("copied folder = %v", got)
	}
	e.expect(e.do("alice", "DELETE", "/dav/docs/sub", nil), http.StatusNoContent)
	if _, err := e.vol.Stat(ctx, "/docs/sub"); !os.IsNotExist(err) {
		t.Fatal("DELETE left the folder")
	}
	// LOCK and UNLOCK.
	lock := `<?xml version="1.0"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
	resp := e.do("alice", "LOCK", "/dav/docs/big.bin", []byte(lock), "Timeout", "Second-60")
	e.expect(resp, http.StatusOK)
	token := resp.Header.Get("Lock-Token")
	e.expect(e.do("alice", "PUT", "/dav/docs/big.bin", []byte("x")), http.StatusLocked)
	e.expect(e.do("alice", "UNLOCK", "/dav/docs/big.bin", nil, "Lock-Token", token), http.StatusNoContent)
	e.expect(e.do("alice", "PUT", "/dav/docs/big.bin", []byte("x")), http.StatusCreated)
}

func TestReadOnlyShare(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "/docs/a.txt", []byte("hello"), 0o644)
	if got := e.expect(e.do("bob", "GET", "/dav/docs/a.txt", nil), http.StatusOK); string(got) != "hello" {
		t.Fatalf("GET = %q", got)
	}
	e.expect(e.do("bob", "PROPFIND", "/dav/docs/", nil, "Depth", "1"), http.StatusMultiStatus)
	for _, m := range []string{"PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK"} {
		e.expect(e.do("bob", m, "/dav/docs/a.txt", nil, "Destination", e.srv.URL+"/dav/docs/b.txt"), http.StatusForbidden)
	}
	if got, _ := e.vol.ReadFile(ctx, "/docs/a.txt"); string(got) != "hello" {
		t.Fatal("read-only share was modified")
	}
}

func TestShareIsConfinedToItsFolder(t *testing.T) {
	e := newEnv(t)
	// The client cannot climb out of the share's folder.
	e.expect(e.do("alice", "GET", "/dav/docs/../secret.txt", nil), http.StatusNotFound)
	e.expect(e.do("alice", "GET", "/dav/docs/%2e%2e/secret.txt", nil), http.StatusNotFound)
	// Nor move a file to another share, nor delete or move the share root.
	e.vol.WriteFile(ctx, "/docs/a.txt", []byte("x"), 0o644)
	e.expect(e.do("alice", "MOVE", "/dav/docs/a.txt", nil, "Destination", e.srv.URL+"/dav/pub/a.txt"), http.StatusNotFound)
	e.expect(e.do("alice", "DELETE", "/dav/docs/", nil), http.StatusMethodNotAllowed) // the library reports any delete failure so
	e.expect(e.do("alice", "MOVE", "/dav/docs/", nil, "Destination", e.srv.URL+"/dav/docs/x/"), http.StatusForbidden)
	if _, err := e.vol.Stat(ctx, "/docs/a.txt"); err != nil {
		t.Fatal("file moved across shares")
	}
}

func TestFileSystemDirect(t *testing.T) {
	f, _ := vfstest.New(t)
	vol := vfstest.Volume(t, f, "v")
	vol.MkdirAll(ctx, "share/d", 0o755)
	vol.WriteFile(ctx, "share/f", []byte("data"), 0o644)
	for i := 0; i < 5; i++ {
		vol.WriteFile(ctx, "share/d/"+string(rune('a'+i)), nil, 0o644)
	}
	rw := FileSystem{Grant: adapter.Grant{Volume: vol, Root: "/share", Writable: true}}
	ro := FileSystem{Grant: adapter.Grant{Volume: vol, Root: "/share"}}

	// Read-only refusals happen in the filesystem too, not only in the handler.
	for name, err := range map[string]error{
		"mkdir":  ro.Mkdir(ctx, "x", 0o755),
		"remove": ro.RemoveAll(ctx, "f"),
		"rename": ro.Rename(ctx, "f", "g"),
	} {
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("read-only %s: %v", name, err)
		}
	}
	if _, err := ro.OpenFile(ctx, "f", os.O_RDWR, 0); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("read-only open for write: %v", err)
	}
	if err := rw.Rename(ctx, "f", "/"); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("rename onto the root: %v", err)
	}
	if _, err := rw.OpenFile(ctx, "d", os.O_WRONLY, 0); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("open a folder for writing: %v", err)
	}
	if _, err := rw.Stat(ctx, "missing"); !os.IsNotExist(err) {
		t.Fatalf("Stat missing: %v", err)
	}
	if _, err := rw.OpenFile(ctx, "missing", os.O_RDONLY, 0); !os.IsNotExist(err) {
		t.Fatalf("open missing: %v", err)
	}

	// A folder handle lists in pages and refuses byte I/O.
	d, err := rw.OpenFile(ctx, "d", os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := d.Stat(); !fi.IsDir() {
		t.Fatal("folder Stat")
	}
	if _, err := d.Read(make([]byte, 1)); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("folder Read: %v", err)
	}
	if _, err := d.Write([]byte("x")); !errors.Is(err, vfs.ErrIsDir) {
		t.Fatalf("folder Write: %v", err)
	}
	if n, err := d.Seek(0, io.SeekStart); n != 0 || err != nil {
		t.Fatal("folder Seek")
	}
	page, err := d.Readdir(2)
	if err != nil || len(page) != 2 || page[0].Name() != "a" {
		t.Fatalf("page 1 = %v, %v", page, err)
	}
	rest, err := d.Readdir(0)
	if err != nil || len(rest) != 3 {
		t.Fatalf("rest = %v, %v", rest, err)
	}
	if _, err := d.Readdir(1); err != io.EOF {
		t.Fatalf("past the end: %v", err)
	}
	d.Close()
	// A folder deleted after opening fails to list.
	d, _ = rw.OpenFile(ctx, "d", os.O_RDONLY, 0)
	vol.RemoveAll(ctx, "share/d")
	if _, err := d.Readdir(0); !os.IsNotExist(err) {
		t.Fatalf("listing a deleted folder: %v", err)
	}
	// A file handle is not a folder.
	fh, _ := rw.OpenFile(ctx, "f", os.O_RDONLY, 0)
	if _, err := fh.Readdir(0); !errors.Is(err, vfs.ErrNotDir) {
		t.Fatalf("file Readdir: %v", err)
	}
	fh.Close()
}

func TestShareMetrics(t *testing.T) {
	e := newEnv(t)
	content := bytes.Repeat([]byte("0123456789"), 100)
	e.expect(e.do("alice", "PUT", "/dav/docs/a.bin", content), http.StatusCreated)
	e.expect(e.do("bob", "GET", "/dav/docs/a.bin", nil), http.StatusOK)
	e.expect(e.do("bob", "PUT", "/dav/docs/b.bin", content), http.StatusForbidden)
	e.expect(e.do("bob", "GET", "/dav/docs/missing.txt", nil), http.StatusNotFound)
	// Requests that find no share are not reported: share labels stay the
	// shares that exist.
	e.expect(e.do("carol", "GET", "/dav/docs/a.bin", nil), http.StatusUnauthorized)
	e.expect(e.do("alice", "GET", "/dav/nowhere/a.bin", nil), http.StatusNotFound)

	got := strings.Join(e.obs.Requests(), ", ")
	if want := "docs webdav put ok, docs webdav get ok, docs webdav put denied, docs webdav get not_found"; got != want {
		t.Fatalf("requests = %s\nwant %s", got, want)
	}
	if in, out := e.obs.Bytes("docs webdav in"), e.obs.Bytes("docs webdav out"); in != 1000 || out != 1000 {
		t.Fatalf("bytes in %d, out %d", in, out)
	}
}

// guessed refuses every sign-in, as after many wrong passwords.
type guessed struct{ *adaptertest.Directory }

func (guessed) Authenticate(context.Context, string, string) error {
	return &adapter.TooManyError{Wait: 90*time.Second + time.Millisecond}
}

// TestTooManyWrongPasswords (ADR-0057): a client refused after many wrong
// passwords is told so, with when to try again, not asked for a password.
func TestTooManyWrongPasswords(t *testing.T) {
	srv := httptest.NewServer(&Handler{Dir: guessed{adaptertest.New()}, Prefix: "/dav"})
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("PROPFIND", srv.URL+"/dav/docs/", nil)
	req.SetBasicAuth("alice", "pw-a")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "91" || resp.Header.Get("WWW-Authenticate") != "" ||
		!strings.HasPrefix(string(body), "Too many wrong passwords from here. Try again in 2 minutes.") {
		t.Fatalf("%d, Retry-After %q, %q", resp.StatusCode, resp.Header.Get("Retry-After"), body)
	}
}
