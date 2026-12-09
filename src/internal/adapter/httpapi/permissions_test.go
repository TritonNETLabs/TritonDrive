package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestPermissionsInTheFileBrowser: administrators see and change owners,
// groups and ACLs, and manage groups (ADR-0026). The file browser acts as
// the server, so no ACL keeps an administrator out; what they make is
// theirs.
func TestPermissionsInTheFileBrowser(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	var users []server.User
	e.call("GET", "/api/users", nil, http.StatusOK, &users)
	if len(users) != 2 || users[1].UID == 0 || users[0].UID == users[1].UID {
		t.Fatalf("users = %+v", users)
	}
	// Groups.
	var g server.Group
	e.call("POST", "/api/groups", map[string]any{"name": "staff", "members": []string{"bob"}}, http.StatusCreated, &g)
	if g.GID == 0 || len(g.Members) != 1 {
		t.Fatalf("group = %+v", g)
	}
	e.call("POST", "/api/groups", map[string]any{"name": "staff"}, http.StatusConflict, nil)
	e.call("POST", "/api/groups", map[string]any{"name": "x", "members": []string{"nobody"}}, http.StatusBadRequest, nil)
	e.call("PUT", "/api/groups/staff", map[string]any{"members": []string{"bob", users[0].Name}}, http.StatusOK, &g)
	var groups []server.Group
	e.call("GET", "/api/groups", nil, http.StatusOK, &groups)
	if len(groups) != 1 || len(groups[0].Members) != 2 {
		t.Fatalf("groups = %+v", groups)
	}

	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/d"}, http.StatusNoContent, nil)
	var perm permissionsJSON
	e.call("GET", "/api/files/v/permissions?path=/d", nil, http.StatusOK, &perm)
	if perm.Owner == nil || perm.Owner.Name != users[0].Name || perm.Group != nil || perm.ACL != nil {
		t.Fatalf("a new folder = %+v; want the administrator's, no ACL", perm)
	}
	// Bob may read d and what is below; staff may change; the owner
	// becomes bob, the group staff.
	e.call("PUT", "/api/files/v/permissions?path=/d", map[string]any{
		"owner": "bob", "group": "staff",
		"acl": map[string]any{"entries": []map[string]any{
			{"type": "allow", "kind": "user", "name": "bob", "rights": 0x1200a9, "files": true, "folders": true},
			{"type": "allow", "kind": "group", "name": "staff", "rights": 0x1301bf, "files": true, "folders": true},
			{"type": "allow", "kind": "owner", "rights": 0x1f01ff, "files": true, "folders": true, "inherit_only": true},
		}},
	}, http.StatusNoContent, nil)
	e.call("GET", "/api/files/v/permissions?path=/d", nil, http.StatusOK, &perm)
	if perm.Owner == nil || perm.Owner.Name != "bob" || perm.Group == nil || perm.Group.Name != "staff" || perm.ACL == nil ||
		len(perm.ACL.Entries) != 3 || perm.ACL.Entries[0].Name != "bob" || !perm.ACL.Entries[0].Files || perm.ACL.Entries[2].Kind != "owner" {
		t.Fatalf("after the change = %+v %+v", perm, perm.ACL)
	}
	// The administrator still does anything, and what they upload inherits.
	e.call("PUT", "/api/files/v/content?path=/d/a.txt", []byte("hello"), http.StatusCreated, nil)
	var list []entryJSON
	e.call("GET", "/api/files/v?path=/d", nil, http.StatusOK, &list)
	if len(list) != 1 || list[0].Owner != users[0].Name || list[0].Group != "staff" || !list[0].ACL {
		t.Fatalf("listing = %+v", list)
	}
	e.call("GET", "/api/files/v/permissions?path=/d/a.txt", nil, http.StatusOK, &perm)
	if perm.ACL == nil || len(perm.ACL.Entries) != 3 || !perm.ACL.Entries[0].Inherited || perm.ACL.Entries[2].Name != users[0].Name {
		t.Fatalf("an uploaded file's ACL = %+v", perm.ACL)
	}
	// Bob, over a share, is held to them.
	v, err := e.s.Volume(context.Background(), "v")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := e.s.Actor(context.Background(), "bob")
	if err != nil || actor.User != users[1].UID || len(actor.Groups) != 1 || actor.Groups[0] != g.GID {
		t.Fatalf("bob's actor = %+v, %v", actor, err)
	}
	asBob := vfs.WithActor(context.Background(), actor)
	if b, err := v.ReadFile(asBob, "/d/a.txt"); err != nil || string(b) != "hello" {
		t.Fatalf("bob reads: %q, %v", b, err)
	}
	if err := v.WriteFile(vfs.WithActor(context.Background(), vfs.Actor{User: 999999}), "/d/x", nil, 0o644); err == nil {
		t.Fatal("a stranger wrote in d")
	}
	// Replacing everything below, and removing.
	e.call("PUT", "/api/files/v/permissions?path=/d", map[string]any{
		"acl":           map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "everyone", "rights": 0x1f01ff, "files": true, "folders": true}}},
		"replace_below": true,
	}, http.StatusNoContent, nil)
	e.call("GET", "/api/files/v/permissions?path=/d/a.txt", nil, http.StatusOK, &perm)
	if perm.ACL == nil || len(perm.ACL.Entries) != 1 || perm.ACL.Entries[0].Kind != "everyone" || !perm.ACL.Entries[0].Inherited {
		t.Fatalf("after replacing below = %+v", perm.ACL)
	}
	e.call("PUT", "/api/files/v/permissions?path=/d/a.txt", map[string]any{"remove_acl": true}, http.StatusNoContent, nil)
	e.call("GET", "/api/files/v/permissions?path=/d/a.txt", nil, http.StatusOK, &perm)
	if perm.ACL != nil {
		t.Fatalf("after removing = %+v", perm.ACL)
	}
	for name, body := range map[string]map[string]any{
		"unknown owner": {"owner": "ghost"},
		"unknown group": {"group": "ghost"},
		"unknown kind":  {"acl": map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "robot", "rights": 1}}}},
		"unknown type":  {"acl": map[string]any{"entries": []map[string]any{{"type": "maybe", "kind": "everyone", "rights": 1}}}},
		"no such user":  {"acl": map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "user", "name": "ghost", "rights": 1}}}},
		"bad rights":    {"acl": map[string]any{"entries": []map[string]any{{"type": "allow", "kind": "everyone", "rights": 0x10000000}}}},
	} {
		t.Log(name)
		e.call("PUT", "/api/files/v/permissions?path=/d", body, http.StatusBadRequest, nil)
	}
	e.call("DELETE", "/api/groups/staff", nil, http.StatusNoContent, nil)
	var after permissionsJSON
	e.call("GET", "/api/files/v/permissions?path=/d", nil, http.StatusOK, &after)
	if perm := after; perm.Group == nil || perm.Group.Name != "" || perm.Group.ID != g.GID {
		t.Fatalf("a deleted group shows by its id: %+v", perm.Group)
	}
}
