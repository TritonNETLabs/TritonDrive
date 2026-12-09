package httpapi

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// visitor is someone with a link's address and no account.
func (e *env) visitor() *env {
	jar, _ := cookiejar.New(nil)
	return &env{t: e.t, srv: e.srv, s: e.s, c: &http.Client{Jar: jar, CheckRedirect: e.c.CheckRedirect}}
}

// linkCode is the code in a link's address.
func linkCode(t *testing.T, l server.Link) string {
	t.Helper()
	m := regexp.MustCompile(`^https://nas\.example\.com/l/([A-Za-z0-9_-]{22})$`).FindStringSubmatch(l.URL)
	if m == nil {
		t.Fatalf("the link's address is %q", l.URL)
	}
	return m[1]
}

func (e *env) failsWith(method, path string, body any, status int, code string) {
	e.t.Helper()
	var p problem
	e.call(method, path, body, status, &p)
	if p.Code != code {
		e.t.Errorf("%s %s: %+v; want %s", method, path, p, code)
	}
}

// TestPublicLinkRoutes (ADR-0061): people make links in shares that allow
// them once an administrator turns links on; anyone with the address
// opens them -- a file, or a folder behind a password -- and nothing else.
func TestPublicLinkRoutes(t *testing.T) {
	e := volumeEnv(t)
	var pic bytes.Buffer
	png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 300, 100)))
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/docs/photos"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/report.pdf", []byte("the report"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/photos/a.png", pic.Bytes(), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/photos/b.txt", []byte("bravo"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/secret.txt", []byte("secret"), http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "docs", "volume": "v", "path": "/docs", "links": true,
		"access": []map[string]any{{"user": "bob", "writable": false}}}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	report := map[string]any{"share": "docs", "path": "/report.pdf"}

	// Off until an administrator turns them on.
	bob.failsWith("POST", "/api/me/links", report, http.StatusConflict, "conflict")
	var setting map[string]bool
	e.call("PUT", "/api/settings/links", map[string]bool{"on": true}, http.StatusOK, nil)
	e.call("GET", "/api/settings/links", nil, http.StatusOK, &setting)
	if !setting["on"] {
		t.Fatalf("the setting = %v", setting)
	}
	bob.call("GET", "/api/settings/links", nil, http.StatusForbidden, nil)
	var shares []server.Share
	bob.call("GET", "/api/me/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || !shares[0].Links {
		t.Errorf("bob's shares = %+v", shares)
	}

	// A file's link.
	var l server.Link
	bob.call("POST", "/api/me/links", report, http.StatusCreated, &l)
	code := linkCode(t, l)
	anyone := e.visitor()
	var info linkJSON
	anyone.call("GET", "/api/l/"+code, nil, http.StatusOK, &info)
	if info.Name != "report.pdf" || info.Dir || info.Entry.Size != 10 || info.Entry.Owner != "" {
		t.Errorf("the link opens %+v", info)
	}
	var body []byte
	resp := anyone.call("GET", "/api/l/"+code+"/content", nil, http.StatusOK, &body)
	if string(body) != "the report" || resp.Header.Get("Content-Disposition") == "" {
		t.Errorf("the download: %q, %v", body, resp.Header)
	}
	anyone.call("GET", "/api/l/"+code+"/content?inline=1", nil, http.StatusOK, nil)
	anyone.failsWith("GET", "/api/l/"+code+"/content?path=/photos/b.txt", nil, http.StatusNotFound, "not_found")
	anyone.failsWith("GET", "/api/l/"+code+"/files", nil, http.StatusBadRequest, "invalid")
	anyone.failsWith("GET", "/api/l/"+code+"/zip", nil, http.StatusBadRequest, "invalid")
	anyone.failsWith("GET", "/api/l/nope/content", nil, http.StatusNotFound, "link_gone")
	var mine []server.Link
	bob.call("GET", "/api/me/links", nil, http.StatusOK, &mine)
	if len(mine) != 1 || mine[0].Downloads != 1 || mine[0].LastUsed.IsZero() || mine[0].Path != "/report.pdf" {
		t.Errorf("bob's links after one download and one preview: %+v", mine)
	}

	// A folder's, with a password.
	var f server.Link
	bob.call("POST", "/api/me/links", map[string]any{"share": "docs", "path": "/photos", "password": "link password", "never": true}, http.StatusCreated, &f)
	fcode := linkCode(t, f)
	base := "/api/l/" + fcode
	anyone.failsWith("GET", base, nil, http.StatusUnauthorized, "link_password")
	anyone.failsWith("GET", base+"/content?path=/b.txt", nil, http.StatusUnauthorized, "link_password")
	anyone.failsWith("POST", base+"/password", map[string]string{"password": "wrong"}, http.StatusUnauthorized, "link_wrong")
	anyone.call("POST", base+"/password", map[string]string{"password": "link password"}, http.StatusNoContent, nil)
	anyone.call("GET", base, nil, http.StatusOK, &info)
	if info.Name != "photos" || !info.Dir {
		t.Errorf("the folder's link opens %+v", info)
	}
	if got := anyone.names(base + "/files"); !slices.Equal(got, []string{"a.png", "b.txt"}) {
		t.Errorf("the folder lists %v", got)
	}
	if got := anyone.names(base + "/files?path=/../.."); !slices.Equal(got, []string{"a.png", "b.txt"}) {
		t.Errorf("above the folder lists %v", got)
	}
	anyone.call("GET", base+"/content?path=/b.txt", nil, http.StatusOK, &body)
	anyone.failsWith("GET", base+"/content?path=/../report.pdf", nil, http.StatusNotFound, "not_found")
	resp = anyone.call("GET", base+"/zip", nil, http.StatusOK, nil)
	if resp.Header.Get("Content-Type") != "application/zip" || resp.Header.Get("Content-Disposition") != "attachment; filename*=UTF-8''photos.zip" {
		t.Errorf("the zip's headers: %v", resp.Header)
	}
	anyone.call("GET", base+"/thumbnail?path=/a.png", nil, http.StatusOK, nil)
	e.visitor().failsWith("GET", base+"/files", nil, http.StatusUnauthorized, "link_password")
	// Nothing changes through a link.
	anyone.call("PUT", base+"/content?path=/new.txt", []byte("x"), http.StatusNotFound, nil)

	// Changing and removing.
	id := strconv.FormatInt(f.ID, 10)
	bob.call("PATCH", "/api/me/links/"+id, map[string]any{"expires": "2001-01-01T00:00:00Z"}, http.StatusBadRequest, nil)
	bob.call("PATCH", "/api/me/links/"+id, map[string]any{"path": "/other"}, http.StatusBadRequest, nil)
	bob.call("PATCH", "/api/me/links/"+id, map[string]any{"password": ""}, http.StatusOK, &f)
	if f.Password {
		t.Errorf("the changed link: %+v", f)
	}
	e.visitor().call("GET", base, nil, http.StatusOK, nil)
	bob.call("GET", "/api/links", nil, http.StatusForbidden, nil)
	bob.failsWith("POST", "/api/me/links", map[string]any{"volume": "v", "path": "/secret.txt"}, http.StatusForbidden, "denied")
	var al server.Link
	e.call("POST", "/api/me/links", map[string]any{"volume": "v", "path": "/secret.txt"}, http.StatusCreated, &al)
	e.visitor().call("GET", "/api/l/"+linkCode(t, al)+"/content", nil, http.StatusOK, &body)
	if string(body) != "secret" {
		t.Errorf("the administrator's link reads %q", body)
	}
	var all []server.Link
	e.call("GET", "/api/links", nil, http.StatusOK, &all)
	if len(all) != 3 || all[0].URL != "" || all[2].URL == "" {
		t.Errorf("everyone's links: %+v", all)
	}
	e.call("DELETE", "/api/links/"+strconv.FormatInt(l.ID, 10), nil, http.StatusNoContent, nil)
	anyone.failsWith("GET", "/api/l/"+code, nil, http.StatusNotFound, "link_gone")
	bob.call("DELETE", "/api/me/links/"+strconv.FormatInt(al.ID, 10), nil, http.StatusNotFound, nil)
	bob.call("DELETE", "/api/me/links/"+id, nil, http.StatusNoContent, nil)

	// Off, every link stops.
	e.call("PUT", "/api/settings/links", map[string]bool{"on": false}, http.StatusOK, nil)
	anyone.failsWith("GET", "/api/l/"+linkCode(t, al), nil, http.StatusNotFound, "link_gone")
	bob.call("GET", "/api/me/shares", nil, http.StatusOK, &shares)
	if shares[0].Links {
		t.Error("bob's share allows links while they are off")
	}
}
