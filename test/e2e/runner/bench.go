// Package runner drives the end-to-end bench from the client container: it
// sets TritonDrive up through its admin API, as an administrator would,
// runs real clients against it, checks every byte read back, and writes
// the run's report. It knows TritonDrive only from outside: its API, its
// shares and its ports.
package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Bench is a running bench, as the scenarios use it.
type Bench struct {
	// URL is TritonDrive's web address; Host its host name on the bench
	// network.
	URL, Host string
	// Cloudsim is cloudsim's control API.
	Cloudsim string
	// Subnet is the bench network, which NFS clients come from.
	Subnet string
	// Report is this run's report directory.
	Report string
	// MetricsToken reads TritonDrive's /metrics; run.sh makes one a run.
	MetricsToken string
	// ServiceToken is a service account's (ADR-0046), on a bench from
	// ServiceVolume: kept in memory only.
	ServiceToken string
	// Project is the bench's compose project, whose containers the runner
	// may stop and start.
	Project string
	// Scale shrinks or grows the speed scenarios' files and counts: 1 is
	// as PLAN.md has them, 0.05 a quick run.
	Scale float64

	// Creds are the run's accounts and secrets, made at bootstrap and kept
	// only in the report directory.
	Creds Creds

	Results *Results
	api     *http.Client
	docker  *docker
}

// Creds are what the bench made in TritonDrive: an administrator, a share
// user with an SMB password and an S3 key, and the share.
type Creds struct {
	Admin         string `json:"admin"`
	AdminPassword string `json:"admin_password"`
	User          string `json:"user"`
	Password      string `json:"password"`
	SMBPassword   string `json:"smb_password"`
	S3AccessKey   string `json:"s3_access_key"`
	S3SecretKey   string `json:"s3_secret_key"`
	S3Endpoint    string `json:"s3_endpoint"`
	Volume        string `json:"volume"`
	Share         string `json:"share"`
	// Folder is the share's folder in the volume.
	Folder string `json:"folder"`
	// Crossed is a second share, of the folder of its name, set up as an
	// administrator sets up one edited over several protocols at once: SMB
	// clients cache nothing of it (ADR-0028).
	Crossed string `json:"crossed_share"`
}

// Crossed is the bench as its clients see the crossed share: clients made
// from it use that share.
func (b *Bench) Crossed() *Bench {
	c := *b
	c.Creds.Share, c.Creds.Folder = b.Creds.Crossed, "/"+b.Creds.Crossed
	return &c
}

// Open finds the bench from the environment the compose file sets.
func Open() (*Bench, error) {
	get := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	b := &Bench{
		URL:          strings.TrimRight(get("E2E_TRITOND", "http://tritond:8080"), "/"),
		Cloudsim:     strings.TrimRight(get("E2E_CLOUDSIM", "http://cloudsim:9101"), "/"),
		Subnet:       get("E2E_SUBNET", "172.30.231.0/24"),
		Report:       get("E2E_REPORT", "reports/latest"),
		MetricsToken: os.Getenv("E2E_METRICS_TOKEN"),
		Project:      get("E2E_PROJECT", "tritondrive-e2e"),
		Results:      &Results{Started: time.Now().UTC(), Commit: os.Getenv("E2E_COMMIT"), dir: get("E2E_REPORT", "reports/latest")},
	}
	scale, err := strconv.ParseFloat(get("E2E_SCALE", "1"), 64)
	if err != nil || scale <= 0 {
		return nil, fmt.Errorf("E2E_SCALE %q: a number above 0, such as 0.05", os.Getenv("E2E_SCALE"))
	}
	b.Scale = scale
	b.Results.Scale = scale
	switch d := get("E2E_NFS_DELEGATIONS", "on"); d {
	case "on":
	case "off":
		b.Results.NFSDelegations = d
	default:
		return nil, fmt.Errorf("E2E_NFS_DELEGATIONS %q: on or off", d)
	}
	b.Results.Machine = machine()
	u, err := url.Parse(b.URL)
	if err != nil {
		return nil, err
	}
	b.Host = u.Hostname()
	jar, _ := cookiejar.New(nil)
	b.api = &http.Client{Jar: jar, Timeout: 5 * time.Minute}
	return b, os.MkdirAll(b.Report, 0o755)
}

// secret makes a password for this run.
func secret() string {
	b := make([]byte, 18)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// APIError is TritonDrive's answer to a call that failed.
type APIError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: %d: %s", e.Method, e.Path, e.Status, strings.TrimSpace(e.Body))
}

// API calls TritonDrive's API as the signed-in administrator, with a JSON
// body if body is set, decoding a JSON reply into out if it is set.
func (b *Bench) API(ctx context.Context, method, path string, body, out any) error {
	return call(ctx, b.api, b.URL, method, path, body, out, true)
}

func call(ctx context.Context, c *http.Client, base, method, path string, body, out any, csrf bool) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rd)
	if err != nil {
		return err
	}
	if csrf {
		req.Header.Set("X-TritonDrive", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return &APIError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// CloudAccount is a simulated account, as cloudsim's control API reports it.
type CloudAccount struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Endpoint  string `json:"endpoint"`
	Region    string `json:"region"`
	Bucket    string `json:"bucket"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
	Email     string `json:"email"`
	Path      string `json:"path"`
	// Spare accounts are registered but left out of the pool.
	Spare bool `json:"spare"`
	// Size is the most TritonDrive may store in the account, given when it
	// is added; 0 for all the account has free.
	Size int64 `json:"size,string,omitempty"`
	// Conditions are cloudsim's: durations as "40ms", sizes in bytes,
	// rates from 0 to 1.
	Conditions map[string]any `json:"conditions"`
	Revoked    bool           `json:"revoked"`
	Outage     *struct {
		Until time.Time `json:"until"`
		Mode  string    `json:"mode"`
	} `json:"outage"`
	Stored  int64 `json:"stored"`
	Objects int   `json:"objects"`
	// Bin is what a OneDrive account's recycle bin holds.
	Bin int64 `json:"bin"`
	// RefreshIssued is when a OneDrive account's newest refresh token was
	// issued: Microsoft gives a new one at every refresh.
	RefreshIssued time.Time `json:"refresh_issued"`
	Counters      struct {
		Requests int64            `json:"requests"`
		Deletes  int64            `json:"deletes"` // among the requests
		BytesIn  int64            `json:"bytes_in"`
		BytesOut int64            `json:"bytes_out"`
		Faults   map[string]int64 `json:"faults"`
	} `json:"counters"`
}

// CloudAccounts lists cloudsim's accounts.
func (b *Bench) CloudAccounts(ctx context.Context) ([]CloudAccount, error) {
	var out []CloudAccount
	err := call(ctx, http.DefaultClient, b.Cloudsim, "GET", "/accounts", nil, &out, false)
	return out, err
}

// SetConditions changes the conditions given, such as {"latency": "50ms",
// "errors": 0.02}, for a target: an account, a kind (s3, drive, disk) or
// all.
func (b *Bench) SetConditions(ctx context.Context, target string, conditions map[string]any) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "PATCH", "/accounts/"+target+"/conditions", conditions, nil, false)
}

// ReplaceConditions sets a target's conditions to exactly these.
func (b *Bench) ReplaceConditions(ctx context.Context, target string, conditions map[string]any) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "PUT", "/accounts/"+target+"/conditions", conditions, nil, false)
}

// ClearConditions puts a target's conditions back to the topology's.
func (b *Bench) ClearConditions(ctx context.Context, target string) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "DELETE", "/accounts/"+target+"/conditions", nil, nil, false)
}

// googleClient is the OAuth client cloudsim's Google accepts.
type googleClient struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// signInDrive adds a Drive account as an administrator does in a browser:
// TritonDrive sends the browser to Google's sign-in -- cloudsim, answering
// for accounts.google.com -- which sends it back to TritonDrive with a
// code TritonDrive exchanges for the account's tokens.
func (b *Bench) signInDrive(ctx context.Context, a CloudAccount) error {
	var start struct {
		URL string `json:"url"`
	}
	if err := b.API(ctx, "POST", "/api/accounts/google", map[string]any{"name": a.Name, "quota": a.Size}, &start); err != nil {
		return err
	}
	outcome, err := b.oauthSignIn(ctx, "Google", start.URL, a.Email)
	if err != nil {
		return err
	}
	if outcome.Get("added") != a.Name {
		return fmt.Errorf("the sign-in did not add the account: %s", outcome.Get("error"))
	}
	return nil
}

// MicrosoftApp is the app cloudsim's Microsoft accepts, and when its secret
// expires.
type MicrosoftApp struct {
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret"`
	SecretExpires time.Time `json:"secret_expires"`
}

// setMicrosoftApp gives TritonDrive the Microsoft app, as an administrator
// does in Settings.
func (b *Bench) setMicrosoftApp(ctx context.Context, app MicrosoftApp) error {
	return b.API(ctx, "PUT", "/api/settings/microsoft",
		map[string]any{"client_id": app.ClientID, "client_secret": app.ClientSecret, "expires": app.SecretExpires}, nil)
}

// NewMicrosoftSecret ends the Microsoft app's client secret at Microsoft,
// as when it expires, and returns the app with the new one its
// administrator adds in Microsoft Entra. TritonDrive still has the old one
// until SetMicrosoftApp.
func (b *Bench) NewMicrosoftSecret(ctx context.Context) (MicrosoftApp, error) {
	var app MicrosoftApp
	err := call(ctx, http.DefaultClient, b.Cloudsim, "POST", "/microsoft/secret", nil, &app, false)
	return app, err
}

// SetMicrosoftApp gives TritonDrive the Microsoft app's new secret, as an
// administrator does in Settings, under OneDrive sign-in.
func (b *Bench) SetMicrosoftApp(ctx context.Context, app MicrosoftApp) error {
	return b.setMicrosoftApp(ctx, app)
}

// LapseRefreshTokens makes a OneDrive account's refresh tokens issued
// before a time lapse at Microsoft, as they do 90 days after they are
// issued.
func (b *Bench) LapseRefreshTokens(ctx context.Context, name string, before time.Time) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "POST", "/accounts/"+name+"/lapse", map[string]time.Time{"before": before}, nil, false)
}

// signInOneDrive adds a OneDrive account as an administrator does in a
// browser, through Microsoft's sign-in -- cloudsim, answering for
// login.microsoftonline.com -- as signInDrive through Google's.
func (b *Bench) signInOneDrive(ctx context.Context, a CloudAccount) error {
	var start struct {
		URL string `json:"url"`
	}
	if err := b.API(ctx, "POST", "/api/accounts/microsoft", map[string]any{"name": a.Name, "quota": a.Size}, &start); err != nil {
		return err
	}
	outcome, err := b.oauthSignIn(ctx, "Microsoft", start.URL, a.Email)
	if err != nil {
		return err
	}
	if outcome.Get("added") != a.Name {
		return fmt.Errorf("the sign-in did not add the account: %s", outcome.Get("error"))
	}
	return nil
}

// SignInOneDriveAgain signs a OneDrive account in again, as
// SignInDriveAgain does a Drive account, as the Microsoft account
// TritonDrive suggests when as is "". It reports the address TritonDrive
// suggested.
func (b *Bench) SignInOneDriveAgain(ctx context.Context, name, as string) (string, error) {
	return b.signInAgain(ctx, "Microsoft", "/api/accounts/"+name+"/microsoft", name, as)
}

// SignInDriveAgain signs a Drive account in again, for new credentials, as
// an administrator does in a browser from the account's card (ADR-0042):
// as the Google account TritonDrive suggests, the account's own, when as
// is "", or as another. It reports the address TritonDrive suggested, and
// an error if the sign-in was refused.
func (b *Bench) SignInDriveAgain(ctx context.Context, name, as string) (string, error) {
	return b.signInAgain(ctx, "Google", "/api/accounts/"+name+"/google", name, as)
}

// signInAgain starts signing an account in again at path, and goes through
// who's sign-in as as, or as the address TritonDrive suggests.
func (b *Bench) signInAgain(ctx context.Context, who, path, name, as string) (string, error) {
	var start struct {
		URL string `json:"url"`
	}
	if err := b.API(ctx, "POST", path, nil, &start); err != nil {
		return "", err
	}
	u, err := url.Parse(start.URL)
	if err != nil {
		return "", fmt.Errorf("the sign-in address %q: %w", start.URL, err)
	}
	hint := u.Query().Get("login_hint")
	if as == "" {
		as = hint
	}
	outcome, err := b.oauthSignIn(ctx, who, start.URL, as)
	if err != nil {
		return hint, err
	}
	if outcome.Get("signed_in") != name {
		return hint, fmt.Errorf("TritonDrive refused the sign-in: %s", outcome.Get("error"))
	}
	return hint, nil
}

// oauthSignIn takes a browser through who's sign-in -- Google's or
// Microsoft's -- from its address, choosing the account email, and back to
// TritonDrive, and returns the outcome TritonDrive sends the browser on to
// its web app with.
func (b *Bench) oauthSignIn(ctx context.Context, who, signIn, email string) (url.Values, error) {
	u, err := url.Parse(signIn)
	if err != nil {
		return nil, fmt.Errorf("the sign-in address %q: %w", signIn, err)
	}
	q := u.Query()
	q.Set("login_hint", email) // cloudsim signs in as the account hinted at
	u.RawQuery = q.Encode()
	browser := &http.Client{Jar: b.api.Jar, Timeout: time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	visit := func(addr string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
		if err != nil {
			return "", err
		}
		resp, err := browser.Do(req)
		if err != nil {
			return "", err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode/100 != 3 {
			return "", fmt.Errorf("GET %s: %s: %s", req.URL.Host+req.URL.Path, resp.Status, strings.TrimSpace(string(body)))
		}
		return resp.Header.Get("Location"), nil
	}
	back, err := visit(u.String())
	if err != nil {
		return nil, fmt.Errorf("%s's sign-in: %w", who, err)
	}
	done, err := visit(back)
	if err != nil {
		return nil, fmt.Errorf("back at TritonDrive: %w", err)
	}
	// TritonDrive sends the browser on to its web app, the outcome in the
	// fragment: /#/accounts?added=name, ?signed_in=name or ?error=...
	_, frag, _ := strings.Cut(done, "#")
	_, query, _ := strings.Cut(frag, "?")
	outcome, _ := url.ParseQuery(query)
	return outcome, nil
}

// Bootstrap sets TritonDrive up as an administrator would, through its API:
// the administrator, every cloudsim account -- Drive and OneDrive accounts
// through Google's and Microsoft's sign-in -- a pool over all but the
// spare ones, a volume, a share user with an SMB password and an S3 key,
// and a share they may write, which NFS clients on the bench network may
// too. The credentials go to the report
// directory, nowhere else.
func (b *Bench) Bootstrap(ctx context.Context, profile string) error {
	c := Creds{Admin: "admin", AdminPassword: secret(), User: "bench", Password: secret(),
		Volume: "bench", Share: "bench", Folder: "/bench", Crossed: "crossed"}
	s3, err := b.fresh(ctx)
	if err != nil {
		return err
	}
	c.S3Endpoint = s3
	accounts, names, err := b.accountSteps(ctx)
	if err != nil {
		return err
	}
	steps := append([]setupStep{
		{what: "make the administrator", method: "POST", path: "/api/setup", body: map[string]string{"username": c.Admin, "password": c.AdminPassword}},
	}, accounts...)
	steps = append(steps, []setupStep{
		{what: "make the pool", method: "POST", path: "/api/pool", body: map[string]any{"name": "bench", "accounts": names}},
		{what: "make the volume", method: "POST", path: "/api/volumes", body: map[string]any{"name": c.Volume, "profile": profile}},
		{what: "make the share user", method: "POST", path: "/api/users", body: map[string]any{"name": c.User, "password": c.Password}},
		// SMB clients may cache the main share's files, as before new shares
		// let them cache nothing (ADR-0036): the SMB figures stay comparable.
		{what: "make the share", method: "POST", path: "/api/shares", body: map[string]any{"name": c.Share, "volume": c.Volume, "path": c.Folder, "smb_no_caching": false,
			"access":      []map[string]any{{"user": c.User, "writable": true}},
			"nfs_clients": []map[string]any{{"network": b.Subnet, "writable": true, "user": c.User}}}},
		{what: "make the crossed share", method: "POST", path: "/api/shares", body: map[string]any{"name": c.Crossed, "volume": c.Volume,
			"path": "/" + c.Crossed, "smb_no_caching": true,
			"access":      []map[string]any{{"user": c.User, "writable": true}},
			"nfs_clients": []map[string]any{{"network": b.Subnet, "writable": true, "user": c.User}}}},
	}...)
	if err := b.runSteps(ctx, steps); err != nil {
		return err
	}
	return b.shareKeys(ctx, c)
}

// setupStep is one thing an administrator does to set TritonDrive up: an
// API call, or something else (do).
type setupStep struct {
	what         string
	method, path string
	body, out    any
	do           func() error
}

// runSteps takes the steps in order, stopping at the first that fails.
func (b *Bench) runSteps(ctx context.Context, steps []setupStep) error {
	for _, s := range steps {
		err := error(nil)
		if s.do != nil {
			err = s.do()
		} else {
			err = b.API(ctx, s.method, s.path, s.body, s.out)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", s.what, err)
		}
	}
	return nil
}

// fresh waits for TritonDrive, which must need setting up, and returns its
// S3 endpoint.
func (b *Bench) fresh(ctx context.Context) (string, error) {
	var state struct {
		SetupNeeded bool   `json:"setup_needed"`
		S3          string `json:"s3"`
	}
	if err := b.waitFor(ctx, "TritonDrive", func() error { return b.API(ctx, "GET", "/api/state", nil, &state) }); err != nil {
		return "", err
	}
	if !state.SetupNeeded {
		return "", fmt.Errorf("TritonDrive is set up already: the bench needs a fresh one (run.sh starts one)")
	}
	return state.S3, nil
}

// shareKeys makes the share user's SMB password and an S3 key, and keeps
// the run's credentials in the report directory, nowhere else.
func (b *Bench) shareKeys(ctx context.Context, c Creds) error {
	var smb struct {
		Password string `json:"password"`
	}
	var key struct {
		AccessKey string `json:"access_key"`
		Secret    string `json:"secret"`
	}
	if err := b.runSteps(ctx, []setupStep{
		{what: "make the SMB password", method: "POST", path: "/api/users/" + c.User + "/smb-password", out: &smb},
		{what: "make the S3 key", method: "POST", path: "/api/users/" + c.User + "/s3-keys", body: map[string]string{"name": "bench"}, out: &key},
	}); err != nil {
		return err
	}
	c.SMBPassword, c.S3AccessKey, c.S3SecretKey = smb.Password, key.AccessKey, key.Secret
	b.Creds = c
	raw, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(filepath.Join(b.Report, "bench.json"), raw, 0o600)
}

// accountSteps register every cloudsim account as an administrator does --
// Drive accounts through Google's sign-in, OneDrive accounts through
// Microsoft's -- and name those the pool is made of: all but the spare
// ones.
func (b *Bench) accountSteps(ctx context.Context) ([]setupStep, []string, error) {
	var steps []setupStep
	clouds, err := b.CloudAccounts(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("cloudsim's accounts: %w", err)
	}
	var names []string
	google, microsoft := false, false
	for _, a := range clouds {
		req := map[string]any{"name": a.Name, "quota": a.Size}
		switch a.Kind {
		case "s3":
			req["provider"] = "s3"
			req["settings"] = map[string]string{"endpoint": a.Endpoint, "bucket": a.Bucket, "region": a.Region,
				"access_key": a.AccessKey, "secret_key": a.SecretKey, "path_style": "true"}
		case "disk":
			req["provider"] = "folder"
			req["settings"] = map[string]string{"path": a.Path}
		case "drive":
			if !google {
				var g googleClient
				if err := call(ctx, http.DefaultClient, b.Cloudsim, "GET", "/google", nil, &g, false); err != nil {
					return nil, nil, fmt.Errorf("cloudsim's Google client: %w", err)
				}
				steps = append(steps, setupStep{what: "set the Google client", method: "PUT", path: "/api/settings/google",
					body: map[string]string{"client_id": g.ClientID, "client_secret": g.ClientSecret}})
				google = true
			}
			steps = append(steps, setupStep{what: "sign in to " + a.Name, do: func() error { return b.signInDrive(ctx, a) }})
			if !a.Spare {
				names = append(names, a.Name)
			}
			continue
		case "onedrive":
			if !microsoft {
				var app MicrosoftApp
				if err := call(ctx, http.DefaultClient, b.Cloudsim, "GET", "/microsoft", nil, &app, false); err != nil {
					return nil, nil, fmt.Errorf("cloudsim's Microsoft app: %w", err)
				}
				steps = append(steps, setupStep{what: "set the Microsoft app", do: func() error { return b.setMicrosoftApp(ctx, app) }})
				microsoft = true
			}
			steps = append(steps, setupStep{what: "sign in to " + a.Name, do: func() error { return b.signInOneDrive(ctx, a) }})
			if !a.Spare {
				names = append(names, a.Name)
			}
			continue
		default:
			return nil, nil, fmt.Errorf("cloudsim account %s: kind %q", a.Name, a.Kind)
		}
		steps = append(steps, setupStep{what: "add account " + a.Name, method: "POST", path: "/api/accounts", body: req})
		if !a.Spare {
			names = append(names, a.Name)
		}
	}
	return steps, names, nil
}

// waitFor retries fn for a minute, for a service still starting.
func (b *Bench) waitFor(ctx context.Context, what string, fn func() error) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := fn()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer: %w", what, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
