package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestSnapshots covers the API of volume snapshots (ADR-0021): the
// schedule on volumes, taking, listing and deleting snapshots, browsing and
// downloading from one read-only, restoring, and locks.
func TestSnapshots(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1"}}, http.StatusOK, nil)
	var vol volumeJSON
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "single"}, http.StatusCreated, &vol)
	if vol.Snapshots != (policyJSON{Hourly: 24, Daily: 14, Weekly: 8}) {
		t.Fatalf("a new volume's schedule = %+v", vol.Snapshots)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("first"), http.StatusCreated, nil)
	var snap snapshotJSON
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{"name": "before"}, http.StatusCreated, &snap)
	if snap.Name != "before" || snap.Auto || snap.LockedUntil != nil {
		t.Fatalf("snapshot = %+v", snap)
	}
	e.call("PUT", "/api/files/v/content?path=/a.txt", []byte("second"), http.StatusCreated, nil)
	// The replaced file waits in the trash (ADR-0060): only once it is
	// emptied does the snapshot alone hold it.
	e.call("DELETE", "/api/files/v/trash", nil, http.StatusOK, nil)

	var list struct {
		Snapshots []snapshotJSON `json:"snapshots"`
		Held      *int64         `json:"held"`
	}
	e.call("GET", "/api/volumes/v/snapshots", nil, http.StatusOK, &list)
	var manual []snapshotJSON // the schedule may have taken one too
	for _, s := range list.Snapshots {
		if !s.Auto {
			manual = append(manual, s)
		}
	}
	if len(manual) != 1 || manual[0].ID != snap.ID || list.Held != nil {
		t.Fatalf("snapshots = %+v", list)
	}
	e.call("GET", "/api/volumes/v/snapshots?held=true", nil, http.StatusOK, &list)
	if list.Held == nil || *list.Held != int64(len("first")) {
		t.Fatalf("held = %v", list.Held)
	}

	// Browse and download from the snapshot; it changes nothing.
	at := fmt.Sprintf("&snapshot=%d", snap.ID)
	var entries []entryJSON
	e.call("GET", "/api/files/v?path=/"+at, nil, http.StatusOK, &entries)
	if len(entries) != 1 || entries[0].Name != "a.txt" || entries[0].Size != 5 {
		t.Fatalf("snapshot listing = %+v", entries)
	}
	var body []byte
	e.call("GET", "/api/files/v/content?path=/a.txt"+at, nil, http.StatusOK, &body)
	if string(body) != "first" {
		t.Fatalf("downloaded %q from the snapshot", body)
	}
	e.call("PUT", "/api/files/v/content?path=/b"+at, []byte("x"), http.StatusForbidden, nil)
	e.call("DELETE", "/api/files/v?path=/a.txt"+at, nil, http.StatusForbidden, nil)
	e.call("GET", "/api/files/v?snapshot=x", nil, http.StatusBadRequest, nil)
	e.call("GET", "/api/files/v?snapshot=999", nil, http.StatusNotFound, nil)

	// Restore beside the file, then in place.
	var out struct{ Path string }
	e.call("POST", "/api/files/v/restore", map[string]any{"snapshot": snap.ID, "path": "/a.txt"}, http.StatusOK, &out)
	if !strings.HasPrefix(out.Path, "/a (restored ") || !strings.HasSuffix(out.Path, ").txt") {
		t.Fatalf("restored copy at %q", out.Path)
	}
	e.call("POST", "/api/files/v/restore", map[string]any{"snapshot": snap.ID, "path": "/a.txt", "replace": true}, http.StatusOK, &out)
	e.call("GET", "/api/files/v/content?path=/a.txt", nil, http.StatusOK, &body)
	if out.Path != "/a.txt" || string(body) != "first" {
		t.Fatalf("restored in place at %q: %q", out.Path, body)
	}
	e.call("POST", "/api/files/v/restore", map[string]any{"snapshot": snap.ID, "path": "/nope"}, http.StatusNotFound, nil)

	// The schedule and the lock; a quota change alone keeps the schedule.
	e.call("PATCH", "/api/volumes/v", map[string]any{"snapshots": map[string]int{"daily": 7, "lock_days": 1}}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/volumes/v", map[string]any{"quota": 1 << 20}, http.StatusNoContent, nil)
	var vols []volumeJSON
	e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
	if vols[0].Snapshots != (policyJSON{Daily: 7, LockDays: 1}) || vols[0].Quota != 1<<20 {
		t.Fatalf("volume after patches = %+v", vols[0])
	}
	e.call("PATCH", "/api/volumes/v", map[string]any{"snapshots": map[string]int{"hourly": -1}}, http.StatusBadRequest, nil)
	var locked snapshotJSON
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{}, http.StatusCreated, &locked)
	if locked.LockedUntil == nil {
		t.Fatalf("snapshot taken with a lock = %+v", locked)
	}
	var p problem
	e.call("DELETE", fmt.Sprintf("/api/volumes/v/snapshots/%d", locked.ID), nil, http.StatusConflict, &p)
	if p.Code != "locked" {
		t.Fatalf("deleting a locked snapshot: %+v", p)
	}
	e.call("DELETE", "/api/volumes/v", nil, http.StatusConflict, nil)
	e.call("DELETE", fmt.Sprintf("/api/volumes/v/snapshots/%d", snap.ID), nil, http.StatusNoContent, nil)
	e.call("DELETE", fmt.Sprintf("/api/volumes/v/snapshots/%d", snap.ID), nil, http.StatusNotFound, nil)
	e.call("DELETE", "/api/volumes/v/snapshots/abc", nil, http.StatusBadRequest, nil)
	e.call("GET", "/api/volumes/nope/snapshots", nil, http.StatusNotFound, nil)
}
