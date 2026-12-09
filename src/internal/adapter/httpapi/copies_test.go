package httpapi

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestCopyRoutes: copies in a volume, out of a snapshot, and in a share
// (ADR-0062).
func TestCopyRoutes(t *testing.T) {
	e := volumeEnv(t)
	e.call("POST", "/api/files/v/mkdir", map[string]string{"path": "/docs/sub"}, http.StatusNoContent, nil)
	e.call("PUT", "/api/files/v/content?path=/docs/report.pdf", []byte("report"), http.StatusCreated, nil)

	var c copyJSON
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/docs/report.pdf", "into": "/docs"}, http.StatusOK, &c)
	if c.Path != "/docs/report (2).pdf" {
		t.Errorf("a copy beside the file went to %q", c.Path)
	}
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/docs", "into": "/"}, http.StatusOK, &c)
	if c.Path != "/docs (2)" {
		t.Errorf("a copy of the folder went to %q", c.Path)
	}
	var body []byte
	e.call("GET", "/api/files/v/content?path=/docs%20(2)/report%20(2).pdf", nil, http.StatusOK, &body)
	if string(body) != "report" {
		t.Errorf("the folder copy's file = %q", body)
	}
	var p problem
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/docs", "into": "/docs/sub"}, http.StatusBadRequest, &p)
	if p.Error != "A folder can't be copied into itself." {
		t.Errorf("a copy into itself = %+v", p)
	}
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/", "into": "/docs"}, http.StatusBadRequest, nil)
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/nope", "into": "/docs"}, http.StatusNotFound, nil)
	e.call("POST", "/api/files/v/copy", map[string]string{"from": "/docs/report.pdf", "into": "/nope"}, http.StatusNotFound, nil)

	// Out of a snapshot, into the live volume.
	var snap snapshotJSON
	e.call("POST", "/api/volumes/v/snapshots", map[string]string{"name": "before"}, http.StatusCreated, &snap)
	e.call("PUT", "/api/files/v/content?path=/docs/report.pdf&exists=replace", []byte("changed"), http.StatusCreated, nil)
	e.call("POST", fmt.Sprintf("/api/files/v/copy?snapshot=%d", snap.ID), map[string]string{"from": "/docs/report.pdf", "into": "/docs/sub"}, http.StatusOK, &c)
	if c.Path != "/docs/sub/report.pdf" {
		t.Errorf("a copy out of the snapshot went to %q", c.Path)
	}
	e.call("GET", "/api/files/v/content?path=/docs/sub/report.pdf", nil, http.StatusOK, &body)
	if string(body) != "report" {
		t.Errorf("the copy out of the snapshot = %q", body)
	}

	// In a share, as its users.
	for _, u := range []string{"bob", "carol"} {
		e.call("POST", "/api/users", map[string]any{"name": u, "password": u + " password"}, http.StatusCreated, nil)
	}
	e.call("POST", "/api/shares", map[string]any{"name": "docs", "volume": "v", "path": "/docs",
		"access": []map[string]any{{"user": "bob", "writable": true}, {"user": "carol", "writable": false}}}, http.StatusCreated, nil)
	bob, carol := e.as("bob", "bob password"), e.as("carol", "carol password")
	bob.call("POST", "/api/me/files/docs/copy", map[string]string{"from": "/report.pdf", "into": "/sub"}, http.StatusOK, &c)
	if c.Path != "/sub/report (2).pdf" {
		t.Errorf("bob's copy went to %q", c.Path)
	}
	bob.call("GET", "/api/me/files/docs/content?path=/sub/report%20(2).pdf", nil, http.StatusOK, &body)
	if string(body) != "changed" {
		t.Errorf("bob's copy = %q", body)
	}
	bob.call("POST", "/api/me/files/docs/copy", map[string]string{"from": "/sub", "into": "/sub"}, http.StatusBadRequest, nil)
	bob.call("POST", "/api/me/files/docs/copy", map[string]string{"from": "/../docs (2)/report.pdf", "into": "/sub"}, http.StatusNotFound, nil)
	carol.call("POST", "/api/me/files/docs/copy", map[string]string{"from": "/report.pdf", "into": "/sub"}, http.StatusForbidden, nil)
	bob.call("POST", "/api/me/files/docs/copy", map[string]string{"from": "/report.pdf", "into": "/", "volume": "w"}, http.StatusBadRequest, nil)

	// Into another volume, in the background.
	e.call("POST", "/api/volumes", map[string]any{"name": "w", "profile": "single"}, http.StatusCreated, nil)
	var job server.CopyJob
	e.call("POST", "/api/files/v/copy", map[string]any{"sources": []string{"/docs", "/docs (2)"}, "into": "/", "volume": "w"}, http.StatusAccepted, &job)
	if job.State != server.CopyRunning || job.From != "v" || job.To != "w" || job.By != "admin" {
		t.Errorf("the copy started = %+v", job)
	}
	var jobs []server.CopyJob
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		e.call("GET", "/api/copies", nil, http.StatusOK, &jobs)
		if len(jobs) == 1 && jobs[0].State != server.CopyRunning {
			break
		}
	}
	if len(jobs) != 1 || jobs[0].State != server.CopyDone || len(jobs[0].Copied) != 2 {
		t.Fatalf("copies = %+v", jobs)
	}
	e.call("GET", "/api/files/w/content?path=/docs/sub/report.pdf", nil, http.StatusOK, &body)
	if string(body) != "report" {
		t.Errorf("the copy in w = %q", body)
	}
	e.call("POST", "/api/copies/"+job.ID+"/cancel", nil, http.StatusNotFound, nil)
	e.call("POST", "/api/files/v/copy", map[string]any{"from": "/docs", "into": "/nope", "volume": "w"}, http.StatusNotFound, nil)
	bob.call("GET", "/api/copies", nil, http.StatusForbidden, nil)
}
