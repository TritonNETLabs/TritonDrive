package webdav

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
)

// topEntry is one response of a PROPFIND of the top level.
type topEntry struct {
	Href        string
	Name        string
	Collection  bool
	Modified    string
	PropsStatus string
}

// propfindTop sends a PROPFIND to the handler itself -- so "/dav", without
// the slash, reaches it as the daemon's mux sends it -- and parses the
// answer.
func (e *env) propfindTop(user, path, depth string) []topEntry {
	e.t.Helper()
	req := httptest.NewRequest("PROPFIND", path, strings.NewReader(`<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:"><D:prop><D:displayname/><D:resourcetype/><D:getlastmodified/></D:prop></D:propfind>`))
	req.SetBasicAuth(user, map[string]string{"alice": "pw-a", "bob": "pw-b", "carol": "pw-c"}[user])
	req.Header.Set("Depth", depth)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMultiStatus {
		e.t.Fatalf("PROPFIND %s Depth %s: %d, want 207: %s", path, depth, rec.Code, rec.Body)
	}
	var ms struct {
		Responses []struct {
			Href     string `xml:"href"`
			Propstat []struct {
				Prop struct {
					DisplayName  string `xml:"displayname"`
					ResourceType struct {
						Collection *struct{} `xml:"collection"`
					} `xml:"resourcetype"`
					LastModified string `xml:"getlastmodified"`
				} `xml:"prop"`
				Status string `xml:"status"`
			} `xml:"propstat"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &ms); err != nil {
		e.t.Fatal(err)
	}
	var out []topEntry
	for _, r := range ms.Responses {
		te := topEntry{Href: r.Href}
		for _, ps := range r.Propstat {
			te.PropsStatus = ps.Status
			te.Name, te.Collection, te.Modified = ps.Prop.DisplayName, ps.Prop.ResourceType.Collection != nil, ps.Prop.LastModified
		}
		out = append(out, te)
	}
	return out
}

func hrefs(es []topEntry) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.Href)
	}
	return out
}

// TestTopLevelListsTheShares: /dav/ lists the shares the user may use, each
// a folder under its share's name, so one mapped drive reaches them all
// (ADR-0064). Asked without the slash, as Windows asks, it answers the same.
func TestTopLevelListsTheShares(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "family", 0o755)
	e.dir.Grant("alice", adapter.Grant{Share: "Family Photos", Volume: e.vol, Root: "/family"})
	e.dir.Grant("alice", adapter.Grant{Share: "gone", Volume: e.vol, Root: "/no-such-folder", Writable: true})

	for _, p := range []string{"/dav/", "/dav"} {
		got := e.propfindTop("alice", p, "1")
		if want := []string{"/dav/", "/dav/docs/", "/dav/pub/", "/dav/Family%20Photos/"}; !reflect.DeepEqual(hrefs(got), want) {
			t.Fatalf("PROPFIND %s lists %q, want %q", p, hrefs(got), want)
		}
		names := map[string]string{"/dav/": "", "/dav/docs/": "docs", "/dav/pub/": "pub", "/dav/Family%20Photos/": "Family Photos"}
		for _, te := range got {
			if !te.Collection || te.Modified == "" || !strings.Contains(te.PropsStatus, "200") {
				t.Errorf("%s: %+v, want a folder with a modified time", te.Href, te)
			}
			if te.Name != names[te.Href] {
				t.Errorf("%s is named %q, want %q", te.Href, te.Name, names[te.Href])
			}
		}
	}
	// Depth 0 answers for the top level alone.
	if got := hrefs(e.propfindTop("alice", "/dav/", "0")); !reflect.DeepEqual(got, []string{"/dav/"}) {
		t.Fatalf("Depth 0 lists %q", got)
	}
	// Only the user's own shares, read-only ones too.
	if got := hrefs(e.propfindTop("bob", "/dav/", "1")); !reflect.DeepEqual(got, []string{"/dav/", "/dav/docs/"}) {
		t.Fatalf("bob sees %q", got)
	}
	// A user with no shares sees an empty top level.
	e.dir.AddUser("carol", "pw-c")
	if got := hrefs(e.propfindTop("carol", "/dav/", "1")); !reflect.DeepEqual(got, []string{"/dav/"}) {
		t.Fatalf("carol sees %q", got)
	}
	// A share listed here is the share: its own contents are its own.
	e.expect(e.do("alice", "PUT", "/dav/docs/note.txt", []byte("hi")), http.StatusCreated)
	if got := e.propfindNames("alice", "/dav/docs/"); !reflect.DeepEqual(got, []string{"/dav/docs/", "/dav/docs/note.txt"}) {
		t.Fatalf("the share lists %q", got)
	}
	// OPTIONS says WebDAV is spoken here, as a share's does; GET has
	// nothing to give.
	resp := e.do("alice", "OPTIONS", "/dav/", nil)
	e.expect(resp, http.StatusOK)
	if !strings.Contains(resp.Header.Get("DAV"), "1") {
		t.Fatalf("OPTIONS: DAV %q", resp.Header.Get("DAV"))
	}
	e.expect(e.do("alice", "GET", "/dav/", nil), http.StatusMethodNotAllowed)
}

// TestTopLevelCannotBeChanged: nothing is made, changed, locked or deleted
// at the top level, and no request lists every share's whole tree.
func TestTopLevelCannotBeChanged(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct{ method, path string }{
		{"MKCOL", "/dav/new"},
		{"MKCOL", "/dav/new/"},
		{"PUT", "/dav/desktop.ini"},
		{"DELETE", "/dav/"},
		{"PROPPATCH", "/dav/"},
		{"LOCK", "/dav/"},
		{"LOCK", "/dav/new.txt"},
		{"MOVE", "/dav/"},
		{"COPY", "/dav/"},
	} {
		body := e.expect(e.do("alice", c.method, c.path, nil, "Destination", e.srv.URL+"/dav/docs/x"), http.StatusForbidden)
		if !strings.Contains(string(body), "can't be changed") {
			t.Errorf("%s %s: %s", c.method, c.path, body)
		}
	}
	if _, err := e.vol.Stat(ctx, "/new"); err == nil {
		t.Fatal("MKCOL at the top level made a folder")
	}
	if _, err := e.vol.Stat(ctx, "/docs/x"); err == nil {
		t.Fatal("a COPY of the top level made something")
	}
	// A missing share deeper down is still only missing.
	e.expect(e.do("alice", "PUT", "/dav/nope/file.txt", []byte("x")), http.StatusNotFound)
	e.expect(e.do("alice", "PROPFIND", "/dav/desktop.ini", nil, "Depth", "0"), http.StatusNotFound)
	// Depth infinity, or none, which means infinity, is refused.
	for _, depth := range []string{"infinity", ""} {
		var hdr []string
		if depth != "" {
			hdr = []string{"Depth", depth}
		}
		body := e.expect(e.do("alice", "PROPFIND", "/dav/", nil, hdr...), http.StatusForbidden)
		if !strings.Contains(string(body), "propfind-finite-depth") {
			t.Errorf("Depth %q: %s", depth, body)
		}
	}
}

// TestTopLevelSignIn: the top level asks for the same sign-in as a share.
func TestTopLevelSignIn(t *testing.T) {
	e := newEnv(t)
	resp := e.do("", "PROPFIND", "/dav/", nil, "Depth", "1")
	e.expect(resp, http.StatusUnauthorized)
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatal("no Basic challenge")
	}
	e.expect(e.do("mallory", "PROPFIND", "/dav/", nil, "Depth", "1"), http.StatusUnauthorized)
	e.expect(e.do("mallory", "OPTIONS", "/dav/", nil), http.StatusUnauthorized)
	e.dir.GrantsErr = adaptertest.ErrInjected
	e.expect(e.do("alice", "PROPFIND", "/dav/", nil, "Depth", "1"), http.StatusInternalServerError)
}
