package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// TestS3EndToEnd: the daemon serves its shares over S3 (ADR-0032). An
// administrator makes a user's key; the user's S3 client writes and lists,
// and the file is there over WebDAV; the S3 endpoint shows with the
// share; a deleted key stops working; options decide where S3 is and
// what people are told.
func TestS3EndToEnd(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d := startDaemon(t, dir, func(o *options) { o.s3Listen = "127.0.0.1:0" })
	if d.s3 == "" {
		t.Fatal("S3 is not listening")
	}
	c := newClient(t, d.http)
	c.do("POST", "/api/setup", map[string]string{"username": "admin", "password": "correct horse"}, 201, nil)
	for i := 1; i <= 2; i++ {
		c.do("POST", "/api/accounts", map[string]any{"name": fmt.Sprintf("disk%d", i), "provider": "folder",
			"settings": map[string]string{"path": filepath.Join(dir, fmt.Sprintf("cloud%d", i))}}, 201, nil)
	}
	c.do("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, 200, nil)
	c.do("POST", "/api/volumes", map[string]any{"name": "family", "profile": "mirror"}, 201, nil)
	c.do("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, 201, nil)
	var sh server.Share
	c.do("POST", "/api/shares", map[string]any{"name": "media", "volume": "family", "path": "/media",
		"access": []map[string]any{{"user": "bob", "writable": true}}}, 201, &sh)
	if sh.S3 != "http://nas.test:9000" {
		t.Errorf("the share's S3 endpoint = %q", sh.S3)
	}
	var key server.NewS3Key
	c.do("POST", "/api/users/bob/s3-keys", map[string]string{"name": "laptop"}, 201, &key)

	mc, err := minio.New(d.s3, &minio.Options{Creds: miniocreds.NewStaticV4(key.AccessKey, key.Secret, ""),
		Region: "us-east-1", BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	buckets, err := mc.ListBuckets(ctx)
	if err != nil || len(buckets) != 1 || buckets[0].Name != "media" {
		t.Fatalf("bob's buckets = %+v, %v", buckets, err)
	}
	data := []byte("over S3, read over WebDAV")
	if _, err := mc.PutObject(ctx, "media", "docs/report.txt", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := c.do("GET", "/dav/media/docs/report.txt", nil, 200, nil, "bob", "bob password"); !bytes.Equal(got, data) {
		t.Errorf("over WebDAV = %q", got)
	}
	c.do("PUT", "/dav/media/docs/back.txt", []byte("over WebDAV, read over S3"), 201, nil, "bob", "bob password")
	obj, err := mc.GetObject(ctx, "media", "docs/back.txt", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(obj); err != nil || string(got) != "over WebDAV, read over S3" {
		t.Errorf("over S3 = %q, %v", got, err)
	}
	var keys []string
	for o := range mc.ListObjects(ctx, "media", minio.ListObjectsOptions{Recursive: true}) {
		if o.Err != nil {
			t.Fatal(o.Err)
		}
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, " ") != "docs/back.txt docs/report.txt" {
		t.Errorf("keys = %v", keys)
	}

	c.do("DELETE", "/api/users/bob/s3-keys/"+key.AccessKey, nil, 204, nil)
	if _, err := mc.ListBuckets(ctx); err == nil || minio.ToErrorResponse(err).Code != "InvalidAccessKeyId" {
		t.Errorf("a deleted key: %v", err)
	}

	// Where S3 is, and what people are told.
	for _, tc := range []struct {
		o    options
		want string
	}{
		{options{s3Listen: "off"}, ""},
		{options{}, ""},
		{options{s3Listen: ":9000", publicURL: "https://nas.example.com"}, "http://nas.example.com:9000"},
		{options{s3Listen: ":9443", publicURL: "https://nas.example.com", tlsCert: "c", tlsKey: "k"}, "https://nas.example.com:9443"},
		{options{s3Listen: ":9000", s3PublicURL: "https://s3.example.com"}, "https://s3.example.com"},
		{options{s3Listen: ":9000", publicURL: "https://nas.example.com", nasAddress: "192.168.200.215"}, "http://192.168.200.215:9000"},
		{options{s3Listen: ":9000", nasAddress: "fd00::215"}, "http://[fd00::215]:9000"},
		{options{s3Listen: ":9000", s3PublicURL: "https://s3.example.com", nasAddress: "192.168.200.215"}, "https://s3.example.com"},
	} {
		if got := tc.o.s3URL(); got != tc.want {
			t.Errorf("s3URL(%+v) = %q, want %q", tc.o, got, tc.want)
		}
	}
}
