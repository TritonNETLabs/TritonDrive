package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// volumeEnv is an administrator's env with a volume v.
func volumeEnv(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	return e
}

func (e *env) trash(base string) []trashJSON {
	e.t.Helper()
	var items []trashJSON
	e.call("GET", base+"/trash", nil, http.StatusOK, &items)
	return items
}

// TestTrashRoutes: the web app's deletes go to the trash, which an
// administrator lists, restores from, and deletes from for good.
func TestTrashRoutes(t *testing.T) {
	e := volumeEnv(t)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/docs/old"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/report.pdf", []byte("report"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/old/notes.txt", []byte("notes"), http.StatusCreated, nil)
	if items := e.trash("/api/files/v"); len(items) != 0 {
		t.Fatalf("a new volume's trash = %+v", items)
	}
	e.call("DELETE", "/api/files/v?path=/docs/report.pdf", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/files/v?path=/docs/old", nil, http.StatusNoContent, nil)
	if got := e.names("/api/files/v?path=/docs"); len(got) != 0 {
		t.Errorf("docs lists %v", got)
	}
	items := e.trash("/api/files/v")
	if len(items) != 2 {
		t.Fatalf("trash = %+v", items)
	}
	var file, folder trashJSON
	for _, it := range items {
		if it.Dir {
			folder = it
		} else {
			file = it
		}
	}
	if file.Path != "/docs/report.pdf" || file.Size != 6 || file.By != "admin" || folder.Path != "/docs/old" || folder.Size != 5 {
		t.Errorf("trash = %+v", items)
	}

	var to map[string]string
	e.call("POST", "/api/files/v/trash/"+file.ID+"/restore", nil, http.StatusOK, &to)
	if to["path"] != "/docs/report.pdf" {
		t.Errorf("restored to %v", to)
	}
	var body []byte
	e.call("GET", "/api/files/v/content?path=/docs/report.pdf", nil, http.StatusOK, &body)
	if string(body) != "report" {
		t.Errorf("restored content = %q", body)
	}
	e.call("POST", "/api/files/v/trash/"+file.ID+"/restore", nil, http.StatusNotFound, nil)
	e.call("DELETE", "/api/files/v/trash/"+folder.ID, nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/files/v/trash/"+folder.ID, nil, http.StatusNotFound, nil)
	e.call("DELETE", "/api/files/v/trash/..%2Fdocs", nil, http.StatusNotFound, nil)

	e.call("DELETE", "/api/files/v?path=/docs", nil, http.StatusNoContent, nil)
	var emptied struct{ Deleted, Left int }
	e.call("DELETE", "/api/files/v/trash", nil, http.StatusOK, &emptied)
	if emptied.Deleted != 1 || emptied.Left != 0 || len(e.trash("/api/files/v")) != 0 {
		t.Errorf("emptied = %+v", emptied)
	}

	// A snapshot's view has none.
	var snap snapshotJSON
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{"name": "s"}, http.StatusCreated, &snap)
	e.call("GET", fmt.Sprintf("/api/files/v/trash?snapshot=%d", snap.ID), nil, http.StatusForbidden, nil)
	e.call("DELETE", fmt.Sprintf("/api/files/v?path=/x&snapshot=%d", snap.ID), nil, http.StatusNotFound, nil)
}

// TestUploadAsks: an upload where a file is fails, replaces it -- which
// goes to the trash -- or goes beside it, as asked; a folder stops it.
func TestUploadAsks(t *testing.T) {
	e := volumeEnv(t)
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("old"), http.StatusCreated, nil)
	var p problem
	e.call("PUT", "/api/files/v/content?path=/a.txt&exists=fail", []byte("new"), http.StatusConflict, &p)
	if p.Code != "exists" || p.Error != `A file named "a.txt" is already there.` {
		t.Errorf("fail = %+v", p)
	}
	var placed struct {
		entryJSON
		Path string `json:"path"`
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt&exists=keep", []byte("new"), http.StatusCreated, &placed)
	if placed.Path != "/a (2).txt" || placed.Name != "a (2).txt" || placed.Size != 3 {
		t.Errorf("keep both = %+v", placed)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt&exists=replace", []byte("newer"), http.StatusCreated, &placed)
	var body []byte
	e.call("GET", "/api/files/v/content?path=/a.txt", nil, http.StatusOK, &body)
	if placed.Path != "/a.txt" || string(body) != "newer" {
		t.Errorf("replace = %+v, %q", placed, body)
	}
	if items := e.trash("/api/files/v"); len(items) != 1 || items[0].Path != "/a.txt" || items[0].Size != 3 {
		t.Errorf("trash = %+v; want the replaced file", items)
	}
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/dir"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/dir&exists=replace", []byte("x"), http.StatusConflict, &p)
	if p.Code != "folder_exists" {
		t.Errorf("over a folder = %+v", p)
	}
	e.call("PUT", "/api/files/v/content?path=/b.txt&exists=maybe", []byte("x"), http.StatusBadRequest, nil)
	e.call("PUT", "/api/files/v/content?path=/", []byte("x"), http.StatusBadRequest, nil)
}

// TestUploadInPiecesRoutes: a big file goes up in pieces, each at the
// offset the node has, and shows once it is finished.
func TestUploadInPiecesRoutes(t *testing.T) {
	e := volumeEnv(t)
	var u uploadJSON
	e.call("POST", "/api/files/v/uploads", map[string]any{"path": "/big.bin", "size": 10}, http.StatusCreated, &u)
	if u.ID == "" || u.Path != "/big.bin" || u.Size != 10 || u.Have != 0 {
		t.Fatalf("started = %+v", u)
	}
	base := "/api/files/v/uploads/" + u.ID
	e.call("PUT", base+"?offset=0", []byte("hello"), http.StatusOK, &u)
	if u.Have != 5 {
		t.Errorf("after a piece = %+v", u)
	}
	var p problem
	e.call("PUT", base+"?offset=2", []byte("llo"), http.StatusConflict, &p)
	if p.Code != "offset" {
		t.Errorf("a piece not where the upload is = %+v", p)
	}
	e.call("POST", base+"/finish", map[string]string{}, http.StatusConflict, &p)
	if p.Code != "incomplete" {
		t.Errorf("finish early = %+v", p)
	}
	e.call("GET", base, nil, http.StatusOK, &u)
	if u.Have != 5 {
		t.Errorf("status = %+v", u)
	}
	if got := e.names("/api/files/v?path=/"); len(got) != 0 {
		t.Errorf("the volume lists %v while uploading", got)
	}
	e.call("PUT", base+"?offset=5", []byte("world"), http.StatusOK, nil)
	var placed struct {
		entryJSON
		Path string `json:"path"`
	}
	e.call("POST", base+"/finish", map[string]string{}, http.StatusCreated, &placed)
	if placed.Path != "/big.bin" || placed.Size != 10 {
		t.Errorf("finished = %+v", placed)
	}
	e.call("GET", base, nil, http.StatusNotFound, nil)

	// Asked before a byte is sent; and cancelled.
	e.call("POST", "/api/files/v/uploads", map[string]any{"path": "/big.bin", "size": 3}, http.StatusConflict, &p)
	if p.Code != "exists" {
		t.Errorf("start over a file = %+v", p)
	}
	e.call("POST", "/api/files/v/uploads", map[string]any{"path": "/big.bin", "size": 3, "exists": "keep"}, http.StatusCreated, &u)
	e.call("DELETE", "/api/files/v/uploads/"+u.ID, nil, http.StatusNoContent, nil)
	e.call("GET", "/api/files/v/uploads/"+u.ID, nil, http.StatusNotFound, nil)
	e.call("POST", "/api/files/v/uploads", map[string]any{"path": "/missing/x", "size": 3}, http.StatusNotFound, nil)
}

// TestShareTrashAndUploads: a share's user sees, in its trash, what was
// deleted from inside its folder, and restores it where they may write;
// their uploads are theirs alone.
func TestShareTrashAndUploads(t *testing.T) {
	e := volumeEnv(t)
	for _, u := range []string{"bob", "carol"} {
		e.call("POST", "/api/users", map[string]any{"name": u, "password": u + " password"}, http.StatusCreated, nil)
	}
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/photos"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/photos/a.txt", []byte("beach"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/outside.txt", []byte("not shared"), http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "photos", "volume": "v", "path": "/photos",
		"access": []map[string]any{{"user": "bob", "writable": true}, {"user": "carol", "writable": false}}}, http.StatusCreated, nil)
	e.call("DELETE", "/api/files/v?path=/photos/a.txt", nil, http.StatusNoContent, nil)
	e.call("DELETE", "/api/files/v?path=/outside.txt", nil, http.StatusNoContent, nil)

	bob := e.as("bob", "bob password")
	bob.call("PUT", "/api/me/files/photos/content?path=/mine.txt", []byte("bob's"), http.StatusCreated, nil)
	bob.call("DELETE", "/api/me/files/photos?path=/mine.txt", nil, http.StatusNoContent, nil)
	items := bob.trash("/api/me/files/photos")
	if len(items) != 2 || items[0].Path != "/mine.txt" || items[0].By != "bob" || items[1].Path != "/a.txt" || items[1].By != "" {
		t.Fatalf("bob's trash = %+v; want his file, then the administrator's without their name", items)
	}
	all := e.trash("/api/files/v")
	var outside string
	for _, it := range all {
		if it.Path == "/outside.txt" {
			outside = it.ID
		}
	}
	bob.call("POST", "/api/me/files/photos/trash/"+outside+"/restore", nil, http.StatusNotFound, nil)
	bob.call("DELETE", "/api/me/files/photos/trash/"+outside, nil, http.StatusNotFound, nil)

	carol := e.as("carol", "carol password")
	if got := carol.trash("/api/me/files/photos"); len(got) != 2 {
		t.Errorf("carol's trash = %+v", got)
	}
	carol.call("POST", "/api/me/files/photos/trash/"+items[1].ID+"/restore", nil, http.StatusForbidden, nil)
	carol.call("DELETE", "/api/me/files/photos/trash", nil, http.StatusForbidden, nil)
	var to map[string]string
	bob.call("POST", "/api/me/files/photos/trash/"+items[1].ID+"/restore", nil, http.StatusOK, &to)
	if to["path"] != "/a.txt" {
		t.Errorf("bob restored to %v", to)
	}
	var emptied struct{ Deleted, Left int }
	bob.call("DELETE", "/api/me/files/photos/trash", nil, http.StatusOK, &emptied)
	if emptied.Deleted != 1 || len(e.trash("/api/files/v")) != 1 {
		t.Errorf("bob emptied %+v; the administrator's trash = %+v", emptied, e.trash("/api/files/v"))
	}

	// Uploads: only who started one sees it.
	var u uploadJSON
	bob.call("POST", "/api/me/files/photos/uploads", map[string]any{"path": "/big.bin", "size": 3}, http.StatusCreated, &u)
	if u.Path != "/big.bin" {
		t.Errorf("bob's upload = %+v", u)
	}
	carol.call("GET", "/api/me/files/photos/uploads/"+u.ID, nil, http.StatusNotFound, nil)
	carol.call("POST", "/api/me/files/photos/uploads", map[string]any{"path": "/c.bin", "size": 3}, http.StatusForbidden, nil)
	e.call("GET", "/api/files/v/uploads/"+u.ID, nil, http.StatusNotFound, nil)
	bob.call("PUT", "/api/me/files/photos/uploads/"+u.ID+"?offset=0", []byte("abc"), http.StatusOK, nil)
	var placed struct {
		Path string `json:"path"`
	}
	bob.call("POST", "/api/me/files/photos/uploads/"+u.ID+"/finish", map[string]string{"exists": "fail"}, http.StatusCreated, &placed)
	if placed.Path != "/big.bin" {
		t.Errorf("bob's finished upload = %+v", placed)
	}
}

// TestSearchRoute: names with every word, in any case, below a folder,
// each with its folder as the user sees it.
func TestSearchRoute(t *testing.T) {
	e := volumeEnv(t)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/work/plans"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/work/Budget%202026.xlsx", []byte("x"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/work/plans/budget-old.xlsx", []byte("x"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/budget.txt", []byte("x"), http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "work", "volume": "v", "path": "/work",
		"access": []map[string]any{{"user": "bob", "writable": false}}}, http.StatusCreated, nil)

	type found struct {
		Results []struct {
			Name   string `json:"name"`
			Folder string `json:"folder"`
		} `json:"results"`
		More bool `json:"more"`
	}
	flat := func(f found) []string {
		var out []string
		for _, r := range f.Results {
			out = append(out, r.Folder+" "+r.Name)
		}
		return out
	}
	var f found
	e.call("GET", "/api/files/v/search?path=/&q=BUDGET+xlsx", nil, http.StatusOK, &f)
	if got := flat(f); !slices.Equal(got, []string{"/work Budget 2026.xlsx", "/work/plans budget-old.xlsx"}) || f.More {
		t.Errorf("found %v, more %v", got, f.More)
	}
	bob := e.as("bob", "bob password")
	bob.call("GET", "/api/me/files/work/search?path=/&q=budget", nil, http.StatusOK, &f)
	if got := flat(f); !slices.Equal(got, []string{"/ Budget 2026.xlsx", "/plans budget-old.xlsx"}) {
		t.Errorf("bob found %v", got)
	}
	e.call("GET", "/api/files/v/search?path=/&q=+", nil, http.StatusBadRequest, nil)
}

// unzip reads a zip's entries: their names, and the files' contents.
func unzip(t *testing.T, b []byte) map[string]string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	out := map[string]string{}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			t.Errorf("%s is compressed", f.Name)
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = string(b)
	}
	return out
}

// TestZipRoute: a folder, or entries of it, download as one zip; links
// are left out, and what the user may not read is listed.
func TestZipRoute(t *testing.T) {
	e := volumeEnv(t)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/photos/empty"}, http.StatusNoContent, nil)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/photos/kept"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/photos/a.txt", []byte("beach"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/photos/kept/k.txt", []byte("kept"), http.StatusCreated, nil)
	v, err := e.s.Volume(context.Background(), "v")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Symlink(context.Background(), "a.txt", "/photos/link"); err != nil {
		t.Fatal(err)
	}
	var body []byte
	resp := e.call("GET", "/api/files/v/zip?path=/photos", nil, http.StatusOK, &body)
	if ct, cd := resp.Header.Get("Content-Type"), resp.Header.Get("Content-Disposition"); ct != "application/zip" || cd != "attachment; filename*=UTF-8''photos.zip" {
		t.Errorf("headers %q, %q", ct, cd)
	}
	got := unzip(t, body)
	want := map[string]string{"a.txt": "beach", "empty/": "", "kept/": "", "kept/k.txt": "kept"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("zip = %v; want %v", got, want)
	}
	resp = e.call("GET", "/api/files/v/zip?path=/photos&name=kept", nil, http.StatusOK, &body)
	if got := unzip(t, body); len(got) != 2 || got["kept/k.txt"] != "kept" || !strings.Contains(resp.Header.Get("Content-Disposition"), "kept.zip") {
		t.Errorf("zip of kept = %v", got)
	}
	e.call("GET", "/api/files/v/zip?path=/photos&name=../x", nil, http.StatusBadRequest, nil)
	e.call("GET", "/api/files/v/zip?path=/photos/a.txt", nil, http.StatusBadRequest, nil)

	// A share's user: what they may not read is listed, not included.
	e.call("PUT", "/api/files/v/permissions?path=/photos/kept", map[string]any{
		"acl":           map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "owner", "rights": 0x1f01ff, "files": true, "folders": true}}},
		"replace_below": true,
	}, http.StatusNoContent, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "photos", "volume": "v", "path": "/photos",
		"access": []map[string]any{{"user": "bob", "writable": false}}}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	resp = bob.call("GET", "/api/me/files/photos/zip?path=/", nil, http.StatusOK, &body)
	got = unzip(t, body)
	if got["a.txt"] != "beach" || !strings.Contains(got["NOT INCLUDED.txt"], "kept/ -- you may not read it") || got["kept/k.txt"] != "" {
		t.Errorf("bob's zip = %v", got)
	}
	if !strings.Contains(resp.Header.Get("Content-Disposition"), "photos.zip") {
		t.Errorf("bob's zip is named %q", resp.Header.Get("Content-Disposition"))
	}

	// A snapshot's view zips too.
	var snap snapshotJSON
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{"name": "s"}, http.StatusCreated, &snap)
	e.call("DELETE", "/api/files/v?path=/photos/a.txt", nil, http.StatusNoContent, nil)
	e.call("GET", fmt.Sprintf("/api/files/v/zip?path=/photos&name=a.txt&snapshot=%d", snap.ID), nil, http.StatusOK, &body)
	if got := unzip(t, body); got["a.txt"] != "beach" {
		t.Errorf("zip from the snapshot = %v", got)
	}
}

// TestPreview: a preview serves pictures, PDFs, sound and video as what
// they are, and everything else as plain text, never sniffed.
func TestPreview(t *testing.T) {
	e := volumeEnv(t)
	for _, n := range []string{"a.png", "a.pdf", "a.html", "a.svg", "a.txt"} {
		e.call("PUT", "/api/files/v/content?path=/"+n, []byte("<script>alert(1)</script>"), http.StatusCreated, nil)
	}
	for _, c := range []struct{ name, ct string }{
		{"a.png", "image/png"},
		{"a.pdf", "application/pdf"},
		{"a.html", "text/plain; charset=utf-8"},
		{"a.svg", "text/plain; charset=utf-8"},
		{"a.txt", "text/plain; charset=utf-8"},
	} {
		resp := e.call("GET", "/api/files/v/content?inline=1&path=/"+c.name, nil, http.StatusOK, nil)
		h := resp.Header
		if h.Get("Content-Type") != c.ct || !strings.HasPrefix(h.Get("Content-Disposition"), "inline;") || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %q, %q, %q", c.name, h.Get("Content-Type"), h.Get("Content-Disposition"), h.Get("X-Content-Type-Options"))
		}
		if sandboxed := strings.Contains(h.Get("Content-Security-Policy"), "sandbox"); sandboxed == (c.name == "a.pdf") {
			t.Errorf("%s: Content-Security-Policy %q", c.name, h.Get("Content-Security-Policy"))
		}
	}
	resp := e.call("GET", "/api/files/v/content?path=/a.html", nil, http.StatusOK, nil)
	if resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") {
		t.Errorf("a download: %v", resp.Header)
	}
}
