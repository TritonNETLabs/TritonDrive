package httpapi

import (
	"net/http"
	"slices"
	"testing"
)

// TestVolumeFastSavesRoutes (ADR-0067): administrators turn a volume's
// faster saves on and off with PATCH; the volume and the pool say so, and
// a save that waited shows how long. Other users are refused.
func TestVolumeFastSavesRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.folder("disk2")
	e.call("POST", "/api/pool", map[string]any{"name": "abyss", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "db", "profile": "single"}, http.StatusCreated, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "photos", "profile": "single"}, http.StatusCreated, nil)
	volume := func(name string) volumeJSON {
		t.Helper()
		var vols []volumeJSON
		e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
		for _, v := range vols {
			if v.Name == name {
				return v
			}
		}
		t.Fatalf("no volume %s in %+v", name, vols)
		return volumeJSON{}
	}
	if v := volume("db"); v.FastSaves || v.Saves != nil {
		t.Fatalf("a new volume: %+v", v)
	}

	e.call("PATCH", "/api/volumes/db", map[string]any{"fast_saves": true}, http.StatusNoContent, nil)
	if !volume("db").FastSaves || volume("photos").FastSaves {
		t.Fatal("faster saves did not turn on for db alone")
	}
	var pool struct {
		FastSaves []string `json:"fast_saves"`
	}
	e.call("GET", "/api/pool", nil, http.StatusOK, &pool)
	if !slices.Equal(pool.FastSaves, []string{"db"}) {
		t.Errorf("the pool's volumes with faster saves: %v", pool.FastSaves)
	}
	var page auditReply
	e.call("GET", "/api/audit?limit=1", nil, http.StatusOK, &page)
	if len(page.Entries) != 1 || page.Entries[0].Action != "volume.saves" {
		t.Errorf("audit = %+v", page.Entries)
	}
	e.call("PATCH", "/api/volumes/nope", map[string]any{"fast_saves": true}, http.StatusNotFound, nil)

	// A save on photos waits for the accounts, and says how long.
	v, err := e.s.Volume(ctx, "photos")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile(ctx, "a.txt", []byte("saved"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s := volume("photos").Saves; s == nil || s.Count != 1 || s.Failed != 0 || s.AverageSeconds <= 0 || s.LongestSeconds < s.AverageSeconds {
		t.Errorf("photos' save waits: %+v", s)
	}

	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	var p problem
	e.as("bob", "bob password").call("PATCH", "/api/volumes/db", map[string]any{"fast_saves": false}, http.StatusForbidden, &p)
	if p.Code != "admin_only" || !volume("db").FastSaves {
		t.Fatalf("bob turned faster saves off: %+v", p)
	}
}
