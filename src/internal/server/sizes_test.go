package server

import (
	"errors"
	"fmt"
	"net/url"
	"sync/atomic"
	"testing"
)

// TestAccountsNeedASize: an account that reports no size is added only
// with the most the pool may store in it, and keeps one; an account that
// reports its size may use all it has free (ADR-0014).
func TestAccountsNeedASize(t *testing.T) {
	var n atomic.Int64
	memory := Provider{ID: "memory", Label: "Memory", ReportsSize: true, Fields: []Field{{Key: "capacity", Kind: "text"}},
		Domain: func(map[string]string) (string, error) { return fmt.Sprintf("memory/%d", n.Add(1)), nil }}
	x := newFixture(t, func(c *Config) { c.ExtraProviders = []Provider{memory} })
	x.admin()
	s := x.s

	// S3 never reports one: refused before the endpoint is even reached.
	s3 := AccountRequest{Name: "s3", Provider: "s3", Settings: map[string]string{
		"endpoint": "http://127.0.0.1:1", "bucket": "b", "access_key": "k", "secret_key": "s"}}
	if _, err := s.AddAccount(ctx, s3); !errors.Is(err, ErrInvalid) {
		t.Fatalf("S3 without a size: %v", err)
	}
	if p := s.providers["s3"]; p.ReportsSize || !s.providers["folder"].ReportsSize || !s.providers["gdrive"].ReportsSize {
		t.Fatalf("providers that report sizes: s3 %v, folder %v, gdrive %v", p.ReportsSize, s.providers["folder"].ReportsSize, s.providers["gdrive"].ReportsSize)
	}

	// A provider that reports sizes, for an account that reports none.
	unsized := AccountRequest{Name: "m1", Provider: "memory", Settings: map[string]string{}}
	if _, err := s.AddAccount(ctx, unsized); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an account reporting no size, without one: %v", err)
	}
	unsized.Quota = 1 << 30
	a, err := s.AddAccount(ctx, unsized)
	if err != nil || a.NeedsSize || a.Quota != 1<<30 {
		t.Fatalf("with a size = %+v, %v", a, err)
	}
	if err := s.SetAccountQuota(ctx, "m1", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("clearing its size: %v", err)
	}
	if err := s.SetAccountQuota(ctx, "m1", 2<<30); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.Account(ctx, "m1"); a.Quota != 2<<30 || a.NeedsSize {
		t.Fatalf("after a new size = %+v", a)
	}

	// An account that reports its size: a limit is optional.
	if _, err := s.AddAccount(ctx, AccountRequest{Name: "m2", Provider: "memory", Settings: map[string]string{"capacity": "1073741824"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountQuota(ctx, "m2", 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAccountQuota(ctx, "m2", 0); err != nil {
		t.Fatalf("back to all it has free: %v", err)
	}
	if a, _ := s.Account(ctx, "m2"); a.Quota != 0 || a.NeedsSize {
		t.Fatalf("m2 = %+v", a)
	}
}

// TestGoogleAccountWithNoLimit: a Drive account Google reports no limit
// for is added after the sign-in, but joins no pool -- created, imported or
// added to -- until it has a size, which it then keeps.
func TestGoogleAccountWithNoLimit(t *testing.T) {
	g := newFakeGoogle(t)
	g.limit = 0
	x := newFixture(t, func(c *Config) { c.Google = g.endpoints() })
	x.admin()
	s := x.s
	if err := s.SetGoogle(ctx, "id", "secret"); err != nil {
		t.Fatal(err)
	}
	u, err := s.StartGoogle(ctx, "admin", "gdrive", 0)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := url.Parse(u)
	a, _, err := s.FinishGoogle(ctx, "admin", parsed.Query().Get("state"), "good-code")
	if err != nil || !a.NeedsSize || a.Total != 0 || a.Quota != 0 {
		t.Fatalf("signed in = %+v, %v", a, err)
	}
	x.folder("d1")
	x.folder("d2")
	if _, err := s.ImportPool(ctx, "any", []string{"d1", "gdrive"}, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("import with it: %v", err)
	}
	if err := s.CreatePool(ctx, "home", []string{"d1", "d2", "gdrive"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a pool with it: %v", err)
	}
	if err := s.CreatePool(ctx, "home", []string{"d1", "d2"}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddToPool(ctx, "gdrive"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("adding it to the pool: %v", err)
	}
	if err := s.SetAccountQuota(ctx, "gdrive", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("clearing a size it does not have: %v", err)
	}
	if err := s.SetAccountQuota(ctx, "gdrive", 100<<30); err != nil {
		t.Fatal(err)
	}
	if a, _ := s.Account(ctx, "gdrive"); a.NeedsSize || a.Quota != 100<<30 {
		t.Fatalf("with a size = %+v", a)
	}
	if err := s.SetAccountQuota(ctx, "gdrive", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("clearing its size: %v", err)
	}
}
