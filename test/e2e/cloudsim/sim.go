package cloudsim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/backend/meta"
	"github.com/versity/versitygw/backend/posix"
	"github.com/versity/versitygw/embedgw"
	"github.com/versity/versitygw/s3api"
	"github.com/versity/versitygw/s3err"
)

// Sim is the simulator: its accounts and their state.
type Sim struct {
	accounts []*account
	byName   map[string]*account
	byKey    map[string]*account
}

type account struct {
	Account
	mu       sync.Mutex
	cond     Conditions
	requests atomic.Int64
}

func (a *account) conditions() Conditions {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cond
}

func (a *account) report() Account {
	r := a.Account
	r.Conditions, r.Requests = a.conditions(), a.requests.Load()
	return r
}

// New makes a simulator of the accounts.
func New(accounts []Account) *Sim {
	s := &Sim{byName: map[string]*account{}, byKey: map[string]*account{}}
	for _, a := range accounts {
		x := &account{Account: a, cond: a.Conditions}
		s.accounts = append(s.accounts, x)
		s.byName[a.Name] = x
		if a.AccessKey != "" {
			s.byKey[a.AccessKey] = x
		}
	}
	return s
}

// PrepareDisks makes every disk account's folder, writable by TritonDrive
// whatever user it runs as.
func (s *Sim) PrepareDisks() error {
	for _, a := range s.accounts {
		if a.Kind != KindDisk {
			continue
		}
		if err := os.MkdirAll(a.Path, 0o777); err != nil {
			return err
		}
		if err := os.Chmod(a.Path, 0o777); err != nil {
			return err
		}
	}
	return nil
}

// ServeS3 serves every S3 account from one versitygw gateway over its
// file-system backend, objects as plain files under dir, until ctx ends.
// Each account owns its bucket, made here if missing.
func (s *Sim) ServeS3(ctx context.Context, listen, dir string, listening func(net.Addr)) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	be, err := posix.New(abs, meta.XattrMeta{}, posix.PosixOpts{AbsolutePaths: true})
	if err != nil {
		return fmt.Errorf("cloudsim: the S3 store: %w", err)
	}
	defer be.Shutdown()
	for _, a := range s.accounts {
		if a.Kind != KindS3 {
			continue
		}
		acl, _ := json.Marshal(auth.ACL{Owner: a.AccessKey})
		err := be.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &a.Bucket, CreateBucketConfiguration: &types.CreateBucketConfiguration{}}, acl)
		if err != nil && !errors.Is(err, s3err.GetAPIError(s3err.ErrBucketAlreadyOwnedByYou)) && !errors.Is(err, s3err.GetAPIError(s3err.ErrBucketAlreadyExists)) {
			return fmt.Errorf("cloudsim: bucket %s: %w", a.Bucket, err)
		}
	}
	opts := []s3api.Option{s3api.WithMiddleware("/", s.middleware)}
	if listening != nil {
		opts = append(opts, s3api.WithOnListenAddrs(func(addrs []net.Addr) {
			if len(addrs) > 0 {
				listening(addrs[0])
			}
		}))
	}
	return embedgw.RunVersityGW(ctx, be, &embedgw.Config{
		RootUserAccess: "SIMROOT" + random(6), RootUserSecret: random(20), Region: "us-east-1",
		Ports: []string{listen}, AdminPorts: []string{"@cloudsim-admin-" + random(6)},
		MaxConnections: 65536, MaxRequests: 8192, MultipartMaxParts: 10000, AdminMaxConnections: 4, AdminMaxRequests: 4,
		Quiet: true, KeepAlive: true, IAMService: keys{s}, S3Options: opts,
	})
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// keys is the gateway's account lookup: the S3 accounts' keys.
type keys struct{ s *Sim }

var errFixed = errors.New("cloudsim: accounts come from the topology")

func (k keys) GetUserAccount(access string) (auth.Account, error) {
	a := k.s.byKey[access]
	if a == nil {
		return auth.Account{}, auth.ErrNoSuchUser
	}
	return auth.Account{Access: a.AccessKey, Secret: a.SecretKey, Role: auth.RoleUser}, nil
}
func (keys) ResolveAccounts(ids []string) ([]string, error)    { return ids, nil }
func (keys) CreateAccount(auth.Account) error                  { return errFixed }
func (keys) UpdateUserAccount(string, auth.MutableProps) error { return errFixed }
func (keys) DeleteUserAccount(string) error                    { return errFixed }
func (k keys) ListUserAccounts() ([]auth.Account, error)       { return nil, nil }
func (keys) Shutdown() error                                   { return nil }

var _ auth.IAMService = keys{}

// Handler is the control API:
//
//	GET  /healthz                      ok
//	GET  /accounts                     every account, its conditions and counts
//	GET  /accounts/{name}              one
//	PUT  /accounts/{name}/conditions   set one's conditions (JSON body)
//	PUT  /conditions                   set every account's
func (s *Sim) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	m.HandleFunc("GET /accounts", func(w http.ResponseWriter, r *http.Request) {
		out := make([]Account, len(s.accounts))
		for i, a := range s.accounts {
			out[i] = a.report()
		}
		reply(w, http.StatusOK, out)
	})
	m.HandleFunc("GET /accounts/{name}", func(w http.ResponseWriter, r *http.Request) {
		if a := s.byName[r.PathValue("name")]; a != nil {
			reply(w, http.StatusOK, a.report())
			return
		}
		reply(w, http.StatusNotFound, map[string]string{"error": "no such account"})
	})
	set := func(w http.ResponseWriter, r *http.Request, targets []*account) {
		var c Conditions
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		out := make([]Account, len(targets))
		for i, a := range targets {
			a.mu.Lock()
			a.cond = c
			a.mu.Unlock()
			out[i] = a.report()
		}
		reply(w, http.StatusOK, out)
	}
	m.HandleFunc("PUT /accounts/{name}/conditions", func(w http.ResponseWriter, r *http.Request) {
		a := s.byName[r.PathValue("name")]
		if a == nil {
			reply(w, http.StatusNotFound, map[string]string{"error": "no such account"})
			return
		}
		set(w, r, []*account{a})
	})
	m.HandleFunc("PUT /conditions", func(w http.ResponseWriter, r *http.Request) { set(w, r, s.accounts) })
	return m
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
