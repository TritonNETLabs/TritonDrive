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

// bench is a simulator under test: its accounts, the control API, Google
// and Microsoft on test servers, and S3 when the topology has S3 accounts. Only
// one versitygw runs in a process, so tests that serve S3 do not run in
// parallel.
type bench struct {
	t       *testing.T
	sim     *Sim
	list    []Account
	dir     string
	control string
	google  string
	// microsoft is where Microsoft's sign-in, Graph, uploads and downloads
	// are served.
	microsoft string
	s3        string
}

func start(t *testing.T, groups ...Group) *bench {
	t.Helper()
	dir := t.TempDir()
	list, err := Topology{Accounts: groups}.Expand("", filepath.Join(dir, "disks"))
	if err != nil {
		t.Fatal(err)
	}
	sim, err := New(list, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := sim.PrepareDisks(); err != nil {
		t.Fatal(err)
	}
	b := &bench{t: t, sim: sim, list: list, dir: dir}
	control := httptest.NewServer(sim.Handler())
	t.Cleanup(control.Close)
	google := httptest.NewServer(sim.GoogleHandler())
	t.Cleanup(google.Close)
	sim.SetGoogleBase(google.URL)
	microsoft := httptest.NewServer(sim.MicrosoftHandler())
	t.Cleanup(microsoft.Close)
	sim.SetMicrosoftBase(microsoft.URL)
	b.control, b.google, b.microsoft = control.URL, google.URL, microsoft.URL
	for _, g := range groups {
		if g.Kind != KindS3 {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		at := make(chan net.Addr, 1)
		stopped := make(chan error, 1)
		go func() {
			stopped <- sim.ServeS3(sctx, "127.0.0.1:0", dir, func(a net.Addr) { at <- a })
		}()
		t.Cleanup(func() {
			cancel()
			<-stopped
		})
		select {
		case a := <-at:
			b.s3 = a.String()
		case err := <-stopped:
			t.Fatalf("S3 did not start: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("S3 never listened")
		}
		break
	}
	return b
}

func (b *bench) account(name string) Account {
	for _, a := range b.list {
		if a.Name == name {
			return a
		}
	}
	b.t.Fatalf("no account %s", name)
	return Account{}
}

// ctl calls the control API, failing the test unless it answers want.
func (b *bench) ctl(method, path, body string, want int) []byte {
	b.t.Helper()
	req, _ := http.NewRequest(method, b.control+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		b.t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, resp.StatusCode, out, want)
	}
	return out
}

func (b *bench) report(name string) Account {
	b.t.Helper()
	var a Account
	if err := json.Unmarshal(b.ctl("GET", "/accounts/"+name, "", 200), &a); err != nil {
		b.t.Fatal(err)
	}
	return a
}

// minio is an S3 client for an account with its first key; keyed with a
// key given.
func (b *bench) minio(name string) *minio.Client {
	a := b.account(name)
	return b.keyed(a.AccessKey, a.SecretKey)
}

func (b *bench) keyed(access, secret string) *minio.Client {
	b.t.Helper()
	c, err := minio.New(b.s3, &minio.Options{Creds: credentials.NewStaticV4(access, secret, ""),
		Region: "us-east-1", BucketLookup: minio.BucketLookupPath, MaxRetries: 1})
	if err != nil {
		b.t.Fatal(err)
	}
	return c
}

func TestTopology(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	os.WriteFile(path, []byte(`accounts:
  - kind: s3
    count: 2
    size: 1TiB
    conditions: { latency: 40ms, jitter: 5ms, up: 20Mbit, errors: 0.01 }
  - kind: drive
    count: 2
    quota: 15GiB
    token_lifetime: 2m
  - kind: disk
    spare: true
`), 0o600)
	top, err := LoadTopology(path)
	if err != nil {
		t.Fatal(err)
	}
	list, err := top.Expand("http://cloudsim:9100", "/disks")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range list {
		names = append(names, a.Name)
	}
	if strings.Join(names, " ") != "s3-1 s3-2 drive-1 drive-2 disk-1" || list[4].Path != "/disks/disk-1" || !list[4].Spare || list[3].Spare {
		t.Fatalf("accounts = %v", names)
	}
	if list[0].Bucket != "bench-s3-1" || list[0].AccessKey != "SIMS31" || len(list[0].SecretKey) != 40 || list[0].SecretKey == list[1].SecretKey {
		t.Errorf("an S3 account = %+v", list[0])
	}
	if list[1].Size != 1<<40 || list[2].Size != 0 {
		t.Errorf("sizes: %s %d, %s %d", list[1].Name, list[1].Size, list[2].Name, list[2].Size)
	}
	// The control API gives the size as a string of bytes, as it does sizes
	// in conditions.
	if raw, _ := json.Marshal(list[1]); !strings.Contains(string(raw), `"size":"1099511627776"`) {
		t.Errorf("an S3 account as the control API gives it: %s", raw)
	}
	c := list[0].Conditions
	if time.Duration(c.Latency) != 40*time.Millisecond || time.Duration(c.Jitter) != 5*time.Millisecond || c.Up != 2_500_000 || c.Errors != 0.01 {
		t.Errorf("conditions = %+v", c)
	}
	d := list[2]
	if d.Email != "drive-1@cloudsim.test" || !strings.HasPrefix(d.RefreshToken, "1//") || d.RefreshToken == list[3].RefreshToken ||
		time.Duration(d.TokenLifetime) != 2*time.Minute || d.Conditions.Quota != 15<<30 {
		t.Errorf("a Drive account = %+v", d)
	}
	again, _ := top.Expand("http://cloudsim:9100", "/disks")
	if again[0].SecretKey != list[0].SecretKey || again[2].RefreshToken != d.RefreshToken {
		t.Error("credentials change between starts")
	}
	for _, bad := range []string{
		"accounts:\n  - kind: tape\n",
		"accounts:\n  - kind: s3\n    colour: blue\n",
		"accounts:\n  - kind: s3\n    quota: lots\n",
	} {
		os.WriteFile(path, []byte(bad), 0o600)
		if top, err := LoadTopology(path); err == nil {
			if _, err := top.Expand("", ""); err == nil {
				t.Errorf("accepted %q", bad)
			}
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]Size{
		"15GiB": 15 << 30, "500MB": 500e6, "4096": 4096, "20Mbit": 2_500_000, "1.5KiB": 1536, "100MB/s": 100e6, "8 bit": 1,
	} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"x", "-1", "5 parsecs", ""} {
		if _, err := ParseSize(in); err == nil {
			t.Errorf("ParseSize(%q) accepted", in)
		}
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

// TestS3: each account a bucket only its key reaches, objects as plain
// files with their previous versions kept, latency per account, traffic
// counted.
func TestS3(t *testing.T) {
	b := start(t, Group{Kind: KindS3, Count: 2}, Group{Kind: KindDisk, Count: 1})
	s31, s32 := b.account("s3-1"), b.account("s3-2")
	if st, err := os.Stat(b.account("disk-1").Path); err != nil || !st.IsDir() {
		t.Fatalf("the disk's folder: %v", err)
	}
	one, two := b.minio("s3-1"), b.minio("s3-2")
	put := func(c *minio.Client, bucket, key string, data []byte) {
		t.Helper()
		if _, err := c.PutObject(ctx, bucket, key, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(c *minio.Client, bucket, key string) []byte {
		t.Helper()
		obj, err := c.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(obj)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	first := []byte("a block of TritonDrive's")
	put(one, s31.Bucket, "blocks/ab/cd", first)
	if got := get(one, s31.Bucket, "blocks/ab/cd"); !bytes.Equal(got, first) {
		t.Errorf("read back %q", got)
	}
	file := filepath.Join(b.dir, "s3", s31.Bucket, "blocks", "ab", "cd")
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, first) {
		t.Errorf("the object's file: %q, %v", got, err)
	}
	if _, err := two.StatObject(ctx, s31.Bucket, "blocks/ab/cd", minio.StatObjectOptions{}); err == nil {
		t.Error("another account read the bucket")
	}
	if bs, err := two.ListBuckets(ctx); err != nil || len(bs) != 1 || bs[0].Name != s32.Bucket {
		t.Errorf("the second account's buckets = %+v, %v", bs, err)
	}

	// An overwrite keeps the previous version, which a stale fault brings
	// back.
	second := []byte("the block, written again")
	put(one, s31.Bucket, "blocks/ab/cd", second)
	if got := get(one, s31.Bucket, "blocks/ab/cd"); !bytes.Equal(got, second) {
		t.Fatalf("after the overwrite: %q", got)
	}
	var dmg []Damage
	json.Unmarshal(b.ctl("POST", "/accounts/s3-1/damage/stale", `{"all":true}`, 200), &dmg)
	if len(dmg) != 1 || dmg[0].Affected != 1 || dmg[0].Keys[0] != "blocks/ab/cd" {
		t.Fatalf("stale = %+v", dmg)
	}
	if got := get(one, s31.Bucket, "blocks/ab/cd"); !bytes.Equal(got, first) {
		t.Errorf("after the stale fault: %q", got)
	}

	// Latency for one account only.
	b.ctl("PATCH", "/accounts/s3-1/conditions", `{"latency":"300ms"}`, 200)
	begin := time.Now()
	one.StatObject(ctx, s31.Bucket, "blocks/ab/cd", minio.StatObjectOptions{})
	if took := time.Since(begin); took < 300*time.Millisecond {
		t.Errorf("a request with 300 ms latency took %v", took)
	}
	begin = time.Now()
	two.ListBuckets(ctx)
	if took := time.Since(begin); took > 250*time.Millisecond {
		t.Errorf("the other account's request took %v", took)
	}
	r1, r2 := b.report("s3-1"), b.report("s3-2")
	if time.Duration(r1.Conditions.Latency) != 300*time.Millisecond || r2.Conditions.Latency != 0 {
		t.Errorf("conditions = %+v / %+v", r1.Conditions, r2.Conditions)
	}
	if r1.Counters.Requests < 6 || r1.Counters.BytesIn < int64(len(first)+len(second)) || r1.Counters.BytesOut < int64(2*len(first)+len(second)) {
		t.Errorf("s3-1's counters = %+v", r1.Counters)
	}
	if r1.Objects != 1 || r1.Stored != int64(len(first)) {
		t.Errorf("s3-1 stores %d objects, %d bytes", r1.Objects, r1.Stored)
	}
	if r2.Counters.Requests < 2 {
		t.Errorf("s3-2's counters = %+v", r2.Counters)
	}

	// Deletes are counted apart, among the requests: one object, then
	// two at once.
	b.ctl("DELETE", "/accounts/s3-1/conditions", "", 200)
	before := b.report("s3-1").Counters
	if err := one.RemoveObject(ctx, s31.Bucket, "blocks/ab/cd", minio.RemoveObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	put(one, s31.Bucket, "blocks/ef/01", first)
	put(one, s31.Bucket, "blocks/ef/02", second)
	objs := make(chan minio.ObjectInfo, 2)
	objs <- minio.ObjectInfo{Key: "blocks/ef/01"}
	objs <- minio.ObjectInfo{Key: "blocks/ef/02"}
	close(objs)
	for e := range one.RemoveObjects(ctx, s31.Bucket, objs, minio.RemoveObjectsOptions{}) {
		t.Fatalf("removing %s: %v", e.ObjectName, e.Err)
	}
	after := b.report("s3-1").Counters
	if d, r := after.Deletes-before.Deletes, after.Requests-before.Requests; d != 2 || r < 4 {
		t.Errorf("%d deletes among %d requests, want 2 among 4 or more", d, r)
	}
	if d := b.report("s3-2").Counters.Deletes; d != 0 {
		t.Errorf("s3-2 counted %d deletes", d)
	}
}
