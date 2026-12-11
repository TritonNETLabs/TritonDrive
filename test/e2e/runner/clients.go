package runner

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Client is a real client program, as a scenario drives it.
type Client struct {
	Protocol, Name string
	// Put copies a job's files from its local folder into its folder of
	// the share, Get copies them back.
	Put func(ctx context.Context, j Job) (Ops, error)
	Get func(ctx context.Context, j Job) (Ops, error)
	// List lists a folder of the share: the names in it.
	List func(ctx context.Context, remote string) ([]string, error)
	// Head reads the first n bytes of each of a job's files into its local
	// folder, as a thumbnail view does. Nil if the client can't.
	Head func(ctx context.Context, j Job, n int64) (Ops, error)
	// Mount mounts the share, for a client that is a mount: where, and how
	// to unmount it. Nil for the others.
	Mount func(ctx context.Context) (dir string, unmount func() error, err error)
	// Apart is set for a client whose files are not in the share, such as
	// a disk's own file system (ADR-0056): nothing else reaches them.
	Apart bool
}

// Job is files to move: a local folder, a folder of the share such as
// "speed/large/nfs-kernel-4.2", and the files' names.
type Job struct {
	Local, Remote string
	Names         []string
	// Streams is how many files move at once; 0 is the client's own way.
	Streams int
}

// Label names the client, such as "nfs kernel-4.2".
func (c Client) Label() string { return c.Protocol + " " + c.Name }

// Slug names the client for a folder, such as "nfs-kernel-4.2".
func (c Client) Slug() string { return c.Protocol + "-" + c.Name }

// each runs fn for every name, streams at once (1 if 0), timing each.
func each(names []string, streams int, fn func(name string) error) (Ops, error) {
	streams = max(streams, 1)
	ops := make(Ops, len(names))
	errs := make([]error, len(names))
	next := make(chan int)
	var failed atomic.Bool
	var wg sync.WaitGroup
	for range min(streams, max(len(names), 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				start := time.Now()
				if errs[i] = fn(names[i]); errs[i] != nil {
					failed.Store(true)
				}
				ops[i] = time.Since(start)
			}
		}()
	}
	sent := 0
	for i := range names {
		if failed.Load() {
			break // the first failure stops more starting
		}
		next <- i
		sent++
	}
	close(next)
	wg.Wait()
	return ops[:sent], errors.Join(errs...)
}

// copyFile copies a file, closing the copy with its error: on a network
// mount the close is where the data reaches the server.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(out, in, make([]byte, 1<<20))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// readHead copies a file's first n bytes.
func readHead(src, dst string, n int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(in, n))
	in.Close()
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o644)
}

// listDir lists a folder as a file browser does: its names, then each
// one's details.
func listDir(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		if _, err := e.Info(); err != nil {
			return nil, err
		}
		names[i] = e.Name()
	}
	return names, nil
}

// WebApp is the web app's own API, as the file browser uses it: the
// administrator's, on the bench's volume.
func (b *Bench) WebApp() Client {
	return b.webApp("api", b.api, "/api/files/"+url.PathEscape(b.Creds.Volume), b.Creds.Folder)
}

// webApp is a client of the web app's file API, as its file browser uses
// it: the files under base, such as /api/files/bench or
// /api/me/files/bench, from folder there, with c's session.
func (b *Bench) webApp(name string, c *http.Client, base, folder string) Client {
	return Client{Protocol: "webapp", Name: name,
		Put: func(ctx context.Context, j Job) (Ops, error) {
			dir := path.Join(folder, j.Remote)
			if err := call(ctx, c, b.URL, "POST", base+"/mkdir", map[string]string{"path": dir}, nil, true); err != nil {
				return nil, err
			}
			return each(j.Names, j.Streams, func(n string) error {
				f, err := os.Open(filepath.Join(j.Local, n))
				if err != nil {
					return err
				}
				defer f.Close()
				fi, _ := f.Stat()
				u := b.URL + base + "/content?path=" + url.QueryEscape(path.Join(dir, n))
				req, _ := http.NewRequestWithContext(ctx, "PUT", u, f)
				req.ContentLength = fi.Size()
				if fi.Size() == 0 {
					// Go sends a body with a length of 0 as chunked, of
					// unknown length, which the node refuses (411); a
					// browser sends Content-Length: 0.
					req.Body = http.NoBody
				}
				req.Header.Set("X-TritonDrive", "1")
				resp, err := c.Do(req)
				if err != nil {
					return err
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode/100 != 2 {
					return fmt.Errorf("upload %s: %s", n, resp.Status)
				}
				return nil
			})
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			return each(j.Names, j.Streams, func(n string) error {
				return b.fetch(ctx, c, base, path.Join(folder, j.Remote, n), filepath.Join(j.Local, n), 0)
			})
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			var entries []struct {
				Name string `json:"name"`
			}
			q := "?path=" + url.QueryEscape(path.Join(folder, remote))
			if err := call(ctx, c, b.URL, "GET", base+q, nil, &entries, true); err != nil {
				return nil, err
			}
			names := make([]string, len(entries))
			for i, e := range entries {
				names[i] = e.Name
			}
			return names, nil
		},
		Head: func(ctx context.Context, j Job, n int64) (Ops, error) {
			return each(j.Names, j.Streams, func(name string) error {
				return b.fetch(ctx, c, base, path.Join(folder, j.Remote, name), filepath.Join(j.Local, name), n)
			})
		},
	}
}

// fetch reads a file p under a web app file API's base, with c's session,
// into a local file: the first n bytes, or all of it if n is 0.
func (b *Bench) fetch(ctx context.Context, c *http.Client, base, p, local string, n int64) error {
	u := b.URL + base + "/content?path=" + url.QueryEscape(p)
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("X-TritonDrive", "1")
	if n > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %d: %s", p, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	out, err := os.Create(local)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(out, resp.Body, make([]byte, 1<<20))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// curlTransfers runs one curl for many transfers, each given by lines of
// its config file, and returns each transfer's time; any answer but 2xx
// fails it. More than one stream runs them in parallel.
func (b *Bench) curlTransfers(ctx context.Context, t *testing.T, auth []string, global string, transfers []string, streams int) (Ops, error) {
	cfg := global + strings.Join(transfers, "")
	file := private(t, fmt.Sprintf("curl-%d", time.Now().UnixNano()), cfg)
	args := append(append([]string{"-sS"}, auth...), "-K", file, "-w", "%{http_code} %{time_total}\n")
	if streams > 1 {
		args = append(args, "--parallel", "--parallel-max", strconv.Itoa(streams))
	}
	out, err := b.Run(ctx, nil, "curl", args...)
	if err != nil {
		return nil, err
	}
	var ops Ops
	for _, line := range strings.Split(out, "\n") {
		code, secs, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || len(code) != 3 {
			continue
		}
		s, err := strconv.ParseFloat(secs, 64)
		if err != nil {
			continue
		}
		if code[0] != '2' {
			return ops, fmt.Errorf("curl: a transfer answered %s", code)
		}
		ops = append(ops, time.Duration(s*float64(time.Second)))
	}
	if len(ops) != len(transfers) {
		return ops, fmt.Errorf("curl: %d of %d transfers reported\n%s", len(ops), len(transfers), b.Redact(out))
	}
	return ops, nil
}

// quote quotes a string for curl's config file.
func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// WebDAVCurl is WebDAV with curl: MKCOL, PUT, GET and PROPFIND, one curl
// for all of a job's files, each file's time from curl itself.
func (b *Bench) WebDAVCurl(t *testing.T) Client {
	u, _ := url.Parse(b.URL)
	netrc := private(t, "netrc", fmt.Sprintf("machine %s login %s password %s\n", u.Hostname(), b.Creds.User, b.Creds.Password))
	auth := []string{"--netrc-file", netrc}
	at := func(remote, name string) string {
		parts := strings.Split(remote, "/")
		if name != "" {
			parts = append(parts, name)
		}
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return b.URL + "/dav/" + url.PathEscape(b.Creds.Share) + "/" + strings.Join(parts, "/")
	}
	curl := func(ctx context.Context, args ...string) (string, error) {
		return b.Run(ctx, nil, "curl", append([]string{"-sS", "--fail-with-body", "--netrc-file", netrc}, args...)...)
	}
	return Client{Protocol: "webdav", Name: "curl",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			parts := strings.Split(j.Remote, "/")
			for i := range parts {
				// A folder that is there already answers 405.
				if _, err := curl(ctx, "-X", "MKCOL", "-o", "/dev/null", at(strings.Join(parts[:i+1], "/"), "")+"/"); err != nil && !strings.Contains(err.Error(), "405") {
					return nil, err
				}
			}
			var tr []string
			for _, n := range j.Names {
				tr = append(tr, fmt.Sprintf("upload-file = %s\nurl = %s\noutput = \"/dev/null\"\n", quote(filepath.Join(j.Local, n)), quote(at(j.Remote, n))))
			}
			return b.curlTransfers(ctx, t, auth, "", tr, j.Streams)
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			var tr []string
			for _, n := range j.Names {
				tr = append(tr, fmt.Sprintf("url = %s\noutput = %s\n", quote(at(j.Remote, n)), quote(filepath.Join(j.Local, n))))
			}
			return b.curlTransfers(ctx, t, auth, "", tr, j.Streams)
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			out, err := curl(ctx, "-X", "PROPFIND", "-H", "Depth: 1", at(remote, "")+"/")
			if err != nil {
				return nil, err
			}
			return propfindNames(out, remote)
		},
		Head: func(ctx context.Context, j Job, n int64) (Ops, error) {
			var tr []string
			for _, name := range j.Names {
				tr = append(tr, fmt.Sprintf("url = %s\noutput = %s\n", quote(at(j.Remote, name)), quote(filepath.Join(j.Local, name))))
			}
			return b.curlTransfers(ctx, t, auth, fmt.Sprintf("range = \"0-%d\"\n", n-1), tr, j.Streams)
		},
	}
}

// propfindNames are the names a PROPFIND of a folder lists, but the
// folder's own.
func propfindNames(body, remote string) ([]string, error) {
	var ms struct {
		Responses []struct {
			Href string `xml:"href"`
		} `xml:"response"`
	}
	if err := xml.Unmarshal([]byte(body), &ms); err != nil {
		return nil, fmt.Errorf("PROPFIND's answer: %w", err)
	}
	var names []string
	for _, r := range ms.Responses {
		p, err := url.PathUnescape(r.Href)
		if err != nil {
			p = r.Href
		}
		p = strings.TrimSuffix(p, "/")
		if strings.HasSuffix(p, "/"+strings.TrimSuffix(remote, "/")) {
			continue // the folder itself
		}
		names = append(names, path.Base(p))
	}
	return names, nil
}

// S3Curl is S3 with curl, signing with SigV4: PUT and GET, ranged GETs
// for heads, one curl for all of a job's files. S3 wants every SigV4
// request to say its payload's hash, which curl leaves to its user.
func (b *Bench) S3Curl(t *testing.T) Client {
	cfg := private(t, "s3-curl", fmt.Sprintf("user = %s\naws-sigv4 = \"aws:amz:us-east-1:s3\"\nheader = \"x-amz-content-sha256: UNSIGNED-PAYLOAD\"\n",
		quote(b.Creds.S3AccessKey+":"+b.Creds.S3SecretKey)))
	auth := []string{"-K", cfg}
	at := func(remote, name string) string {
		parts := append(strings.Split(remote, "/"), name)
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return strings.TrimRight(b.Creds.S3Endpoint, "/") + "/" + b.Creds.Share + "/" + strings.Join(parts, "/")
	}
	transfers := func(j Job, upload bool) []string {
		var tr []string
		for _, n := range j.Names {
			if upload {
				tr = append(tr, fmt.Sprintf("upload-file = %s\nurl = %s\noutput = \"/dev/null\"\n", quote(filepath.Join(j.Local, n)), quote(at(j.Remote, n))))
			} else {
				tr = append(tr, fmt.Sprintf("url = %s\noutput = %s\n", quote(at(j.Remote, n)), quote(filepath.Join(j.Local, n))))
			}
		}
		return tr
	}
	return Client{Protocol: "s3", Name: "curl",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			return b.curlTransfers(ctx, t, auth, "", transfers(j, true), j.Streams)
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			return b.curlTransfers(ctx, t, auth, "", transfers(j, false), j.Streams)
		},
		Head: func(ctx context.Context, j Job, n int64) (Ops, error) {
			return b.curlTransfers(ctx, t, auth, fmt.Sprintf("range = \"0-%d\"\n", n-1), transfers(j, false), j.Streams)
		},
	}
}

// SFTP is OpenSSH's sftp, given the password by sshpass, one batch each
// way.
func (b *Bench) SFTP(t *testing.T) Client {
	env := []string{"SSHPASS=" + b.Creds.Password}
	sftp := func(ctx context.Context, batch string) (string, error) {
		file := private(t, fmt.Sprintf("batch-%d", time.Now().UnixNano()), batch)
		return b.Run(ctx, env, "sshpass", "-e", "sftp", "-q", "-oBatchMode=no", "-oStrictHostKeyChecking=no",
			"-oUserKnownHostsFile=/dev/null", "-oLogLevel=ERROR", "-P", "2222", "-b", file, b.Creds.User+"@"+b.Host)
	}
	q := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
	in := func(remote string) string { return "/" + b.Creds.Share + "/" + remote }
	return Client{Protocol: "sftp", Name: "openssh",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			var batch strings.Builder
			dir := "/" + b.Creds.Share
			for _, p := range strings.Split(j.Remote, "/") {
				dir += "/" + p
				fmt.Fprintf(&batch, "-mkdir %s\n", q(dir))
			}
			for _, n := range j.Names {
				fmt.Fprintf(&batch, "put %s %s\n", q(filepath.Join(j.Local, n)), q(dir+"/"+n))
			}
			_, err := sftp(ctx, batch.String())
			return nil, err
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			var batch strings.Builder
			for _, n := range j.Names {
				fmt.Fprintf(&batch, "get %s %s\n", q(in(j.Remote)+"/"+n), q(filepath.Join(j.Local, n)))
			}
			_, err := sftp(ctx, batch.String())
			return nil, err
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			out, err := sftp(ctx, fmt.Sprintf("cd %s\nls -1a\n", q(in(remote))))
			if err != nil {
				return nil, err
			}
			var names []string
			for _, line := range strings.Split(out, "\n") {
				line = strings.TrimSpace(line)
				if line == "" || strings.HasPrefix(line, "sftp>") || line == "." || line == ".." {
					continue
				}
				names = append(names, path.Base(line))
			}
			return names, nil
		},
	}
}

// rclone is a client through one of rclone's backends, configured in its
// environment as the remote "td". Its own way is four files at once.
func (b *Bench) rclone(protocol string, env []string, root string) Client {
	run := func(ctx context.Context, args ...string) (string, error) {
		return b.Run(ctx, append([]string{"RCLONE_CONFIG=/dev/null"}, env...), "rclone", append(args, "-q", "--retries", "1")...)
	}
	at := func(remote string) string { return "td:" + path.Join(root, remote) }
	transfers := func(j Job) []string {
		if j.Streams > 0 {
			return []string{"--transfers", strconv.Itoa(j.Streams)}
		}
		return nil
	}
	return Client{Protocol: protocol, Name: "rclone",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			_, err := run(ctx, append([]string{"copy", j.Local, at(j.Remote)}, transfers(j)...)...)
			return nil, err
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			_, err := run(ctx, append([]string{"copy", at(j.Remote), j.Local}, transfers(j)...)...)
			return nil, err
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			out, err := run(ctx, "lsf", at(remote))
			if err != nil {
				return nil, err
			}
			var names []string
			for _, line := range strings.Split(out, "\n") {
				if line = strings.TrimSuffix(strings.TrimSpace(line), "/"); line != "" {
					names = append(names, line)
				}
			}
			return names, nil
		},
	}
}

// obscured is a password as rclone keeps it, given to rclone on stdin.
func (b *Bench) obscured(t *testing.T, password string) string {
	cmd := b.command(context.Background(), nil, "rclone", "obscure", "-")
	cmd.Stdin = strings.NewReader(password)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rclone obscure: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// WebDAVRclone is rclone's WebDAV backend.
func (b *Bench) WebDAVRclone(t *testing.T) Client {
	return b.rclone("webdav", []string{"RCLONE_CONFIG_TD_TYPE=webdav", "RCLONE_CONFIG_TD_VENDOR=other",
		"RCLONE_CONFIG_TD_URL=" + b.URL + "/dav/" + b.Creds.Share, "RCLONE_CONFIG_TD_USER=" + b.Creds.User,
		"RCLONE_CONFIG_TD_PASS=" + b.obscured(t, b.Creds.Password)}, "")
}

// SFTPRclone is rclone's SFTP backend, which runs no commands on the
// server.
func (b *Bench) SFTPRclone(t *testing.T) Client {
	return b.rclone("sftp", []string{"RCLONE_CONFIG_TD_TYPE=sftp", "RCLONE_CONFIG_TD_HOST=" + b.Host, "RCLONE_CONFIG_TD_PORT=2222",
		"RCLONE_CONFIG_TD_USER=" + b.Creds.User, "RCLONE_CONFIG_TD_PASS=" + b.obscured(t, b.Creds.Password),
		"RCLONE_CONFIG_TD_SHELL_TYPE=none", "RCLONE_CONFIG_TD_DISABLE_HASHCHECK=true"}, "/"+b.Creds.Share)
}

// S3Rclone is rclone's S3 backend.
func (b *Bench) S3Rclone(t *testing.T) Client {
	return b.rclone("s3", []string{"RCLONE_CONFIG_TD_TYPE=s3", "RCLONE_CONFIG_TD_PROVIDER=Other",
		"RCLONE_CONFIG_TD_ENDPOINT=" + b.Creds.S3Endpoint, "RCLONE_CONFIG_TD_REGION=us-east-1", "RCLONE_CONFIG_TD_FORCE_PATH_STYLE=true",
		"RCLONE_CONFIG_TD_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "RCLONE_CONFIG_TD_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey}, b.Creds.Share)
}

// mounted is a client that mounts the share with mount(8). The runner
// itself copies files in and out of the mount, timing each one, as an
// application would; a job mounts, moves its files and unmounts, so every
// read comes from the server, not the kernel's cache.
func (b *Bench) mounted(t *testing.T, protocol, name string, mount func(ctx context.Context, dir string) error) Client {
	dir := filepath.Join("/mnt/e2e", protocol+"-"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	umount := func() error {
		// A stuck unmount fails the scenario instead of the run.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, err := b.Run(ctx, nil, "umount", dir)
		return err
	}
	t.Cleanup(func() { b.Run(context.Background(), nil, "umount", "-l", dir) })
	mounted := func(ctx context.Context, fn func() (Ops, error)) (Ops, error) {
		if err := mount(ctx, dir); err != nil {
			return nil, err
		}
		ops, err := fn()
		return ops, errors.Join(err, umount())
	}
	return Client{Protocol: protocol, Name: name,
		Put: func(ctx context.Context, j Job) (Ops, error) {
			return mounted(ctx, func() (Ops, error) {
				target := filepath.Join(dir, filepath.FromSlash(j.Remote))
				if err := os.MkdirAll(target, 0o755); err != nil {
					return nil, err
				}
				return each(j.Names, j.Streams, func(n string) error {
					return copyFile(filepath.Join(j.Local, n), filepath.Join(target, n))
				})
			})
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			return mounted(ctx, func() (Ops, error) {
				return each(j.Names, j.Streams, func(n string) error {
					return copyFile(filepath.Join(dir, filepath.FromSlash(j.Remote), n), filepath.Join(j.Local, n))
				})
			})
		},
		List: func(ctx context.Context, remote string) (names []string, err error) {
			_, err = mounted(ctx, func() (Ops, error) {
				names, err = listDir(filepath.Join(dir, filepath.FromSlash(remote)))
				return nil, err
			})
			return names, err
		},
		Head: func(ctx context.Context, j Job, n int64) (Ops, error) {
			return mounted(ctx, func() (Ops, error) {
				return each(j.Names, j.Streams, func(name string) error {
					return readHead(filepath.Join(dir, filepath.FromSlash(j.Remote), name), filepath.Join(j.Local, name), n)
				})
			})
		},
		Mount: func(ctx context.Context) (string, func() error, error) {
			if err := mount(ctx, dir); err != nil {
				return "", nil, err
			}
			return dir, umount, nil
		},
	}
}

// SMBKernel is Linux's SMB client: mount -t cifs, SMB 3.1.1, encrypted.
func (b *Bench) SMBKernel(t *testing.T) Client {
	creds := private(t, "smb-credentials", fmt.Sprintf("username=%s\npassword=%s\n", b.Creds.User, b.Creds.SMBPassword))
	return b.mounted(t, "smb", "kernel", func(ctx context.Context, dir string) error {
		_, err := b.Run(ctx, nil, "mount", "-t", "cifs", "//"+b.Host+"/"+b.Creds.Share, dir,
			"-o", "credentials="+creds+",vers=3.1.1,seal,uid=0,gid=0,file_mode=0644,dir_mode=0755")
		return err
	})
}

// NFSKernel is Linux's NFS client at a version: "4.2", "4.1" or "3" (NFSv3
// without locks: the client container runs no rpc.statd).
func (b *Bench) NFSKernel(t *testing.T, version string) Client {
	return b.nfsKernel(t, version, "kernel-"+version)
}

// NFSKernelAs is NFSKernel with a mount of its own beside NFSKernel's,
// named after what it is for.
func (b *Bench) NFSKernelAs(t *testing.T, version, what string) Client {
	return b.nfsKernel(t, version, "kernel-"+version+"-"+what)
}

func (b *Bench) nfsKernel(t *testing.T, version, name string) Client {
	opts := "vers=" + version + ",port=2049"
	if version == "3" {
		opts = "vers=3,proto=tcp,port=2049,mountport=2049,nolock"
	}
	return b.mounted(t, "nfs", name, func(ctx context.Context, dir string) error {
		_, err := b.Run(ctx, nil, "mount", "-t", "nfs", "-o", opts, b.Host+":/"+b.Creds.Share, dir)
		return err
	})
}

// WebDAVDavfs2 is davfs2, a WebDAV mount. It keeps files in a local cache
// and uploads them when they are closed; each mount gets a fresh cache, so
// reads come from the server.
func (b *Bench) WebDAVDavfs2(t *testing.T) Client {
	share := b.URL + "/dav/" + b.Creds.Share
	secrets := private(t, "davfs2-secrets", fmt.Sprintf("%s %s %s\n", share, b.Creds.User, b.Creds.Password))
	return b.mounted(t, "webdav", "davfs2", func(ctx context.Context, dir string) error {
		// mount.davfs works as its own user, davfs2: the cache goes where
		// that user may go.
		cache, err := os.MkdirTemp("/var/cache/davfs2", "e2e-")
		if err != nil {
			return err
		}
		t.Cleanup(func() { os.RemoveAll(cache) })
		if err := os.Chmod(cache, 0o777); err != nil {
			return err
		}
		conf := private(t, fmt.Sprintf("davfs2-%d.conf", time.Now().UnixNano()), fmt.Sprintf(
			"cache_dir %s\nsecrets %s\ndelay_upload 0\nuse_locks 0\nask_auth 0\n", cache, secrets))
		_, err = b.Run(ctx, nil, "mount", "-t", "davfs", share, dir, "-o", "conf="+conf)
		return err
	})
}

// SMBClient is Samba's smbclient, encrypted, one session each way.
func (b *Bench) SMBClient(t *testing.T) Client {
	auth := private(t, "smb-auth", fmt.Sprintf("username = %s\npassword = %s\n", b.Creds.User, b.Creds.SMBPassword))
	smbclient := func(ctx context.Context, commands string) (string, error) {
		return b.Run(ctx, nil, "smbclient", "//"+b.Host+"/"+b.Creds.Share, "-A", auth, "-m", "SMB3",
			"--client-protection=encrypt", "-c", commands)
	}
	q := func(s string) string { return `"` + s + `"` }
	return Client{Protocol: "smb", Name: "smbclient",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			dir := ""
			for _, p := range strings.Split(j.Remote, "/") {
				dir = path.Join(dir, p)
				// smbclient stops at a failing command: one session per
				// folder, and one that is there already is fine.
				if _, err := smbclient(ctx, "mkdir "+q(dir)); err != nil && !strings.Contains(err.Error(), "NT_STATUS_OBJECT_NAME_COLLISION") {
					return nil, err
				}
			}
			// Every file of the local folder: a job's folder holds just its
			// files, and a command per file would outgrow -c.
			_, err := smbclient(ctx, "cd "+q(j.Remote)+"; lcd "+q(j.Local)+"; prompt off; mput *")
			return nil, err
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			_, err := smbclient(ctx, "cd "+q(j.Remote)+"; lcd "+q(j.Local)+"; prompt off; mget *")
			return nil, err
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			out, err := smbclient(ctx, "cd "+q(remote)+"; ls")
			if err != nil {
				return nil, err
			}
			var names []string
			for _, line := range strings.Split(out, "\n") {
				if m := smbLine.FindStringSubmatch(line); m != nil && m[1] != "." && m[1] != ".." {
					names = append(names, m[1])
				}
			}
			return names, nil
		},
	}
}

// smbLine is a file in smbclient's ls: name, attributes, size, date.
var smbLine = regexp.MustCompile(`^  (.+?)\s+[A-Z]*\s+\d+\s+[A-Z][a-z]{2} [A-Z][a-z]{2} +\d+ \d\d:\d\d:\d\d \d{4}$`)

// S3AWSCLI is the AWS CLI, path-style, copying the folder each way.
func (b *Bench) S3AWSCLI(t *testing.T) Client {
	config := private(t, "aws-config", "[default]\nregion = us-east-1\ns3 =\n    addressing_style = path\n")
	env := []string{"AWS_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "AWS_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey,
		"AWS_CONFIG_FILE=" + config, "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_EC2_METADATA_DISABLED=true"}
	aws := func(ctx context.Context, args ...string) (string, error) {
		return b.Run(ctx, env, "aws", append([]string{"--endpoint-url", b.Creds.S3Endpoint}, args...)...)
	}
	bucket := "s3://" + b.Creds.Share + "/"
	return Client{Protocol: "s3", Name: "awscli",
		Put: func(ctx context.Context, j Job) (Ops, error) {
			_, err := aws(ctx, "s3", "cp", "--no-progress", "--recursive", j.Local, bucket+j.Remote+"/")
			return nil, err
		},
		Get: func(ctx context.Context, j Job) (Ops, error) {
			_, err := aws(ctx, "s3", "cp", "--no-progress", "--recursive", bucket+j.Remote+"/", j.Local)
			return nil, err
		},
		List: func(ctx context.Context, remote string) ([]string, error) {
			out, err := aws(ctx, "s3api", "list-objects-v2", "--bucket", b.Creds.Share, "--prefix", remote+"/",
				"--delimiter", "/", "--output", "json")
			if err != nil {
				return nil, err
			}
			var list struct {
				Contents []struct {
					Key string `json:"Key"`
				} `json:"Contents"`
			}
			if strings.TrimSpace(out) == "" {
				return nil, nil
			}
			if err := json.Unmarshal([]byte(out), &list); err != nil {
				return nil, fmt.Errorf("list-objects-v2: %w", err)
			}
			names := make([]string, len(list.Contents))
			for i, c := range list.Contents {
				names[i] = path.Base(c.Key)
			}
			return names, nil
		},
	}
}
