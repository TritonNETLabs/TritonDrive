package webdav

import (
	"net/http"
	"slices"
	"testing"
)

// TestSymlinks: WebDAV has no links, so the share follows them -- never out
// of the share -- and leaves out those that lead nowhere (ADR-0024).
func TestSymlinks(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "docs/dir", 0o755)
	e.vol.WriteFile(ctx, "docs/dir/f.txt", []byte("in the share"), 0o644)
	e.vol.WriteFile(ctx, "public/p.txt", []byte("another share"), 0o644)
	for p, target := range map[string]string{
		"docs/l":        "dir/f.txt",
		"docs/dl":       "dir",
		"docs/up":       "../public/p.txt",
		"docs/abs":      "/docs/dir/f.txt",
		"docs/dangling": "nothing",
		"docs/loop":     "loop",
	} {
		if err := e.vol.Symlink(ctx, target, p); err != nil {
			t.Fatal(err)
		}
	}
	if got := string(e.expect(e.do("bob", "GET", "/dav/docs/l", nil), http.StatusOK)); got != "in the share" {
		t.Fatalf("GET through a link = %q", got)
	}
	if got := string(e.expect(e.do("bob", "GET", "/dav/docs/dl/f.txt", nil), http.StatusOK)); got != "in the share" {
		t.Fatalf("GET through a linked folder = %q", got)
	}
	for _, p := range []string{"/dav/docs/up", "/dav/docs/abs", "/dav/docs/dangling", "/dav/docs/loop"} {
		if resp := e.do("bob", "GET", p, nil); resp.StatusCode == http.StatusOK {
			t.Errorf("GET %s followed a link that leads nowhere", p)
		}
	}
	want := []string{"/dav/docs/", "/dav/docs/dir/", "/dav/docs/dl/", "/dav/docs/l"}
	if got := e.propfindNames("bob", "/dav/docs/"); !slices.Equal(got, want) {
		t.Fatalf("listing = %q, want %q", got, want)
	}
	if got := e.propfindNames("bob", "/dav/docs/dl/"); !slices.Equal(got, []string{"/dav/docs/dl/", "/dav/docs/dl/f.txt"}) {
		t.Fatalf("listing a linked folder = %q", got)
	}

	// Writing through a link writes what it leads to; moving and deleting
	// act on the link.
	e.expect(e.do("alice", "PUT", "/dav/docs/dl/new.txt", []byte("new")), http.StatusCreated)
	if got, err := e.vol.ReadFile(ctx, "docs/dir/new.txt"); err != nil || string(got) != "new" {
		t.Fatalf("PUT through a linked folder: %q, %v", got, err)
	}
	e.expect(e.do("alice", "MOVE", "/dav/docs/l", nil, "Destination", e.srv.URL+"/dav/docs/dir/l2"), http.StatusCreated)
	if got, err := e.vol.Readlink(ctx, "docs/dir/l2"); err != nil || got != "dir/f.txt" {
		t.Fatalf("moved link = %q, %v", got, err)
	}
	e.expect(e.do("alice", "DELETE", "/dav/docs/dl", nil), http.StatusNoContent)
	if _, err := e.vol.Stat(ctx, "docs/dir/f.txt"); err != nil {
		t.Fatalf("deleting a link deleted what it leads to: %v", err)
	}
	if _, err := e.vol.Stat(ctx, "docs/dl"); err == nil {
		t.Fatal("the link is still there")
	}
}

// TestHardLinks: WebDAV knows no hard links; each name is a file, with the
// file's content, and deleting one leaves the others (ADR-0025).
func TestHardLinks(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("one"), 0o644)
	if err := e.vol.Link(ctx, "docs/a.txt", "docs/b.txt"); err != nil {
		t.Fatal(err)
	}
	if got := e.propfindNames("bob", "/dav/docs/"); !slices.Equal(got, []string{"/dav/docs/", "/dav/docs/a.txt", "/dav/docs/b.txt"}) {
		t.Fatalf("listing = %q", got)
	}
	e.expect(e.do("alice", "PUT", "/dav/docs/b.txt", []byte("changed")), http.StatusCreated)
	if got := string(e.expect(e.do("bob", "GET", "/dav/docs/a.txt", nil), http.StatusOK)); got != "changed" {
		t.Fatalf("the other name reads %q", got)
	}
	e.expect(e.do("alice", "DELETE", "/dav/docs/a.txt", nil), http.StatusNoContent)
	if got := string(e.expect(e.do("bob", "GET", "/dav/docs/b.txt", nil), http.StatusOK)); got != "changed" {
		t.Fatalf("after deleting a name: %q", got)
	}
}
