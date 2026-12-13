package httpapi

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestVolumeDescriptionRoutes: administrators describe a volume when they
// make it, or later with PATCH; the description comes back with the
// volume and goes with it through a rename. One too long is 400 and makes
// no volume; a volume that isn't there is 404; other users are refused.
func TestVolumeDescriptionRoutes(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")
	e.folder("disk2")
	e.call("POST", "/api/pool", map[string]any{"name": "abyss", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, nil)
	described := func(want map[string]string) {
		t.Helper()
		var vols []volumeJSON
		e.call("GET", "/api/volumes", nil, http.StatusOK, &vols)
		got := map[string]string{}
		for _, v := range vols {
			got[v.Name] = v.Description
		}
		if !maps.Equal(got, want) {
			t.Fatalf("descriptions = %q; want %q", got, want)
		}
	}

	var p problem
	e.call("POST", "/api/volumes", map[string]any{"name": "photos", "profile": "single", "description": strings.Repeat("x", server.MaxVolumeDescription+1)},
		http.StatusBadRequest, &p)
	if p.Code != "invalid" {
		t.Fatalf("problem = %+v", p)
	}
	described(map[string]string{})

	var v volumeJSON
	e.call("POST", "/api/volumes", map[string]any{"name": "photos", "profile": "single", "description": " Off-site copy of the photos share.\n"},
		http.StatusCreated, &v)
	if v.Description != "Off-site copy of the photos share." {
		t.Fatalf("created = %+v", v)
	}
	e.call("POST", "/api/volumes", map[string]any{"name": "files", "profile": "single"}, http.StatusCreated, &v)
	described(map[string]string{"photos": "Off-site copy of the photos share.", "files": ""})

	e.call("PATCH", "/api/volumes/files", map[string]string{"description": "Documents and scans."}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/volumes/files", map[string]string{"description": "Documents and scans."}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/volumes/photos", map[string]string{"description": "Photos and videos.", "name": "pictures"}, http.StatusNoContent, nil)
	e.call("PATCH", "/api/volumes/nope", map[string]string{"description": "x"}, http.StatusNotFound, &p)
	described(map[string]string{"pictures": "Photos and videos.", "files": "Documents and scans."})

	// The same description again logs nothing; the new name comes after
	// the description that goes with it.
	var page auditReply
	e.call("GET", "/api/audit?limit=3", nil, http.StatusOK, &page)
	var got []string
	for _, a := range page.Entries {
		got = append(got, a.Action+": "+a.Text)
	}
	if want := []string{
		"volume.rename: Renamed volume photos to pictures.",
		"volume.describe: Changed volume photos's description.",
		"volume.describe: Changed volume files's description.",
	}; !slices.Equal(got, want) {
		t.Fatalf("audit = %q", got)
	}

	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")
	bob.call("PATCH", "/api/volumes/files", map[string]string{"description": "Bob's now."}, http.StatusForbidden, &p)
	if p.Code != "admin_only" {
		t.Fatalf("problem = %+v", p)
	}
	described(map[string]string{"pictures": "Photos and videos.", "files": "Documents and scans."})
}
