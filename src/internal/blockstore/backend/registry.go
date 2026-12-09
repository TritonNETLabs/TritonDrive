package backend

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// Config is what configuration supplies for one backend block:
//
//	backend "r2" {            // Name
//	  provider = "s3"         // Provider: selects the registered driver
//	  domain   = "cloudflare" // Domain: failure domain
//	  endpoint = "..."        // everything else: Settings, driver-specific
//	}
type Config struct {
	Name     string
	Provider string
	Domain   string
	Settings map[string]string

	// Quota and Drain are pool settings for this account, used by Layer 1
	// and never passed to the driver's own logic: the most bytes the pool
	// may store here (0 = no limit beyond the provider's), and whether the
	// account is being emptied before removal.
	Quota int64
	Drain bool

	// DailyUpload and DailyDownload are the most bytes the provider lets
	// the account move each way in a UTC day (0 = no limit), and
	// AutoRebalance whether automatic rebalancing may move data to and from
	// it: pool settings too (ADR-0037).
	DailyUpload, DailyDownload int64
	AutoRebalance              bool

	// SaveSettings, when set, keeps settings a driver replaces on its own,
	// such as a sign-in token the provider replaces each time it is used
	// (ADR-0053). old holds the values the driver had, new the values to
	// keep; the owner keeps them only where it still holds old, so a
	// driver opened with older settings never overwrites newer ones.
	SaveSettings func(ctx context.Context, old, new map[string]string) error
}

// Factory builds a Backend from its configuration. It validates the
// driver-specific Settings and fails with a message naming the bad key.
type Factory func(ctx context.Context, cfg Config) (Backend, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register makes a provider driver available under name. Drivers call it from
// an init function, and the daemon links the drivers it ships with a blank
// import, the same way database/sql drivers work:
//
//	import _ "github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
//
// Register panics if name is empty, factory is nil, or name is already taken:
// all three are programming errors that should fail at startup.
func Register(name string, factory Factory) {
	if name == "" {
		panic("backend: Register with empty provider name")
	}
	if factory == nil {
		panic("backend: Register " + name + " with nil factory")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic("backend: provider " + name + " registered twice")
	}
	registry[name] = factory
}

// Providers lists the registered provider names, sorted.
func Providers() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Open builds the backend cfg describes using the driver registered for
// cfg.Provider.
func Open(ctx context.Context, cfg Config) (Backend, error) {
	if cfg.Name == "" {
		return nil, fmt.Errorf("backend: config has no name")
	}
	if err := ValidateDomain(cfg.Domain); err != nil {
		return nil, fmt.Errorf("backend %q: %w", cfg.Name, err)
	}
	registryMu.RLock()
	factory, ok := registry[cfg.Provider]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("backend %q: unknown provider %q (registered: %s)",
			cfg.Name, cfg.Provider, strings.Join(Providers(), ", "))
	}
	b, err := factory(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("backend %q (%s): %w", cfg.Name, cfg.Provider, err)
	}
	return b, nil
}

// ValidateDomain checks a failure-domain path: one or more non-empty segments
// separated by "/", for example "cloudflare" or "google/acct-personal".
func ValidateDomain(domain string) error {
	if domain == "" {
		return fmt.Errorf("failure domain is empty")
	}
	for _, seg := range strings.Split(domain, "/") {
		if strings.TrimSpace(seg) == "" {
			return fmt.Errorf("failure domain %q has an empty segment", domain)
		}
	}
	return nil
}
