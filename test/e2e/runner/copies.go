package runner

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Copies and thumbnails (ADR-0062): copies that share blocks in a volume,
// through the web app, WebDAV's COPY and S3's CopyObject; copies to
// another volume, in the background; and pictures' thumbnails.

// Copy copies a file or folder into a folder of the place, as the web
// app does, and says where the copy went: the name it kept, or a
// numbered one.
func (f *FileAPI) Copy(ctx context.Context, from, into string) (string, error) {
	var out struct {
		Path string `json:"path"`
	}
	err := f.call(ctx, "POST", "/copy", map[string]any{"from": from, "into": into}, &out)
	return out.Path, err
}

// CopyJob is a copy to another volume, running in the background.
type CopyJob struct {
	ID         string   `json:"id"`
	From       string   `json:"from"`
	Sources    []string `json:"sources"`
	To         string   `json:"to"`
	Into       string   `json:"into"`
	State      string   `json:"state"`
	Error      string   `json:"error"`
	Copied     []string `json:"copied"`
	Files      int64    `json:"files"`
	Bytes      int64    `json:"bytes"`
	TotalFiles int64    `json:"total_files"`
	TotalBytes int64    `json:"total_bytes"`
}

// CopyToVolume starts copying sources, paths of the place's volume, into
// a folder of another volume.
func (f *FileAPI) CopyToVolume(ctx context.Context, sources []string, volume, into string) (CopyJob, error) {
	var job CopyJob
	err := f.call(ctx, "POST", "/copy", map[string]any{"sources": sources, "volume": volume, "into": into}, &job)
	return job, err
}

// CopyDone waits for a copy to another volume to end, and returns it as
// it ended.
func (b *Bench) CopyDone(ctx context.Context, id string, within time.Duration) (CopyJob, error) {
	deadline := time.Now().Add(within)
	for {
		var jobs []CopyJob
		if err := b.API(ctx, "GET", "/api/copies", nil, &jobs); err != nil {
			return CopyJob{}, err
		}
		for _, j := range jobs {
			if j.ID == id && j.State != "running" {
				return j, nil
			}
		}
		if time.Now().After(deadline) {
			return CopyJob{}, fmt.Errorf("the copy %s still runs after %s", id, within)
		}
		select {
		case <-ctx.Done():
			return CopyJob{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Thumbnail is a file's thumbnail: a JPEG.
func (f *FileAPI) Thumbnail(ctx context.Context, p string) ([]byte, error) {
	return f.get(ctx, "/thumbnail?path="+url.QueryEscape(p))
}

// DAVCopy copies a file or folder of the share to another path of it with
// WebDAV's COPY, as the share's user, and says what the server answered.
func (b *Bench) DAVCopy(ctx context.Context, t *testing.T, from, to string) (string, error) {
	u, _ := url.Parse(b.URL)
	netrc := private(t, "netrc-copy", fmt.Sprintf("machine %s login %s password %s\n", u.Hostname(), b.Creds.User, b.Creds.Password))
	at := func(p string) string {
		parts := strings.Split(strings.Trim(p, "/"), "/")
		for i, s := range parts {
			parts[i] = url.PathEscape(s)
		}
		return b.URL + "/dav/" + url.PathEscape(b.Creds.Share) + "/" + strings.Join(parts, "/")
	}
	return b.Run(ctx, nil, "curl", "-sS", "--fail-with-body", "--netrc-file", netrc, "-o", "/dev/null", "-w", "%{http_code}",
		"-X", "COPY", "-H", "Destination: "+at(to), "-H", "Overwrite: F", at(from))
}

// S3Copy copies an object of the share's bucket to another key with S3's
// CopyObject, as the share's user, and returns the reply.
func (b *Bench) S3Copy(ctx context.Context, t *testing.T, from, to string) (string, error) {
	cfg := private(t, "s3-copy", fmt.Sprintf("user = %s\naws-sigv4 = \"aws:amz:us-east-1:s3\"\nheader = \"x-amz-content-sha256: UNSIGNED-PAYLOAD\"\n",
		quote(b.Creds.S3AccessKey+":"+b.Creds.S3SecretKey)))
	key := func(k string) string {
		parts := strings.Split(strings.Trim(k, "/"), "/")
		for i, s := range parts {
			parts[i] = url.PathEscape(s)
		}
		return strings.Join(parts, "/")
	}
	return b.Run(ctx, nil, "curl", "-sS", "--fail-with-body", "-K", cfg, "-X", "PUT", "--data-binary", "",
		"-H", "x-amz-copy-source: /"+b.Creds.Share+"/"+key(from),
		strings.TrimRight(b.Creds.S3Endpoint, "/")+"/"+b.Creds.Share+"/"+key(to))
}

// CloudBytesIn is how much every cloud account has taken in, all told.
func (b *Bench) CloudBytesIn(ctx context.Context) (int64, error) {
	clouds, err := b.CloudAccounts(ctx)
	if err != nil {
		return 0, err
	}
	var in int64
	for _, c := range clouds {
		in += c.Counters.BytesIn
	}
	return in, nil
}
