package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/gdrive"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/pool"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/redundancy"
	"github.com/TritonNET/TritonDrive/src/internal/observability"
	"github.com/TritonNET/TritonDrive/src/internal/server/systemstore"

	// Providers offered by default register themselves.
	_ "github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/folder"
	_ "github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/s3"
)

// Provider describes a kind of cloud account the web application can
// register.
type Provider struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// OAuth providers sign in through the browser instead of fields.
	OAuth  bool    `json:"oauth"`
	Fields []Field `json:"fields"`
	// ReportsSize is set for providers that report how much an account
	// holds, as a disk or Google does. An account of one that does not,
	// such as S3, is added with the most the pool may store in it
	// (ADR-0014).
	ReportsSize bool `json:"reports_size"`
	// DailyUpload and DailyDownload are the daily transfer limits a new
	// account starts with (ADR-0037); 0 is none.
	DailyUpload   int64 `json:"daily_upload,omitempty"`
	DailyDownload int64 `json:"daily_download,omitempty"`
	// Domain names an account's failure domain from its settings.
	Domain func(settings map[string]string) (string, error) `json:"-"`
}

// Field is one setting a provider asks for.
type Field struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Kind        string `json:"kind"` // "text", "secret" or "bool"
	Required    bool   `json:"required"`
	Placeholder string `json:"placeholder,omitempty"`
	Help        string `json:"help,omitempty"`
	// Credential marks the settings that make up the account's
	// credentials, which the web app offers to change (ADR-0042).
	Credential bool `json:"credential,omitempty"`
}

func builtinProviders() map[string]Provider {
	return map[string]Provider{
		gdrive.Provider: {
			ID: gdrive.Provider, Label: "Google Drive", OAuth: true,
			// Google reports an account's storage, but not when it has no
			// limit: such an account needs a size after the sign-in.
			ReportsSize: true,
			// Google lets an account upload 750 GiB a day; downloads stop
			// at about 10 TiB, a limit it does not publish.
			DailyUpload: 750 << 30, DailyDownload: 10 << 40,
			Description: "Sign in with Google. TritonDrive keeps its encrypted data in the account's hidden application folder and cannot see your own files.",
		},
		"s3": {
			// S3 has no way to ask how much a bucket may hold.
			ID: "s3", Label: "S3-compatible storage",
			Description: "Amazon S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO and other S3-compatible services.",
			Fields: []Field{
				{Key: "endpoint", Label: "Endpoint", Kind: "text", Required: true, Placeholder: "s3.amazonaws.com",
					Help: "Host name of the S3 API, such as s3.eu-west-1.amazonaws.com or <account>.r2.cloudflarestorage.com."},
				{Key: "region", Label: "Region", Kind: "text", Placeholder: "us-east-1"},
				{Key: "bucket", Label: "Bucket", Kind: "text", Required: true},
				{Key: "access_key", Label: "Access key ID", Kind: "text", Required: true, Credential: true},
				{Key: "secret_key", Label: "Secret access key", Kind: "secret", Required: true, Credential: true},
				{Key: "prefix", Label: "Folder in the bucket", Kind: "text", Help: "Optional: keep TritonDrive's data under this prefix."},
				{Key: "path_style", Label: "Path-style requests", Kind: "bool", Help: "Needed by MinIO and some other servers."},
			},
			Domain: func(s map[string]string) (string, error) {
				host := s["endpoint"]
				if u, err := url.Parse(host); err == nil && u.Host != "" {
					host = u.Host
				}
				d := "s3/" + strings.ToLower(host) + "/" + s["bucket"]
				if p := strings.Trim(s["prefix"], "/"); p != "" {
					d += "/" + p
				}
				return d, nil
			},
		},
		"folder": {
			ID: "folder", Label: "Local or mounted folder", ReportsSize: true,
			Description: "A directory on this server: a second disk, a USB drive or a network mount.",
			Fields: []Field{
				{Key: "path", Label: "Folder path", Kind: "text", Required: true, Placeholder: "/mnt/disk2/tritondrive",
					Help: "An absolute path as the server sees it (inside the container, a mounted volume)."},
			},
			Domain: func(s map[string]string) (string, error) {
				p := s["path"]
				if !path.IsAbs(p) {
					return "", invalid("the folder path must be absolute")
				}
				if p = strings.Trim(path.Clean(p), "/"); p == "" {
					p = "root"
				}
				return "folder/" + p, nil
			},
		},
	}
}

// Providers lists the account kinds that can be registered, by label.
func (s *Server) Providers() []Provider {
	out := make([]Provider, 0, len(s.providers))
	for _, p := range s.providers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out
}

var accountName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Account is a registered cloud account.
type Account struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Domain   string `json:"domain"`
	// Quota is the most the pool may store in the account; 0 = as much as
	// the account has free.
	Quota    int64 `json:"quota"`
	InPool   bool  `json:"in_pool"`
	Draining bool  `json:"draining"`
	// Total and Used are the provider's report; Total 0 means it reports
	// no limit. Free is what is left, -1 when unknown.
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
	Free  int64 `json:"free"`
	// NeedsSize is set when the account reports no size and has no Quota:
	// the pool could not count its room, so it cannot join the pool until
	// it is given one (ADR-0014).
	NeedsSize bool `json:"needs_size"`
	// Checked is when the account was last reached; Error why it failed.
	Checked *time.Time `json:"checked,omitempty"`
	Error   string     `json:"error,omitempty"`
	Created time.Time  `json:"created"`
	// Details are its non-secret settings, for display.
	Details map[string]string `json:"details,omitempty"`
	// For pool members: what the pool stores there, and whether it is
	// currently reachable. Full is set while the provider refuses writes for
	// lack of space, until its next usage refresh; Problem says what else is
	// wrong -- its credentials refused, or it not answering -- since when,
	// and why (ADR-0041).
	Stored  int64           `json:"stored"`
	Shards  int64           `json:"shards"`
	Healthy bool            `json:"healthy"`
	Full    bool            `json:"full"`
	Problem *AccountProblem `json:"problem,omitempty"`

	// DailyUpload and DailyDownload are the provider's daily transfer
	// limits (0 = none), and AutoRebalance lets automatic rebalancing move
	// data to and from the account (ADR-0037).
	DailyUpload   int64 `json:"daily_upload"`
	DailyDownload int64 `json:"daily_download"`
	AutoRebalance bool  `json:"auto_rebalance"`
	// Today is what the account moved so far today (UTC).
	Today observability.Day `json:"today"`
	// For pool members: Reserve is what the pool leaves free for the
	// account's owner; Target the pool data rebalancing aims to leave here
	// and AutoTarget automatic rebalancing's; Rest is set while the account
	// takes no new data (its daily upload limit, or refusals), and
	// DownloadRest while it is read last (its daily download limit).
	Reserve      int64        `json:"reserve"`
	Target       int64        `json:"target"`
	AutoTarget   int64        `json:"auto_target"`
	Rest         *AccountRest `json:"rest,omitempty"`
	DownloadRest bool         `json:"download_rest,omitempty"`
}

// AccountProblem is what is wrong with a pool member (ADR-0041): Kind
// "refused" -- the provider refuses its credentials: sign in again, or fix
// its key -- or "unreachable" -- it fails or does not answer; since when,
// and what its latest failure said.
type AccountProblem struct {
	Kind    string    `json:"kind"`
	Since   time.Time `json:"since"`
	Message string    `json:"message"`
}

// AccountRest says why an account takes no new data for now, and until
// when: "daily-limit" or "refusing".
type AccountRest struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

// AccountRequest registers an account.
type AccountRequest struct {
	Name     string            `json:"name"`
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings"`
	Quota    int64             `json:"quota"`
}

// Probe is what testing an account found.
type Probe struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
	Free  int64 `json:"free"`
	// Pools are TritonDrive pools already in the account, for import.
	Pools []string `json:"pools"`
}

func free(total, used int64) int64 {
	if total <= 0 {
		return -1
	}
	return max(0, total-used)
}

// providerFor validates a request against its provider's fields.
func (s *Server) providerFor(id string, settings map[string]string) (Provider, error) {
	p, ok := s.providers[id]
	if !ok {
		return Provider{}, invalid("unknown provider %q", id)
	}
	if p.OAuth {
		return Provider{}, invalid("%s accounts are added by signing in", p.Label)
	}
	known := map[string]bool{}
	for _, f := range p.Fields {
		known[f.Key] = true
		if f.Required && strings.TrimSpace(settings[f.Key]) == "" {
			return Provider{}, invalid("%s is required", f.Label)
		}
	}
	for k, v := range settings {
		if !known[k] {
			return Provider{}, invalid("unknown setting %q", k)
		}
		if v == "" || v == "false" {
			delete(settings, k)
		}
	}
	return p, nil
}

// probe reaches an account: it lists TritonDrive's area, which proves the
// credentials and finds existing pools, and asks for usage where the
// provider reports it. It writes nothing.
func (s *Server) probe(ctx context.Context, bc backend.Config) (Probe, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	b, err := backend.Open(ctx, bc)
	if err != nil {
		return Probe{}, invalid("%v", err)
	}
	pools, err := pool.Discover(ctx, []backend.Backend{b})
	if err != nil {
		return Probe{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	pr := Probe{Pools: pools, Free: -1}
	if u, ok, err := backend.UsageOf(ctx, b); err == nil && ok {
		pr.Total, pr.Used, pr.Free = u.Total, u.Used, free(u.Total, u.Used)
	}
	return pr, nil
}

// TestAccount checks settings without saving them.
func (s *Server) TestAccount(ctx context.Context, req AccountRequest) (Probe, error) {
	settings := cloneMap(req.Settings)
	p, err := s.providerFor(req.Provider, settings)
	if err != nil {
		return Probe{}, err
	}
	domain, err := p.Domain(settings)
	if err != nil {
		return Probe{}, err
	}
	return s.probe(ctx, backend.Config{Name: "test", Provider: p.ID, Domain: domain, Settings: settings})
}

// AddAccount tests an account and registers it.
func (s *Server) AddAccount(ctx context.Context, req AccountRequest) (Account, error) {
	if !accountName.MatchString(req.Name) {
		return Account{}, invalid("account names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	if req.Quota < 0 {
		return Account{}, invalid("negative quota")
	}
	settings := cloneMap(req.Settings)
	p, err := s.providerFor(req.Provider, settings)
	if err != nil {
		return Account{}, err
	}
	if !p.ReportsSize && req.Quota == 0 {
		return Account{}, invalid("%s reports no size: set the most the pool may store in the account", p.Label)
	}
	domain, err := p.Domain(settings)
	if err != nil {
		return Account{}, err
	}
	return s.register(ctx, req.Name, p.ID, domain, settings, req.Quota, false)
}

// register probes an account and records it. An account that reports no
// size needs a quota, unless sizeLater: one signed in to already, whose
// size the administrator is asked for next.
func (s *Server) register(ctx context.Context, name, provider, domain string, settings map[string]string, quota int64, sizeLater bool) (Account, error) {
	if err := s.unusedAccount(ctx, name, domain); err != nil {
		return Account{}, err
	}
	pr, err := s.probe(ctx, backend.Config{Name: name, Provider: provider, Domain: domain, Settings: settings})
	if err != nil {
		return Account{}, err
	}
	if needsSize(quota, pr.Total) && !sizeLater {
		return Account{}, invalid("the account reports no size: set the most the pool may store in it")
	}
	raw, _ := json.Marshal(settings)
	sealed, err := s.seal(ctx, raw)
	if err != nil {
		return Account{}, err
	}
	now := time.Unix(0, s.now().UnixNano()).UTC()
	err = s.update(ctx, func(tx systemstore.Tx) error {
		return tx.CreateAccount(systemstore.Account{Name: name, Provider: provider, Domain: domain, Settings: sealed, Quota: quota,
			Created: now, Total: pr.Total, Used: pr.Used, Checked: now,
			DailyUpload: s.providers[provider].DailyUpload, DailyDownload: s.providers[provider].DailyDownload})
	})
	if errors.Is(err, systemstore.ErrExists) {
		return Account{}, s.unusedAccount(ctx, name, domain)
	}
	if err != nil {
		return Account{}, err
	}
	return s.Account(ctx, name)
}

func (s *Server) unusedAccount(ctx context.Context, name, domain string) error {
	var a systemstore.Account
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		a, err = tx.AccountNamedOrAt(name, domain)
		return err
	})
	switch {
	case errors.Is(err, systemstore.ErrNotFound):
		return nil
	case err != nil:
		return err
	case a.Name == name:
		return fmt.Errorf("%w: an account named %s exists", ErrConflict, name)
	}
	return fmt.Errorf("%w: this storage is already registered as %s", ErrConflict, a.Name)
}

type accountRow struct {
	Account
	settings []byte // sealed
}

func toAccountRow(r systemstore.Account) accountRow {
	a := accountRow{settings: r.Settings, Account: Account{
		Name: r.Name, Provider: r.Provider, Domain: r.Domain, Quota: r.Quota, InPool: r.InPool, Draining: r.Draining,
		Created: r.Created, Total: r.Total, Used: r.Used, Error: r.Error,
		DailyUpload: r.DailyUpload, DailyDownload: r.DailyDownload, AutoRebalance: r.AutoRebalance,
	}}
	if !r.Checked.IsZero() {
		t := r.Checked
		a.Checked = &t
	}
	a.Free = free(a.Total, a.Used)
	a.NeedsSize = needsSize(a.Quota, a.Total)
	return a
}

// needsSize reports whether an account must be given a quota: it reports
// no size of its own (ADR-0014).
func needsSize(quota, total int64) bool { return quota <= 0 && total <= 0 }

// sized refuses accounts that report no size and have none set: the pool
// could not count their room.
func sized(rows []accountRow) error {
	for _, r := range rows {
		if r.NeedsSize {
			return invalid("%s reports no size: set the most the pool may store in it first", r.Name)
		}
	}
	return nil
}

// accountRows lists the registered accounts the filter selects, by name.
func (s *Server) accountRows(ctx context.Context, f systemstore.AccountFilter) ([]accountRow, error) {
	var out []accountRow
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Accounts(f)
		for _, r := range all {
			out = append(out, toAccountRow(r))
		}
		return err
	})
	return out, err
}

func (s *Server) settingsOf(ctx context.Context, a accountRow) (map[string]string, error) {
	raw, err := s.unseal(ctx, a.settings)
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("server: account %s settings: %w", a.Name, err)
	}
	return m, nil
}

// details picks the settings that are safe to show.
func (s *Server) details(ctx context.Context, a accountRow) map[string]string {
	p, ok := s.providers[a.Provider]
	if !ok {
		return nil
	}
	m, err := s.settingsOf(ctx, a)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, f := range p.Fields {
		if f.Kind != "secret" && m[f.Key] != "" {
			out[f.Key] = m[f.Key]
		}
	}
	return out
}

// Accounts lists every registered account. Pool members carry live numbers
// from Layer 1.
func (s *Server) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.accountRows(ctx, systemstore.AccountFilter{})
	if err != nil {
		return nil, err
	}
	live, bal := s.backendStatus(ctx)
	targets := map[string]redundancy.BalanceBackend{}
	for _, b := range bal.Backends {
		targets[b.Name] = b
	}
	today := observability.DayOf(s.now())
	out := make([]Account, len(rows))
	for i, r := range rows {
		a := r.Account
		a.Details = s.details(ctx, r)
		a.Today = s.metrics.Daily.Today(a.Name).Day(today)
		if b, ok := live[a.Name]; ok {
			a.Stored, a.Shards, a.Healthy, a.Full = b.Bytes, b.Shards, b.Healthy, b.Full
			if p := b.Problem; p != nil {
				a.Problem = &AccountProblem{Kind: p.Kind, Since: p.Since, Message: p.Message}
			}
			if b.ProviderTotal > 0 || b.ProviderUsed > 0 {
				a.Total, a.Used, a.Free = b.ProviderTotal, b.ProviderUsed, free(b.ProviderTotal, b.ProviderUsed)
				a.NeedsSize = needsSize(a.Quota, a.Total)
			}
			a.Reserve, a.DownloadRest = b.Reserve, b.DownloadResting
			if b.Rest != nil {
				a.Rest = &AccountRest{Until: b.Rest.Until, Reason: b.Rest.Reason}
			}
			a.Target, a.AutoTarget = targets[a.Name].Target, targets[a.Name].AutoTarget
		}
		out[i] = a
	}
	return out, nil
}

// Account returns one account.
func (s *Server) Account(ctx context.Context, name string) (Account, error) {
	all, err := s.Accounts(ctx)
	if err != nil {
		return Account{}, err
	}
	for _, a := range all {
		if a.Name == name {
			return a, nil
		}
	}
	return Account{}, fmt.Errorf("%w: account %s", ErrNotFound, name)
}

func (s *Server) accountRow(ctx context.Context, name string) (accountRow, error) {
	var r systemstore.Account
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		r, err = tx.Account(name)
		return err
	})
	return toAccountRow(r), err
}

// RefreshAccount reaches the account again and records its usage.
func (s *Server) RefreshAccount(ctx context.Context, name string) (Account, error) {
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return Account{}, err
	}
	settings, err := s.settingsOf(ctx, r)
	if err != nil {
		return Account{}, err
	}
	pr, perr := s.probe(ctx, backend.Config{Name: r.Name, Provider: r.Provider, Domain: r.Domain, Settings: settings})
	now := s.now()
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if perr != nil {
			return tx.RecordAccountError(name, now, perr.Error())
		}
		return tx.RecordAccountUsage(name, now, pr.Total, pr.Used)
	})
	if err != nil {
		return Account{}, err
	}
	// The pool sees a new size at once -- an owner who bought storage or
	// deleted files sees what rebalancing would add -- not at its next
	// usage refresh, up to five minutes on.
	if r.InPool && perr == nil {
		if st := s.store.current(); st != nil {
			if err := st.Redundancy.RefreshUsage(ctx); err != nil {
				s.log.Warn("refreshing the pool's view of its accounts", "err", err)
			}
		}
	}
	return s.Account(ctx, name)
}

// SetAccountQuota changes the most the pool may store in an account.
func (s *Server) SetAccountQuota(ctx context.Context, name string, quota int64) error {
	return s.UpdateAccount(ctx, name, AccountChange{Quota: &quota})
}

// AccountChange changes an account's pool settings; nil fields stay.
type AccountChange struct {
	// Quota is the most the pool may store in the account; 0 = as much as
	// it has free, for an account that reports its size.
	Quota *int64 `json:"quota,omitempty"`
	// DailyUpload and DailyDownload are the provider's daily transfer
	// limits; 0 = none (ADR-0037).
	DailyUpload   *int64 `json:"daily_upload,omitempty"`
	DailyDownload *int64 `json:"daily_download,omitempty"`
	// AutoRebalance lets automatic rebalancing move data to and from it.
	AutoRebalance *bool `json:"auto_rebalance,omitempty"`
}

// UpdateAccount changes an account's pool settings. A new quota reopens
// the pool; daily limits and automatic rebalancing apply at once. An
// account that reports no size keeps a quota.
func (s *Server) UpdateAccount(ctx context.Context, name string, c AccountChange) error {
	for _, v := range []*int64{c.Quota, c.DailyUpload, c.DailyDownload} {
		if v != nil && *v < 0 {
			return invalid("negative limit")
		}
	}
	if c.Quota != nil && *c.Quota == 0 {
		a, err := s.Account(ctx, name) // a pool member's live size
		if err != nil {
			return err
		}
		if a.Total <= 0 {
			return invalid("%s reports no size, so it needs the most the pool may store in it", name)
		}
	}
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	up, down := r.DailyUpload, r.DailyDownload
	if c.DailyUpload != nil {
		up = *c.DailyUpload
	}
	if c.DailyDownload != nil {
		down = *c.DailyDownload
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if c.Quota != nil {
			if err := tx.SetAccountQuota(name, *c.Quota); err != nil {
				return err
			}
		}
		if c.DailyUpload != nil || c.DailyDownload != nil {
			if err := tx.SetAccountDailyLimits(name, up, down); err != nil {
				return err
			}
		}
		if c.AutoRebalance != nil {
			return tx.SetAccountAutoRebalance(name, *c.AutoRebalance)
		}
		return nil
	})
	if err != nil || !r.InPool {
		return err
	}
	if c.Quota != nil && *c.Quota != r.Quota {
		return s.reload(ctx) // the new stack takes every setting from the records
	}
	if st := s.store.current(); st != nil {
		if err := st.Redundancy.SetLimits(name, redundancy.Limits{Upload: up, Download: down}); err != nil {
			return err
		}
		s.moves.kick("") // a move waiting for the limits may go on (ADR-0052)
		if c.AutoRebalance != nil {
			return st.Redundancy.SetAutoRebalance(name, *c.AutoRebalance)
		}
	}
	return nil
}

// DeleteAccount forgets an account that is not in the pool.
func (s *Server) DeleteAccount(ctx context.Context, name string) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	if r.InPool {
		return fmt.Errorf("%w: %s is in the pool; drain and remove it from the pool first", ErrConflict, name)
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.DeleteAccount(name); err != nil {
			return err
		}
		return tx.DeleteSetting(speedSetting + name)
	})
	if err != nil {
		return err
	}
	s.metrics.ForgetAccount(name)
	return nil
}

// ChangeCredentials gives an account new credentials for the same
// storage: an S3 account's new key, say (ADR-0042). Settings left out or
// empty keep their values. It is refused if the settings would name other
// storage -- another endpoint, bucket or folder -- or, for a pool member,
// if the account reached with them holds none of the pool's data.
func (s *Server) ChangeCredentials(ctx context.Context, name string, changed map[string]string) (Account, error) {
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return Account{}, err
	}
	p, ok := s.providers[r.Provider]
	if !ok {
		return Account{}, invalid("unknown provider %q", r.Provider)
	}
	if p.OAuth {
		return Account{}, invalid("%s accounts get new credentials by signing in again", p.Label)
	}
	settings, err := s.settingsOf(ctx, r)
	if err != nil {
		return Account{}, err
	}
	for k, v := range changed {
		if v != "" {
			settings[k] = v
		}
	}
	if _, err := s.providerFor(p.ID, settings); err != nil {
		return Account{}, err
	}
	domain, err := p.Domain(settings)
	if err != nil {
		return Account{}, err
	}
	if domain != r.Domain {
		return Account{}, invalid("these settings name other storage (%s, not %s): add it as a new account instead", domain, r.Domain)
	}
	return s.recredential(ctx, name, domain, settings)
}

// recredential stores new credentials for an account, once the account is
// reached with them: its usage is recorded and its error cleared. A pool
// member must hold the pool's data as reached with them, if the pool keeps
// any there, and the pool opens it again with them, which ends a refusal
// of the old ones at once (ADR-0042).
func (s *Server) recredential(ctx context.Context, name, domain string, settings map[string]string) (Account, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return Account{}, err
	}
	if r.Domain != domain {
		return Account{}, fmt.Errorf("%w: %s changed while its credentials were checked", ErrConflict, name)
	}
	bc := backend.Config{Name: r.Name, Provider: r.Provider, Domain: r.Domain, Settings: settings}
	pr, err := s.probe(ctx, bc)
	if err != nil {
		return Account{}, err
	}
	if r.InPool {
		if err := s.holdsPool(ctx, bc); err != nil {
			return Account{}, err
		}
	}
	raw, _ := json.Marshal(settings)
	sealed, err := s.seal(ctx, raw)
	if err != nil {
		return Account{}, err
	}
	now := s.now()
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if err := tx.SetAccountSettings(name, sealed); err != nil {
			return err
		}
		return tx.RecordAccountUsage(name, now, pr.Total, pr.Used)
	})
	if err != nil {
		return Account{}, err
	}
	if r.InPool {
		if err := s.reload(ctx); err != nil {
			return Account{}, err
		}
		s.alertsNow() // a refusal ended is told fixed now (ADR-0050)
	}
	return s.Account(ctx, name)
}

// errFound stops a listing at its first object.
var errFound = errors.New("found")

// holdsPool checks that a pool member, reached as bc says, holds some of
// the pool's data -- its superblock, a snapshot, a shard -- when the pool
// records shards on it. New credentials for the same storage can still see
// other data: another Google OAuth client's application folder, or an S3
// key confined to another folder.
func (s *Server) holdsPool(ctx context.Context, bc backend.Config) error {
	rec, ok, err := s.poolRecord(ctx)
	if err != nil || !ok {
		return err
	}
	live, _ := s.backendStatus(ctx)
	shards := live[bc.Name].Shards
	if shards == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	b, err := backend.Open(ctx, bc)
	if err != nil {
		return invalid("%v", err)
	}
	err = b.List(ctx, redundancy.PoolPrefix(rec.PoolID), func(backend.ObjectInfo) error { return errFound })
	switch {
	case errors.Is(err, errFound):
		return nil
	case err != nil:
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return invalid("reached with these credentials, %s holds none of the pool's data, though the pool keeps %d shards there: "+
		"they may belong to another Google OAuth client, or be confined to another folder", bc.Name, shards)
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ---- Google sign-in ------------------------------------------------------------

type googleClient struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

const googleSetting = "google.client"

func (s *Server) googleClient(ctx context.Context) (googleClient, bool, error) {
	sealed, ok, err := s.setting(ctx, googleSetting)
	if err != nil || !ok {
		return googleClient{}, false, err
	}
	raw, err := s.unseal(ctx, sealed)
	if err != nil {
		return googleClient{}, false, err
	}
	var c googleClient
	err = json.Unmarshal(raw, &c)
	return c, err == nil, err
}

// GoogleSettings is the Google OAuth client the node signs in with.
type GoogleSettings struct {
	ClientID    string `json:"client_id"`
	Configured  bool   `json:"configured"`
	RedirectURL string `json:"redirect_url"`
}

// Google reports the Google OAuth client, without its secret.
func (s *Server) Google(ctx context.Context) (GoogleSettings, error) {
	c, ok, err := s.googleClient(ctx)
	return GoogleSettings{ClientID: c.ID, Configured: ok, RedirectURL: s.googleRedirect()}, err
}

// SetGoogle stores the Google OAuth client (a "web application" client
// whose redirect URI is RedirectURL).
func (s *Server) SetGoogle(ctx context.Context, clientID, secret string) error {
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(secret) == "" {
		return invalid("both the client ID and the client secret are required")
	}
	raw, _ := json.Marshal(googleClient{ID: strings.TrimSpace(clientID), Secret: strings.TrimSpace(secret)})
	sealed, err := s.seal(ctx, raw)
	if err != nil {
		return err
	}
	return s.setSetting(ctx, googleSetting, sealed)
}

func (s *Server) googleRedirect() string {
	if s.cfg.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/api/oauth/google/callback"
}

func (s *Server) oauthConfig(c googleClient) *oauth2.Config {
	cfg := gdrive.OAuthConfig(c.ID, c.Secret, s.googleRedirect(), s.cfg.Google.TokenURL)
	if s.cfg.Google.AuthURL != "" {
		cfg.Endpoint.AuthURL = s.cfg.Google.AuthURL
	}
	return cfg
}

const oauthStateTTL = 15 * time.Minute

// StartGoogle begins adding a Google Drive account: it returns the Google
// sign-in address to send the administrator's browser to.
func (s *Server) StartGoogle(ctx context.Context, admin, name string, quota int64) (string, error) {
	if !accountName.MatchString(name) {
		return "", invalid("account names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	if quota < 0 {
		return "", invalid("negative quota")
	}
	if s.googleRedirect() == "" {
		return "", invalid("set the server's public URL (TD_PUBLIC_URL) before adding Google accounts")
	}
	c, ok, err := s.googleClient(ctx)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("configure the Google OAuth client in Settings first")
	}
	if err := s.unusedAccount(ctx, name, "\x00"); err != nil {
		return "", err
	}
	return s.startGoogle(ctx, admin, c, systemstore.OAuthState{Name: name, Quota: quota}, "")
}

// StartGoogleAgain begins signing a Google Drive account in again, for new
// credentials: Google revoked the old ones, or they expired (ADR-0042). It
// returns the Google sign-in address, which suggests the account's own
// Google address.
func (s *Server) StartGoogleAgain(ctx context.Context, admin, name string) (string, error) {
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return "", err
	}
	if r.Provider != gdrive.Provider {
		return "", invalid("%s is not a Google Drive account; change its credentials instead", name)
	}
	if s.googleRedirect() == "" {
		return "", invalid("set the server's public URL (TD_PUBLIC_URL) before signing in to Google")
	}
	c, ok, err := s.googleClient(ctx)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", invalid("configure the Google OAuth client in Settings first")
	}
	return s.startGoogle(ctx, admin, c, systemstore.OAuthState{Name: name, Again: true}, googleEmail(r.Domain))
}

// startGoogle records a sign-in in progress and returns the address of
// Google's sign-in for it, suggesting the Google address hint if not empty.
func (s *Server) startGoogle(ctx context.Context, admin string, c googleClient, st systemstore.OAuthState, hint string) (string, error) {
	raw := make([]byte, 24)
	rand.Read(raw)
	st.State = base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	st.Expires = now.Add(oauthStateTTL)
	err := s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(admin)
		if err != nil {
			return err
		}
		st.UserID = u.ID
		return tx.PutOAuthState(st, now)
	})
	if err != nil {
		return "", err
	}
	return gdrive.AuthCodeURL(s.oauthConfig(c), st.State, hint), nil
}

// googleDomain is the failure domain of the Google account with this
// address; googleEmail is the address a domain names.
func googleDomain(email string) string { return "google/" + strings.ToLower(email) }
func googleEmail(domain string) string { return strings.TrimPrefix(domain, "google/") }

// FinishGoogle completes the sign-in Google redirected back with: it
// registers the account, or, signing an account in again, gives it the new
// credentials, again true.
func (s *Server) FinishGoogle(ctx context.Context, admin, state, code string) (Account, bool, error) {
	var st systemstore.OAuthState
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		st, err = tx.TakeOAuthState(state)
		return err
	})
	if errors.Is(err, systemstore.ErrNotFound) {
		return Account{}, false, invalid("this sign-in link is unknown or was already used; start again")
	}
	if err != nil {
		return Account{}, false, err
	}
	name, quota := st.Name, st.Quota
	if st.Owner != admin {
		return Account{}, st.Again, fmt.Errorf("%w: the sign-in was started by another user", ErrDenied)
	}
	if s.now().After(st.Expires) {
		return Account{}, st.Again, invalid("the sign-in took too long; start again")
	}
	c, ok, err := s.googleClient(ctx)
	if err != nil || !ok {
		return Account{}, st.Again, invalid("the Google OAuth client is not configured")
	}
	refresh, email, err := gdrive.Exchange(ctx, s.oauthConfig(c), code, s.cfg.Google.APIBase)
	if err != nil {
		return Account{}, st.Again, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	settings := map[string]string{"client_id": c.ID, "client_secret": c.Secret, "refresh_token": refresh}
	if s.cfg.Google.APIBase != "" {
		settings["api_base"] = s.cfg.Google.APIBase
	}
	if s.cfg.Google.TokenURL != "" {
		settings["token_url"] = s.cfg.Google.TokenURL
	}
	if st.Again {
		r, err := s.accountRow(ctx, name)
		if err != nil {
			return Account{}, true, err
		}
		if googleDomain(email) != r.Domain {
			return Account{}, true, invalid("you signed in to Google as %s, but %s is the Drive of %s: sign in again as %s",
				strings.ToLower(email), name, googleEmail(r.Domain), googleEmail(r.Domain))
		}
		a, err := s.recredential(ctx, name, r.Domain, settings)
		return a, true, err
	}
	// An account Google reports no limit for is added all the same -- the
	// sign-in is done -- and the web app asks for its size next.
	a, err := s.register(ctx, name, gdrive.Provider, googleDomain(email), settings, quota, true)
	return a, false, err
}
