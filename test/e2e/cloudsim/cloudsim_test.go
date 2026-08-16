package cloudsim

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var ctx = context.Background()

func TestTopology(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	os.WriteFile(path, []byte("accounts:\n  - kind: s3\n    count: 2\n    conditions: { latency: 40ms, jitter: 5ms }\n  - kind: disk\n"), 0o600)
	top, err := LoadTopology(path)
	if err != nil {
		t.Fatal(err)
	}
	list, err := top.Expand("http://cloudsim:9100", "/disks")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].Name != "s3-1" || list[1].Name != "s3-2" || list[2].Name != "disk-1" || list[2].Path != "/disks/disk-1" {
		t.Fatalf("accounts = %+v", list)
	}
	if list[0].Bucket != "bench-s3-1" || list[0].AccessKey != "SIMS31" || len(list[0].SecretKey) != 40 || list[0].SecretKey == list[1].SecretKey {
		t.Errorf("an S3 account = %+v", list[0])
	}
	again, _ := top.Expand("http://cloudsim:9100", "/disks")
	if again[0].SecretKey != list[0].SecretKey {
		t.Error("keys change between starts")
	}
	if time.Duration(list[0].Conditions.Latency) != 40*time.Millisecond || time.Duration(list[0].Conditions.Jitter) != 5*time.Millisecond {
		t.Errorf("conditions = %+v", list[0].Conditions)
	}
	os.WriteFile(path, []byte("accounts:\n  - kind: tape\n"), 0o600)
	if top, err := LoadTopology(path); err == nil {
		if _, err := top.Expand("", ""); err == nil {
			t.Error("an unknown kind was accepted")
		}
	}
	os.WriteFile(path, []byte("accounts:\n  - kind: s3\n    colour: blue\n"), 0o600)
	if _, err := LoadTopology(path); err == nil {
		t.Error("an unknown field was accepted")
	}
}

func TestAccessKeyOf(t *testing.T) {
	if k := accessKeyOf("AWS4-HMAC-SHA256 Credential=SIMS31/20261128/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=x", ""); k != "SIMS31" {
		t.Errorf("from the header: %q", k)
	}
	if k := accessKeyOf("", "X-Amz-Credential=SIMS32%2F20261128%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Signature=x"); k != "SIMS32" {
		t.Errorf("from a presigned URL: %q", k)
	}
	if k := accessKeyOf("", "a=b"); k != "" {
		t.Errorf("unsigned: %q", k)
	}
}

// TestS3Accounts: each account a bucket only its key reaches, objects as
// plain files, latency applied per account and changed through the control
// API, requests counted.
func TestS3Accounts(t *testing.T) {
	dir := t.TempDir()
	list, _ := Topology{Accounts: []Group{{Kind: KindS3, Count: 2}, {Kind: KindDisk, Count: 1}}}.Expand("", filepath.Join(dir, "disks"))
	sim := New(list)
	if err := sim.PrepareDisks(); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(list[2].Path); err != nil || !st.IsDir() {
		t.Fatalf("the disk's folder: %v", err)
	}
	control := httptest.NewServer(sim.Handler())
	defer control.Close()
	sctx, cancel := context.WithCancel(ctx)
	at := make(chan net.Addr, 1)
	stopped := make(chan error, 1)
	go func() {
		stopped <- sim.ServeS3(sctx, "127.0.0.1:0", filepath.Join(dir, "s3"), func(a net.Addr) { at <- a })
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	var addr string
	select {
	case a := <-at:
		addr = a.String()
	case err := <-stopped:
		t.Fatalf("S3 did not start: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("S3 never listened")
	}
	client := func(a Account) *minio.Client {
		c, err := minio.New(addr, &minio.Options{Creds: credentials.NewStaticV4(a.AccessKey, a.SecretKey, ""), Region: "us-east-1", BucketLookup: minio.BucketLookupPath})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	one, two := client(list[0]), client(list[1])
	data := []byte("a block of TritonDrive's")
	if _, err := one.PutObject(ctx, list[0].Bucket, "blocks/ab/cd", bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	obj, err := one.GetObject(ctx, list[0].Bucket, "blocks/ab/cd", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(obj); !bytes.Equal(got, data) {
		t.Errorf("read back %q", got)
	}
	// A plain file, which faults can act on.
	if got, err := os.ReadFile(filepath.Join(dir, "s3", list[0].Bucket, "blocks", "ab", "cd")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("the object's file: %q, %v", got, err)
	}
	if _, err := two.StatObject(ctx, list[0].Bucket, "blocks/ab/cd", minio.StatObjectOptions{}); err == nil {
		t.Error("another account read the bucket")
	}
	if b, err := two.ListBuckets(ctx); err != nil || len(b) != 1 || b[0].Name != list[1].Bucket {
		t.Errorf("the second account's buckets = %+v, %v", b, err)
	}

	// Latency through the control API, for one account only.
	req, _ := http.NewRequest("PUT", control.URL+"/accounts/s3-1/conditions", strings.NewReader(`{"latency":"300ms"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("set latency: %v, %v", resp, err)
	}
	start := time.Now()
	one.StatObject(ctx, list[0].Bucket, "blocks/ab/cd", minio.StatObjectOptions{})
	if took := time.Since(start); took < 300*time.Millisecond {
		t.Errorf("a request with 300 ms latency took %v", took)
	}
	start = time.Now()
	two.ListBuckets(ctx)
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Errorf("the other account's request took %v", took)
	}
	resp, err = http.Get(control.URL + "/accounts")
	if err != nil {
		t.Fatal(err)
	}
	var got []Account
	json.NewDecoder(resp.Body).Decode(&got)
	resp.Body.Close()
	if len(got) != 3 || time.Duration(got[0].Conditions.Latency) != 300*time.Millisecond || got[0].Requests < 3 || got[1].Requests < 2 || got[1].Conditions.Latency != 0 {
		t.Errorf("accounts = %+v", got)
	}
	req, _ = http.NewRequest("PUT", control.URL+"/conditions", strings.NewReader(`{"latency":"0s"}`))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Errorf("clear every account's conditions: %v, %v", resp, err)
	}
	req, _ = http.NewRequest("PUT", control.URL+"/accounts/nope/conditions", strings.NewReader(`{}`))
	if resp, _ := http.DefaultClient.Do(req); resp == nil || resp.StatusCode != 404 {
		t.Errorf("an unknown account: %v", resp)
	}
}
