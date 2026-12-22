package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Buckets made over S3 (ADR-0072), by users with keys of their own, with
// the AWS CLI and rclone; and what a web page in a browser asks of one.

// BucketPlace is where buckets made over S3 go; with no volume, none can
// be made.
type BucketPlace struct {
	Volume string `json:"volume"`
	Folder string `json:"folder"`
}

// BucketPlace reads the setting.
func (b *Bench) BucketPlace(ctx context.Context) (BucketPlace, error) {
	var p BucketPlace
	err := b.API(ctx, "GET", "/api/settings/buckets", nil, &p)
	return p, err
}

// SetBucketPlace changes it, as Settings, S3 buckets does.
func (b *Bench) SetBucketPlace(ctx context.Context, p BucketPlace) error {
	return b.API(ctx, "PUT", "/api/settings/buckets", p, nil)
}

// LetMakeBuckets lets a user make buckets over S3, or no longer.
func (b *Bench) LetMakeBuckets(ctx context.Context, user string, on bool) error {
	return b.API(ctx, "PATCH", "/api/users/"+url.PathEscape(user), map[string]bool{"buckets": on}, nil)
}

// S3User adds a user with an S3 key, and removes them when the scenario
// ends. The bench returned has their password and key as its share
// user's: its AWS, S3RcloneRun and WebDAV calls are theirs, and its Redact
// takes their secrets out. Its API calls are still the administrator's.
func (b *Bench) S3User(t *testing.T, name string) (*Bench, error) {
	ctx := context.Background()
	u := *b
	u.Creds.User, u.Creds.Password, u.Creds.SMBPassword, u.Creds.Share = name, secret(), "", ""
	if err := b.API(ctx, "POST", "/api/users", map[string]string{"name": name, "password": u.Creds.Password}, nil); err != nil {
		return nil, err
	}
	t.Cleanup(func() { b.API(context.Background(), "DELETE", "/api/users/"+url.PathEscape(name), nil, nil) })
	var key struct {
		AccessKey string `json:"access_key"`
		Secret    string `json:"secret"`
	}
	if err := b.API(ctx, "POST", "/api/users/"+url.PathEscape(name)+"/s3-keys", map[string]string{"name": "e2e"}, &key); err != nil {
		return nil, err
	}
	u.Creds.S3AccessKey, u.Creds.S3SecretKey = key.AccessKey, key.Secret
	return &u, nil
}

// NewSMBPassword makes the user of S3User an SMB password.
func (b *Bench) NewSMBPassword(ctx context.Context) error {
	var smb struct {
		Password string `json:"password"`
	}
	err := b.API(ctx, "POST", "/api/users/"+url.PathEscape(b.Creds.User)+"/smb-password", nil, &smb)
	b.Creds.SMBPassword = smb.Password
	return err
}

// OnShare is the bench as its user's clients see another share.
func (b *Bench) OnShare(name string) *Bench {
	c := *b
	c.Creds.Share = name
	return &c
}

// AWS runs the AWS CLI with the share user's key, path-style.
func (b *Bench) AWS(ctx context.Context, t *testing.T, args ...string) (string, error) {
	config := private(t, "aws-config", "[default]\nregion = us-east-1\ns3 =\n    addressing_style = path\n")
	env := []string{"AWS_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "AWS_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey,
		"AWS_CONFIG_FILE=" + config, "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_EC2_METADATA_DISABLED=true", "AWS_PAGER="}
	return b.Run(ctx, env, "aws", append([]string{"--endpoint-url", b.Creds.S3Endpoint}, args...)...)
}

// AWSJSON runs one of the AWS CLI's s3api commands and decodes its answer
// into out.
func (b *Bench) AWSJSON(ctx context.Context, t *testing.T, out any, args ...string) error {
	got, err := b.AWS(ctx, t, append([]string{"--output", "json", "s3api"}, args...)...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(got) == "" { // an answer with nothing in it
		return nil
	}
	if err := json.Unmarshal([]byte(got), out); err != nil {
		return fmt.Errorf("aws s3api %s: %w: %s", args[0], err, b.Redact(got))
	}
	return nil
}

// Buckets lists the user's buckets, as `aws s3 ls` does.
func (b *Bench) Buckets(ctx context.Context, t *testing.T) ([]string, error) {
	var l struct {
		Buckets []struct{ Name string }
	}
	if err := b.AWSJSON(ctx, t, &l, "list-buckets"); err != nil {
		return nil, err
	}
	names := make([]string, len(l.Buckets))
	for i, x := range l.Buckets {
		names[i] = x.Name
	}
	return names, nil
}

// awsError is how the AWS CLI says an S3 error.
var awsError = regexp.MustCompile(`An error occurred \((\w+)\) when calling`)

// S3Code is the S3 error a call of AWS ended with, such as AccessDenied:
// "" without an error, and the whole error if it was another.
func S3Code(err error) string {
	if err == nil {
		return ""
	}
	if m := awsError.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}
	return err.Error()
}

// s3RcloneEnv configures rclone's S3 backend, as the remote "td".
func (b *Bench) s3RcloneEnv() []string {
	return []string{"RCLONE_CONFIG_TD_TYPE=s3", "RCLONE_CONFIG_TD_PROVIDER=Other",
		"RCLONE_CONFIG_TD_ENDPOINT=" + b.Creds.S3Endpoint, "RCLONE_CONFIG_TD_REGION=us-east-1", "RCLONE_CONFIG_TD_FORCE_PATH_STYLE=true",
		"RCLONE_CONFIG_TD_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "RCLONE_CONFIG_TD_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey}
}

// S3RcloneRun runs an rclone command over S3 with the share user's key:
// "td:logs" is the bucket logs.
func (b *Bench) S3RcloneRun(ctx context.Context, args ...string) (string, error) {
	return b.Run(ctx, append(b.s3RcloneEnv(), "RCLONE_CONFIG=/dev/null"), "rclone", append(args, "-q", "--retries", "1")...)
}

// BucketShare is a share as the Shares page lists it: who made it over
// S3, if anyone did.
type BucketShare struct {
	Name   string `json:"name"`
	Volume string `json:"volume"`
	Path   string `json:"path"`
	Maker  string `json:"maker"`
	Access []struct {
		User     string `json:"user"`
		Writable bool   `json:"writable"`
	} `json:"access"`
	LifecycleRules int  `json:"lifecycle_rules"`
	Policy         bool `json:"policy"`
	Public         bool `json:"public"`
}

// BucketShare finds a share by name; ok is false if there is none.
func (b *Bench) BucketShare(ctx context.Context, name string) (sh BucketShare, ok bool, err error) {
	var all []BucketShare
	if err := b.API(ctx, "GET", "/api/shares", nil, &all); err != nil {
		return sh, false, err
	}
	for _, s := range all {
		if s.Name == name {
			return s, true, nil
		}
	}
	return sh, false, nil
}

// Page is a web page's request to the S3 endpoint, as its browser makes
// it: with the page's Origin, and no key.
type Page struct {
	Origin string
	b      *Bench
}

// Page is a page of an origin, such as https://app.example.
func (b *Bench) Page(origin string) Page { return Page{Origin: origin, b: b} }

// Preflight asks, as a browser does before it sends a page's request,
// whether the page may send a method with some headers to a key.
func (p Page) Preflight(ctx context.Context, bucket, key, method string, headers ...string) (int, http.Header, error) {
	u := strings.TrimRight(p.b.Creds.S3Endpoint, "/") + "/" + url.PathEscape(bucket) + "/" + url.PathEscape(key)
	h := http.Header{"Access-Control-Request-Method": {method}}
	if len(headers) > 0 {
		h.Set("Access-Control-Request-Headers", strings.Join(headers, ","))
	}
	status, hdr, _, err := p.send(ctx, http.MethodOptions, u, h)
	return status, hdr, err
}

// Get reads an address, such as a presigned one.
func (p Page) Get(ctx context.Context, u string) (int, http.Header, []byte, error) {
	return p.send(ctx, http.MethodGet, strings.TrimSpace(u), http.Header{})
}

func (p Page) send(ctx context.Context, method, u string, h http.Header) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header = h
	req.Header.Set("Origin", p.Origin)
	resp, err := (&http.Client{Transport: p.b.api.Transport, Timeout: time.Minute}).Do(req) // no cookies
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, body, err
}

// SetPublicBuckets lets bucket policies open their buckets to anyone, or
// no longer, as Settings, S3 buckets does.
func (b *Bench) SetPublicBuckets(ctx context.Context, on bool) error {
	return b.API(ctx, "PUT", "/api/settings/public-buckets", map[string]bool{"on": on}, nil)
}

// S3Unsigned sends an S3 request with no key, as anyone who reaches the
// port can: p is a bucket and key, with a query if any. hdr is headers and
// their values, in pairs.
func (b *Bench) S3Unsigned(ctx context.Context, method, p string, body []byte, hdr ...string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(b.Creds.S3Endpoint, "/")+"/"+p, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := (&http.Client{Transport: b.api.Transport, Timeout: time.Minute}).Do(req) // no cookies
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	return resp.StatusCode, got, err
}

// LocalFile writes a file for a client to send, and returns its path.
func (r *Run) LocalFile(name string, data []byte) string {
	return private(r.T, filepath.Base(name), string(data))
}
