package onedrive

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

var ctx = context.Background()

func newOneDrive(t *testing.T) (*fakeGraph, *Backend) {
	t.Helper()
	g := newFakeGraph(t)
	b, err := New("onedrive", "microsoft/person@outlook.example", g.settings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return g, b
}

func TestContract(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		_, b := newOneDrive(t)
		return b
	})
}

// TestContractUploadSessions runs the suite with nearly every object going
// up through an upload session, in pieces of 320 KiB.
func TestContractUploadSessions(t *testing.T) {
	backendtest.Run(t, func(t *testing.T) backend.Backend {
		g := newFakeGraph(t)
		b, err := backend.Open(ctx, backend.Config{Name: "onedrive", Provider: Provider, Domain: "microsoft/x", Settings: g.settings()})
		if err != nil {
			t.Fatal(err)
		}
		b.(*Backend).simpleLimit = 16
		b.(*Backend).fragment = 320 << 10
		return b
	})
}

// TestUploads checks which objects go up in one request and which in an
// upload session's pieces, and that a session's address and a download's
// get no sign-in (the fake refuses one).
func TestUploads(t *testing.T) {
	g, b := newOneDrive(t)
	g.autoFolders = true
	small := make([]byte, 4<<20)
	big := make([]byte, 25<<20+7)
	for i := range big {
		big[i] = byte(i * 7)
	}
	if err := b.Put(ctx, "small", small); err != nil {
		t.Fatal(err)
	}
	if err := b.Put(ctx, "big", big); err != nil {
		t.Fatal(err)
	}
	got, err := b.Get(ctx, "big", 10<<20, 5)
	if err != nil || string(got) != string(big[10<<20:10<<20+5]) {
		t.Fatalf("range of the big object = %v, %v", got, err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var simple, sessions int
	for _, r := range g.requests {
		switch {
		case strings.HasPrefix(r, "PUT ") && strings.HasSuffix(r, ":/content"):
			simple++
		case strings.HasSuffix(r, ":/createUploadSession"):
			sessions++
		}
	}
	if simple < 1 || sessions != 1 {
		t.Fatalf("%d uploads in one request and %d sessions; want the 4 MiB object in one and the 25 MiB one in a session:\n%s",
			simple, sessions, strings.Join(g.requests, "\n"))
	}
}

// TestObjectNames: every id gets a name OneDrive takes as it is -- lower
// case letters, digits, '-', '_' and '~' -- that gives the id back; ids
// differing only in case get different names; and objects spread evenly
// over the 256 folders.
func TestObjectNames(t *testing.T) {
	for _, id := range []string{"td/pool-1/b/abc_1_rs_4_2_100_0", "A", "a", "x.y z:*?<>|\"\\", "~7e", "élan", "td/p/m/3/meta/0"} {
		folder, name, err := objectPath(backend.ObjectID(id))
		if err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		if strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-_~") != "" || len(folder) != 2 {
			t.Errorf("%q: folder %q name %q", id, folder, name)
		}
		if back, ok := objectID(name); !ok || string(back) != id {
			t.Errorf("%q: name %q gives back %q %v", id, name, back, ok)
		}
	}
	if _, a, _ := objectPath("A"); a == "a" {
		t.Error("A and a share a name")
	}
	for _, stray := range []string{"Desktop.ini", "~61", "~zz", "a~2", ""} {
		if id, ok := objectID(stray); ok {
			t.Errorf("%q read as object %q", stray, id)
		}
	}
	count := map[string]int{}
	for i := range 25600 {
		f, _, _ := objectPath(backend.ObjectID(fmt.Sprintf("td/pool/b/%064x_1_mirror_1_1_4096_%d", i*7919, i%3)))
		count[f]++
	}
	most := 0
	for _, n := range count {
		most = max(most, n)
	}
	if len(count) != 256 || most > 200 {
		t.Fatalf("25,600 objects in %d folders, at most %d in one; want 256 folders of about 100", len(count), most)
	}
	if _, _, err := objectPath(backend.ObjectID(strings.Repeat("/", 100))); err == nil {
		t.Fatal("an id too long for OneDrive was taken")
	}
}

// TestFoldersMadeOnFirstUse: an object's folder is made before its first
// upload, once, whether Graph makes folders for an upload or not; one that
// went is made again; and a listing tells which are there.
func TestFoldersMadeOnFirstUse(t *testing.T) {
	made := func(g *fakeGraph) int {
		n := 0
		for _, r := range g.requests {
			if r == "POST /me/drive/special/approot/children" {
				n++
			}
		}
		return n
	}
	for _, auto := range []bool{false, true} {
		g, b := newOneDrive(t)
		g.autoFolders = auto
		for i := range 3 {
			if err := b.Put(ctx, "same-object", []byte{byte(i)}); err != nil {
				t.Fatal(err)
			}
		}
		if made(g) != 1 {
			t.Errorf("Graph making folders %v: %d folders made, want 1", auto, made(g))
		}
		folder, _, _ := objectPath("same-object")
		g.mu.Lock()
		delete(g.dirs, folder)
		for k := range g.files {
			delete(g.files, k)
		}
		g.mu.Unlock()
		if err := b.Put(ctx, "same-object", []byte{9}); err != nil {
			t.Fatal(err)
		}
		if got, err := b.Get(ctx, "same-object", 0, -1); err != nil || got[0] != 9 {
			t.Fatalf("after its folder went: %v %v", got, err)
		}
		fresh, _ := New("fresh", "microsoft/x", g.settings(), nil)
		fresh.List(ctx, "", func(backend.ObjectInfo) error { return nil })
		before := made(g)
		fresh.Put(ctx, "same-object", []byte{1})
		if made(g) != before {
			t.Errorf("a folder a listing found was made again")
		}
		// A stray file in a folder is left out of listings.
		g.files["00/Notes.txt"] = &fakeItem{id: "stray", data: []byte("mine")}
		g.dirs["00"] = true
		var ids []backend.ObjectID
		b.List(ctx, "", func(o backend.ObjectInfo) error { ids = append(ids, o.ID); return nil })
		if len(ids) != 1 || ids[0] != "same-object" {
			t.Errorf("listed %v", ids)
		}
	}
}

// TestListPages: a folder of more objects than a page is listed whole.
func TestListPages(t *testing.T) {
	_, b := newOneDrive(t)
	b.listPage = 25
	put := 0
	for i := 0; put < 40; i++ {
		id := backend.ObjectID(fmt.Sprintf("p/%d", i))
		if f, _, _ := objectPath(id); f != "00" {
			continue
		}
		if err := b.Put(ctx, id, []byte{1}); err != nil {
			t.Fatal(err)
		}
		put++
	}
	n := 0
	if err := b.List(ctx, "p/", func(backend.ObjectInfo) error { n++; return nil }); err != nil || n != 40 {
		t.Fatalf("listed %d, %v; want 40 from one folder, in two pages", n, err)
	}
}

// TestPermanentDeletes: deletes leave nothing in the recycle bin; where
// OneDrive refuses a permanent delete, they go to the recycle bin, the
// account's usage says how much is there, and later deletes don't ask
// again.
func TestPermanentDeletes(t *testing.T) {
	g, b := newOneDrive(t)
	for _, id := range []backend.ObjectID{"a", "b", "c"} {
		if err := b.Put(ctx, id, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if u, _ := b.Usage(ctx); u.Bin != 0 || u.Used != 2000 {
		t.Fatalf("after a permanent delete: %+v", u)
	}
	g.noPermanent = true
	for _, id := range []backend.ObjectID{"b", "c", "missing"} {
		if err := b.Delete(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	u, _ := b.Usage(ctx)
	if u.Bin != 2000 || u.Used != 2000 {
		t.Fatalf("after deletes to the recycle bin: %+v; want 2000 used, all in the bin", u)
	}
	asked := 0
	for _, r := range g.requests {
		if strings.HasSuffix(r, "/permanentDelete") {
			asked++
		}
	}
	if asked != 2 {
		t.Fatalf("asked for a permanent delete %d times; want 2 (a, and b refused)", asked)
	}
}

// saved waits for a backend's token saves to end.
func saved(t *testing.T, b backend.Backend) {
	t.Helper()
	s := b.(*Backend).src
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		busy := s.saving
		s.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a token save did not end")
		}
	}
}

// TestRotatedTokensSaved: each refresh token Microsoft gives is handed to
// SaveSettings with the one it replaces, so the newest is kept; a save that
// fails is tried with the next token, from the one still kept; and a
// request doesn't wait for a save.
func TestRotatedTokensSaved(t *testing.T) {
	g := newFakeGraph(t)
	g.lifetime = 1 // every request refreshes
	g.retireOld = true
	var mu sync.Mutex
	var saves []string
	fail := false
	save := func(_ context.Context, old, new map[string]string) error {
		mu.Lock()
		defer mu.Unlock()
		saves = append(saves, old["refresh_token"]+">"+new["refresh_token"])
		if fail {
			return errors.New("disk full")
		}
		return nil
	}
	b, err := backend.Open(ctx, backend.Config{Name: "onedrive", Provider: Provider, Domain: "microsoft/x", Settings: g.settings(), SaveSettings: save})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrNotFound) {
			t.Fatal(err)
		}
		saved(t, b)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	b.Stat(ctx, "x")
	saved(t, b)
	mu.Lock()
	fail = false
	mu.Unlock()
	b.Stat(ctx, "x")
	saved(t, b)
	mu.Lock()
	got := strings.Join(saves, " ")
	mu.Unlock()
	if want := "rt-0>rt-1 rt-1>rt-2 rt-2>rt-3 rt-3>rt-4 rt-3>rt-5"; got != want {
		t.Fatalf("saves %s; want %s", got, want)
	}

	// A save that hangs holds up no request.
	hang := make(chan struct{})
	defer close(hang)
	g2 := newFakeGraph(t)
	g2.lifetime = 1
	b2, _ := New("onedrive", "microsoft/x", g2.settings(), func(context.Context, map[string]string, map[string]string) error {
		<-hang
		return nil
	})
	start := time.Now()
	for range 3 {
		b2.Stat(ctx, "x")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("requests took %s with a save hanging", took)
	}
}

func TestErrorMapping(t *testing.T) {
	g, b := newOneDrive(t)
	if err := b.Put(ctx, "obj", []byte("data")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		reply fakeReply
		want  error
		after time.Duration
	}{
		{fakeReply{status: 429, code: "activityLimitReached", retryAfter: "7"}, backend.ErrThrottled, 7 * time.Second},
		{fakeReply{status: 503, code: "serviceNotAvailable", retryAfter: "3"}, backend.ErrThrottled, 3 * time.Second},
		{fakeReply{status: 503, code: "serviceNotAvailable"}, backend.ErrUnavailable, 0},
		{fakeReply{status: 507, code: "quotaLimitReached"}, backend.ErrCapacity, 0},
		{fakeReply{status: 401, code: "InvalidAuthenticationToken"}, backend.ErrCredentials, 0},
		{fakeReply{status: 423, code: "resourceLocked"}, backend.ErrUnavailable, 0},
	} {
		g.mu.Lock()
		g.next = []fakeReply{tc.reply}
		g.mu.Unlock()
		_, err := b.Stat(ctx, "obj")
		if !errors.Is(err, tc.want) {
			t.Errorf("%d %s: %v, want %v", tc.reply.status, tc.reply.code, err, tc.want)
		}
		var ra backend.RetryAfterError
		if tc.after > 0 && (!errors.As(err, &ra) || ra.RetryAfter() != tc.after) {
			t.Errorf("%d %s: no Retry-After of %s in %v", tc.reply.status, tc.reply.code, tc.after, err)
		}
	}
	if _, err := b.Stat(ctx, "nothing"); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if _, err := b.Get(ctx, "obj", 2, 10); !errors.Is(err, backend.ErrInvalidRange) {
		t.Errorf("range past the end: %v", err)
	}
	g.total = 10
	if err := b.Put(ctx, "big", make([]byte, 100)); !errors.Is(err, backend.ErrCapacity) {
		t.Errorf("full account: %v", err)
	}
}

func TestUsage(t *testing.T) {
	g, b := newOneDrive(t)
	b.Put(ctx, "a", make([]byte, 3000))
	u, err := b.Usage(ctx)
	if err != nil || u.Total != 5<<30 || u.Used != 3000 || u.Bin != 0 {
		t.Fatalf("usage %+v %v", u, err)
	}
	_ = g
}

// TestNoAnswer (ADR-0041): with Microsoft taking requests and sending
// nothing back -- the token endpoint, an upload, a lookup -- or stopping a
// download halfway, a request fails as no answer once nothing has moved for
// backend.NoAnswerAfter.
func TestNoAnswer(t *testing.T) {
	was := backend.NoAnswerAfter
	backend.NoAnswerAfter = 300 * time.Millisecond
	t.Cleanup(func() { backend.NoAnswerAfter = was })
	g, b := newOneDrive(t)
	if err := b.Put(ctx, "obj", make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	fresh, err := New("fresh", "microsoft/x", g.settings(), nil) // no access token yet
	if err != nil {
		t.Fatal(err)
	}
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })
	g.mu.Lock()
	g.stalled = stalled
	g.mu.Unlock()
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
	g := newFakeGraph(t)
	g.revoked = true
	b, _ := New("onedrive", "m", g.settings(), nil)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrCredentials) || backend.IsTransient(err) ||
		!strings.Contains(err.Error(), "refused the account's sign-in") {
		t.Fatalf("revoked sign-in: %v", err)
	}
	g.revoked = false
	g.secret = "the new secret"
	b, _ = New("onedrive", "m", g.settings(), nil)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrCredentials) || !strings.Contains(err.Error(), SecretRefused) {
		t.Fatalf("expired client secret: %v", err)
	}
	s := g.settings()
	s["api_base"] = "http://127.0.0.1:1" // nothing listens here
	s["token_url"] = "http://127.0.0.1:1/token"
	b, _ = New("onedrive", "m", s, nil)
	if _, err := b.Stat(ctx, "x"); !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("unreachable Microsoft: %v", err)
	}
	for name, set := range map[string]map[string]string{
		"missing refresh": {"client_id": "a", "client_secret": "b"},
		"unknown key":     {"client_id": "a", "client_secret": "b", "refresh_token": "c", "colour": "x"},
	} {
		if _, err := New("d", "m", set, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSignIn(t *testing.T) {
	g := newFakeGraph(t)
	cfg := OAuthConfig("cid", "secret", "https://nas.example/api/oauth/microsoft/callback", "", g.srv.URL+"/token")
	u, _ := url.Parse(AuthCodeURL(cfg, "state-123", ""))
	q := u.Query()
	if u.Host != "login.microsoftonline.com" || !strings.HasPrefix(u.Path, "/consumers/") ||
		q.Get("scope") != "Files.ReadWrite.AppFolder offline_access User.Read" || q.Get("state") != "state-123" ||
		q.Get("prompt") != "select_account" || q.Has("login_hint") {
		t.Fatalf("auth URL = %s", u)
	}
	u, _ = url.Parse(AuthCodeURL(cfg, "state-1", "someone@outlook.example"))
	if q := u.Query(); q.Get("login_hint") != "someone@outlook.example" || q.Has("prompt") {
		t.Fatalf("auth URL to sign in again = %s", u)
	}
	rt, email, err := Exchange(ctx, cfg, "good-code", g.srv.URL)
	if err != nil || rt != "rt-1" || email != "person@outlook.example" {
		t.Fatalf("Exchange = %q %q %v", rt, email, err)
	}
	if _, _, err := Exchange(ctx, cfg, "bad-code", g.srv.URL); err == nil {
		t.Fatal("bad code accepted")
	}
	g.secret = "another"
	if _, _, err := Exchange(ctx, cfg, "good-code", g.srv.URL); err == nil || !strings.Contains(err.Error(), SecretRefused) {
		t.Fatalf("expired secret: %v", err)
	}
}

// TestOwnConnections (ADR-0069): each account has connections of its own.
func TestOwnConnections(t *testing.T) {
	g := newFakeGraph(t)
	a, _ := New("a", "microsoft/a@example.com", g.settings(), nil)
	b, _ := New("b", "microsoft/b@example.com", g.settings(), nil)
	if a.conns == b.conns {
		t.Fatal("accounts share connections")
	}
}
