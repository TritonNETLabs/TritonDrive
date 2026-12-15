package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestBucketRoutes (ADR-0072): an administrator chooses where buckets made
// over S3 go and lets users make them; the share list says who made one.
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

	e.call("PATCH", "/api/users/bob", map[string]bool{"buckets": true}, http.StatusNoContent, nil)
	var me server.User
	bob.call("GET", "/api/me", nil, http.StatusOK, &me)
	if !me.Buckets {
		t.Errorf("bob = %+v", me)
	}
	if err := e.s.MakeBucket(context.Background(), "bob", "photos"); err != nil {
		t.Fatal(err)
	}
	var shares []server.Share
	e.call("GET", "/api/shares", nil, http.StatusOK, &shares)
	if len(shares) != 1 || shares[0].Maker != "bob" || shares[0].Path != "/s3/photos" {
		t.Errorf("the shares = %+v", shares)
	}
}
