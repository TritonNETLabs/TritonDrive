package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestBucketRoutes (ADR-0072): an administrator chooses where buckets made
// over S3 go and lets users make them; the share list says who made one,
// and which have Object Lock, whose governance locks an administrator
// lifts (ADR-0074).
func TestBucketRoutes(t *testing.T) {
	e := volumeEnv(t)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)
	bob := e.as("bob", "bob password")

	var p server.BucketPlace
	e.call("GET", "/api/settings/buckets", nil, http.StatusOK, &p)
	if p != (server.BucketPlace{Folder: "/"}) {
		t.Errorf("the place = %+v", p)
	}
	e.call("PUT", "/api/settings/buckets", server.BucketPlace{Volume: "v", Folder: "s3"}, http.StatusOK, &p)
	if p != (server.BucketPlace{Volume: "v", Folder: "/s3"}) {
		t.Errorf("the place set = %+v", p)
	}
	e.call("PUT", "/api/settings/buckets", server.BucketPlace{Volume: "nope"}, http.StatusNotFound, nil)
	bob.call("GET", "/api/settings/buckets", nil, http.StatusForbidden, nil)
	bob.call("PUT", "/api/settings/buckets", server.BucketPlace{}, http.StatusForbidden, nil)

	// Public buckets (ADR-0076): off until an administrator turns them on.
	var public map[string]bool
	e.call("GET", "/api/settings/public-buckets", nil, http.StatusOK, &public)
	if public["on"] {
		t.Errorf("public buckets start %v", public)
	}
	e.call("PUT", "/api/settings/public-buckets", map[string]bool{"on": true}, http.StatusOK, nil)
	e.call("GET", "/api/settings/public-buckets", nil, http.StatusOK, &public)
	if !public["on"] {
		t.Errorf("public buckets set %v", public)
	}
	bob.call("GET", "/api/settings/public-buckets", nil, http.StatusForbidden, nil)
	bob.call("PUT", "/api/settings/public-buckets", map[string]bool{"on": false}, http.StatusForbidden, nil)

	e.call("PATCH", "/api/users/bob", map[string]bool{"buckets": true}, http.StatusNoContent, nil)
	var me server.User
	bob.call("GET", "/api/me", nil, http.StatusOK, &me)
	if !me.Buckets {
		t.Errorf("bob = %+v", me)
	}
	if err := e.s.MakeBucket(context.Background(), "bob", "photos", false); err != nil {
		t.Fatal(err)
	}
	var shares []server.Share
	e.call("GET", "/api/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || shares[0].Maker != "bob" || shares[0].Path != "/s3/photos" || shares[0].ObjectLock != nil {
		t.Errorf("the shares = %+v", shares)
	}

	// An administrator lifts a bucket's governance locks (ADR-0074).
	if err := e.s.MakeBucket(context.Background(), "bob", "vault", true); err != nil {
		t.Fatal(err)
	}
	e.call("GET", "/api/shares", nil, http.StatusOK, &shares)
	if len(shares) != 2 || shares[1].Name != "vault" || shares[1].ObjectLock == nil {
		t.Errorf("the shares = %+v", shares)
	}
	var lifted map[string]int
	e.call("POST", "/api/shares/vault/lift-governance", nil, http.StatusOK, &lifted)
	if lifted["lifted"] != 0 {
		t.Errorf("lifted = %v", lifted)
	}
	bob.call("POST", "/api/shares/vault/lift-governance", nil, http.StatusForbidden, nil)
	e.call("POST", "/api/shares/photos/lift-governance", nil, http.StatusBadRequest, nil)
}
