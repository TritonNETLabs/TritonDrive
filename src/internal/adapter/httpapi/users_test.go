package httpapi

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// as returns a client of the same server for someone else, signed in with
// their password.
func (e *env) as(name, password string) *env {
	e.t.Helper()
	jar, _ := cookiejar.New(nil)
	o := &env{t: e.t, srv: e.srv, s: e.s, c: &http.Client{Jar: jar, CheckRedirect: e.c.CheckRedirect}}
	o.call("POST", "/api/login", map[string]string{"username": name, "password": password}, http.StatusOK, nil)
	return o
}

// names lists a folder of a share as its user sees it.
func (e *env) names(path string) []string {
	e.t.Helper()
	var list []entryJSON
	e.call("GET", path, nil, http.StatusOK, &list)
	var out []string
	for _, x := range list {
		if x.Owner != "" || x.Group != "" {
			e.t.Errorf("%s shows %s's owner %q and group %q", path, x.Name, x.Owner, x.Group)
		}
		out = append(out, x.Name)
	}
	slices.Sort(out)
	return out
}

// TestUsersInTheWebApp: a user who is not an administrator signs in with
// their password and finds their shares' files (ADR-0051): inside each
// share's folder, as themselves -- ACLs apply, what they make is theirs --
// and only reading where their access is read-only. The administrators'
// routes refuse them.
func TestUsersInTheWebApp(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "family", "profile": "single"}, http.StatusCreated, nil)
	for _, u := range []string{"bob", "carol"} {
		e.call("POST", "/api/users", map[string]any{"name": u, "password": u + " password"}, http.StatusCreated, nil)
	}
	for _, d := range []string{"/photos/sub", "/photos/kept", "/papers"} {
		e.call("POST", "/api/files/family/mkdir", map[string]string{"path": d}, http.StatusNoContent, nil)
	}
	e.call("PUT", "/api/files/family/content?path=/photos/a.txt", []byte("beach"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/family/content?path=/photos/kept/k.txt", []byte("kept"), http.StatusCreated, nil)
	e.call("PUT", "/api/files/family/content?path=/outside.txt", []byte("not shared"), http.StatusCreated, nil)
	v, err := e.s.Volume(context.Background(), "family")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Symlink(context.Background(), "../outside.txt", "/photos/out"); err != nil {
		t.Fatal(err)
	}
	// kept, and what is in it: only its owner, the administrator, may use
	// it.
	e.call("PUT", "/api/files/family/permissions?path=/photos/kept", map[string]any{
		"acl":           map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "owner", "rights": 0x1f01ff, "files": true, "folders": true}}},
		"replace_below": true,
	}, http.StatusNoContent, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "photos", "volume": "family", "path": "/photos",
		"access": []map[string]any{{"user": "bob", "writable": true}, {"user": "carol", "writable": false}}}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "papers", "volume": "family", "path": "/papers",
		"access": []map[string]any{{"user": "carol", "writable": true}}}, http.StatusCreated, nil)

	bob := e.as("bob", "bob password")
	var me server.User
	bob.call("GET", "/api/me", nil, http.StatusOK, &me)
	if me.Name != "bob" || me.Admin {
		t.Fatalf("me = %+v", me)
	}
	var p problem
	for _, route := range []string{"/api/accounts", "/api/users", "/api/files/family?path=/", "/api/alerts"} {
		bob.call("GET", route, nil, http.StatusForbidden, &p)
		if p.Code != "admin_only" {
			t.Errorf("%s: %+v", route, p)
		}
	}
	var shares []server.Share
	bob.call("GET", "/api/me/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || shares[0].Name != "photos" {
		t.Fatalf("bob's shares = %+v", shares)
	}

	// Inside the share's folder only.
	want := []string{"a.txt", "kept", "out", "sub"}
	for _, q := range []string{"", "/", "/..", "/sub/../.."} {
		if got := bob.names("/api/me/files/photos?path=" + q); !slices.Equal(got, want) {
			t.Errorf("bob's photos at %q = %v, want %v", q, got, want)
		}
	}
	var body []byte
	bob.call("GET", "/api/me/files/photos/content?path=/a.txt", nil, http.StatusOK, &body)
	if string(body) != "beach" {
		t.Fatalf("a.txt = %q", body)
	}
	bob.call("GET", "/api/me/files/photos/content?path=/../outside.txt", nil, http.StatusNotFound, &p)
	if strings.Contains(p.Error, "/photos/") {
		t.Errorf("an error shows where the share is in its volume: %q", p.Error)
	}
	bob.call("GET", "/api/me/files/photos/content?path=/out", nil, http.StatusNotFound, nil)
	for _, route := range []string{"/api/me/files/papers?path=/", "/api/me/files/nothing?path=/"} {
		bob.call("GET", route, nil, http.StatusNotFound, &p)
		if p.Error != `You have no share named "`+strings.TrimSuffix(strings.TrimPrefix(route, "/api/me/files/"), "?path=/")+`".` {
			t.Errorf("%s: %+v", route, p)
		}
	}

	// ACLs apply.
	bob.call("GET", "/api/me/files/photos?path=/kept", nil, http.StatusForbidden, &p)
	bob.call("GET", "/api/me/files/photos/content?path=/kept/k.txt", nil, http.StatusForbidden, &p)
	if p.Code != "denied" || strings.Contains(p.Error, "/photos/") {
		t.Errorf("an ACL's refusal: %+v", p)
	}

	// Bob writes, and what he makes is his.
	bob.call("PUT", "/api/me/files/photos/content?path=/new.txt", []byte("bob's"), http.StatusCreated, nil)
	bob.call("POST", "/api/me/files/photos/mkdir", map[string]string{"path": "/mine/deeper"}, http.StatusNoContent, nil)
	bob.call("POST", "/api/me/files/photos/move", map[string]string{"from": "/new.txt", "to": "/mine/new.txt"}, http.StatusNoContent, nil)
	bob.call("POST", "/api/me/files/photos/move", map[string]string{"from": "/", "to": "/elsewhere"}, http.StatusBadRequest, nil)
	bob.call("POST", "/api/me/files/photos/move", map[string]string{"from": "/mine", "to": "/.."}, http.StatusBadRequest, nil)
	bob.call("DELETE", "/api/me/files/photos?path=/", nil, http.StatusBadRequest, nil)
	bob.call("DELETE", "/api/me/files/photos?path=/mine/deeper", nil, http.StatusNoContent, nil)
	var list []entryJSON
	e.call("GET", "/api/files/family?path=/photos/mine", nil, http.StatusOK, &list)
	if len(list) != 1 || list[0].Name != "new.txt" || list[0].Owner != "bob" {
		t.Fatalf("what bob made, as the administrator sees it = %+v", list)
	}
	if got := bob.names("/api/me/files/photos?path=/mine"); !slices.Equal(got, []string{"new.txt"}) {
		t.Fatalf("bob's mine = %v", got)
	}

	// Carol only reads photos; papers she writes.
	carol := e.as("carol", "carol password")
	if got := carol.names("/api/me/files/photos?path=/"); !slices.Equal(got, []string{"a.txt", "kept", "mine", "out", "sub"}) {
		t.Fatalf("carol's photos = %v", got)
	}
	carol.call("GET", "/api/me/files/photos/content?path=/mine/new.txt", nil, http.StatusOK, &body)
	for _, c := range []struct{ method, route string }{
		{"PUT", "/api/me/files/photos/content?path=/c.txt"},
		{"POST", "/api/me/files/photos/mkdir"},
		{"POST", "/api/me/files/photos/move"},
		{"DELETE", "/api/me/files/photos?path=/a.txt"},
	} {
		carol.call(c.method, c.route, map[string]string{"path": "/x", "from": "/a.txt", "to": "/b.txt"}, http.StatusForbidden, &p)
		if p.Code != "denied" || p.Error != "You can only read this share." {
			t.Errorf("%s %s: %+v", c.method, c.route, p)
		}
	}
	carol.call("PUT", "/api/me/files/papers/content?path=/c.txt", []byte("carol's"), http.StatusCreated, nil)
}

// TestOpenShare: a share's user opens the locked private volume it is on
// by the share's name, with their password (ADR-0051). Nothing they see
// names the volume.
func TestOpenShare(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "secret", "profile": "single", "private": true}, http.StatusCreated, nil)
	for _, u := range []string{"bob", "carol"} {
		e.call("POST", "/api/users", map[string]any{"name": u, "password": u + " password"}, http.StatusCreated, nil)
	}
	e.call("PUT", "/api/files/secret/content?path=/a.txt", "hello", http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "vault", "volume": "secret", "path": "/",
		"access": []map[string]any{{"user": "bob", "writable": true}}}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	var shares []server.Share
	bob.call("GET", "/api/me/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || shares[0].Name != "vault" || shares[0].Volume != "" {
		t.Fatalf("bob's shares = %+v", shares)
	}
	e.call("POST", "/api/volumes/secret/lock", nil, http.StatusOK, nil)

	// carol's share comes while the volume is locked, so she holds no copy
	// of its key yet. The error says so by the share's name.
	e.call("POST", "/api/shares", map[string]any{"name": "carols", "volume": "secret", "path": "/",
		"access": []map[string]any{{"user": "carol", "writable": true}}}, http.StatusCreated, nil)
	carol := e.as("carol", "carol password")
	var p problem
	carol.call("POST", "/api/me/files/carols/open", map[string]string{"password": "carol password"}, http.StatusForbidden, &p)
	if p.Code != "denied" || !strings.Contains(p.Error, "share carols") || strings.Contains(p.Error, "secret") {
		t.Fatalf("carol, with no copy: %+v", p)
	}

	bob.call("POST", "/api/me/files/carols/open", map[string]string{"password": "bob password"}, http.StatusNotFound, nil)
	bob.call("POST", "/api/me/files/vault/open", map[string]string{"password": "wrong password"}, http.StatusForbidden, &p)
	if p.Code != "denied" || strings.Contains(p.Error, "secret") {
		t.Fatalf("a wrong password: %+v", p)
	}
	bob.call("GET", "/api/me/files/vault?path=/", nil, http.StatusForbidden, &p)
	if p.Code != "volume_locked" {
		t.Fatalf("still locked: %+v", p)
	}
	bob.call("POST", "/api/me/files/vault/open", map[string]string{"password": "bob password"}, http.StatusNoContent, nil)
	if got := bob.names("/api/me/files/vault?path=/"); !slices.Equal(got, []string{"a.txt"}) {
		t.Fatalf("vault, open = %v", got)
	}
	// Open already: nothing to do.
	bob.call("POST", "/api/me/files/vault/open", map[string]string{"password": "bob password"}, http.StatusNoContent, nil)
}

// TestChangeOwnPassword: anyone signed in changes their own password with
// their current one (ADR-0051). This browser stays signed in; the old
// password stops working.
func TestChangeOwnPassword(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	other := e.as("bob", "bob password")
	var p problem
	bob.call("POST", "/api/me/password", map[string]string{"current": "wrong password", "password": "bob's new password"}, http.StatusForbidden, &p)
	if p.Code != "denied" || p.Error != "Your current password is wrong." {
		t.Fatalf("a wrong current password: %+v", p)
	}
	bob.call("POST", "/api/me/password", map[string]string{"current": "bob password", "password": "short"}, http.StatusBadRequest, nil)
	var me server.User
	bob.call("POST", "/api/me/password", map[string]string{"current": "bob password", "password": "bob's new password"}, http.StatusOK, &me)
	if me.Name != "bob" {
		t.Fatalf("me = %+v", me)
	}
	bob.call("GET", "/api/me", nil, http.StatusOK, nil)
	other.call("GET", "/api/me", nil, http.StatusUnauthorized, nil)
	e.call("GET", "/api/me", nil, http.StatusOK, nil)
	e.call("POST", "/api/login", map[string]string{"username": "bob", "password": "bob password"}, http.StatusUnauthorized, nil)
	e.as("bob", "bob's new password")

	// The administrator changes theirs the same way.
	e.call("POST", "/api/me/password", map[string]string{"current": "correct horse", "password": "correct horse battery"}, http.StatusOK, &me)
	if me.Name != "admin" || !me.Admin {
		t.Fatalf("the administrator = %+v", me)
	}
	e.call("GET", "/api/accounts", nil, http.StatusOK, nil)
}
