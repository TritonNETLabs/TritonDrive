package webdav

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// TestSnapshotsOverWebDAV: a share's snapshots in its hidden folder,
// read-only, and a file copied out of one to restore it (ADR-0029).
func TestSnapshotsOverWebDAV(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("before"), 0o644)
	s, err := e.fs.TakeSnapshot(ctx, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	e.vol.WriteFile(ctx, "docs/a.txt", []byte("after"), 0o644)
	dir := "/dav/docs/" + adapter.SnapshotDir + "/"
	snap := dir + adapter.SnapshotName(s) + "/"

	// Hidden from the share's listing, found by its path.
	if names := e.propfindNames("alice", "/dav/docs/"); slices.ContainsFunc(names, func(n string) bool { return strings.Contains(n, adapter.SnapshotDir) }) {
		t.Fatalf("the share lists its snapshots folder: %q", names)
	}
	if names := e.propfindNames("bob", dir); !slices.Equal(names, []string{dir, snap}) {
		t.Fatalf("the snapshots folder lists %q", names)
	}
	if names := e.propfindNames("bob", snap); !slices.Contains(names, snap+"a.txt") {
		t.Fatalf("the snapshot lists %q", names)
	}
	get := func(user, p string) string {
		t.Helper()
		resp := e.do(user, "GET", p, nil)
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %s", p, resp.StatusCode, b)
		}
		return string(b)
	}
	if got := get("bob", snap+"a.txt"); got != "before" {
		t.Fatalf("the snapshot's a.txt = %q", got)
	}
	if got := get("alice", "/dav/docs/a.txt"); got != "after" {
		t.Fatalf("the live a.txt = %q", got)
	}

	// Read-only, even for a writer.
	dest := func(p string) []string { return []string{"Destination", e.srv.URL + p, "Overwrite", "T"} }
	for _, c := range []struct {
		method, path string
		hdr          []string
	}{
		{"PUT", snap + "a.txt", nil},
		{"PUT", snap + "new.txt", nil},
		{"DELETE", snap + "a.txt", nil},
		{"DELETE", dir, nil},
		{"MKCOL", snap + "d", nil},
		{"MKCOL", dir + "d", nil},
		{"PROPPATCH", snap + "a.txt", nil},
		{"LOCK", snap + "a.txt", nil},
		{"MOVE", snap + "a.txt", dest("/dav/docs/b.txt")},
		{"COPY", "/dav/docs/a.txt", dest(snap + "b.txt")},
		{"MOVE", "/dav/docs/a.txt", dest(dir + "a.txt")},
	} {
		e.expect(e.do("alice", c.method, c.path, []byte("x"), c.hdr...), http.StatusForbidden)
	}
	if got := get("alice", snap+"a.txt"); got != "before" {
		t.Fatalf("the snapshot's a.txt after the refusals = %q", got)
	}

	// Restoring: a file copied out of the snapshot.
	e.expect(e.do("alice", "COPY", snap+"a.txt", nil, dest("/dav/docs/a.txt")...), http.StatusNoContent)
	if got := get("alice", "/dav/docs/a.txt"); got != "before" {
		t.Fatalf("a.txt after the copy back = %q", got)
	}

	// Snapshots that are not there.
	e.expect(e.do("alice", "GET", dir+"@GMT-2000.01.01-00.00.00/a.txt", nil), http.StatusNotFound)
	if err := e.fs.DeleteSnapshot(ctx, "main", s.ID); err != nil {
		t.Fatal(err)
	}
	e.expect(e.do("alice", "GET", snap+"a.txt", nil), http.StatusNotFound)
	if names := e.propfindNames("alice", dir); !slices.Equal(names, []string{dir}) {
		t.Fatalf("the snapshots folder after the deletion lists %q", names)
	}
}
