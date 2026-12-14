package gdrive

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

var ctx = context.Background()

func newDrive(t *testing.T) (*fakeDrive, *Backend) {
	t.Helper()
	d := newFakeDrive(t)
	b, err := New("drive", "google/person@example.com", d.settings())
	if err != nil {
		t.Fatal(err)
	}
	return d, b
}

func TestContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		_, b := newDrive(t)
		return b
	})
}

func TestContractResumableUploadsThroughRegistry(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		d := newFakeDrive(t)
		b, err := backend.Open(ctx, backend.Config{Name: "drive", Provider: Provider, Domain: "google/x", Settings: d.settings()})
		if err != nil {
			t.Fatal(err)
		}
		b.(*Backend).simpleLimit = 16 // nearly everything goes resumable
		return b
	})
}

func TestUploadPaths(t *testing.T) {
	d, b := newDrive(t)
	b.simpleLimit = 100
	b.Put(ctx, "small", []byte("x"))
	b.Put(ctx, "large", bytes.Repeat([]byte("y"), 500))
	if d.count("resumable") != 1 || d.count("upload") != 2 {
		t.Fatalf("resumable=%d uploads=%d", d.count("resumable"), d.count("upload"))
	}
	b.Put(ctx, "large", bytes.Repeat([]byte("z"), 300)) // update, resumable
	b.Put(ctx, "small", []byte("w"))                    // update, media
	if d.count("resumable") != 2 || len(d.files) != 2 {
		t.Fatalf("updates created files: %d files, %d resumable", len(d.files), d.count("resumable"))
	}
	if got, _ := b.Get(ctx, "large", 0, -1); !bytes.Equal(got, bytes.Repeat([]byte("z"), 300)) {
		t.Fatal("large update lost")
	}
}

func TestNameCacheAndRecovery(t *testing.T) {
	d, b := newDrive(t)
	b.Put(ctx, "obj", []byte("1"))
	lists := d.count("list")
	for i := 0; i < 5; i++ {
		b.Get(ctx, "obj", 0, -1)
	}
	if d.count("list") != lists {
		t.Fatal("cached file id not used")
	}
	// Someone deletes the file in Drive: the stale cache entry heals.
	d.mu.Lock()
	for id := range d.files {
		delete(d.files, id)
	}
	d.mu.Unlock()
	if _, err := b.Get(ctx, "obj", 0, -1); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Get after external delete: %v", err)
	}
	b.Put(ctx, "obj2", []byte("x"))
	b.remember("obj3", "gone-id")
	if err := b.Put(ctx, "obj3", []byte("again")); err != nil {
		t.Fatalf("Put over a stale id: %v", err)
	}
	if got, _ := b.Get(ctx, "obj3", 0, -1); string(got) != "again" {
		t.Fatalf("obj3 = %q", got)
	}
}

func TestDuplicateNamesAreCleanedUp(t *testing.T) {
	d, b := newDrive(t)
	d.mu.Lock()
	d.files["old"] = &fakeFile{id: "old", name: "dup", data: []byte("old"), modified: time.Now().Add(-time.Hour)}
	d.files["new"] = &fakeFile{id: "new", name: "dup", data: []byte("new"), modified: time.Now()}
	d.mu.Unlock()
	if got, err := b.Get(ctx, "dup", 0, -1); err != nil || string(got) != "new" {
		t.Fatalf("Get dup = %q %v", got, err)
	}
	if _, ok := d.files["old"]; ok || len(d.files) != 1 {
		t.Fatal("older duplicate not removed")
	}
}

func TestErrorMapping(t *testing.T) {
	d, b := newDrive(t)
	b.Put(ctx, "obj", []byte("0123456789"))
	for _, tc := range []struct {
		f    fault
		want error
	}{
		{fault{status: 403, reason: "userRateLimitExceeded"}, backend.ErrThrottled},
		{fault{status: 403, reason: "rateLimitExceeded"}, backend.ErrThrottled},
		{fault{status: 429, reason: "rateLimitExceeded", retryAfter: "7"}, backend.ErrThrottled},
		{fault{status: 503, reason: "backendError"}, backend.ErrUnavailable},
		{fault{status: 403, reason: "storageQuotaExceeded"}, backend.ErrCapacity},
	} {
		d.fail(1, tc.f)
		if _, err := b.Stat(ctx, "obj"); !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.f, err, tc.want)
		}
	}
	d.fail(1, fault{status: 429, retryAfter: "7"})
	_, err := b.Stat(ctx, "obj")
	var ra backend.RetryAfterError
	if !errors.As(err, &ra) || ra.RetryAfter() != 7*time.Second {
		t.Fatalf("Retry-After not carried: %v", err)
	}
	d.fail(1, fault{status: 403, reason: "insufficientPermissions"})
	if _, err := b.Stat(ctx, "obj"); err == nil || backend.IsTransient(err) {
		t.Fatalf("permission error: %v", err)
	}
	d.limit = 12
	if err := b.Put(ctx, "big", []byte("this will not fit")); !errors.Is(err, backend.ErrCapacity) {
		t.Fatalf("Put over quota: %v", err)
	}
}

func TestUsage(t *testing.T) {
	d, b := newDrive(t)
	b.Put(ctx, "a", make([]byte, 100))
	d.foreign = 900
	u, ok, err := backend.UsageOf(ctx, b)
	if err != nil || !ok || u.Total != 0 || u.Used != 1000 {
		t.Fatalf("unlimited account usage = %+v %v %v", u, ok, err)
	}
	d.limit = 15 << 30
	u, _, _ = backend.UsageOf(ctx, b)
	if u.Total != 15<<30 || u.Used != 1000 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestListPages(t *testing.T) {
	d, b := newDrive(t)
	for i := 0; i < 1500; i++ {
		id := "id" + strconv.Itoa(i)
		d.files[id] = &fakeFile{id: id, name: "td/" + strconv.Itoa(i), data: []byte("1"), modified: time.Now()}
	}
	d.files["other"] = &fakeFile{id: "other", name: "elsewhere", data: []byte("1"), modified: time.Now()}
	n := 0
	if err := b.List(ctx, "td/", func(backend.ObjectInfo) error { n++; return nil }); err != nil || n != 1500 {
		t.Fatalf("listed %d of 1500 across pages: %v", n, err)
	}
}

// TestNoAnswer (ADR-0041): with Google taking requests and sending nothing
// back -- the token endpoint, an upload, a lookup -- or stopping a download
// halfway, a request fails as no answer once nothing has moved for
// backend.NoAnswerAfter. The driver had no limit at all.
func TestNoAnswer(t *testing.T) {
	was := backend.NoAnswerAfter
	backend.NoAnswerAfter = 300 * time.Millisecond
	t.Cleanup(func() { backend.NoAnswerAfter = was })
	d, b := newDrive(t)
	if err := b.Put(ctx, "obj", make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	fresh, err := New("fresh", "google/person@example.com", d.settings()) // no access token yet
	if err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })
	d.mu.Lock()
	d.stalled = stalled
	d.mu.Unlock()
	for _, tc := range []struct {
		what string
		op   func() error
	}{
		{"the token endpoint", func() error { _, err := fresh.Stat(ctx, "obj"); return err }},
		{"an upload", func() error { return b.Put(ctx, "obj2", make([]byte, 1000)) }},
		{"a lookup", func() error { _, err := b.Stat(ctx, "obj"); return err }},
		{"a download", func() error { _, err := b.Get(ctx, "obj", 0, -1); return err }},
	} {
		start := time.Now()
		err := tc.op()
		if took := time.Since(start); !errors.Is(err, backend.ErrNoAnswer) || !errors.Is(err, backend.ErrUnavailable) || took > 3*time.Second {
			t.Errorf("%s not answering: %v after %s; want no answer after about 300 ms", tc.what, err, took)
		}
	}
}

func TestCredentialsAndNetworkErrors(t *testing.T) {
	d := newFakeDrive(t)
	s := d.settings()
	s["refresh_token"] = "revoked"
	b, _ := New("drive", "g", s)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrCredentials) || backend.IsTransient(err) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("revoked credentials: %v", err)
	}
	s = d.settings()
	s["api_base"] = "http://127.0.0.1:1" // nothing listens here
	s["token_url"] = "http://127.0.0.1:1/token"
	b, _ = New("drive", "g", s)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("unreachable Google: %v", err)
	}
	for name, set := range map[string]map[string]string{
		"missing refresh": {"client_id": "a", "client_secret": "b"},
		"unknown key":     {"client_id": "a", "client_secret": "b", "refresh_token": "c", "colour": "x"},
	} {
		if _, err := New("d", "g", set); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignIn(t *testing.T) {
	d := newFakeDrive(t)
	cfg := OAuthConfig("cid", "secret", "https://nas.example/api/oauth/google/callback", d.srv.URL+"/token")
	u, _ := url.Parse(AuthCodeURL(cfg, "state-123", "someone@example.com"))
	q := u.Query()
	if q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("scope") != Scope || q.Get("state") != "state-123" ||
		q.Get("login_hint") != "someone@example.com" {
		t.Fatalf("auth URL = %s", u)
	}
	rt, email, err := Exchange(ctx, cfg, "good-code", d.srv.URL)
	if err != nil || rt != "rt" || email != "person@example.com" {
		t.Fatalf("Exchange = %q %q %v", rt, email, err)
	}
	if _, _, err := Exchange(ctx, cfg, "bad-code", d.srv.URL); err == nil {
		t.Fatal("bad code accepted")
	}
}

// TestOwnConnections (ADR-0069): each account has connections of its own,
// over HTTP/1.1.
func TestOwnConnections(t *testing.T) {
	d := newFakeDrive(t)
	a, _ := New("a", "google/a@example.com", d.settings())
	b, _ := New("b", "google/b@example.com", d.settings())
	if a.conns == b.conns || a.conns.Protocols == nil || a.conns.Protocols.HTTP2() || !a.conns.Protocols.HTTP1() {
		t.Fatalf("accounts share connections, or may use HTTP/2: %v", a.conns.Protocols)
	}
}
