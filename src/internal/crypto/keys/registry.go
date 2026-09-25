package keys

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
)

// Factory builds a KEK from its URI.
type Factory func(ctx context.Context, uri *url.URL) (Wrapper, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register makes a KEK provider available under a URI scheme, such as
// "gcpkms". It panics on an empty scheme, a nil factory, or a duplicate:
// programming errors that should fail at start-up.
func Register(scheme string, f Factory) {
	if scheme == "" {
		panic("keys: Register with empty scheme")
	}
	if f == nil {
		panic("keys: Register " + scheme + " with nil factory")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[scheme]; dup {
		panic("keys: scheme " + scheme + " registered twice")
	}
	registry[scheme] = f
}

// Schemes lists the registered URI schemes, sorted.
func Schemes() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for s := range registry {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Open builds the KEK a URI names. Built in:
//
//	local:///path/to/kek.key   a file holding 32 raw bytes or 64 hex digits
//	env://VARIABLE             an environment variable holding 64 hex digits
//
// Both accept ?id=name to override the default id, the key's fingerprint.
func Open(ctx context.Context, uri string) (Wrapper, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("keys: KEK uri: %w", err)
	}
	registryMu.RLock()
	f, ok := registry[u.Scheme]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keys: KEK uri %q: unknown scheme %q (registered: %s)",
			redact(u), u.Scheme, strings.Join(Schemes(), ", "))
	}
	w, err := f(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("keys: KEK uri %q: %w", redact(u), err)
	}
	return w, nil
}

func redact(u *url.URL) string {
	c := *u
	c.User = nil
	return c.String()
}

func init() {
	for _, scheme := range []string{"local", "env"} {
		Register(scheme, func(_ context.Context, u *url.URL) (Wrapper, error) {
			key, err := readKey(u)
			if err != nil {
				return nil, err
			}
			return NewLocal(u.Query().Get("id"), key)
		})
	}
}

// ReadKey returns the key a local:// or env:// URI names, and the id its
// ?id= gives, if any. A node's key file is read this way (ADR-0044).
func ReadKey(uri string) (key []byte, id string, err error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, "", fmt.Errorf("keys: key uri: %w", err)
	}
	if u.Scheme != "local" && u.Scheme != "env" {
		return nil, "", fmt.Errorf("keys: key uri %q: want local:///path or env://VARIABLE", redact(u))
	}
	key, err = readKey(u)
	if err != nil {
		return nil, "", fmt.Errorf("keys: key uri %q: %w", redact(u), err)
	}
	return key, u.Query().Get("id"), nil
}

func readKey(u *url.URL) ([]byte, error) {
	if u.Scheme == "env" {
		name := u.Host
		if name == "" {
			return nil, fmt.Errorf("no variable name")
		}
		v, ok := os.LookupEnv(name)
		if !ok {
			return nil, fmt.Errorf("variable %s is not set", name)
		}
		key, err := decodeKey([]byte(v))
		if err != nil {
			return nil, fmt.Errorf("variable %s: %w", name, err)
		}
		return key, nil
	}
	if u.Path == "" {
		return nil, fmt.Errorf("no key file path")
	}
	raw, err := os.ReadFile(u.Path)
	if err != nil {
		return nil, err
	}
	return decodeKey(raw)
}

// decodeKey accepts KeySize raw bytes, or 2*KeySize hex digits with optional
// surrounding whitespace.
func decodeKey(raw []byte) ([]byte, error) {
	if len(raw) == KeySize {
		return raw, nil
	}
	s := strings.TrimSpace(string(raw))
	if len(s) != 2*KeySize {
		return nil, fmt.Errorf("want %d raw bytes or %d hex digits", KeySize, 2*KeySize)
	}
	key, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("not hex: %w", err)
	}
	return key, nil
}
