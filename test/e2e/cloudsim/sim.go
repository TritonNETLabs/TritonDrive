package cloudsim

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// Sim is the simulator: its accounts, their state and their data.
type Sim struct {
	accounts []*account
	byName   map[string]*account
	byEmail  map[string]*account // Drive and OneDrive accounts by address

	keyMu sync.Mutex
	byKey map[string]*account // S3 accounts by active access key

	google    *google    // Google's OAuth and tokens, for Drive accounts
	microsoft *microsoft // Microsoft's, for OneDrive accounts
}

// account is one account: what the topology made it, and its state. Its
// credentials -- AccessKey, SecretKey, RefreshToken -- change, under mu, as
// keys are replaced and grants revoked.
type account struct {
	Account
	store store
	owner string // an S3 account's identity, which owns its bucket: its first access key

	requests, deletes, bytesIn, bytesOut atomic.Int64

	mu       sync.Mutex
	cond     Conditions
	outage   *Outage
	revoked  bool
	faults   map[string]int64
	window   time.Time // the minute the request quota counts in
	inWindow int
	day      time.Time // the UTC day the daily upload cap counts in
	upToday  int64
	up, down *rate.Limiter
	// refreshIssued is when a OneDrive account's newest refresh token was
	// issued.
	refreshIssued time.Time
}

// New makes a simulator of the accounts, keeping their data under dir.
func New(accounts []Account, dir string) (*Sim, error) {
	s := &Sim{byName: map[string]*account{}, byKey: map[string]*account{}, byEmail: map[string]*account{}}
	for _, info := range accounts {
		a := &account{Account: info, faults: map[string]int64{}}
		if err := a.setConditions(info.Conditions); err != nil {
			return nil, fmt.Errorf("%s: %w", info.Name, err)
		}
		switch info.Kind {
		case KindS3:
			a.store = &dirStore{root: filepath.Join(dir, "s3", info.Bucket), versions: filepath.Join(dir, "versions", info.Name),
				skip: map[string]bool{".sgwtmp": true}}
			a.owner = info.AccessKey
			s.byKey[info.AccessKey] = a
		case KindDrive:
			ds, err := openDrive(filepath.Join(dir, "drive", info.Name))
			if err != nil {
				return nil, err
			}
			a.store = ds
			s.byEmail[info.Email] = a
		case KindOneDrive:
			ods, err := openOneDrive(filepath.Join(dir, "onedrive", info.Name))
			if err != nil {
				return nil, err
			}
			a.store = ods
			s.byEmail[info.Email] = a
		case KindDisk:
			a.store = &dirStore{root: info.Path}
		}
		s.accounts = append(s.accounts, a)
		s.byName[info.Name] = a
	}
	s.google = newGoogle(s)
	s.microsoft = newMicrosoft(s)
	return s, nil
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

// state is the account's conditions, outage and credentials now.
func (a *account) state() (Conditions, *Outage, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cond, a.outage, a.revoked
}

func (a *account) setConditions(c Conditions) error {
	if err := c.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cond = c
	a.up, a.down = limiter(c.Up), limiter(c.Down)
	return nil
}

// limiter holds a body to a bandwidth; nil for none.
func limiter(bw Size) *rate.Limiter {
	if bw <= 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(bw), max(int(bw)/10, chunk))
}

func (a *account) limiters() (up, down *rate.Limiter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.up, a.down
}

// admit counts a request against the request quota: false once the minute
// has had its share.
func (a *account) admit(now time.Time, rpm int) bool {
	if rpm <= 0 {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.Sub(a.window) >= time.Minute {
		a.window, a.inWindow = now, 0
	}
	a.inWindow++
	return a.inWindow <= rpm
}

// uploaded counts n bytes uploaded now and reports the day's total.
func (a *account) uploaded(now time.Time, n int64) int64 {
	day := now.UTC().Truncate(24 * time.Hour)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !day.Equal(a.day) {
		a.day, a.upToday = day, 0
	}
	a.upToday += n
	return a.upToday
}

func (a *account) fault(kind string) {
	a.mu.Lock()
	a.faults[kind]++
	a.mu.Unlock()
}

// report is the account as the control API shows it.
func (a *account) report() Account {
	a.mu.Lock()
	r := a.Account
	r.Conditions, r.Revoked = a.cond, a.revoked
	r.RefreshIssued = a.refreshIssued
	if a.outage.active(time.Now()) {
		o := *a.outage
		r.Outage = &o
	}
	r.Counters.Faults = map[string]int64{}
	for k, v := range a.faults {
		r.Counters.Faults[k] = v
	}
	a.mu.Unlock()
	r.Counters.Requests, r.Counters.Deletes = a.requests.Load(), a.deletes.Load()
	r.Counters.BytesIn, r.Counters.BytesOut = a.bytesIn.Load(), a.bytesOut.Load()
	if a.store != nil {
		r.Stored, r.Objects = a.store.usage()
	}
	if b, ok := a.store.(interface{ bin() int64 }); ok {
		r.Bin = b.bin()
	}
	return r
}

// keyed finds the S3 account an access key is active for, and the key's
// secret: nil for a key that does not exist, or no longer does.
func (s *Sim) keyed(access string) (*account, string) {
	s.keyMu.Lock()
	a := s.byKey[access]
	s.keyMu.Unlock()
	if a == nil {
		return nil, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.AccessKey != access {
		return nil, ""
	}
	return a, a.SecretKey
}

// newKey gives an S3 account a new access key and deletes the old one, as
// an administrator does who replaces a key: requests signed with the old
// key are refused from then on, as made with a key that does not exist
// (InvalidAccessKeyId). The account keeps its bucket.
func (s *Sim) newKey(a *account) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(s.byKey, a.AccessKey)
	a.AccessKey = "SIM" + strings.ToUpper(random(8))
	a.SecretKey = random(20)
	s.byKey[a.AccessKey] = a
}

// account finds one by name.
func (s *Sim) account(name string) (*account, bool) {
	a, ok := s.byName[name]
	return a, ok
}
