package s3

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/minio/minio-go/v7"
	miniocreds "github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	keyring "github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

const (
	aliceID = 1001
	bobID   = 1002
)

// directory is adaptertest's, with S3 keys and buckets made over S3
// (buckets_test.go).
type directory struct {
	*adaptertest.Directory
	mu   sync.Mutex
	keys map[string][2]string // access key -> user, secret
	buckets
}

func (d *directory) S3Key(_ context.Context, access string) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	k, ok := d.keys[access]
	if !ok {
		return "", "", adapter.ErrDenied
	}
	return k[0], k[1], nil
}

func (d *directory) deleteKey(access string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.keys, access)
}

type env struct {
	t     *testing.T
	url   string
	ca    *x509.CertPool
	dir   *directory
	fsys  *vfs.FS
	store *vfstest.MemStore
	vol   *vfs.Volume
	obs   *adaptertest.Recorder
}

// start serves a fresh volume over S3. Shares: docs (folder /docs), which
// alice may write and bob read; pub (/public), alice's alone.
func start(t *testing.T, useTLS bool) *env {
	t.Helper()
	store := vfstest.NewMemStore()
	f, err := vfs.Open(ctx, vfs.Options{MetaPath: filepath.Join(t.TempDir(), "metadata.db"),
		Blocks: store, Keys: vfstest.Keys(t), Crypto: crypto.Options{}, Profiles: []string{"standard"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	vol := vfstest.Volume(t, f, "main")
	sys := vfs.WithActor(ctx, vfs.System)
	vol.MkdirAll(sys, "docs", 0o777)
	vol.MkdirAll(sys, "public", 0o777)
	d := &directory{Directory: adaptertest.New(), keys: map[string][2]string{
		"ALICEKEY": {"alice", "alice-secret"}, "BOBKEY": {"bob", "bob-secret"}}}
	alice, bob := vfs.Actor{User: aliceID}, vfs.Actor{User: bobID}
	d.Grant("alice", adapter.Grant{ID: 1, Share: "docs", Volume: vol, Root: "/docs", Writable: true, Actor: alice})
	d.Grant("alice", adapter.Grant{ID: 2, Share: "pub", Volume: vol, Root: "/public", Writable: true, Actor: alice})
	d.Grant("bob", adapter.Grant{ID: 1, Share: "docs", Volume: vol, Root: "/docs", Actor: bob})
	d.buckets = buckets{vol: vol, makers: map[string]bool{"alice": true}, made: map[string]*made{}}
	e := &env{t: t, dir: d, fsys: f, store: store, vol: vol, obs: &adaptertest.Recorder{}}
	cfg := Config{Dir: d, Listen: "127.0.0.1:0", Observe: e.obs,
		Volumes: func(context.Context) ([]*vfs.Volume, error) { return []*vfs.Volume{vol}, nil }}
	scheme := "http"
	if useTLS {
		cfg.CertFile, cfg.KeyFile, e.ca = selfSigned(t)
		scheme = "https"
	}
	at := make(chan net.Addr, 1)
	cfg.Listening = func(a net.Addr) { at <- a }
	sctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	var served error
	go func() {
		served = Serve(sctx, cfg)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
			if served != nil {
				t.Errorf("gateway: %v", served)
			}
		case <-time.After(20 * time.Second):
			t.Error("the gateway did not stop")
		}
	})
	select {
	case a := <-at:
		e.url = scheme + "://" + a.String()
	case <-stopped:
		t.Fatalf("the gateway did not start: %v", served)
	case <-time.After(20 * time.Second):
		t.Fatal("the gateway never listened")
	}
	return e
}

func selfSigned(t *testing.T) (cert, key string, pool *x509.CertPool) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "tritondrive"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	c, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(c)
	return cert, key, pool
}

// client is the AWS SDK for Go v2 with its current defaults: CRC32 checksums,
// sent as trailers of chunked uploads.
func (e *env) client(access, secret string) *s3.Client {
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: e.ca}}}
	return s3.New(s3.Options{Region: "us-east-1", Credentials: awscreds.NewStaticCredentialsProvider(access, secret, ""),
		BaseEndpoint: aws.String(e.url), UsePathStyle: true, HTTPClient: hc,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported, RetryMaxAttempts: 1})
}

func (e *env) alice() *s3.Client { return e.client("ALICEKEY", "alice-secret") }
func (e *env) bob() *s3.Client   { return e.client("BOBKEY", "bob-secret") }

// code is an S3 error's code, "ok" for none.
func code(err error) string {
	var ae smithy.APIError
	switch {
	case err == nil:
		return "ok"
	case errors.As(err, &ae):
		return ae.ErrorCode()
	}
	return "error: " + err.Error()
}

func want(t *testing.T, what string, err error, c string) {
	t.Helper()
	if got := code(err); got != c {
		t.Errorf("%s: %s; want %s", what, got, c)
	}
}

func put(t *testing.T, c *s3.Client, bucket, key, body string, opts ...func(*s3.PutObjectInput)) (*s3.PutObjectOutput, error) {
	t.Helper()
	in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)}
	for _, o := range opts {
		o(in)
	}
	return c.PutObject(ctx, in)
}

func get(t *testing.T, c *s3.Client, bucket, key string) (string, *s3.GetObjectOutput, error) {
	t.Helper()
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		return "", nil, err
	}
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	return string(b), out, err
}

// TestCopySharesBlocks: CopyObject in a volume, between buckets too,
// stores no block (ADR-0062), and the copy keeps the source's ETag.
func TestCopySharesBlocks(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	big := strings.Repeat("0123456789", 100)
	if _, err := put(t, a, "docs", "big.bin", big, func(in *s3.PutObjectInput) { in.Metadata = map[string]string{"colour": "blue"} }); err != nil {
		t.Fatal(err)
	}
	blocks := e.store.Len()
	_, err := a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("pub"), Key: aws.String("big.bin"), CopySource: aws.String("docs/big.bin")})
	want(t, "copy between buckets", err, "ok")
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("big.bin"), CopySource: aws.String("docs/big.bin"),
		MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("text/plain")})
	want(t, "copy onto itself", err, "ok")
	if n := e.store.Len() - blocks; n != 0 {
		t.Fatalf("copies stored %d blocks", n)
	}
	for _, o := range [][2]string{{"pub", "big.bin"}, {"docs", "big.bin"}} {
		body, g, err := get(t, a, o[0], o[1])
		if err != nil || body != big || *g.ETag != md5ETag(big) {
			t.Errorf("%s/%s = %d bytes, %+v, %v", o[0], o[1], len(body), g, err)
		}
	}
	if _, g, _ := get(t, a, "pub", "big.bin"); g == nil || g.Metadata["colour"] != "blue" {
		t.Errorf("the copy's metadata = %+v", g)
	}
	if _, g, _ := get(t, a, "docs", "big.bin"); g == nil || *g.ContentType != "text/plain" {
		t.Errorf("replaced metadata = %+v", g)
	}
}

func md5ETag(s string) string {
	sum := md5.Sum([]byte(s))
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func listKeys(t *testing.T, c *s3.Client, in *s3.ListObjectsV2Input) (objects, prefixes []string) {
	t.Helper()
	out, err := c.ListObjectsV2(ctx, in)
	if err != nil {
		t.Fatalf("list %+v: %v", in, err)
	}
	for _, o := range out.Contents {
		objects = append(objects, *o.Key)
	}
	for _, p := range out.CommonPrefixes {
		prefixes = append(prefixes, *p.Prefix)
	}
	return objects, prefixes
}

// TestObjects: objects as files, over HTTPS with the AWS SDK's defaults.
func TestObjects(t *testing.T) {
	e := start(t, true)
	a := e.alice()

	out, err := put(t, a, "docs", "notes/today.txt", "hello", func(in *s3.PutObjectInput) {
		in.ContentType = aws.String("text/plain")
		in.Metadata = map[string]string{"colour": "blue"}
	})
	if err != nil || *out.ETag != md5ETag("hello") {
		t.Fatalf("put = %+v, %v", out, err)
	}
	body, g, err := get(t, a, "docs", "notes/today.txt")
	if err != nil || body != "hello" || *g.ETag != md5ETag("hello") || *g.ContentType != "text/plain" || g.Metadata["colour"] != "blue" {
		t.Fatalf("get = %q, %+v, %v", body, g, err)
	}
	// It is a file in the share's folder, owned by alice.
	if b, err := e.vol.ReadFile(ctx, "docs/notes/today.txt"); err != nil || string(b) != "hello" {
		t.Errorf("the file = %q, %v", b, err)
	}
	if st, _ := e.vol.Stat(ctx, "docs/notes/today.txt"); st.Owner != aliceID {
		t.Errorf("owner = %d", st.Owner)
	}
	// Ranges, HEAD, conditions.
	r, err := a.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("notes/today.txt"), Range: aws.String("bytes=1-3")})
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := io.ReadAll(r.Body)
	if string(rb) != "ell" || *r.ContentRange != "bytes 1-3/5" {
		t.Errorf("range = %q, %s", rb, *r.ContentRange)
	}
	h, err := a.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("notes/today.txt")})
	if err != nil || *h.ContentLength != 5 || *h.ETag != md5ETag("hello") {
		t.Errorf("head = %+v, %v", h, err)
	}
	_, err = a.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("notes/today.txt"), IfNoneMatch: aws.String(md5ETag("hello"))})
	if code(err) != "NotModified" && !strings.Contains(fmt.Sprint(err), "304") {
		t.Errorf("If-None-Match on the same ETag: %v", err)
	}
	_, err = a.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("docs"), Key: aws.String("notes/today.txt"), IfMatch: aws.String(`"nope"`)})
	want(t, "If-Match on another ETag", err, "PreconditionFailed")
	_, err = put(t, a, "docs", "notes/today.txt", "again", func(in *s3.PutObjectInput) { in.IfNoneMatch = aws.String("*") })
	want(t, "If-None-Match: * over an object", err, "PreconditionFailed")
	_, err = put(t, a, "docs", "notes/today.txt", "again", func(in *s3.PutObjectInput) { in.IfMatch = aws.String(md5ETag("hello")) })
	want(t, "If-Match the current ETag", err, "ok")
	_, err = put(t, a, "docs", "notes/today.txt", "third", func(in *s3.PutObjectInput) { in.IfMatch = aws.String(md5ETag("hello")) })
	want(t, "If-Match an old ETag", err, "PreconditionFailed")
	_, err = put(t, a, "docs", "fresh.txt", "new", func(in *s3.PutObjectInput) { in.IfNoneMatch = aws.String("*") })
	want(t, "If-None-Match: * where nothing is", err, "ok")

	// A checksum the body does not match: refused, nothing stored.
	_, err = put(t, a, "docs", "bad.txt", "payload", func(in *s3.PutObjectInput) { in.ChecksumCRC32 = aws.String("AAAAAA==") })
	want(t, "a wrong CRC32", err, "BadDigest")
	_, err = a.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("bad.txt")})
	if err == nil {
		t.Error("a body that failed its checksum was stored")
	}
	if l, _ := e.vol.Uploads(vfs.WithActor(ctx, vfs.System)); l != nil {
		if es, _ := l.List(vfs.WithActor(ctx, vfs.System), "/"); len(es) != 0 {
			t.Errorf("the upload area holds %d entries after the uploads", len(es))
		}
	}

	// rclone's modification time sets the file's.
	when := time.Date(2020, 5, 17, 10, 0, 0, 500_000_000, time.UTC)
	put(t, a, "docs", "old.txt", "from 2020", func(in *s3.PutObjectInput) {
		in.Metadata = map[string]string{"mtime": fmt.Sprintf("%d.5", when.Unix())}
	})
	if st, _ := e.vol.Stat(ctx, "docs/old.txt"); !st.ModTime.Equal(when) {
		t.Errorf("mtime = %v, want %v", st.ModTime, when)
	}
	if h, _ := a.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("old.txt")}); h == nil || !h.LastModified.Equal(when.Truncate(time.Second)) {
		t.Errorf("last modified = %v", h)
	}

	// Keys a file system can't hold, and keys over folders and files.
	for _, k := range []string{"a//b", "/lead"} {
		_, err := put(t, a, "docs", k, "x")
		want(t, "key "+k, err, "InvalidArgument")
	}
	// The gateway itself turns away "." and ".." parts.
	for _, k := range []string{"a/./b", "a/../b"} {
		if _, err := put(t, a, "docs", k, "x"); err == nil {
			t.Errorf("key %s was stored", k)
		}
	}
	_, err = put(t, a, "docs", "notes", "a file over a folder")
	want(t, "a key naming a folder", err, "ExistingObjectIsDirectory")
	_, err = put(t, a, "docs", "fresh.txt/inner", "below a file")
	want(t, "a key below a file", err, "ObjectParentIsFile")
	_, _, err = get(t, a, "docs", "fresh.txt/inner")
	want(t, "read a key below a file", err, "NoSuchKey")

	// Folders: "dir/" makes one, which lists as an object.
	_, err = put(t, a, "docs", "empty/", "")
	want(t, "make a folder", err, "ok")
	if st, err := e.vol.Stat(ctx, "docs/empty"); err != nil || !st.IsDir {
		t.Errorf("the folder = %+v, %v", st, err)
	}
	if h, err := a.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("empty/")}); err != nil || *h.ContentLength != 0 || *h.ETag != md5ETag("") {
		t.Errorf("head of a folder = %+v, %v", h, err)
	}
	_, err = put(t, a, "docs", "full/", "data")
	want(t, "a folder with data", err, "DirectoryObjectContainsData")

	// Listings in S3's order.
	put(t, a, "docs", "a-b", "dash")
	put(t, a, "docs", "a/c", "slash")
	objs, _ := listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs")})
	if w := []string{"a-b", "a/c", "empty/", "fresh.txt", "notes/today.txt", "old.txt"}; !slices.Equal(objs, w) {
		t.Errorf("list = %v, want %v", objs, w)
	}
	objs, prefixes := listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Delimiter: aws.String("/")})
	if !slices.Equal(objs, []string{"a-b", "fresh.txt", "old.txt"}) || !slices.Equal(prefixes, []string{"a/", "empty/", "notes/"}) {
		t.Errorf("list / = %v, %v", objs, prefixes)
	}
	var paged []string
	var token *string
	for range 10 {
		out, err := a.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), MaxKeys: aws.Int32(2), ContinuationToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range out.Contents {
			paged = append(paged, *o.Key)
		}
		if !*out.IsTruncated {
			break
		}
		token = out.NextContinuationToken
	}
	if len(paged) != 6 || paged[0] != "a-b" || paged[5] != "old.txt" {
		t.Errorf("paged = %v", paged)
	}
	v1, err := a.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String("docs"), Prefix: aws.String("notes/")})
	if err != nil || len(v1.Contents) != 1 || *v1.Contents[0].Key != "notes/today.txt" {
		t.Errorf("list v1 = %+v, %v", v1, err)
	}

	// Copies, within and between shares, keeping or replacing metadata.
	// (Writing an object replaces its metadata, as in S3.)
	if _, g, _ := get(t, a, "docs", "notes/today.txt"); g == nil || g.Metadata["colour"] != "" {
		t.Errorf("metadata after a rewrite = %+v", g)
	}
	put(t, a, "docs", "notes/today.txt", "again", func(in *s3.PutObjectInput) { in.Metadata = map[string]string{"colour": "blue"} })
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("pub"), Key: aws.String("copy.txt"), CopySource: aws.String("docs/notes/today.txt")})
	want(t, "copy between shares", err, "ok")
	body, g, _ = get(t, a, "pub", "copy.txt")
	if body != "again" || g.Metadata["colour"] != "blue" || *g.ETag != md5ETag("again") {
		t.Errorf("the copy = %q, %+v", body, g)
	}
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("notes/copy.txt"), CopySource: aws.String("docs/notes/today.txt"),
		MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("text/markdown")})
	want(t, "copy replacing metadata", err, "ok")
	if _, g, _ := get(t, a, "docs", "notes/copy.txt"); g == nil || *g.ContentType != "text/markdown" || g.Metadata["colour"] != "" {
		t.Errorf("replaced metadata = %+v", g)
	}

	// Deleting, idempotently; folders left empty go, a folder made over S3
	// stays.
	_, err = a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("a/c")})
	want(t, "delete", err, "ok")
	if _, err := e.vol.Stat(ctx, "docs/a"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the emptied folder a: %v", err)
	}
	_, err = a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("a/c")})
	want(t, "delete again", err, "ok")
	put(t, a, "docs", "empty/inside", "x")
	a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("empty/inside")})
	if _, err := e.vol.Stat(ctx, "docs/empty"); err != nil {
		t.Errorf("a folder made over S3 went with its last object: %v", err)
	}
	del, err := a.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("docs"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("a-b")}, {Key: aws.String("old.txt")}, {Key: aws.String("bad//key")}}}})
	if err != nil || len(del.Deleted) != 2 || len(del.Errors) != 1 {
		t.Errorf("delete objects = %+v, %v", del, err)
	}

	// The observer saw the share's requests and bytes.
	if e.obs.Bytes("docs s3 in") == 0 || e.obs.Bytes("docs s3 out") == 0 {
		t.Errorf("bytes counted: in %d, out %d", e.obs.Bytes("docs s3 in"), e.obs.Bytes("docs s3 out"))
	}
	if r := e.obs.Requests(); !slices.Contains(r, "docs s3 put ok") || !slices.Contains(r, "docs s3 get ok") {
		t.Errorf("requests = %v", r)
	}
}

// TestAccess: shares are buckets for their users only, read-only grants
// refuse writes, ACLs inside a share apply, and keys stop at once.
func TestAccess(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	names := func(c *s3.Client) (out []string) {
		l, err := c.ListBuckets(ctx, &s3.ListBucketsInput{})
		if err != nil {
			t.Fatalf("list buckets: %v", err)
		}
		for _, x := range l.Buckets {
			out = append(out, *x.Name)
		}
		return out
	}
	if got := names(a); !slices.Equal(got, []string{"docs", "pub"}) {
		t.Errorf("alice's buckets = %v", got)
	}
	if got := names(b); !slices.Equal(got, []string{"docs"}) {
		t.Errorf("bob's buckets = %v", got)
	}
	put(t, a, "docs", "shared.txt", "for bob")
	if body, _, err := get(t, b, "docs", "shared.txt"); err != nil || body != "for bob" {
		t.Errorf("bob reads: %q, %v", body, err)
	}
	_, err := put(t, b, "docs", "bob.txt", "x")
	want(t, "bob writes a read-only share", err, "AccessDenied")
	_, err = b.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("shared.txt")})
	want(t, "bob deletes", err, "AccessDenied")
	_, _, err = get(t, b, "pub", "anything")
	want(t, "bob reads alice's share", err, "NoSuchBucket")
	_, err = b.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("x"), CopySource: aws.String("pub/x")})
	if code(err) == "ok" {
		t.Error("bob copied out of alice's share")
	}
	_, err = b.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("newbucket")})
	want(t, "bob makes a bucket, unallowed", err, "AccessDenied")

	// An ACL inside the share: alice's private folder, bob kept out.
	sys := vfs.WithActor(ctx, vfs.System)
	e.vol.MkdirAll(sys, "docs/private", 0o700)
	e.vol.Chown(sys, "docs/private", aliceID, 0)
	if err := e.vol.SetACL(sys, "docs/private", &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: aliceID, Mask: acl.All, Flags: acl.FileInherit | acl.DirInherit}}}); err != nil {
		t.Fatal(err)
	}
	_, err = put(t, a, "docs", "private/mine.txt", "alice only")
	want(t, "alice writes her private folder", err, "ok")
	_, _, err = get(t, b, "docs", "private/mine.txt")
	want(t, "bob reads alice's private file", err, "AccessDenied")

	// Credentials.
	_, err = e.client("ALICEKEY", "wrong").ListBuckets(ctx, &s3.ListBucketsInput{})
	want(t, "a wrong secret", err, "SignatureDoesNotMatch")
	_, err = e.client("NOBODY", "x").ListBuckets(ctx, &s3.ListBucketsInput{})
	want(t, "an unknown key", err, "InvalidAccessKeyId")
	e.dir.deleteKey("BOBKEY")
	_, err = b.ListBuckets(ctx, &s3.ListBucketsInput{})
	want(t, "bob's key deleted", err, "InvalidAccessKeyId")
	// Revoked access applies at once.
	e.dir.Revoke("alice")
	_, _, err = get(t, a, "docs", "shared.txt")
	want(t, "alice's access revoked", err, "NoSuchBucket")
}

// TestMultipart: multipart uploads from minio-go, TritonDrive's own S3
// client, over plain HTTP with chunk-signed parts, and part by part with
// the AWS SDK.
func TestMultipart(t *testing.T) {
	e := start(t, false)
	mc, err := minio.New(strings.TrimPrefix(e.url, "http://"), &minio.Options{
		Creds: miniocreds.NewStaticV4("ALICEKEY", "alice-secret", ""), Region: "us-east-1", BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 12<<20+123)
	rand.Read(big)
	if _, err := mc.PutObject(ctx, "docs", "big.bin", bytes.NewReader(big), -1, minio.PutObjectOptions{PartSize: 5 << 20}); err != nil {
		t.Fatalf("minio-go's streamed multipart upload: %v", err)
	}
	obj, err := mc.GetObject(ctx, "docs", "big.bin", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(obj)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("read back %d bytes, %v", len(got), err)
	}
	st, err := mc.StatObject(ctx, "docs", "big.bin", minio.StatObjectOptions{})
	if err != nil || !strings.HasSuffix(st.ETag, "-3") {
		t.Errorf("multipart ETag = %q, %v", st.ETag, err)
	}

	a := e.alice()
	key := aws.String("parts.bin")
	cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: key, ContentType: aws.String("application/x-test")})
	if err != nil {
		t.Fatal(err)
	}
	part := func(n int32, data []byte) string {
		t.Helper()
		up, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: key, UploadId: cm.UploadId, PartNumber: aws.Int32(n), Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatalf("part %d: %v", n, err)
		}
		return *up.ETag
	}
	p1, p2 := bytes.Repeat([]byte("1"), 5<<20), []byte("tail")
	e1 := part(1, bytes.Repeat([]byte("x"), 5<<20)) // replaced next
	e1 = part(1, p1)
	e2 := part(2, p2)
	parts, err := a.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("docs"), Key: key, UploadId: cm.UploadId})
	if err != nil || len(parts.Parts) != 2 || *parts.Parts[0].ETag != e1 || *parts.Parts[1].Size != 4 {
		t.Fatalf("list parts = %+v, %v", parts, err)
	}
	ups, err := a.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("docs")})
	if err != nil || len(ups.Uploads) != 1 || *ups.Uploads[0].UploadId != *cm.UploadId {
		t.Fatalf("list uploads = %+v, %v", ups, err)
	}
	complete := func(ps ...types.CompletedPart) error {
		_, err := a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: key, UploadId: cm.UploadId,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: ps}})
		return err
	}
	cp := func(n int32, etag string) types.CompletedPart {
		return types.CompletedPart{PartNumber: aws.Int32(n), ETag: aws.String(etag)}
	}
	want(t, "parts out of order", complete(cp(2, e2), cp(1, e1)), "InvalidPartOrder")
	want(t, "a wrong ETag", complete(cp(1, e2), cp(2, e2)), "InvalidPart")
	want(t, "a part that isn't there", complete(cp(1, e1), cp(3, e2)), "InvalidPart")
	want(t, "complete", complete(cp(1, e1), cp(2, e2)), "ok")
	body, g, err := get(t, a, "docs", "parts.bin")
	if err != nil || body != string(p1)+string(p2) || *g.ContentType != "application/x-test" || !strings.HasSuffix(*g.ETag, `-2"`) {
		t.Errorf("completed object: %d bytes, %+v, %v", len(body), g, err)
	}
	want(t, "complete again", complete(cp(1, e1), cp(2, e2)), "NoSuchUpload")

	// Too small a part; an upload copied from objects; an abort.
	cm2, _ := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("small.bin")})
	s1, _ := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("small.bin"), UploadId: cm2.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("tiny")})
	s2, _ := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("small.bin"), UploadId: cm2.UploadId, PartNumber: aws.Int32(2), Body: strings.NewReader("tail")})
	_, err = a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("small.bin"), UploadId: cm2.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{cp(1, *s1.ETag), cp(2, *s2.ETag)}}})
	want(t, "a first part under 5 MiB", err, "EntityTooSmall")
	pc, err := a.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String("docs"), Key: aws.String("small.bin"), UploadId: cm2.UploadId,
		PartNumber: aws.Int32(1), CopySource: aws.String("docs/big.bin"), CopySourceRange: aws.String(fmt.Sprintf("bytes=0-%d", 5<<20-1))})
	if err != nil {
		t.Fatalf("upload part copy: %v", err)
	}
	_, err = a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("small.bin"), UploadId: cm2.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{cp(1, *pc.CopyPartResult.ETag), cp(2, *s2.ETag)}}})
	want(t, "complete with a copied part", err, "ok")
	if body, _, _ := get(t, a, "docs", "small.bin"); body != string(big[:5<<20])+"tail" {
		t.Errorf("the copied part's object differs (%d bytes)", len(body))
	}
	cm3, _ := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("abandoned.bin")})
	a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("abandoned.bin"), UploadId: cm3.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("x")})
	_, err = a.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("abandoned.bin"), UploadId: cm3.UploadId})
	want(t, "abort", err, "ok")
	_, err = a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("abandoned.bin"), UploadId: cm3.UploadId, PartNumber: aws.Int32(2), Body: strings.NewReader("x")})
	want(t, "a part for an aborted upload", err, "NoSuchUpload")
	// Bob, who may only read, cannot start one.
	_, err = e.bob().CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("bob.bin")})
	want(t, "bob starts a multipart upload", err, "AccessDenied")

	// Uploads left unfinished are cleared; recent ones stay. A locked
	// private volume is passed over (ADR-0045).
	cm4, _ := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("later.bin")})
	vkey, _ := keyring.NewLocal("", bytes.Repeat([]byte{7}, 32))
	if _, err := e.fsys.CreatePrivateVolume(ctx, "secret", "standard", 0, vkey); err != nil {
		t.Fatal(err)
	}
	locked, err := e.fsys.Volume(ctx, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.fsys.LockVolume(ctx, "secret"); err != nil {
		t.Fatal(err)
	}
	vols := func(context.Context) ([]*vfs.Volume, error) { return []*vfs.Volume{e.vol, locked}, nil }
	if err := Sweep(ctx, vols, 7*24*time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if ups, _ := a.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("docs")}); len(ups.Uploads) != 1 {
		t.Errorf("a recent upload was cleared: %+v", ups.Uploads)
	}
	if err := Sweep(ctx, vols, 7*24*time.Hour, time.Now().Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, err = a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("later.bin"), UploadId: cm4.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader("x")})
	want(t, "a part for a cleared upload", err, "NoSuchUpload")
}

// TestAcrossProtocols: files written over other protocols read over S3,
// and other protocols' locks bind S3 (ADR-0028).
func TestAcrossProtocols(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	asAlice := vfs.WithActor(ctx, vfs.Actor{User: aliceID, Protocol: "smb"})
	if err := e.vol.WriteFile(asAlice, "docs/from-smb.txt", []byte("written over SMB"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, g, err := get(t, a, "docs", "from-smb.txt")
	if err != nil || body != "written over SMB" || !strings.HasSuffix(*g.ETag, `-1"`) {
		t.Fatalf("a file written over SMB: %q, %+v, %v", body, g, err)
	}
	// An S3 object changed over SMB loses its S3 ETag.
	put(t, a, "docs", "both.txt", "s3")
	if err := e.vol.WriteFile(asAlice, "docs/both.txt", []byte("smb, longer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, g, _ := get(t, a, "docs", "both.txt"); g == nil || *g.ETag == md5ETag("s3") || !strings.HasSuffix(*g.ETag, `-1"`) {
		t.Errorf("ETag after a change over SMB = %v", g)
	}
	// SMB's lock on a file stops S3 writing and reading it.
	st, _ := e.vol.Stat(ctx, "docs/from-smb.txt")
	if err := e.vol.Lock(asAlice, st.ID, vfs.Lock{Owner: vfs.LockOwner{Protocol: "smb", ID: 7}, Kind: vfs.ExclusiveLock, Start: 0, End: 100}, false); err != nil {
		t.Fatal(err)
	}
	_, err = put(t, a, "docs", "from-smb.txt", "over the lock")
	want(t, "write over SMB's lock", err, "OperationAborted")
	_, _, err = get(t, a, "docs", "from-smb.txt")
	want(t, "read under SMB's lock", err, "OperationAborted")
	_, err = a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String("from-smb.txt")})
	want(t, "delete under SMB's lock", err, "OperationAborted")
	e.vol.Unlock(st.ID, vfs.LockOwner{Protocol: "smb", ID: 7}, 0, 100)
	_, err = put(t, a, "docs", "from-smb.txt", "now")
	want(t, "write once unlocked", err, "ok")
	// Links lead within the share only.
	e.vol.Symlink(asAlice, "both.txt", "docs/link.txt")
	e.vol.Symlink(asAlice, "../public/x", "docs/out.txt")
	if body, _, err := get(t, a, "docs", "link.txt"); err != nil || body != "smb, longer" {
		t.Errorf("a link in the share: %q, %v", body, err)
	}
	_, _, err = get(t, a, "docs", "out.txt")
	want(t, "a link out of the share", err, "NoSuchKey")
	objs, _ := listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs")})
	if !slices.Contains(objs, "link.txt") || slices.Contains(objs, "out.txt") {
		t.Errorf("listing with links = %v", objs)
	}
	// The upload area is no protocol's to see.
	l, _ := e.vol.List(vfs.WithActor(ctx, vfs.System), "/")
	for _, x := range l {
		if x.Name == vfs.UploadArea {
			t.Error("the volume lists its upload area")
		}
	}
}

// TestSnapshots: the snapshots folder over S3, read-only (ADR-0029).
func TestSnapshots(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	put(t, a, "docs", "report.txt", "version 1")
	snap, err := e.fsys.TakeSnapshot(ctx, "main", "s1")
	if err != nil {
		t.Fatal(err)
	}
	put(t, a, "docs", "report.txt", "version 2")
	folder := adapter.SnapshotDir + "/" + adapter.SnapshotName(snap) + "/"
	_, prefixes := listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Delimiter: aws.String("/")})
	if slices.Contains(prefixes, adapter.SnapshotDir+"/") {
		t.Errorf("the root listing shows the snapshots folder: %v", prefixes)
	}
	_, prefixes = listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Prefix: aws.String(adapter.SnapshotDir + "/"), Delimiter: aws.String("/")})
	if !slices.Equal(prefixes, []string{folder}) {
		t.Errorf("the snapshots folder lists %v, want %s", prefixes, folder)
	}
	objs, _ := listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Prefix: aws.String(folder)})
	if !slices.Equal(objs, []string{folder + "report.txt"}) {
		t.Errorf("the snapshot lists %v", objs)
	}
	objs, _ = listKeys(t, a, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Prefix: aws.String(adapter.SnapshotDir + "/")})
	if !slices.Equal(objs, []string{folder + "report.txt"}) {
		t.Errorf("every snapshot lists %v", objs)
	}
	if body, _, err := get(t, a, "docs", folder+"report.txt"); err != nil || body != "version 1" {
		t.Errorf("the old version: %q, %v", body, err)
	}
	_, err = put(t, a, "docs", folder+"report.txt", "rewrite history")
	want(t, "write into a snapshot", err, "AccessDenied")
	_, err = a.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("docs"), Key: aws.String(folder + "report.txt")})
	want(t, "delete from a snapshot", err, "AccessDenied")
	// Copied out of a snapshot: a restore.
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("report.txt"), CopySource: aws.String("docs/" + folder + "report.txt")})
	want(t, "copy out of a snapshot", err, "ok")
	if body, _, _ := get(t, a, "docs", "report.txt"); body != "version 1" {
		t.Errorf("restored = %q", body)
	}

	// Pages of one key across two snapshots: a key that sorts before the
	// snapshots folder's own name is not lost between them.
	time.Sleep(1100 * time.Millisecond) // snapshots are named by the second
	put(t, a, "docs", "!first.txt", "early in the order")
	snap2, err := e.fsys.TakeSnapshot(ctx, "main", "s2")
	if err != nil {
		t.Fatal(err)
	}
	folder2 := adapter.SnapshotDir + "/" + adapter.SnapshotName(snap2) + "/"
	var paged []string
	var token *string
	for range 10 {
		out, err := a.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("docs"), Prefix: aws.String(adapter.SnapshotDir + "/"),
			MaxKeys: aws.Int32(1), ContinuationToken: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range out.Contents {
			paged = append(paged, *o.Key)
		}
		if !*out.IsTruncated {
			break
		}
		token = out.NextContinuationToken
	}
	if w := []string{folder + "report.txt", folder2 + "!first.txt", folder2 + "report.txt"}; !slices.Equal(paged, w) {
		t.Errorf("paged through the snapshots = %v, want %v", paged, w)
	}
}
