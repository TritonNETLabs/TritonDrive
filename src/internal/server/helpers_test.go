package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/vfstest"
)

var ctx = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	t     *testing.T
	s     *Server
	cfg   Config
	clock *clock
}

func testConfig(t *testing.T, ring *keys.Ring, dir string, c *clock) Config {
	return Config{
		DataDir:       dir,
		Keys:          ring,
		Crypto:        crypto.Options{FrameSize: 64, BlockFrames: 4},
		PasswordCost:  bcrypt.MinCost,
		SnapshotEvery: time.Hour,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:           c.now,
		PublicURL:     "https://nas.example.com",
		SFTPPort:      2222,
	}
}

func newFixture(t *testing.T, tweak ...func(*Config)) *fixture {
	t.Helper()
	c := &clock{t: time.Now().UTC()}
	cfg := testConfig(t, vfstest.Keys(t), t.TempDir(), c)
	for _, fn := range tweak {
		fn(&cfg)
	}
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return &fixture{t: t, s: s, cfg: cfg, clock: c}
}

// reopen closes the server and opens another on the same data directory.
func (x *fixture) reopen() {
	x.t.Helper()
	if err := x.s.Close(); err != nil {
		x.t.Fatal(err)
	}
	s, err := Open(ctx, x.cfg)
	if err != nil {
		x.t.Fatal(err)
	}
	x.s = s
	x.t.Cleanup(func() { s.Close() })
}

func (x *fixture) admin() string {
	x.t.Helper()
	tok, _, err := x.s.Setup(ctx, "admin", "correct horse")
	if err != nil {
		x.t.Fatal(err)
	}
	return tok
}

// folder registers a folder account in a fresh directory.
func (x *fixture) folder(name string) string {
	x.t.Helper()
	dir := x.t.TempDir()
	if _, err := x.s.AddAccount(ctx, AccountRequest{Name: name, Provider: "folder", Settings: map[string]string{"path": dir}}); err != nil {
		x.t.Fatal(err)
	}
	return dir
}

// pool registers n folder accounts and makes a pool of them.
func (x *fixture) pool(n int) []string {
	x.t.Helper()
	var names []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("disk%d", i+1)
		x.folder(name)
		names = append(names, name)
	}
	if err := x.s.CreatePool(ctx, "home", names); err != nil {
		x.t.Fatal(err)
	}
	return names
}

// waitJobs waits for background jobs to finish.
func (x *fixture) waitJobs() {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		running := false
		for _, j := range x.s.Jobs() {
			running = running || j.Running
		}
		if !running {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.t.Fatal("background jobs did not finish")
}

// fakeGoogle serves Google's token endpoint and the few Drive calls an
// account registration makes. The code "good-code" gives the refresh token
// "rt", "again-code" "rt2"; a refresh token named in revoked is refused.
type fakeGoogle struct {
	srv     *httptest.Server
	email   string
	limit   int64
	revoked string
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	g := &fakeGoogle{email: "Person@Example.com", limit: 15 << 30}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/token":
			r.ParseForm()
			rt := r.Form.Get("refresh_token")
			switch {
			case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "good-code":
				fmt.Fprint(w, `{"access_token":"at","token_type":"Bearer","expires_in":3600,"refresh_token":"rt"}`)
			case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "again-code":
				fmt.Fprint(w, `{"access_token":"at","token_type":"Bearer","expires_in":3600,"refresh_token":"rt2"}`)
			case r.Form.Get("grant_type") == "refresh_token" && (rt == "rt" || rt == "rt2") && rt != g.revoked:
				fmt.Fprint(w, `{"access_token":"at","token_type":"Bearer","expires_in":3600}`)
			default:
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":"invalid_grant"}`)
			}
		case r.Header.Get("Authorization") != "Bearer at":
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"code":401,"message":"no"}}`)
		case r.URL.Path == "/drive/v3/about" && strings.Contains(r.URL.Query().Get("fields"), "user"):
			fmt.Fprintf(w, `{"user":{"emailAddress":%q}}`, g.email)
		case r.URL.Path == "/drive/v3/about" && g.limit == 0: // Google leaves out the limit of unlimited storage
			fmt.Fprint(w, `{"storageQuota":{"usage":"1000"}}`)
		case r.URL.Path == "/drive/v3/about":
			fmt.Fprintf(w, `{"storageQuota":{"limit":"%d","usage":"1000"}}`, g.limit)
		case r.URL.Path == "/drive/v3/files":
			fmt.Fprint(w, `{"files":[]}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":404,"message":"not found"}}`)
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGoogle) endpoints() GoogleEndpoints {
	return GoogleEndpoints{AuthURL: "https://accounts.example/auth", TokenURL: g.srv.URL + "/token", APIBase: g.srv.URL}
}
