package httpapi

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// texts lists entries' sentences, the newest first.
func texts(es []server.AuditEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Text
	}
	return out
}

// TestAuditRoutes: administrators read the activity log a page at a time,
// filter it and download it; everyone sees their own account's (ADR-0059).
func TestAuditRoutes(t *testing.T) {
	e := newProxiedEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("POST", "/api/shares", map[string]any{"name": "docs", "volume": "v", "path": "/docs",
		"access": []map[string]any{{"user": "bob", "writable": true}}}, http.StatusCreated, nil)

	var page auditReply
	e.call("GET", "/api/audit", nil, http.StatusOK, &page)
	got := texts(page.Entries)
	for _, want := range []string{"Added share docs on volume v.", "Added user bob.", "Added volume v.", "Set up TritonDrive, with administrator admin."} {
		if !slices.Contains(got, want) {
			t.Fatalf("log = %q, want %q", got, want)
		}
	}
	if page.More || got[0] != "Added share docs on volume v." || page.Entries[0].By != "admin" || page.Entries[0].Protocol != "web" ||
		page.Entries[0].Address != "127.0.0.1" || page.Entries[0].Area != server.AreaShares {
		t.Fatalf("newest = %+v, more = %v", page.Entries[0], page.More)
	}

	// Filters, and a page at a time.
	e.call("GET", "/api/audit?area=users", nil, http.StatusOK, &page)
	if got := texts(page.Entries); !slices.Equal(got, []string{"Added user bob.", "Set up TritonDrive, with administrator admin."}) {
		t.Fatalf("users = %q", got)
	}
	e.call("GET", "/api/audit?q=DOCS", nil, http.StatusOK, &page)
	if len(page.Entries) != 1 {
		t.Fatalf("search = %q", texts(page.Entries))
	}
	e.call("GET", "/api/audit?by=bob", nil, http.StatusOK, &page)
	if len(page.Entries) != 0 {
		t.Fatalf("by bob = %q", texts(page.Entries))
	}
	e.call("GET", "/api/audit?until=2000-01-01", nil, http.StatusOK, &page)
	if len(page.Entries) != 0 {
		t.Fatalf("until 2000 = %q", texts(page.Entries))
	}
	e.call("GET", "/api/audit?since=2000-01-01&until=2999-01-01T00:00:00Z", nil, http.StatusOK, &page)
	all := len(page.Entries)
	var first, second auditReply
	e.call("GET", "/api/audit?limit=2", nil, http.StatusOK, &first)
	e.call("GET", fmt.Sprintf("/api/audit?limit=2&before=%d", first.Entries[1].ID), nil, http.StatusOK, &second)
	if all < 4 || len(first.Entries) != 2 || !first.More || second.Entries[0].ID >= first.Entries[1].ID {
		t.Fatalf("pages = %d, %+v, %+v", all, first, second)
	}
	for _, bad := range []string{"area=files", "since=yesterday", "until=12/09/2026", "before=x", "before=0", "limit=0", "limit=501", "limit=x"} {
		e.call("GET", "/api/audit?"+bad, nil, http.StatusBadRequest, nil)
	}

	// The spreadsheet: every entry that matches, safe to open.
	var raw []byte
	resp := e.call("GET", "/api/audit.csv?area=shares", nil, http.StatusOK, &raw)
	if ct := resp.Header.Get("Content-Type"); ct != "text/csv; charset=utf-8" ||
		!strings.HasPrefix(resp.Header.Get("Content-Disposition"), `attachment; filename="tritondrive-activity-`) {
		t.Fatalf("csv headers = %v", resp.Header)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil || len(rows) != 2 || rows[0][0] != "Time (UTC)" || rows[1][1] != "admin" || rows[1][6] != "Added share docs on volume v." ||
		!strings.Contains(rows[1][8], "Users: none to bob (read and write)") {
		t.Fatalf("csv = %q, %v", rows, err)
	}
	e.call("GET", "/api/audit.csv?area=files", nil, http.StatusBadRequest, nil)
	if got := cells("=1+1", "+x", "-x", "@x", "a=b", ""); !slices.Equal(got, []string{"'=1+1", "'+x", "'-x", "'@x", "a=b", ""}) {
		t.Fatalf("cells = %q", got)
	}

	// Others see only their own account's, not the log.
	bob := e.as("bob", "bob password")
	bob.call("GET", "/api/audit", nil, http.StatusForbidden, nil)
	bob.call("GET", "/api/audit.csv", nil, http.StatusForbidden, nil)
	bob.call("POST", "/api/me/password", map[string]string{"current": "bob password", "password": "bob's new password"}, http.StatusOK, nil)
	var mine []server.AuditEntry
	bob.call("GET", "/api/me/activity", nil, http.StatusOK, &mine)
	if got := texts(mine); !slices.Equal(got, []string{"Changed their password.", "Signed in with a password.", "Added user bob."}) {
		t.Fatalf("bob's activity = %q", got)
	}
	e.call("GET", "/api/me/activity", nil, http.StatusOK, &mine)
	if got := texts(mine); !slices.Contains(got, "Set up TritonDrive, with administrator admin.") || slices.Contains(got, "Changed their password.") {
		t.Fatalf("admin's activity = %q", got)
	}
}

// TestAuditFileBrowser: restores and permission changes made in the file
// browser are recorded; the file changes themselves aren't.
func TestAuditFileBrowser(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("first"), http.StatusCreated, nil)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/d"}, http.StatusNoContent, nil)
	var snap struct{ ID int64 }
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{"name": "before"}, http.StatusCreated, &snap)
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("second"), http.StatusCreated, nil)
	e.call("POST", "/api/files/v/restore", map[string]any{"snapshot": snap.ID, "path": "/a.txt", "replace": true}, http.StatusOK, nil)

	// Owner, then an ACL passed down, then the same again: nothing new.
	e.call("PUT", "/api/files/v/permissions?path=/d", map[string]any{"owner": "bob"}, http.StatusNoContent, nil)
	acl := map[string]any{"acl": map[string]any{"protected": true, "entries": []map[string]any{
		{"type": "allow", "kind": "user", "name": "bob", "rights": 0x1f01ff, "files": true, "folders": true}}}, "replace_below": true}
	e.call("PUT", "/api/files/v/permissions?path=/d", acl, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/permissions?path=/d", map[string]any{"owner": "bob"}, http.StatusNoContent, nil)

	var page auditReply
	e.call("GET", "/api/audit?area=volumes", nil, http.StatusOK, &page)
	got := texts(page.Entries)
	want := []string{
		"Changed the permissions of /d in volume v, and of everything below it.",
		"Changed the permissions of /d in volume v.",
		"Restored /a.txt in volume v from snapshot " + fmt.Sprint(snap.ID) + " (before), replacing what was there.",
		"Took snapshot " + fmt.Sprint(snap.ID) + " (before) of volume v.",
		"Added volume v.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("log = %q\nwant  %q", got, want)
	}
	if c := page.Entries[1].Changes; len(c) != 1 || c[0] != (server.Change{What: "Owner", From: "admin", To: "bob"}) {
		t.Fatalf("owner change = %+v", c)
	}
	if c := page.Entries[0].Changes; len(c) != 1 || c[0].What != "ACL" || c[0].From != "none" ||
		c[0].To != "allow bob: full control; inherits nothing from above" {
		t.Fatalf("ACL change = %+v", c)
	}
}
