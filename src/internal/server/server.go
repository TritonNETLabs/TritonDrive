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
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/auth"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore/sqlitesystem" // the default system store driver
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Errors. Each is wrapped with detail; the HTTP layer maps them to statuses.
var (
	ErrInvalid = errors.New("invalid request")
	// ErrNotFound is the system store's, so its errors match too.
	ErrNotFound = systemstore.ErrNotFound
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
	// DataDir holds every local file: with SQLite, system.db, metadata.db
	// and placements.db; the cache; the SFTP host key. Required.
	DataDir string

	// Database names the driver of the system store, the namespace and the
	// placements (ADR-0016); default "sqlite", which keeps one file per
	// store in DataDir.
	Database string

	// DatabaseURL locates a server database, for drivers that use one. The
	// stores share it, each with its own tables.
	DatabaseURL string

	// Keys holds the master keys that seal everything: Keeper's ring when
	// Keeper is set. One of them is required.
	Keys *keys.Ring

	// Keeper, if set, keeps the master keys in key slots (ADR-0044):
	// recovery keys and passphrases are added in Settings, kept with the
	// pool, and open it on a new machine. A locked keeper (ADR-0049) makes
	// the node start locked: it waits for a way in to unlock it.
	Keeper *keys.Keeper

	// Security, if set, is the security level the Docker settings choose
	// (ADR-0049): it wins over the web app's, which cannot change it.
	Security *SecurityConfig

	// PublicURL is how people reach the web application, such as
	// "https://nas.example.com". It forms the Google and OIDC sign-in
	// redirects and the addresses shown for shares.
	PublicURL string

	// NASAddress, if set, is the NAS's own address on the network, an IP
	// address or a host name: SFTP, NFS and SMB addresses, and disks'
	// unless NVMeAddress is set, are shown with it in place of the public
	// URL's host. For a web app behind a proxy whose shares are reached
	// on another address.
	NASAddress string

	// OIDC, if set, signs people in to the web application through an
	// OpenID Connect provider such as authentik, and password sign-in to
	// the web application is off. Shares keep using passwords.
	OIDC *OIDCConfig

	// SFTPPort is shown in share addresses; 0 hides SFTP.
	SFTPPort int

	// NFSPort is shown in share addresses; 0 hides NFS. SMB shows SMB
	// addresses and SMB passwords.
	NFSPort int
	SMB     bool

	// S3URL is the S3 endpoint shown with shares, whose buckets are the
	// shares (ADR-0032); empty when S3 is off, which hides it and refuses
	// new S3 keys.
	S3URL string

	// NVMePort is the port disks are served on over NVMe/TCP (ADR-0056),
	// shown in the command that connects a machine; 0 hides it.
	// NVMeAddress is the address shown there; if empty, NASAddress, else
	// the public URL's host.
	NVMePort    int
	NVMeAddress string

	// CacheBytes sizes the local block cache; 0 runs without one.
	CacheBytes int64

	// Pack packs small blocks (ADR-0022): with a cache, blocks under 1 MiB
	// are acknowledged once journalled on local disk and uploaded together
	// in packs of about 4 MiB within seconds. Without a cache it does
	// nothing.
	Pack bool

	// PackLinger is how long a small block waits for others to share its
	// pack; default 5s. Tests shorten it.
	PackLinger time.Duration

	// WriteLog logs small synced writes (ADR-0054): with a cache, a sync
	// that changes only parts of blocks within a file appends them to a
	// log on local disk, and they are merged into blocks within seconds.
	// Without a cache it does nothing.
	WriteLog bool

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

	// Google and Microsoft override Google's and Microsoft's endpoints,
	// for tests.
	Google, Microsoft CloudEndpoints

	// ExtraProviders are offered in addition to the built-in ones; tests
	// use it for in-memory accounts.
	ExtraProviders []Provider

	// Logger receives operational messages. Default slog.Default().
	Logger *slog.Logger

	// Now replaces time.Now, for tests.
	Now func() time.Time

	// Metrics receives the node's measurements; nil makes a private set.
	// The daemon serves it to Prometheus.
	Metrics *observability.Metrics
}

// CloudEndpoints locate a cloud's OAuth sign-in and its API: Google's and
// Drive, or Microsoft's and Graph.
type CloudEndpoints struct {
	AuthURL, TokenURL, APIBase string
}

// GoogleEndpoints locate Google's OAuth and Drive APIs.
type GoogleEndpoints = CloudEndpoints

// Server is one node's control plane. It is safe for concurrent use.
type Server struct {
	cfg    Config
	sys    systemstore.Store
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
	files  fileWatchers
	guards fileGuards
	keep   keeper // locks kept across restarts

	trafficDone chan struct{} // closed when the traffic saver stops
	auditDone   chan struct{} // closed when the audit log's trimming stops
	maint       *maintenance

	authMu    sync.Mutex
	authCache map[string]authEntry
	keysMu    sync.Mutex // one saving of the key slots at a time
	rotMu     sync.Mutex
	rotation  *KeyRotation // the last master key rotation since the start
	rotStop   func()       // stops the one under way
	s3        s3Keys       // S3 keys' secrets, for the S3 adapter (ADR-0032)

	busyMu sync.Mutex
	jobs   map[string]*Job // background pool jobs by name
	copies copyRuns        // copies to another volume (ADR-0062)
	links  links           // public links (ADR-0061)

	metrics    *observability.Metrics
	speedTests sync.Map // account name -> *sync.Mutex, one test at a time

	changes notifier    // users, shares and SMB passwords
	access  accessCache // what share requests ask, until a change
	priv    privateVolumes
	tang    tangState     // Tang servers' answers (ADR-0048)
	sec     securityState // the security level, and unlocking (ADR-0049)
	alerts  alertsRun     // alerts to administrators (ADR-0050)
	journal journalOff    // the journal not running while it should (ADR-0067)
	moves   volumeMoves   // volumes' protection changes (ADR-0052)
	disks   diskState     // disks' users (ADR-0056)
	signins signIns       // sign-in protection (ADR-0057)
	second  secondSteps   // second sign-in steps (ADR-0058)
}

// Open opens a node's control plane, creating its database on first use,
// and reopens the pool if one exists. A node whose keeper is locked starts
// locked (ADR-0049): the pool opens once something unlocks it.
func Open(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Keeper != nil {
		cfg.Keys = cfg.Keeper.Ring()
	}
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
	sysPath := Location(cfg.DataDir, cfg.DatabaseURL, "system")
	if fileDatabases(cfg) {
		// The pool's journal keeps the changes to what an import merges
		// (ADR-0066).
		sqlitedb.Watched(sysPath, sqlitesystem.MergedTables...)
	}
	sys, err := systemstore.Open(ctx, cfg.Database, sysPath)
	if err != nil {
		sqlitedb.Unwatch(sysPath)
		return nil, fmt.Errorf("server: %w", err)
	}
	m := cfg.Metrics
	if m == nil {
		m = observability.New(cfg.Now)
	}
	s := &Server{cfg: cfg, sys: m.System(sys), sealer: sealer, log: cfg.Logger, oidc: oc, authCache: map[string]authEntry{},
		jobs: map[string]*Job{}, metrics: m, second: secondSteps{pending: map[[32]byte]*pendingSignIn{}, enrolling: map[int64]enrollment{}}}
	s.priv.init()
	s.store.m = m
	if err := s.endOtherSessions(ctx); err != nil {
		sys.Close()
		return nil, fmt.Errorf("server: %w", err)
	}
	if err := s.ensureIDs(ctx); err != nil {
		sys.Close()
		return nil, fmt.Errorf("server: %w", err)
	}
	if err := m.Register(&poolCollector{s: s}); err != nil {
		sys.Close()
		return nil, fmt.Errorf("server: metrics: %w", err)
	}
	if err := s.initSignIns(); err != nil {
		sys.Close()
		return nil, fmt.Errorf("server: metrics: %w", err)
	}
	s.loadSpeedTests(ctx)
	s.providers = builtinProviders()
	for _, p := range cfg.ExtraProviders {
		s.providers[p.ID] = p
	}
	s.bg, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	s.alerts.kick = make(chan struct{}, 1)
	s.startKeeper()
	s.startTraffic(ctx)
	s.startAuditTrim()
	if cfg.Keeper != nil && cfg.Keeper.Locked() {
		s.startLocked()
		s.startAlerts()
		return s, nil
	}
	if err := s.openPool(ctx); err != nil {
		s.Close()
		return nil, err
	}
	s.sec.open.Store(true)
	s.poolOpened()
	s.resumeRotation(ctx)
	s.applySecurity(ctx)
	s.startAlerts()
	return s, nil
}

// Close stops maintenance and closes the pool and the databases. It takes a
// final metadata snapshot first if a pool is open.
func (s *Server) Close() error {
	s.stopAlerts()
	s.stopLocked()
	s.stopRotation()
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	var errs []error
	if s.maint != nil {
		errs = append(errs, s.snapshot(context.Background()))
	}
	s.stopPool()
	s.cancel()
	if s.auditDone != nil {
		<-s.auditDone
	}
	errs = append(errs, s.closeKeeper(), s.closeTraffic())
	s.fsMu.Lock()
	if s.fs != nil {
		errs = append(errs, s.fs.Close())
		s.fs = nil
	}
	s.fsMu.Unlock()
	s.access.changed()
	errs = append(errs, s.sys.Close())
	sqlitedb.Unwatch(s.location("metadata"))
	sqlitedb.Unwatch(s.location("system"))
	return errors.Join(errs...)
}

// fileDatabases reports whether the system store and namespace are SQLite
// files in the data directory: only then does the pool's journal keep
// their changes (ADR-0066).
func fileDatabases(cfg Config) bool {
	return (cfg.Database == "" || cfg.Database == "sqlite") && cfg.DatabaseURL == ""
}

// now is the configured clock.
func (s *Server) now() time.Time { return s.cfg.Now() }

// path returns a file in the data directory.
func (s *Server) path(name string) string { return filepath.Join(s.cfg.DataDir, name) }

// Location says where a store lives: the server database when there is
// one, else a SQLite file named after the store in the data directory.
func Location(dataDir, databaseURL, store string) string {
	if databaseURL != "" {
		return databaseURL
	}
	return filepath.Join(dataDir, store+".db")
}

// location is Location for this node.
func (s *Server) location(store string) string {
	return Location(s.cfg.DataDir, s.cfg.DatabaseURL, store)
}

// view and update run a unit of work on the system store.
func (s *Server) view(ctx context.Context, fn func(systemstore.Tx) error) error {
	return s.sys.View(ctx, fn)
}

// update forgets what share requests asked (accessCache) once the unit of
// work is done, whatever it changed.
func (s *Server) update(ctx context.Context, fn func(systemstore.Tx) error) error {
	defer s.access.changed()
	return s.sys.Update(ctx, fn)
}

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

func (s *Server) setting(ctx context.Context, key string) (v []byte, ok bool, err error) {
	err = s.view(ctx, func(tx systemstore.Tx) error {
		v, ok, err = tx.Setting(key)
		return err
	})
	return v, ok, err
}

func (s *Server) setSetting(ctx context.Context, key string, value []byte) error {
	return s.update(ctx, func(tx systemstore.Tx) error { return tx.SetSetting(key, value) })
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
