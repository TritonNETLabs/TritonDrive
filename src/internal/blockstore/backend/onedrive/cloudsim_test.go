package onedrive

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

// TestCloudsim runs the contract suite against the e2e bench's simulated
// OneDrive -- Microsoft's own host names, served by cloudsim over TLS from
// a test CA -- signs in as Microsoft's sign-in does, and checks how the
// driver reports each of cloudsim's faults: the recycle bin when deleting
// for good is refused, a refresh token that lapsed, the app's secret
// replaced, and the account's access removed. It runs in the bench's
// conformance suite, with TD_CLOUDSIM set; elsewhere it skips.
func TestCloudsim(t *testing.T) {
	sim := backendtest.NewCloudsim(t)
	a := sim.Account("onedrive")
	m := sim.Microsoft()
	settings := map[string]string{"client_id": m.ClientID, "client_secret": m.ClientSecret, "refresh_token": a.RefreshToken}
	if m.APIBase != DefaultAPI {
		settings["api_base"], settings["token_url"] = m.APIBase, m.TokenURL
	}
	// The newest refresh token each backend saves, as TritonDrive does.
	var mu sync.Mutex
	save := func(_ context.Context, old, new map[string]string) error {
		mu.Lock()
		defer mu.Unlock()
		if old["refresh_token"] == settings["refresh_token"] {
			settings["refresh_token"] = new["refresh_token"]
		}
		return nil
	}
	open := func(t *testing.T) *Backend {
		t.Helper()
		mu.Lock()
		s := map[string]string{}
		for k, v := range settings {
			s[k] = v
		}
		mu.Unlock()
		b, err := New("cloudsim-"+a.Name, "microsoft/"+a.Email, s, save)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	t.Run("Contract", func(t *testing.T) {
		backendtest.Run(t, func(t *testing.T) backend.Backend {
			sim.Wipe(a.Name)
			return open(t)
		})
	})
	t.Run("ContractUploadSessions", func(t *testing.T) {
		backendtest.Run(t, func(t *testing.T) backend.Backend {
			sim.Wipe(a.Name)
			b := open(t)
			b.simpleLimit = 16 // nearly everything goes in pieces
			b.fragment = 320 << 10
			return b
		})
	})

	// signIn signs in to the account as Microsoft's sign-in does,
	// suggesting its address, for which cloudsim consents at once, and
	// returns a refresh token.
	signIn := func(t *testing.T) string {
		t.Helper()
		m := sim.Microsoft()
		cfg := OAuthConfig(m.ClientID, m.ClientSecret, "https://nas.example/api/oauth/microsoft/callback", m.AuthURL, m.TokenURL)
		u := AuthCodeURL(cfg, "state-1", a.Email)
		hc := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := hc.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		back, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != http.StatusFound || back == nil || back.Query().Get("state") != "state-1" || back.Query().Get("code") == "" {
			t.Fatalf("sign-in: %s, to %v", resp.Status, back)
		}
		refresh, email, err := Exchange(ctx, cfg, back.Query().Get("code"), settings["api_base"])
		if err != nil || !strings.EqualFold(email, a.Email) || refresh == "" {
			t.Fatalf("Exchange = %q, %q, %v", refresh, email, err)
		}
		return refresh
	}
	t.Run("SignIn", func(t *testing.T) {
		signIn(t)
	})

	t.Run("Faults", func(t *testing.T) {
		sim.Wipe(a.Name)
		b := open(t)
		if err := b.Put(ctx, "obj", []byte("a block")); err != nil {
			t.Fatal(err)
		}
		get := func(ctx context.Context, b *Backend) error {
			_, err := b.Get(ctx, "obj", 0, -1)
			return err
		}
		for _, c := range []struct {
			name, conditions string
			want             error
		}{
			{"errors", `{"errors":1}`, backend.ErrUnavailable},
			{"resets", `{"resets":1}`, backend.ErrUnavailable},
		} {
			t.Run(c.name, func(t *testing.T) {
				sim.Set(t, a.Name, c.conditions)
				if err := get(ctx, b); !errors.Is(err, c.want) {
					t.Errorf("Get = %v, want %v", err, c.want)
				}
			})
		}
		t.Run("throttle", func(t *testing.T) {
			sim.Set(t, a.Name, `{"throttle":1,"retry_after":"2s"}`)
			for range 4 { // both of Graph's ways
				err := get(ctx, b)
				var ra interface{ RetryAfter() time.Duration }
				if !errors.Is(err, backend.ErrThrottled) || !errors.As(err, &ra) || ra.RetryAfter() != 2*time.Second {
					t.Errorf("Get = %v", err)
				}
			}
		})
		t.Run("quota", func(t *testing.T) {
			sim.Set(t, a.Name, `{"quota":10}`)
			if err := b.Put(ctx, "more", []byte("more than ten bytes")); !errors.Is(err, backend.ErrCapacity) {
				t.Errorf("Put past the quota = %v", err)
			}
			u, err := b.Usage(ctx)
			if err != nil || u.Total != 10 || u.Used != 7 || u.Bin != 0 {
				t.Errorf("Usage = %+v, %v", u, err)
			}
		})
		t.Run("recycle bin", func(t *testing.T) {
			// Deleted for good: nothing goes to the recycle bin.
			if err := b.Put(ctx, "gone", []byte("deleted for good")); err != nil {
				t.Fatal(err)
			}
			if err := b.Delete(ctx, "gone"); err != nil {
				t.Fatal(err)
			}
			if r := sim.Report(a.Name); r.Bin != 0 {
				t.Errorf("deleted for good, the recycle bin holds %d", r.Bin)
			}
			// Refused: to the recycle bin, which Usage counts.
			sim.Set(t, a.Name, `{"recycle_only":true}`)
			binned := open(t)
			if err := binned.Put(ctx, "binned", []byte("to the bin")); err != nil {
				t.Fatal(err)
			}
			if err := binned.Delete(ctx, "binned"); err != nil {
				t.Fatal(err)
			}
			if _, err := binned.Stat(ctx, "binned"); !errors.Is(err, backend.ErrNotFound) {
				t.Errorf("Stat of a binned object = %v", err)
			}
			if r := sim.Report(a.Name); r.Bin != 10 {
				t.Errorf("the recycle bin holds %d", r.Bin)
			}
			u, err := binned.Usage(ctx)
			if err != nil || u.Bin != 10 || u.Used < 17 {
				t.Errorf("Usage = %+v, %v", u, err)
			}
		})
		for _, mode := range []string{"error", "refuse"} {
			t.Run("outage "+mode, func(t *testing.T) {
				sim.Outage(t, a.Name, mode)
				if err := get(ctx, b); !errors.Is(err, backend.ErrUnavailable) {
					t.Errorf("Get = %v", err)
				}
				// A new connection cannot even get a token.
				if err := get(ctx, open(t)); !errors.Is(err, backend.ErrUnavailable) {
					t.Errorf("Get, signing in = %v", err)
				}
			})
		}
		t.Run("outage hang", func(t *testing.T) {
			sim.Outage(t, a.Name, "hang")
			tctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if err := get(tctx, b); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Get = %v", err)
			}
		})
		t.Run("secret replaced", func(t *testing.T) {
			mu.Lock()
			old := settings["client_secret"]
			mu.Unlock()
			fresh := sim.NewMicrosoftSecret()
			err := get(ctx, open(t))
			if !errors.Is(err, backend.ErrCredentials) || !strings.Contains(err.Error(), SecretRefused) {
				t.Errorf("Get with the expired secret = %v", err)
			}
			if fresh.ClientSecret == old || !fresh.SecretExpires.After(time.Now().Add(365*24*time.Hour)) {
				t.Errorf("the new secret: %+v", fresh)
			}
			mu.Lock()
			settings["client_secret"] = fresh.ClientSecret
			mu.Unlock()
			if err := get(ctx, open(t)); err != nil {
				t.Errorf("Get with the new secret = %v", err)
			}
		})
		t.Run("revoked", func(t *testing.T) {
			sim.Revoke(t, a.Name)
			err := get(ctx, open(t))
			if !errors.Is(err, backend.ErrCredentials) || strings.Contains(err.Error(), SecretRefused) {
				t.Errorf("Get, signing in to a revoked account = %v", err)
			}
			// Microsoft's are for good: the account signs in again, for a
			// new refresh token (ADR-0042).
			sim.Unrevoke(a.Name)
			if err := get(ctx, open(t)); !errors.Is(err, backend.ErrCredentials) {
				t.Errorf("Get with a removed refresh token, the revocation lifted = %v", err)
			}
			refresh := signIn(t)
			mu.Lock()
			settings["refresh_token"] = refresh
			mu.Unlock()
			b = open(t)
			if err := get(ctx, b); err != nil {
				t.Errorf("Get, signed in again = %v", err)
			}
		})
		t.Run("deleted", func(t *testing.T) {
			if n := sim.Damage(a.Name, "delete", `{"all":true,"prefix":"obj"}`); n != 1 {
				t.Fatalf("deleted %d", n)
			}
			if err := get(ctx, b); !errors.Is(err, backend.ErrNotFound) {
				t.Errorf("Get of a lost object = %v", err)
			}
		})
		t.Run("wiped", func(t *testing.T) {
			// The folders go too: a backend that made one puts into it
			// again, making it anew.
			if err := b.Put(ctx, "after", []byte("before a wipe")); err != nil {
				t.Fatal(err)
			}
			sim.Wipe(a.Name)
			if err := b.Put(ctx, "after", []byte("after a wipe")); err != nil {
				t.Fatalf("Put after a wipe = %v", err)
			}
			if got, err := b.Get(ctx, "after", 0, -1); err != nil || string(got) != "after a wipe" {
				t.Errorf("Get = %q, %v", got, err)
			}
		})
	})
}
