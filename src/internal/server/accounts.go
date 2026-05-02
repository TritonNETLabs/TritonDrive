package server

import (
	"context"
	"crypto/rand"
	"database/sql"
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
}

func builtinProviders() map[string]Provider {
	return map[string]Provider{
		gdrive.Provider: {
			ID: gdrive.Provider, Label: "Google Drive", OAuth: true,
			Description: "Sign in with Google. TritonDrive keeps its encrypted data in the account's hidden application folder and cannot see your own files.",
		},
		"s3": {
			ID: "s3", Label: "S3-compatible storage",
			Description: "Amazon S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO and other S3-compatible services.",
			Fields: []Field{
				{Key: "endpoint", Label: "Endpoint", Kind: "text", Required: true, Placeholder: "s3.amazonaws.com",
					Help: "Host name of the S3 API, such as s3.eu-west-1.amazonaws.com or <account>.r2.cloudflarestorage.com."},
				{Key: "region", Label: "Region", Kind: "text", Placeholder: "us-east-1"},
				{Key: "bucket", Label: "Bucket", Kind: "text", Required: true},
				{Key: "access_key", Label: "Access key ID", Kind: "text", Required: true},
				{Key: "secret_key", Label: "Secret access key", Kind: "secret", Required: true},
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
			ID: "folder", Label: "Local or mounted folder",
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
	// Quota is the most the pool may store in the account; 0 = no limit.
	Quota    int64 `json:"quota"`
	InPool   bool  `json:"in_pool"`
	Draining bool  `json:"draining"`
	// Total and Used are the provider's report; Total 0 means it reports
	// no limit. Free is what is left, -1 when unknown.
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
	Free  int64 `json:"free"`
	// Checked is when the account was last reached; Error why it failed.
	Checked *time.Time `json:"checked,omitempty"`
	Error   string     `json:"error,omitempty"`
	Created time.Time  `json:"created"`
	// Details are its non-secret settings, for display.
	Details map[string]string `json:"details,omitempty"`
	// For pool members: what the pool stores there, and whether it is
	// currently reachable.
	Stored  int64 `json:"stored"`
	Shards  int64 `json:"shards"`
	Healthy bool  `json:"healthy"`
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
	domain, err := p.Domain(settings)
	if err != nil {
		return Account{}, err
	}
	return s.register(ctx, req.Name, p.ID, domain, settings, req.Quota)
}

func (s *Server) register(ctx context.Context, name, provider, domain string, settings map[string]string, quota int64) (Account, error) {
	if err := s.unusedAccount(ctx, name, domain); err != nil {
		return Account{}, err
	}
	pr, err := s.probe(ctx, backend.Config{Name: name, Provider: provider, Domain: domain, Settings: settings})
	if err != nil {
		return Account{}, err
	}
	raw, _ := json.Marshal(settings)
	sealed, err := s.seal(ctx, raw)
	if err != nil {
		return Account{}, err
	}
	now := s.now().UnixNano()
	_, err = s.db.ExecContext(ctx, `INSERT INTO accounts (name, provider, domain, settings, quota, created, total, used, checked) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		name, provider, domain, sealed, quota, now, pr.Total, pr.Used, now)
	if isUnique(err) {
		return Account{}, s.unusedAccount(ctx, name, domain)
	}
	if err != nil {
		return Account{}, err
	}
	return s.Account(ctx, name)
}

func (s *Server) unusedAccount(ctx context.Context, name, domain string) error {
	var n string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM accounts WHERE name = ? OR domain = ?`, name, domain).Scan(&n)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	case n == name:
		return fmt.Errorf("%w: an account named %s exists", ErrConflict, name)
	}
	return fmt.Errorf("%w: this storage is already registered as %s", ErrConflict, n)
}

type accountRow struct {
	Account
	settings []byte // sealed
}

const accountCols = `name, provider, domain, settings, quota, in_pool, draining, created, total, used, checked, error`

func scanAccount(row interface{ Scan(...any) error }) (accountRow, error) {
	var a accountRow
	var created, checked int64
	err := row.Scan(&a.Name, &a.Provider, &a.Domain, &a.settings, &a.Quota, &a.InPool, &a.Draining, &created, &a.Total, &a.Used, &checked, &a.Error)
	a.Created = time.Unix(0, created).UTC()
	if checked > 0 {
		t := time.Unix(0, checked).UTC()
		a.Checked = &t
	}
	a.Free = free(a.Total, a.Used)
	return a, err
}

func (s *Server) accountRows(ctx context.Context, where string, args ...any) ([]accountRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+accountCols+` FROM accounts `+where+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []accountRow
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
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
	rows, err := s.accountRows(ctx, "")
	if err != nil {
		return nil, err
	}
	live := s.backendStatus(ctx)
	out := make([]Account, len(rows))
	for i, r := range rows {
		a := r.Account
		a.Details = s.details(ctx, r)
		if b, ok := live[a.Name]; ok {
			a.Stored, a.Shards, a.Healthy = b.Bytes, b.Shards, b.Healthy
			if b.ProviderTotal > 0 || b.ProviderUsed > 0 {
				a.Total, a.Used, a.Free = b.ProviderTotal, b.ProviderUsed, free(b.ProviderTotal, b.ProviderUsed)
			}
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
	rows, err := s.accountRows(ctx, "WHERE name = ?", name)
	if err != nil {
		return accountRow{}, err
	}
	if len(rows) == 0 {
		return accountRow{}, fmt.Errorf("%w: account %s", ErrNotFound, name)
	}
	return rows[0], nil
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
	now := s.now().UnixNano()
	if perr != nil {
		_, err = s.db.ExecContext(ctx, `UPDATE accounts SET checked = ?, error = ? WHERE name = ?`, now, perr.Error(), name)
	} else {
		_, err = s.db.ExecContext(ctx, `UPDATE accounts SET checked = ?, error = '', total = ?, used = ? WHERE name = ?`, now, pr.Total, pr.Used, name)
	}
	if err != nil {
		return Account{}, err
	}
	return s.Account(ctx, name)
}

// SetAccountQuota changes the most the pool may store in an account.
func (s *Server) SetAccountQuota(ctx context.Context, name string, quota int64) error {
	if quota < 0 {
		return invalid("negative quota")
	}
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	r, err := s.accountRow(ctx, name)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE accounts SET quota = ? WHERE name = ?`, quota, name); err != nil {
		return err
	}
	if r.InPool {
		return s.reload(ctx)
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
	_, err = s.db.ExecContext(ctx, `DELETE FROM accounts WHERE name = ?`, name)
	return err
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
	raw := make([]byte, 24)
	rand.Read(raw)
	state := base64.RawURLEncoding.EncodeToString(raw)
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM oauth_states WHERE expires < ?`, now.UnixNano()); err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO oauth_states (state, user_id, name, quota, expires) SELECT ?, id, ?, ?, ? FROM users WHERE name = ?`,
		state, name, quota, now.Add(oauthStateTTL).UnixNano(), admin)
	if err != nil {
		return "", err
	}
	return gdrive.AuthCodeURL(s.oauthConfig(c), state), nil
}

// FinishGoogle completes the sign-in Google redirected back with, and
// registers the account.
func (s *Server) FinishGoogle(ctx context.Context, admin, state, code string) (Account, error) {
	var name, owner string
	var quota, expires int64
	err := s.db.QueryRowContext(ctx, `SELECT o.name, o.quota, o.expires, u.name FROM oauth_states o JOIN users u ON u.id = o.user_id WHERE o.state = ?`,
		state).Scan(&name, &quota, &expires, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, invalid("this sign-in link is unknown or was already used; start again")
	}
	if err != nil {
		return Account{}, err
	}
	s.db.ExecContext(ctx, `DELETE FROM oauth_states WHERE state = ?`, state)
	if owner != admin {
		return Account{}, fmt.Errorf("%w: the sign-in was started by another user", ErrDenied)
	}
	if expires < s.now().UnixNano() {
		return Account{}, invalid("the sign-in took too long; start again")
	}
	c, ok, err := s.googleClient(ctx)
	if err != nil || !ok {
		return Account{}, invalid("the Google OAuth client is not configured")
	}
	refresh, email, err := gdrive.Exchange(ctx, s.oauthConfig(c), code, s.cfg.Google.APIBase)
	if err != nil {
		return Account{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	settings := map[string]string{"client_id": c.ID, "client_secret": c.Secret, "refresh_token": refresh}
	if s.cfg.Google.APIBase != "" {
		settings["api_base"] = s.cfg.Google.APIBase
	}
	if s.cfg.Google.TokenURL != "" {
		settings["token_url"] = s.cfg.Google.TokenURL
	}
	return s.register(ctx, name, gdrive.Provider, "google/"+strings.ToLower(email), settings, quota)
}
