package httpapi

import (
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestRenamePoolRoute: PATCH /api/pool renames the pool for administrators
// and logs it; a bad name is 400, no pool 409, and leaving the name out
// changes nothing.
func TestRenamePoolRoute(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	var p problem
	e.call("PATCH", "/api/pool", map[string]string{"name": "abyss"}, http.StatusConflict, &p)
	if p.Code != "no_pool" {
		t.Fatalf("problem = %+v", p)
	}
	e.folder("disk1")
	e.folder("disk2")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, nil)

	e.call("PATCH", "/api/pool", map[string]string{"name": ""}, http.StatusBadRequest, &p)
	if p.Code != "invalid" {
		t.Fatalf("problem = %+v", p)
	}
	e.call("PATCH", "/api/pool", map[string]string{"color": "blue"}, http.StatusBadRequest, nil)
	e.call("PATCH", "/api/pool", map[string]any{}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/pool", map[string]string{"name": "home"}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/pool", map[string]string{"name": "abyss"}, http.StatusNoContent, nil)

	var pool server.PoolStatus
	e.call("GET", "/api/pool", nil, http.StatusOK, &pool)
	if pool.Name != "abyss" {
		t.Fatalf("pool = %q", pool.Name)
	}
	var page auditReply
	e.call("GET", "/api/audit?limit=1", nil, http.StatusOK, &page)
	if len(page.Entries) != 1 || page.Entries[0].Action != "pool.rename" || page.Entries[0].By != "admin" {
		t.Fatalf("audit = %+v", page.Entries)
	}
	var found []server.FoundPool
	e.call("POST", "/api/pool/scan", map[string]any{"accounts": []string{"disk1"}}, http.StatusOK, &found)
	if len(found) != 1 || found[0].Name != "abyss" {
		t.Fatalf("scan = %+v", found)
	}
}
