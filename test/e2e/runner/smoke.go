package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Smoke is the smoke check for one client: it writes the smoke files with
// it, reads them back with it into a new folder, and checks every byte.
// Then it reads them through the web app's API too, so they are known to be
// in TritonDrive, not only in the client's cache. The outcome and the
// times go to the report.
func (b *Bench) Smoke(t *testing.T, c Client) {
	t.Helper()
	res := Result{Scenario: t.Name(), Group: "smoke", Protocol: c.Protocol, Client: c.Name}
	t.Cleanup(func() {
		res.Passed = !t.Failed()
		b.Results.Add(res)
	})
	fail := func(format string, args ...any) {
		t.Helper()
		msg := b.Redact(fmt.Sprintf(format, args...))
		res.Error = msg
		t.Fatal(msg)
	}
	ctx := context.Background()
	work := t.TempDir()
	set, err := MakeSet(filepath.Join(work, "written"), SmokeFiles())
	if err != nil {
		fail("making the files: %v", err)
	}
	res.Files, res.Bytes = len(set.Files), set.Bytes()
	remote := "smoke/" + c.Slug()

	start := time.Now()
	if _, err := c.Put(ctx, Job{Local: set.Dir, Remote: remote, Names: set.Names()}); err != nil {
		fail("writing with %s: %v", c.Name, err)
	}
	res.Write = time.Since(start).Seconds()

	back := filepath.Join(work, "read")
	os.MkdirAll(back, 0o755)
	start = time.Now()
	if _, err := c.Get(ctx, Job{Local: back, Remote: remote, Names: set.Names()}); err != nil {
		fail("reading with %s: %v", c.Name, err)
	}
	res.Read = time.Since(start).Seconds()
	if err := set.Verify(back); err != nil {
		fail("read back with %s: %v", c.Name, err)
	}
	if c.Apart {
		return // the files are not in the share
	}
	// Through the web app: every file whole, waiting a little for a client
	// whose close reaches the server late. How late goes to the report.
	start = time.Now()
	deadline := start.Add(10 * time.Second)
	for _, f := range set.Files {
		for {
			data, err := b.Download(ctx, path.Join(b.Creds.Folder, remote, f.Name))
			if err == nil {
				err = f.Check(data)
			}
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				fail("through the web app, 10 s after the client finished: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	res.Visible = time.Since(start).Seconds()
}

// Download reads a file of the volume through the web app's API.
func (b *Bench) Download(ctx context.Context, p string) ([]byte, error) {
	u := b.URL + "/api/files/" + url.PathEscape(b.Creds.Volume) + "/content?path=" + url.QueryEscape(p)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("X-TritonDrive", "1")
	resp, err := b.api.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, err
}

// Redact takes the run's secrets out of what goes to logs and reports.
func (b *Bench) Redact(s string) string {
	c := b.Creds
	for _, secret := range []string{c.AdminPassword, c.Password, c.SMBPassword, c.S3SecretKey, b.MetricsToken, b.ServiceToken} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	return s
}

// Run runs a client program and returns its output. A failure carries the
// output, secrets taken out. Secrets go to programs in files or in env,
// never on the command line.
func (b *Bench) Run(ctx context.Context, env []string, name string, args ...string) (string, error) {
	out, err := b.command(ctx, env, name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, b.Redact(strings.Join(args, " ")), err, b.Redact(string(out)))
	}
	return string(out), nil
}

func (b *Bench) command(ctx context.Context, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	return cmd
}

// private writes a file only its owner can read, for a client's secrets.
func private(t *testing.T, name, content string) string {
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
