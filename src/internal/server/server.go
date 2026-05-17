// Package server is the control plane of a TritonDrive node: the system
// database of users, sessions, cloud accounts and shares; the storage pool's
// lifecycle (create, grow, drain, import); and the maintenance that keeps it
// healthy. Specification: docs/architecture/layer4.md.
//
// It owns the whole layer stack. Layer 1 is assembled from the accounts that
// are pool members and can be swapped -- when an account joins or leaves --
// underneath a long-lived Layer 3 filesystem, so open files and share
// sessions survive a reconfiguration. Every secret it keeps (provider
// credentials, the Google OAuth client secret) is sealed by Layer 2 at rest.
//
// HTTP lives elsewhere (adapter/httpapi); this package is plain Go so it can
// be driven and tested without a network.
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/auth"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/crypto"
	"github.com/TritonNET/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNET/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNET/TritonDrive/src/internal/vfs"
)

// Errors. Each is wrapped with detail; the HTTP layer maps them to statuses.
var (
	ErrInvalid  = errors.New("invalid request")
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrDenied   = errors.New("access denied")
	// ErrNoPool means the operation needs a storage pool and none exists.
	ErrNoPool = errors.New("no storage pool yet")
	// ErrUnavailable means a provider could not be reached or refused.
	ErrUnavailable = errors.New("provider unavailable")
	// ErrReauth means the action needs a recent sign-in: sign in at the
	// identity provider again, then repeat it.
	ErrReauth = errors.New("confirm it's you")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Config configures a node.
type Config struct {
	// DataDir holds every local file: system.db, metadata.db,
	// placements.db, the cache and the SFTP host key. Required.
	DataDir string

	// Keys holds the KEKs that seal everything. Required.
	Keys *keys.Ring

	// RecoveryKey, if set, returns the KEK material an operator must keep
	// to recover the pool elsewhere.
	RecoveryKey func() ([]byte, error)

	// PublicURL is how people reach the web application, such as
	// "https://nas.example.com". It forms the Google and OIDC sign-in
	// redirects and the addresses shown for shares.
	PublicURL string

	// OIDC, if set, signs people in to the web application through an
	// OpenID Connect provider such as authentik, and password sign-in to
	// the web application is off. Shares keep using passwords.
	OIDC *OIDCConfig

	// SFTPPort is shown in share addresses; 0 hides SFTP.
	SFTPPort int

	// CacheBytes sizes the local block cache; 0 runs without one.
	CacheBytes int64

	// Crypto tunes Layer 2. Tests use a small geometry.
	Crypto crypto.Options

	// PasswordCost is the bcrypt cost; 0 is bcrypt.DefaultCost. Tests use
	// bcrypt.MinCost.
	PasswordCost int

	// Retry is Layer 1's retry policy; the zero value is the default.
	Retry backend.RetryPolicy

	// SnapshotEvery is how often the pool's metadata is snapshotted to the
	// cloud. Default 15 minutes. Released blocks are kept for three times
	// as long, so the newest snapshot always restores intact.
	SnapshotEvery time.Duration

	// Google overrides Google's endpoints, for tests.
	Google GoogleEndpoints

	// ExtraProviders are offered in addition to the built-in ones; tests
	// use it for in-memory accounts.
	ExtraProviders []Provider

	// Logger receives operational messages. Default slog.Default().
	Logger *slog.Logger

	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// GoogleEndpoints locate Google's OAuth and Drive APIs.
type GoogleEndpoints struct {
	AuthURL, TokenURL, APIBase string
}

// Server is one node's control plane. It is safe for concurrent use.
type Server struct {
	cfg    Config
	db     *sql.DB
	sealer *crypto.Engine // storeless: seals secrets and snapshot attachments
	log    *slog.Logger

	providers map[string]Provider
	oidc      *auth.OIDC // nil when sign-in uses passwords

	bg     context.Context // lives as long as the server
	cancel context.CancelFunc

	poolMu sync.Mutex // serialises pool reconfiguration
	store  switchStore
	fsMu   sync.RWMutex
	fs     *vfs.FS // nil until a pool exists
	maint  *maintenance

	authMu    sync.Mutex
	authCache map[string]authEntry

	busyMu sync.Mutex
	jobs   map[string]*Job // background pool jobs by name
}

// Open opens a node's control plane, creating its database on first use,
// and reopens the pool if one exists.
func Open(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.DataDir == "" || cfg.Keys == nil {
		return nil, errors.New("server: DataDir and Keys are required")
	}
	if cfg.SnapshotEvery <= 0 {
		cfg.SnapshotEvery = 15 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	oc, err := newOIDC(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	sealer, err := crypto.New(crypto.Options{Keys: cfg.Keys})
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	db, err := sqlitedb.Open(filepath.Join(cfg.DataDir, "system.db"))
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	if err := sqlitedb.Migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, fmt.Errorf("server: %w", err)
	}
	s := &Server{cfg: cfg, db: db, sealer: sealer, log: cfg.Logger, oidc: oc, authCache: map[string]authEntry{}, jobs: map[string]*Job{}}
	if err := s.endOtherSessions(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("server: %w", err)
	}
	s.providers = builtinProviders()
	for _, p := range cfg.ExtraProviders {
		s.providers[p.ID] = p
	}
	s.bg, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	if err := s.openPool(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close stops maintenance and closes the pool and the databases. It takes a
// final metadata snapshot first if a pool is open.
func (s *Server) Close() error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	var errs []error
	if s.maint != nil {
		errs = append(errs, s.snapshot(context.Background()))
	}
	s.stopPool()
	s.cancel()
	s.fsMu.Lock()
	if s.fs != nil {
		errs = append(errs, s.fs.Close())
		s.fs = nil
	}
	s.fsMu.Unlock()
	errs = append(errs, s.db.Close())
	return errors.Join(errs...)
}

// now is the configured clock.
func (s *Server) now() time.Time { return s.cfg.Now() }

// path returns a file in the data directory.
func (s *Server) path(name string) string { return filepath.Join(s.cfg.DataDir, name) }

// FS returns the filesystem, or ErrNoPool.
func (s *Server) FS() (*vfs.FS, error) {
	s.fsMu.RLock()
	defer s.fsMu.RUnlock()
	if s.fs == nil {
		return nil, ErrNoPool
	}
	return s.fs, nil
}

// ---- Settings ------------------------------------------------------------------

func (s *Server) setting(ctx context.Context, key string) ([]byte, bool, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return v, err == nil, err
}

func (s *Server) setSetting(ctx context.Context, key string, value []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// seal and unseal protect secrets at rest with Layer 2.
func (s *Server) seal(ctx context.Context, plain []byte) ([]byte, error) {
	return s.sealer.SealBytes(ctx, plain)
}

func (s *Server) unseal(ctx context.Context, sealed []byte) ([]byte, error) {
	plain, err := s.sealer.OpenBytes(ctx, sealed)
	if err != nil {
		return nil, fmt.Errorf("server: cannot unseal a stored secret (was the key changed?): %w", err)
	}
	return plain, nil
}
