package httpapi

import (
	"context"
	"net/http"
	"testing"
)

// TestLinksInTheFileBrowser: the web app shows symbolic links with their
// targets, follows them inside the volume to list and download, and deletes
// and moves the links themselves (ADR-0024).
func TestLinksInTheFileBrowser(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/d"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/d/a.txt", []byte("hello"), http.StatusCreated, nil)
	ctx := context.Background()
	v, err := e.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	for p, target := range map[string]string{"/l": "d/a.txt", "/dl": "d", "/out": "../x", "/abs": "/d/a.txt", "/gone": "nothing"} {
		if err := v.Symlink(ctx, target, p); err != nil {
			t.Fatal(err)
		}
	}

	var list []entryJSON
	e.call("GET", "/api/files/v?path=/", nil, http.StatusOK, &list)
	got := map[string]entryJSON{}
	for _, x := range list {
		got[x.Name] = x
	}
	if l := got["l"]; l.Link != "d/a.txt" || l.LinkDir || l.LinkBroken || l.Dir || l.Size != 7 {
		t.Fatalf("link to a file = %+v", l)
	}
	if l := got["dl"]; l.Link != "d" || !l.LinkDir || l.LinkBroken || l.Dir {
		t.Fatalf("link to a folder = %+v", l)
	}
	for _, name := range []string{"out", "abs", "gone"} {
		if l := got[name]; !l.LinkBroken || l.LinkDir {
			t.Fatalf("%s = %+v", name, l)
		}
	}
	if d := got["d"]; d.Link != "" || d.LinkBroken {
		t.Fatalf("a folder = %+v", d)
	}

	// Through links: listing, downloading, uploading.
	e.call("GET", "/api/files/v?path=/dl", nil, http.StatusOK, &list)
	if len(list) != 1 || list[0].Name != "a.txt" {
		t.Fatalf("listing through a link = %+v", list)
	}
	var body []byte
	resp := e.call("GET", "/api/files/v/content?path=/l", nil, http.StatusOK, &body)
	if string(body) != "hello" || resp.Header.Get("Content-Disposition") != "attachment; filename*=UTF-8''l" {
		t.Fatalf("download through a link: %q, %s", body, resp.Header.Get("Content-Disposition"))
	}
	e.call("GET", "/api/files/v/content?path=/out", nil, http.StatusNotFound, nil)
	e.call("GET", "/api/files/v?path=/out", nil, http.StatusNotFound, nil)
	e.call("PUT", "/api/files/v/content?path=/dl/b.txt", []byte("b"), http.StatusCreated, nil)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/dl/sub"}, http.StatusNoContent, nil)
	if _, err := v.Stat(ctx, "d/b.txt"); err != nil {
		t.Fatalf("upload through a link: %v", err)
	}
	if e, err := v.Stat(ctx, "d/sub"); err != nil || !e.IsDir {
		t.Fatalf("folder through a link: %v", err)
	}

	// The links themselves move and go.
	e.call("POST", "/api/files/v/move", map[string]string{"from": "/l", "to": "/dl/l2"}, http.StatusNoContent, nil)
	if got, err := v.Readlink(ctx, "d/l2"); err != nil || got != "d/a.txt" {
		t.Fatalf("moved link = %q, %v", got, err)
	}
	e.call("DELETE", "/api/files/v?path=/dl", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/files/v?path=/out", nil, http.StatusNoContent, nil)
	if _, err := v.Stat(ctx, "d/a.txt"); err != nil {
		t.Fatalf("deleting a link deleted what it leads to: %v", err)
	}
	e.call("GET", "/api/files/v?path=/", nil, http.StatusOK, &list)
	if len(list) != 3 { // abs, d, gone
		t.Fatalf("after deleting links: %+v", list)
	}
}

// TestHardLinksInTheFileBrowser: a file with several names says how many,
// and deleting one name leaves the file (ADR-0025).
func TestHardLinksInTheFileBrowser(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("hello"), http.StatusCreated, nil)
	ctx := context.Background()
	v, err := e.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Link(ctx, "a.txt", "b.txt"); err != nil {
		t.Fatal(err)
	}
	var list []entryJSON
	e.call("GET", "/api/files/v?path=/", nil, http.StatusOK, &list)
	if len(list) != 2 || list[0].Names != 2 || list[1].Names != 2 || list[0].Size != 5 {
		t.Fatalf("listing = %+v", list)
	}
	// The deleted name waits in the trash (ADR-0060) until it is emptied.
	e.call("DELETE", "/api/files/v?path=/a.txt", nil, http.StatusNoContent, nil)
	var after []entryJSON
	e.call("GET", "/api/files/v?path=/", nil, http.StatusOK, &after)
	if len(after) != 1 || after[0].Name != "b.txt" || after[0].Names != 2 {
		t.Fatalf("after deleting a name: %+v", after)
	}
	var emptied struct{ Deleted, Left int }
	e.call("DELETE", "/api/files/v/trash", nil, http.StatusOK, &emptied)
	if emptied.Deleted != 1 {
		t.Errorf("emptied = %+v", emptied)
	}
	var emptiedList []entryJSON
	e.call("GET", "/api/files/v?path=/", nil, http.StatusOK, &emptiedList)
	if len(emptiedList) != 1 || emptiedList[0].Name != "b.txt" || emptiedList[0].Names != 0 {
		t.Fatalf("after emptying the trash: %+v", emptiedList)
	}
	var body []byte
	e.call("GET", "/api/files/v/content?path=/b.txt", nil, http.StatusOK, &body)
	if string(body) != "hello" {
		t.Fatalf("the other name reads %q", body)
	}
}
