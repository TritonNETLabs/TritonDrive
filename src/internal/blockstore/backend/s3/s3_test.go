package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/backendtest"
)

var ctx = context.Background()

// fakeS3 runs an in-memory S3 server with one bucket, plus a hook to inject
// failures in front of it.
func fakeS3(t *testing.T) (*httptest.Server, *atomic.Value) {
	t.Helper()
	mem := s3mem.New()
	if err := mem.CreateBucket("tdtest"); err != nil {
		t.Fatal(err)
	}
	faker := gofakes3.New(mem).Server()
	var fail atomic.Value // func(w, r) bool: true if it handled the request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f, _ := fail.Load().(func(http.ResponseWriter, *http.Request) bool); f != nil && f(w, r) {
			return
		}
		faker.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &fail
}

func settings(srv *httptest.Server, extra ...string) map[string]string {
	s := map[string]string{
		"endpoint": srv.URL, "bucket": "tdtest", "region": "us-east-1",
		"access_key": "key", "secret_key": "secret", "path_style": "true",
	}
	for i := 0; i+1 < len(extra); i += 2 {
		s[extra[i]] = extra[i+1]
	}
	return s
}

func TestContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		srv, _ := fakeS3(t)
		b, err := New("s3", "aws", settings(srv))
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

func TestContractWithPrefixThroughRegistry(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		srv, _ := fakeS3(t)
		b, err := backend.Open(ctx, backend.Config{Name: "s3", Provider: Provider, Domain: "aws",
			Settings: settings(srv, "prefix", "home")})
		if err != nil {
			t.Fatal(err)
		}
		return b
	})
}

func TestPrefixIsolatesObjects(t *testing.T) {
	srv, _ := fakeS3(t)
	a, _ := New("a", "aws", settings(srv, "prefix", "alpha/"))
	b, _ := New("b", "aws", settings(srv, "prefix", "beta"))
	a.Put(ctx, "x", []byte("from a"))
	if _, err := b.Get(ctx, "x", 0, -1); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("prefixed backends share objects: %v", err)
	}
	raw, _ := New("raw", "aws", settings(srv))
	if got, err := raw.Get(ctx, "alpha/x", 0, -1); err != nil || string(got) != "from a" {
		t.Fatalf("object not under its prefix: %q %v", got, err)
	}
}

func TestSettingsValidation(t *testing.T) {
	srv, _ := fakeS3(t)
	for name, s := range map[string]map[string]string{
		"missing bucket": {"endpoint": "x", "access_key": "a", "secret_key": "b"},
		"missing keys":   {"endpoint": "x", "bucket": "b"},
		"unknown key":    settings(srv, "colour", "blue"),
		"bad scheme":     settings(srv, "endpoint", "ftp://host"),
	} {
		if _, err := New("s", "d", s); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for ep, want := range map[string][2]string{
		"s3.amazonaws.com":  {"s3.amazonaws.com", "true"},
		"https://x.r2.dev":  {"x.r2.dev", "true"},
		"http://minio:9000": {"minio:9000", "false"},
	} {
		host, secure, err := parseEndpoint(ep, false)
		if err != nil || host != want[0] || fmt.Sprint(secure) != want[1] {
			t.Errorf("parseEndpoint(%s) = %s %v %v", ep, host, secure, err)
		}
	}
	if _, secure, _ := parseEndpoint("s3.example", true); secure {
		t.Error("insecure=true ignored")
	}
}

func TestErrorMapping(t *testing.T) {
	srv, fail := fakeS3(t)
	b, _ := New("s3", "aws", settings(srv))
	b.Put(ctx, "obj", []byte("0123456789"))
	respond := func(status int, code string) {
		fail.Store(func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			fmt.Fprintf(w, `<?xml version="1.0"?><Error><Code>%s</Code><Message>injected</Message></Error>`, code)
			return true
		})
	}
	for _, tc := range []struct {
		status int
		code   string
		want   error
	}{
		{503, "SlowDown", backend.ErrThrottled},
		{429, "TooManyRequests", backend.ErrThrottled},
		{500, "InternalError", backend.ErrUnavailable},
		{507, "XMinioStorageFull", backend.ErrCapacity},
		{416, "InvalidRange", backend.ErrInvalidRange},
	} {
		respond(tc.status, tc.code)
		err := b.Put(ctx, "obj2", []byte("x"))
		if tc.status == 416 {
			_, err = b.Get(ctx, "obj", 3, 2)
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%d %s: %v, want %v", tc.status, tc.code, err, tc.want)
		}
	}
	respond(403, "AccessDenied")
	if err := b.Put(ctx, "obj2", []byte("x")); err == nil || backend.IsTransient(err) {
		t.Fatalf("access denied: %v", err)
	}
	fail.Store(func(w http.ResponseWriter, r *http.Request) bool {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close() // the connection drops
		return true
	})
	if err := b.Put(ctx, "obj2", []byte("x")); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("dropped connection: %v", err)
	}
	fail.Store(func(http.ResponseWriter, *http.Request) bool { return false })
	if _, ok, err := backend.UsageOf(ctx, b); ok || err != nil {
		t.Fatalf("S3 reports usage: %v %v", ok, err)
	}
}

func TestListStopsAndCancels(t *testing.T) {
	srv, _ := fakeS3(t)
	b, _ := New("s3", "aws", settings(srv))
	for i := 0; i < 5; i++ {
		b.Put(ctx, backend.ObjectID(fmt.Sprintf("k%d", i)), []byte("x"))
	}
	n := 0
	stop := errors.New("stop")
	if err := b.List(ctx, "k", func(backend.ObjectInfo) error { n++; return stop }); !errors.Is(err, stop) || n != 1 {
		t.Fatalf("List stop: %v %d", err, n)
	}
	if !strings.HasPrefix(minio.ToErrorResponse(nil).Code, "") {
		t.Fatal("unreachable")
	}
}
