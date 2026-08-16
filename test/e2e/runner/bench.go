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

	// Creds are the run's accounts and secrets, made at bootstrap and kept
	// only in the report directory.
	Creds Creds

	Results *Results
	api     *http.Client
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
		URL:      strings.TrimRight(get("E2E_TRITOND", "http://tritond:8080"), "/"),
		Cloudsim: strings.TrimRight(get("E2E_CLOUDSIM", "http://cloudsim:9101"), "/"),
		Subnet:   get("E2E_SUBNET", "172.30.231.0/24"),
		Report:   get("E2E_REPORT", "reports/latest"),
		Results:  &Results{Started: time.Now().UTC()},
	}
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
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Endpoint   string `json:"endpoint"`
	Region     string `json:"region"`
	Bucket     string `json:"bucket"`
	AccessKey  string `json:"access_key"`
	SecretKey  string `json:"secret_key"`
	Path       string `json:"path"`
	Requests   int64  `json:"requests"`
	Conditions struct {
		Latency string `json:"latency"`
		Jitter  string `json:"jitter"`
	} `json:"conditions"`
}

// CloudAccounts lists cloudsim's accounts.
func (b *Bench) CloudAccounts(ctx context.Context) ([]CloudAccount, error) {
	var out []CloudAccount
	err := call(ctx, http.DefaultClient, b.Cloudsim, "GET", "/accounts", nil, &out, false)
	return out, err
}

// SetConditions sets every cloud account's conditions, such as
// {"latency": "50ms", "jitter": "10ms"}.
func (b *Bench) SetConditions(ctx context.Context, latency, jitter string) error {
	return call(ctx, http.DefaultClient, b.Cloudsim, "PUT", "/conditions", map[string]string{"latency": latency, "jitter": jitter}, nil, false)
}

// Bootstrap sets TritonDrive up as an administrator would, through its API:
// the administrator, every cloudsim account, a pool over all of them, a
// volume, a share user with an SMB password and an S3 key, and a share
// they may write, which NFS clients on the bench network may too. The
// credentials go to the report directory, nowhere else.
func (b *Bench) Bootstrap(ctx context.Context, profile string) error {
	c := Creds{Admin: "admin", AdminPassword: secret(), User: "bench", Password: secret(),
		Volume: "bench", Share: "bench", Folder: "/bench"}
	var state struct {
		SetupNeeded bool   `json:"setup_needed"`
		S3          string `json:"s3"`
	}
	if err := b.waitFor(ctx, "TritonDrive", func() error { return b.API(ctx, "GET", "/api/state", nil, &state) }); err != nil {
		return err
	}
	if !state.SetupNeeded {
		return fmt.Errorf("TritonDrive is set up already: the bench needs a fresh one (run.sh starts one)")
	}
	c.S3Endpoint = state.S3
	type step struct {
		what         string
		method, path string
		body, out    any
	}
	steps := []step{
		{"make the administrator", "POST", "/api/setup", map[string]string{"username": c.Admin, "password": c.AdminPassword}, nil},
	}
	clouds, err := b.CloudAccounts(ctx)
	if err != nil {
		return fmt.Errorf("cloudsim's accounts: %w", err)
	}
	var names []string
	for _, a := range clouds {
		req := map[string]any{"name": a.Name}
		switch a.Kind {
		case "s3":
			req["provider"] = "s3"
			req["settings"] = map[string]string{"endpoint": a.Endpoint, "bucket": a.Bucket, "region": a.Region,
				"access_key": a.AccessKey, "secret_key": a.SecretKey, "path_style": "true"}
		case "disk":
			req["provider"] = "folder"
			req["settings"] = map[string]string{"path": a.Path}
		default:
			return fmt.Errorf("cloudsim account %s: kind %q", a.Name, a.Kind)
		}
		steps = append(steps, step{"add account " + a.Name, "POST", "/api/accounts", req, nil})
		names = append(names, a.Name)
	}
	var smb struct {
		Password string `json:"password"`
	}
	var key struct {
		AccessKey string `json:"access_key"`
		Secret    string `json:"secret"`
	}
	steps = append(steps, []step{
		{"make the pool", "POST", "/api/pool", map[string]any{"name": "bench", "accounts": names}, nil},
		{"make the volume", "POST", "/api/volumes", map[string]any{"name": c.Volume, "profile": profile}, nil},
		{"make the share user", "POST", "/api/users", map[string]any{"name": c.User, "password": c.Password}, nil},
		{"make the share", "POST", "/api/shares", map[string]any{"name": c.Share, "volume": c.Volume, "path": c.Folder,
			"access":      []map[string]any{{"user": c.User, "writable": true}},
			"nfs_clients": []map[string]any{{"network": b.Subnet, "writable": true, "user": c.User}}}, nil},
		{"make the SMB password", "POST", "/api/users/" + c.User + "/smb-password", nil, &smb},
		{"make the S3 key", "POST", "/api/users/" + c.User + "/s3-keys", map[string]string{"name": "bench"}, &key},
	}...)
	for _, s := range steps {
		if err := b.API(ctx, s.method, s.path, s.body, s.out); err != nil {
			return fmt.Errorf("%s: %w", s.what, err)
		}
	}
	c.SMBPassword, c.S3AccessKey, c.S3SecretKey = smb.Password, key.AccessKey, key.Secret
	b.Creds = c
	raw, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(filepath.Join(b.Report, "bench.json"), raw, 0o600)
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
