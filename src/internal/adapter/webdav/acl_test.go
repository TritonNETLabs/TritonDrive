package webdav

import (
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// TestACLs: over WebDAV the ACLs decide what each user may do (ADR-0026);
// what they make is theirs.
func TestACLs(t *testing.T) {
	e := newEnv(t)
	e.dir.Revoke("alice")
	e.dir.Revoke("bob")
	e.dir.Grant("alice", adapter.Grant{Share: "docs", Volume: e.vol, Root: "/docs", Writable: true, Actor: vfs.Actor{User: 100001}})
	e.dir.Grant("bob", adapter.Grant{Share: "docs", Volume: e.vol, Root: "/docs", Writable: true, Actor: vfs.Actor{User: 100002}})
	if err := e.vol.SetACL(vfs.WithActor(ctx, vfs.System), "docs", &acl.ACL{Entries: []acl.Entry{
		{Kind: acl.User, ID: 100001, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit},
		{Kind: acl.User, ID: 100002, Mask: acl.ReadExecute, Flags: acl.FileInherit | acl.DirInherit},
	}}); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("alice", "PUT", "/dav/docs/a.txt", []byte("alice's")), http.StatusCreated)
	if st, _ := e.vol.Stat(ctx, "docs/a.txt"); st.Owner != 100001 || !st.HasACL {
		t.Errorf("a.txt = %+v", st)
	}
	if b := e.expect(e.do("bob", "GET", "/dav/docs/a.txt", nil), http.StatusOK); string(b) != "alice's" {
		t.Errorf("bob reads %q", b)
	}
	if names := e.propfindNames("bob", "/dav/docs/"); len(names) < 2 {
		t.Errorf("bob lists %v", names)
	}
	for name, try := range map[string]*http.Response{
		"writes":  e.do("bob", "PUT", "/dav/docs/a.txt", []byte("bob's")),
		"makes":   e.do("bob", "PUT", "/dav/docs/b.txt", []byte("bob's")),
		"deletes": e.do("bob", "DELETE", "/dav/docs/a.txt", nil),
		"moves":   e.do("bob", "MOVE", "/dav/docs/a.txt", nil, "Destination", e.srv.URL+"/dav/docs/c.txt"),
		"mkcol":   e.do("bob", "MKCOL", "/dav/docs/sub", nil),
	} {
		// x/net/webdav answers refusals its own way: a PUT it could not
		// open with 404, a DELETE or MKCOL with 405.
		if c := try.StatusCode; c != http.StatusForbidden && c != http.StatusNotFound && c != http.StatusMethodNotAllowed {
			t.Errorf("bob %s: %s", name, try.Status)
		}
		try.Body.Close()
	}
	if b, _ := e.vol.ReadFile(vfs.WithActor(ctx, vfs.System), "docs/a.txt"); string(b) != "alice's" {
		t.Errorf("a.txt = %q", b)
	}
}
