package gdrive

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/backendtest"
)

// TestCloudsim runs the contract suite against the e2e bench's simulated
// Google Drive -- Google's own host names, served by cloudsim over TLS
// from a test CA -- signs in as Google's sign-in does, and checks how the
// driver reports each of cloudsim's faults. It runs in the bench's
// conformance suite, with TD_CLOUDSIM set; elsewhere it skips.
func TestCloudsim(t *testing.T) {
	sim := backendtest.NewCloudsim(t)
	a := sim.Account("drive")
	g := sim.Google()
	settings := map[string]string{"client_id": g.ClientID, "client_secret": g.ClientSecret, "refresh_token": a.RefreshToken}
	if g.APIBase != DefaultAPI {
		settings["api_base"], settings["token_url"] = g.APIBase, g.TokenURL
	}
	open := func(t *testing.T) *Backend {
		t.Helper()
		b, err := New("cloudsim-"+a.Name, "google/"+a.Email, settings)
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
	t.Run("ContractResumable", func(t *testing.T) {
		backendtest.Run(t, func(t *testing.T) backend.Backend {
			sim.Wipe(a.Name)
			b := open(t)
			b.simpleLimit = 16 // nearly everything goes resumable
			return b
		})
	})

	// signIn signs in to the account as Google's sign-in does, suggesting
	// its address, for which cloudsim consents at once, and returns the
	// refresh token.
	signIn := func(t *testing.T) string {
		t.Helper()
		cfg := OAuthConfig(g.ClientID, g.ClientSecret, "https://nas.example/api/oauth/google/callback", g.TokenURL)
		cfg.Endpoint.AuthURL = g.AuthURL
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
		if err != nil || !strings.EqualFold(email, a.Email) {
			t.Fatalf("Exchange = %q, %q, %v", refresh, email, err)
		}
		return refresh
	}
	t.Run("SignIn", func(t *testing.T) {
		if refresh := signIn(t); refresh != a.RefreshToken {
			t.Errorf("signed in, the refresh token is %q, not the account's", refresh)
		}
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
			for range 4 { // both of Google's ways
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
			if err != nil || u.Total != 10 || u.Used != 7 {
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
		t.Run("revoked", func(t *testing.T) {
			sim.Revoke(t, a.Name)
			if err := get(ctx, b); !errors.Is(err, backend.ErrCredentials) {
				t.Errorf("Get with a revoked token = %v; want credentials refused", err)
			}
			err := get(ctx, open(t))
			if !errors.Is(err, backend.ErrCredentials) || !strings.Contains(err.Error(), "refused the account's credentials") {
				t.Errorf("Get, signing in to a revoked account = %v", err)
			}
			// Google's revocations are for good: the account signs in
			// again, for a new refresh token (ADR-0042).
			sim.Unrevoke(a.Name)
			if err := get(ctx, open(t)); !errors.Is(err, backend.ErrCredentials) {
				t.Errorf("Get with a revoked grant's refresh token, the revocation lifted = %v", err)
			}
			refresh := signIn(t)
			if refresh == "" || refresh == settings["refresh_token"] {
				t.Fatalf("signed in again, the refresh token is %q", refresh)
			}
			settings["refresh_token"] = refresh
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
	})
}
