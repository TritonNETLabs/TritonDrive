package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Losses and recovery (PLAN.md, phase 4): what cloudsim does to the
// clouds, what TritonDrive's pool page says of it, TritonDrive killed and
// started again, and a new machine importing the pool from the clouds.

// ---- What cloudsim does to the clouds ----------------------------------------------

// Selection picks the objects a data fault acts on, as cloudsim takes it:
// all of them, a count or a percentage, chosen at random (the same each
// time with Seed), among those whose key starts with Prefix and that were
// written between Since and Until.
type Selection struct {
	All     bool      `json:"all,omitempty"`
	Count   int       `json:"count,omitempty"`
	Percent float64   `json:"percent,omitempty"`
	Prefix  string    `json:"prefix,omitempty"`
	Since   time.Time `json:"since,omitzero"`
	Until   time.Time `json:"until,omitzero"`
	Seed    uint64    `json:"seed,omitempty"`
}

// Data faults cloudsim applies.
const (
	FaultDelete   = "delete"   // the objects are gone
	FaultCorrupt  = "corrupt"  // some of their bytes are flipped
	FaultTruncate = "truncate" // they lose their second half
	FaultWipe     = "wipe"     // the account is emptied
)

// Damage is what a data fault did to an account.
type Damage struct {
	Account  string   `json:"account"`
	Fault    string   `json:"fault"`
	Affected int      `json:"affected"`
	Keys     []string `json:"keys,omitempty"`
}

// Damage applies a data fault to the objects sel picks in a target's
// accounts: one account, a kind (s3, drive, disk) or all.
func (b *Bench) Damage(ctx context.Context, target, fault string, sel Selection) ([]Damage, error) {
	var out []Damage
	err := call(ctx, http.DefaultClient, b.Cloudsim, "POST", "/accounts/"+target+"/damage/"+fault, sel, &out, false)
	return out, err
}

// Outage modes: refused connections, requests never answered, or every
// request answered with a server error.
const (
	OutageRefuse = "refuse"
	OutageHang   = "hang"
	OutageError  = "error"
)

// Outage takes a target's accounts down for d.
func (b *Bench) Outage(ctx context.Context, target, mode string, d time.Duration) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "PUT", "/accounts/"+target+"/outage",
		map[string]string{"for": d.String(), "mode": mode}, nil, false)
}

// EndOutage brings a target's accounts back.
func (b *Bench) EndOutage(ctx context.Context, target string) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "DELETE", "/accounts/"+target+"/outage", nil, nil, false)
}

// Revoke revokes a target's credentials, or gives them back: Drive and
// OneDrive answer invalid_grant, S3 InvalidAccessKeyId. Disks have none. A
// Drive or OneDrive account's access is removed for good, as Google's and
// Microsoft's is: giving it back does nothing, and the account signs in
// again instead (SignInDriveAgain, SignInOneDriveAgain).
func (b *Bench) Revoke(ctx context.Context, target string, revoked bool) error {
	method := "PUT"
	if !revoked {
		method = "DELETE"
	}
	return call(ctx, http.DefaultClient, b.Cloudsim, method, "/accounts/"+target+"/revoked", nil, nil, false)
}

// NewS3Key replaces an S3 account's access key at the provider, as its
// administrator does, and returns the account with the new key. The old
// key no longer exists: S3 answers InvalidAccessKeyId to it.
func (b *Bench) NewS3Key(ctx context.Context, name string) (CloudAccount, error) {
	var a CloudAccount
	err := call(ctx, http.DefaultClient, b.Cloudsim, "POST", "/accounts/"+name+"/keys", nil, &a, false)
	return a, err
}

// ChangeCredentials gives a TritonDrive account new credentials for the
// same storage, such as an S3 account's new key (ADR-0042).
func (b *Bench) ChangeCredentials(ctx context.Context, name string, settings map[string]string) error {
	return b.API(ctx, "PUT", "/api/accounts/"+name+"/credentials", map[string]any{"settings": settings}, nil)
}

// CloudAccount is one of cloudsim's accounts, by name.
func (b *Bench) CloudAccount(ctx context.Context, name string) (CloudAccount, error) {
	var a CloudAccount
	err := call(ctx, http.DefaultClient, b.Cloudsim, "GET", "/accounts/"+name, nil, &a, false)
	return a, err
}

// LastMeasure is the scenario's latest measure, nil before its first.
func (r *Run) LastMeasure() *Measure {
	if len(r.Res.Measures) == 0 {
		return nil
	}
	return &r.Res.Measures[len(r.Res.Measures)-1]
}

// ---- What the pool page says ------------------------------------------------------

// PoolHealth is the pool's health as its page shows it.
type PoolHealth struct {
	ID string `json:"id"`
	// Health is "healthy", "degraded" (some blocks lack a shard, being
	// repaired), "attention" (an account is unreachable, full or refuses
	// its credentials) or "lost" (some blocks cannot be rebuilt, ADR-0040).
	Health         string `json:"health"`
	Blocks         int64  `json:"blocks"`
	DegradedBlocks int64  `json:"degraded_blocks"`
	// LostBlocks are blocks a file still uses that cannot be rebuilt.
	LostBlocks     int64           `json:"lost_blocks"`
	RepairQueue    int             `json:"repair_queue"`
	LastLightScrub *time.Time      `json:"last_light_scrub"`
	LastDeepScrub  *time.Time      `json:"last_deep_scrub"`
	LastSnapshot   *time.Time      `json:"last_snapshot"`
	Jobs           []PoolJob       `json:"jobs"`
	Accounts       []AccountHealth `json:"accounts"`
}

// PoolJob is a background job: a scrub, an import.
type PoolJob struct {
	Name     string     `json:"name"`
	Running  bool       `json:"running"`
	Started  time.Time  `json:"started"`
	Finished *time.Time `json:"finished"`
	Error    string     `json:"error"`
}

// AccountHealth is an account as the pool page shows it: whether it is
// reachable, and why not.
type AccountHealth struct {
	Name    string `json:"name"`
	Healthy bool   `json:"healthy"`
	Error   string `json:"error"`
	Shards  int64  `json:"shards"`
	Stored  int64  `json:"stored"`
	Rest    *Rest  `json:"rest"`
	// Full: the provider refused a write for lack of space. Problem: it
	// refuses its credentials, or does not answer (ADR-0041).
	Full    bool            `json:"full"`
	Problem *AccountProblem `json:"problem"`
}

// AccountProblem is what is wrong with an account: Kind "refused" or
// "unreachable", since its first failure in a row, and its latest.
type AccountProblem struct {
	Kind    string    `json:"kind"`
	Since   time.Time `json:"since"`
	Message string    `json:"message"`
}

// Account finds an account by name.
func (h PoolHealth) Account(name string) (AccountHealth, bool) {
	for _, a := range h.Accounts {
		if a.Name == name {
			return a, true
		}
	}
	return AccountHealth{}, false
}

// Healthy reports the pool is healthy, with no block lacking a shard and
// nothing waiting for repair.
func (h PoolHealth) Healthy() bool {
	return h.Health == "healthy" && h.DegradedBlocks == 0 && h.RepairQueue == 0
}

func (h PoolHealth) String() string {
	var bad []string
	for _, a := range h.Accounts {
		if !a.Healthy || a.Error != "" || a.Rest != nil || a.Full || a.Problem != nil {
			s := a.Name
			if a.Error != "" {
				s += ": " + a.Error
			}
			if a.Full {
				s += " (full)"
			}
			if p := a.Problem; p != nil {
				s += fmt.Sprintf(" (%s since %s: %s)", p.Kind, p.Since.Format(time.TimeOnly), p.Message)
			}
			if a.Rest != nil {
				s += " (resting: " + a.Rest.Reason + ")"
			}
			bad = append(bad, s)
		}
	}
	s := fmt.Sprintf("%s, %d of %d blocks degraded, %d lost, %d waiting for repair", h.Health, h.DegradedBlocks, h.Blocks, h.LostBlocks, h.RepairQueue)
	if len(bad) > 0 {
		s += "; " + strings.Join(bad, "; ")
	}
	return s
}

// Health reads the pool's page.
func (b *Bench) Health(ctx context.Context) (PoolHealth, error) {
	var h PoolHealth
	err := b.API(ctx, "GET", "/api/pool", nil, &h)
	return h, err
}

// LostFile is a file lost blocks leave unreadable, as the pool page lists
// it (ADR-0040).
type LostFile struct {
	Volume string `json:"volume"`
	Path   string `json:"path"`
}

// LostFiles lists the files lost blocks leave unreadable.
func (b *Bench) LostFiles(ctx context.Context) ([]LostFile, error) {
	var out []LostFile
	err := b.API(ctx, "GET", "/api/pool/lost", nil, &out)
	return out, err
}

// WaitHealthy waits until the pool is healthy (PoolHealth.Healthy),
// returning how long that took.
func (b *Bench) WaitHealthy(ctx context.Context, within time.Duration) (time.Duration, PoolHealth, error) {
	start := time.Now()
	for {
		h, err := b.Health(ctx)
		if err == nil && h.Healthy() {
			return time.Since(start), h, nil
		}
		if time.Since(start) > within {
			if err == nil {
				err = errors.New(h.String())
			}
			return time.Since(start), h, fmt.Errorf("the pool is not healthy after %s: %w", within, err)
		}
		select {
		case <-ctx.Done():
			return time.Since(start), h, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Scrub runs a scrub -- light checks every shard exists, deep reads and
// verifies every one -- and waits until it ends, failing if it failed.
// What it finds goes to the repair queue.
func (b *Bench) Scrub(ctx context.Context, deep bool, within time.Duration) error {
	name := "scrub:light"
	if deep {
		name = "scrub:deep"
	}
	start := time.Now().Add(-2 * time.Second)
	if err := b.API(ctx, "POST", "/api/pool/scrub", map[string]bool{"deep": deep}, nil); err != nil {
		return err
	}
	for {
		h, err := b.Health(ctx)
		if err == nil {
			for _, j := range h.Jobs {
				if j.Name == name && !j.Started.Before(start) && !j.Running {
					if j.Error != "" {
						return fmt.Errorf("the %s ended with %s", name, j.Error)
					}
					return nil
				}
			}
		}
		if time.Since(start) > within {
			return fmt.Errorf("the %s has not ended after %s", name, within)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// HeldLock is a lock on a volume's file, as the locks page lists it.
type HeldLock struct {
	Volume   string `json:"volume"`
	Path     string `json:"path"`
	Protocol string `json:"protocol"`
	Holder   string `json:"holder"`
	Kind     string `json:"kind"`
}

// Locks lists every lock TritonDrive holds.
func (b *Bench) Locks(ctx context.Context) ([]HeldLock, error) {
	var out []HeldLock
	err := b.API(ctx, "GET", "/api/locks", nil, &out)
	return out, err
}

// ---- TritonDrive killed, and a new machine ------------------------------------------

// engine is the Docker engine, reached the first time it is needed.
func (b *Bench) engine() (*docker, error) {
	if b.docker == nil {
		d, err := newDocker(b.Project)
		if err != nil {
			return nil, err
		}
		b.docker = d
	}
	return b.docker, nil
}

// KillAndRestart kills TritonDrive's process at once (SIGKILL) -- no
// shutdown, no last snapshot, nothing flushed -- and starts it again,
// waiting until its pool is open.
func (b *Bench) KillAndRestart(ctx context.Context) error {
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tritond")
	if err != nil {
		return err
	}
	if err := d.do(ctx, "POST", "/containers/"+id+"/kill?signal=KILL", nil, nil); err != nil {
		return err
	}
	if err := d.waitStopped(ctx, id, time.Minute); err != nil {
		return err
	}
	if err := d.start(ctx, id, 3*time.Minute); err != nil {
		return err
	}
	return b.waitPoolOpen(ctx)
}

// waitPoolOpen waits until TritonDrive's pool is open after a start. The
// session the runner signed in with is in its database, so it holds.
func (b *Bench) waitPoolOpen(ctx context.Context) error {
	return b.waitFor(ctx, "TritonDrive's pool after its restart", func() error {
		var pool poolState
		if err := b.API(ctx, "GET", "/api/pool", nil, &pool); err != nil {
			return err
		}
		if !pool.Exists || pool.Packs == nil {
			return fmt.Errorf("the pool is not open")
		}
		return nil
	})
}

// AddRecoveryKey adds a recovery key, as Settings does after the
// administrator's password again (ADR-0044), and returns it. The pool's
// copy of the key slots in the clouds has it at once.
func (b *Bench) AddRecoveryKey(ctx context.Context) (string, error) {
	var out struct {
		Key   string `json:"key"`
		Saved bool   `json:"saved"`
	}
	err := b.API(ctx, "POST", "/api/keys/recovery", map[string]string{"password": b.Creds.AdminPassword, "label": "the bench"}, &out)
	switch {
	case err != nil:
	case !strings.HasPrefix(out.Key, "TDRK1-"):
		err = fmt.Errorf("a recovery key %d characters long, not TDRK1-", len(out.Key))
	case !out.Saved:
		err = errors.New("the recovery key is not yet kept with the pool")
	}
	return out.Key, err
}

// Rotation is a master key rotation, as GET /api/keys reports it.
type Rotation struct {
	Running   bool   `json:"running"`
	Stage     string `json:"stage"`
	Rewrapped int    `json:"rewrapped"`
	Resealed  int    `json:"resealed"`
	Retired   int    `json:"retired"`
	Error     string `json:"error"`
}

// RotateKeys rotates the master key (ADR-0044) and waits for it to finish:
// no master key is left but the new one, and the pool's copy of the key
// slots has it.
func (b *Bench) RotateKeys(ctx context.Context) (Rotation, error) {
	type status struct {
		Current  string    `json:"current"`
		Older    []string  `json:"older"`
		Saved    bool      `json:"saved"`
		Rotation *Rotation `json:"rotation"`
	}
	var before status
	if err := b.API(ctx, "GET", "/api/keys", nil, &before); err != nil {
		return Rotation{}, err
	}
	if err := b.API(ctx, "POST", "/api/keys/rotate", map[string]string{"password": b.Creds.AdminPassword}, nil); err != nil {
		return Rotation{}, err
	}
	for {
		var st status
		if err := b.API(ctx, "GET", "/api/keys", nil, &st); err != nil {
			return Rotation{}, err
		}
		if r := st.Rotation; r != nil && !r.Running {
			switch {
			case r.Error != "":
				return *r, fmt.Errorf("the rotation stopped at %s: %s", r.Stage, r.Error)
			case st.Current == before.Current || len(st.Older) != 0 || !st.Saved:
				return *r, fmt.Errorf("after the rotation: master key %s (was %s), %d older, saved %v", st.Current, before.Current, len(st.Older), st.Saved)
			}
			return *r, nil
		}
		select {
		case <-ctx.Done():
			return Rotation{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// NewMachine is a lost machine replaced: TritonDrive is killed -- a lost
// machine takes no last snapshot as a shutdown does -- its data volume --
// databases, cache, key slots and key file -- is emptied, and it starts
// again with nothing, making keys of its own. The clouds are as they were.
// TritonDrive then needs setting up.
func (b *Bench) NewMachine(ctx context.Context) error {
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tritond")
	if err != nil {
		return err
	}
	st, err := d.inspect(ctx, id)
	if err != nil {
		return err
	}
	if err := d.do(ctx, "POST", "/containers/"+id+"/kill?signal=KILL", nil, nil); err != nil {
		return err
	}
	if err := d.waitStopped(ctx, id, time.Minute); err != nil {
		return err
	}
	script := `set -e; cd /var/lib/tritondrive; find . -mindepth 1 -delete`
	if err := d.runWith(ctx, st.Image, id, []string{"sh", "-c", script}); err != nil {
		return fmt.Errorf("emptying the data volume: %w", err)
	}
	if err := d.start(ctx, id, 3*time.Minute); err != nil {
		return err
	}
	jar := b.api.Jar
	b.api.Jar = nil // the old session is gone with the database
	_, err = b.fresh(ctx)
	b.api.Jar = jar
	return err
}

// ImportReport is what an import brought.
type ImportReport struct {
	Name     string     `json:"name"`
	ID       string     `json:"id"`
	Volumes  int        `json:"volumes"`
	Shares   int        `json:"shares"`
	Users    int        `json:"users"`
	Orphans  int        `json:"orphans_deleted"`
	Snapshot *time.Time `json:"snapshot"`
	// Changes is how far the batches of changes brought the import past
	// its snapshot (ADR-0066).
	Changes *ImportedChanges `json:"changes"`
}

// ImportedChanges is how far an import got past its snapshot.
type ImportedChanges struct {
	Batches int       `json:"batches"`
	Through time.Time `json:"through"`
	Stopped string    `json:"stopped"`
	Failed  []string  `json:"failed"`
}

// BootstrapImport sets a new machine up as the operations guide has it
// after a lost one: an administrator, every account registered under the
// name it had -- Drive and OneDrive accounts signed in again -- then the
// pool found in them, needing a recovery key, and imported with
// recoveryKey. Imports don't carry SMB passwords or S3 keys, so the share
// user gets new ones.
func (b *Bench) BootstrapImport(ctx context.Context, poolID, recoveryKey string) (ImportReport, error) {
	var rep ImportReport
	c := b.Creds
	c.AdminPassword = secret()
	accounts, names, err := b.accountSteps(ctx)
	if err != nil {
		return rep, err
	}
	var found []struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Accounts []string `json:"accounts"`
		Keys     string   `json:"keys"`
	}
	steps := append([]setupStep{
		{what: "make the administrator", method: "POST", path: "/api/setup", body: map[string]string{"username": c.Admin, "password": c.AdminPassword}},
	}, accounts...)
	steps = append(steps, setupStep{what: "look for pools", method: "POST", path: "/api/pool/scan", body: map[string]any{"accounts": names}, out: &found})
	if err := b.runSteps(ctx, steps); err != nil {
		return rep, err
	}
	seen := false
	for _, p := range found {
		if p.ID == poolID && p.Keys != "slots" {
			return rep, fmt.Errorf("the pool found needs %q to import, not a recovery key", p.Keys)
		}
		seen = seen || p.ID == poolID
	}
	if !seen {
		return rep, fmt.Errorf("looking for pools found %+v, not %s", found, poolID)
	}
	if err := b.API(ctx, "POST", "/api/pool/import", map[string]any{"pool_id": poolID, "accounts": names, "secret": recoveryKey}, &rep); err != nil {
		return rep, fmt.Errorf("import: %w", err)
	}
	return rep, b.shareKeys(ctx, c)
}

// ---- Reading every file, and sorting what came back ---------------------------------

// Outcome is how each file of a set read back: right, failed with an
// error, or wrong -- bytes other than those written, which nothing may
// ever return.
type Outcome struct {
	Right  []string
	Failed map[string]string // the file's name: the error
	Wrong  []string
}

func (o Outcome) String() string {
	s := fmt.Sprintf("%d right, %d failed, %d wrong", len(o.Right), len(o.Failed), len(o.Wrong))
	if len(o.Wrong) > 0 {
		s += fmt.Sprintf(" (wrong: %s)", strings.Join(o.Wrong, ", "))
	}
	if len(o.Failed) > 0 {
		names := make([]string, 0, len(o.Failed))
		for n := range o.Failed {
			names = append(names, n)
		}
		sort.Strings(names)
		n := names[0]
		s += fmt.Sprintf(" (first failure: %s: %s)", n, o.Failed[n])
	}
	return s
}

// FailedNames are the files that failed, sorted.
func (o Outcome) FailedNames() []string {
	names := make([]string, 0, len(o.Failed))
	for n := range o.Failed {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// outcomes sorts files as they come back, from any goroutine.
type outcomes struct {
	mu sync.Mutex
	o  Outcome
}

func (s *outcomes) add(f File, data []byte, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err != nil:
		if s.o.Failed == nil {
			s.o.Failed = map[string]string{}
		}
		s.o.Failed[f.Name] = err.Error()
	case f.Check(data) != nil:
		s.o.Wrong = append(s.o.Wrong, f.Name)
	default:
		s.o.Right = append(s.o.Right, f.Name)
	}
}

// ReadEach reads every file of set, from the folder remote of the share,
// through the web app's API, several at once, and sorts what came back.
func (b *Bench) ReadEach(ctx context.Context, set Set, remote string) (Outcome, Ops) {
	var got outcomes
	files := map[string]File{}
	for _, f := range set.Files {
		files[f.Name] = f
	}
	ops, _ := each(set.Names(), 8, func(n string) error {
		data, err := b.Download(ctx, path.Join(b.Creds.Folder, remote, n))
		got.add(files[n], data, err)
		return nil
	})
	return got.o, ops
}

// ReadEachWith reads every file of set through a client, one at a time:
// from one mount for a client that is one, each file a transfer of its own
// otherwise.
func (b *Bench) ReadEachWith(ctx context.Context, c Client, set Set, remote string) (Outcome, error) {
	var got outcomes
	if c.Mount != nil {
		dir, unmount, err := c.Mount(ctx)
		if err != nil {
			return Outcome{}, fmt.Errorf("mounting: %w", err)
		}
		o := ReadEachIn(dir, set, remote)
		if err := unmount(); err != nil {
			return o, fmt.Errorf("unmounting: %w", err)
		}
		return o, nil
	}
	tmp, err := os.MkdirTemp("", "e2e-read-")
	if err != nil {
		return Outcome{}, err
	}
	defer os.RemoveAll(tmp)
	for _, f := range set.Files {
		local := filepath.Join(tmp, f.Name)
		_, err := c.Get(ctx, Job{Local: tmp, Remote: remote, Names: []string{f.Name}})
		var data []byte
		if err == nil {
			data, err = os.ReadFile(local)
		}
		got.add(f, data, err)
		os.Remove(local)
	}
	return got.o, nil
}

// ReadEachIn reads each file of set from remote, in dir: a share mounted
// already.
func ReadEachIn(dir string, set Set, remote string) Outcome {
	var got outcomes
	for _, f := range set.Files {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(remote), f.Name))
		got.add(f, data, err)
	}
	return got.o
}

// Same reports two outcomes failed the same files.
func Same(a, b Outcome) bool { return slices.Equal(a.FailedNames(), b.FailedNames()) }
