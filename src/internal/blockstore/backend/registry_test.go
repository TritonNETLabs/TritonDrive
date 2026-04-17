package backend

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// stub is the smallest Backend, used only to exercise the registry.
type stub struct{ cfg Config }

func (s stub) Name() string                              { return s.cfg.Name }
func (s stub) Domain() string                            { return s.cfg.Domain }
func (stub) Put(context.Context, ObjectID, []byte) error { return nil }
func (stub) Get(context.Context, ObjectID, int64, int64) ([]byte, error) {
	return nil, ErrNotFound
}
func (stub) Delete(context.Context, ObjectID) error { return nil }
func (stub) Stat(context.Context, ObjectID) (ObjectInfo, error) {
	return ObjectInfo{}, ErrNotFound
}
func (stub) List(context.Context, string, func(ObjectInfo) error) error { return nil }

// registerForTest registers a provider and removes it when the test ends.
// The registry is process-global, so without this a test could not be
// repeated in the same process (go test -count=N).
func registerForTest(t *testing.T, name string, f Factory) {
	t.Helper()
	Register(name, f)
	t.Cleanup(func() {
		registryMu.Lock()
		delete(registry, name)
		registryMu.Unlock()
	})
}

func TestRegisterAndOpen(t *testing.T) {
	registerForTest(t, "test-stub", func(_ context.Context, cfg Config) (Backend, error) {
		if cfg.Settings["fail"] == "yes" {
			return nil, fmt.Errorf("setting fail: refused")
		}
		return stub{cfg}, nil
	})

	found := false
	for _, p := range Providers() {
		if p == "test-stub" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Providers() = %v, missing test-stub", Providers())
	}

	b, err := Open(context.Background(), Config{Name: "a", Provider: "test-stub", Domain: "x/y"})
	if err != nil {
		t.Fatal(err)
	}
	if b.Name() != "a" || b.Domain() != "x/y" {
		t.Fatalf("Open built %q in %q", b.Name(), b.Domain())
	}

	_, err = Open(context.Background(), Config{Name: "a", Provider: "test-stub", Domain: "x",
		Settings: map[string]string{"fail": "yes"}})
	if err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("factory error not surfaced with backend name: %v", err)
	}
}

func TestOpenRejectsBadConfig(t *testing.T) {
	ctx := context.Background()
	cases := map[string]Config{
		"no name":          {Provider: "test-stub-2", Domain: "d"},
		"no domain":        {Name: "a", Provider: "test-stub-2"},
		"empty segment":    {Name: "a", Provider: "test-stub-2", Domain: "google//x"},
		"unknown provider": {Name: "a", Provider: "does-not-exist", Domain: "d"},
	}
	registerForTest(t, "test-stub-2", func(_ context.Context, cfg Config) (Backend, error) { return stub{cfg}, nil })
	for name, cfg := range cases {
		if _, err := Open(ctx, cfg); err == nil {
			t.Errorf("%s: Open succeeded", name)
		}
	}
}

func TestRegisterPanicsOnMisuse(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: no panic", name)
			}
		}()
		fn()
	}
	f := func(context.Context, Config) (Backend, error) { return nil, nil }
	mustPanic("empty name", func() { Register("", f) })
	mustPanic("nil factory", func() { Register("test-nil", nil) })
	registerForTest(t, "test-dup", f)
	mustPanic("duplicate", func() { Register("test-dup", f) })
}

func TestValidateDomain(t *testing.T) {
	for _, ok := range []string{"cloudflare", "google/acct-personal", "aws/us-east-1/acct"} {
		if err := ValidateDomain(ok); err != nil {
			t.Errorf("ValidateDomain(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "/", "a/", "/a", "a//b", "a/ /b"} {
		if err := ValidateDomain(bad); err == nil {
			t.Errorf("ValidateDomain(%q) accepted", bad)
		}
	}
}

func TestIsTransient(t *testing.T) {
	if !IsTransient(fmt.Errorf("x: %w", ErrUnavailable)) || !IsTransient(ErrThrottled) {
		t.Fatal("transient errors not recognised")
	}
	for _, err := range []error{ErrNotFound, ErrCapacity, ErrInvalidRange, errors.New("other"), nil} {
		if IsTransient(err) {
			t.Fatalf("IsTransient(%v) = true", err)
		}
	}
}
