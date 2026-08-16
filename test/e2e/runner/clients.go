package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The clients a person's machine uses, one Client each. Mounts are
// unmounted between writing and reading, so reads come from the server,
// not the kernel's cache.

// WebApp is the web app's own API, as the file browser uses it.
func (b *Bench) WebApp() Client {
	return Client{Protocol: "webapp", Name: "api",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			dir := path.Join(b.Creds.Folder, remote)
			if err := b.API(ctx, "POST", "/api/files/"+b.Creds.Volume+"/mkdir", map[string]string{"path": dir}, nil); err != nil {
				return err
			}
			for _, n := range names {
				data, err := os.ReadFile(filepath.Join(local, n))
				if err != nil {
					return err
				}
				u := b.URL + "/api/files/" + url.PathEscape(b.Creds.Volume) + "/content?path=" + url.QueryEscape(path.Join(dir, n))
				req, _ := http.NewRequestWithContext(ctx, "PUT", u, bytes.NewReader(data))
				req.Header.Set("X-TritonDrive", "1")
				resp, err := b.api.Do(req)
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode/100 != 2 {
					return fmt.Errorf("upload %s: %s", n, resp.Status)
				}
			}
			return nil
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			for _, n := range names {
				data, err := b.Download(ctx, path.Join(b.Creds.Folder, remote, n))
				if err != nil {
					return fmt.Errorf("%s: %w", n, err)
				}
				if err := os.WriteFile(filepath.Join(local, n), data, 0o644); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// WebDAVCurl is WebDAV with curl: MKCOL, PUT and GET.
func (b *Bench) WebDAVCurl(t *testing.T) Client {
	u, _ := url.Parse(b.URL)
	netrc := private(t, "netrc", fmt.Sprintf("machine %s login %s password %s\n", u.Hostname(), b.Creds.User, b.Creds.Password))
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
	curl := func(ctx context.Context, args ...string) error {
		_, err := b.Run(ctx, nil, "curl", append([]string{"-sS", "--fail-with-body", "--netrc-file", netrc}, args...)...)
		return err
	}
	return Client{Protocol: "webdav", Name: "curl",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			parts := strings.Split(remote, "/")
			for i := range parts {
				// A folder that is there already answers 405.
				if err := curl(ctx, "-X", "MKCOL", "-o", "/dev/null", "-w", "", at(strings.Join(parts[:i+1], "/"), "")+"/"); err != nil && !strings.Contains(err.Error(), "405") {
					return err
				}
			}
			for _, n := range names {
				if err := curl(ctx, "-T", filepath.Join(local, n), at(remote, n)); err != nil {
					return err
				}
			}
			return nil
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			for _, n := range names {
				if err := curl(ctx, "-o", filepath.Join(local, n), at(remote, n)); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

// SFTP is OpenSSH's sftp, given the password by sshpass, one batch each
// way.
func (b *Bench) SFTP(t *testing.T) Client {
	env := []string{"SSHPASS=" + b.Creds.Password}
	sftp := func(ctx context.Context, batch string) error {
		file := private(t, "batch-"+strconv.Itoa(len(batch)), batch)
		_, err := b.Run(ctx, env, "sshpass", "-e", "sftp", "-q", "-oBatchMode=no", "-oStrictHostKeyChecking=no",
			"-oUserKnownHostsFile=/dev/null", "-oLogLevel=ERROR", "-P", "2222", "-b", file, b.Creds.User+"@"+b.Host)
		return err
	}
	q := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
	return Client{Protocol: "sftp", Name: "openssh",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			var batch strings.Builder
			dir := "/" + b.Creds.Share
			for _, p := range strings.Split(remote, "/") {
				dir += "/" + p
				fmt.Fprintf(&batch, "-mkdir %s\n", q(dir))
			}
			for _, n := range names {
				fmt.Fprintf(&batch, "put %s %s\n", q(filepath.Join(local, n)), q(dir+"/"+n))
			}
			return sftp(ctx, batch.String())
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			var batch strings.Builder
			for _, n := range names {
				fmt.Fprintf(&batch, "get %s %s\n", q("/"+b.Creds.Share+"/"+remote+"/"+n), q(filepath.Join(local, n)))
			}
			return sftp(ctx, batch.String())
		},
	}
}

// mounted is a client that mounts the share with mount(8): it writes with
// cp into the mount, unmounts, and mounts again to read.
func (b *Bench) mounted(t *testing.T, protocol, name string, mount func(ctx context.Context, dir string) error) Client {
	dir := filepath.Join("/mnt/e2e", protocol+"-"+name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	umount := func(ctx context.Context) error {
		_, err := b.Run(ctx, nil, "umount", dir)
		return err
	}
	t.Cleanup(func() { b.Run(context.Background(), nil, "umount", "-l", dir) })
	return Client{Protocol: protocol, Name: name,
		Put: func(ctx context.Context, local, remote string, names []string) error {
			if err := mount(ctx, dir); err != nil {
				return err
			}
			target := filepath.Join(dir, filepath.FromSlash(remote))
			err := os.MkdirAll(target, 0o755)
			for _, n := range names {
				if err != nil {
					break
				}
				_, err = b.Run(ctx, nil, "cp", filepath.Join(local, n), filepath.Join(target, n))
			}
			if err == nil {
				_, err = b.Run(ctx, nil, "sync")
			}
			return errors.Join(err, umount(ctx))
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			if err := mount(ctx, dir); err != nil {
				return err
			}
			var err error
			for _, n := range names {
				if _, err = b.Run(ctx, nil, "cp", filepath.Join(dir, filepath.FromSlash(remote), n), filepath.Join(local, n)); err != nil {
					break
				}
			}
			return errors.Join(err, umount(ctx))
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
	opts := "vers=" + version + ",port=2049"
	if version == "3" {
		opts = "vers=3,proto=tcp,port=2049,mountport=2049,nolock"
	}
	return b.mounted(t, "nfs", "kernel-"+version, func(ctx context.Context, dir string) error {
		_, err := b.Run(ctx, nil, "mount", "-t", "nfs", "-o", opts, b.Host+":/"+b.Creds.Share, dir)
		return err
	})
}

// SMBClient is Samba's smbclient, encrypted, one session each way.
func (b *Bench) SMBClient(t *testing.T) Client {
	auth := private(t, "smb-auth", fmt.Sprintf("username = %s\npassword = %s\n", b.Creds.User, b.Creds.SMBPassword))
	smbclient := func(ctx context.Context, commands string) error {
		_, err := b.Run(ctx, nil, "smbclient", "//"+b.Host+"/"+b.Creds.Share, "-A", auth, "-m", "SMB3",
			"--client-protection=encrypt", "-c", commands)
		return err
	}
	q := func(s string) string { return `"` + s + `"` }
	return Client{Protocol: "smb", Name: "smbclient",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			dir := ""
			for _, p := range strings.Split(remote, "/") {
				dir = path.Join(dir, p)
				// smbclient stops at a failing command: one session per
				// folder, and one that is there already is fine.
				if err := smbclient(ctx, "mkdir "+q(dir)); err != nil && !strings.Contains(err.Error(), "NT_STATUS_OBJECT_NAME_COLLISION") {
					return err
				}
			}
			cmds := []string{"cd " + q(remote), "lcd " + q(local)}
			for _, n := range names {
				cmds = append(cmds, "put "+q(n))
			}
			return smbclient(ctx, strings.Join(cmds, "; "))
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			cmds := []string{"cd " + q(remote), "lcd " + q(local)}
			for _, n := range names {
				cmds = append(cmds, "get "+q(n))
			}
			return smbclient(ctx, strings.Join(cmds, "; "))
		},
	}
}

// S3AWSCLI is the AWS CLI, path-style, copying the folder each way.
func (b *Bench) S3AWSCLI(t *testing.T) Client {
	config := private(t, "aws-config", "[default]\nregion = us-east-1\ns3 =\n    addressing_style = path\n")
	env := []string{"AWS_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "AWS_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey,
		"AWS_CONFIG_FILE=" + config, "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_EC2_METADATA_DISABLED=true"}
	aws := func(ctx context.Context, args ...string) error {
		_, err := b.Run(ctx, env, "aws", append([]string{"--endpoint-url", b.Creds.S3Endpoint, "--no-progress"}, args...)...)
		return err
	}
	bucket := "s3://" + b.Creds.Share + "/"
	return Client{Protocol: "s3", Name: "awscli",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			return aws(ctx, "s3", "cp", "--recursive", local, bucket+remote+"/")
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			return aws(ctx, "s3", "cp", "--recursive", bucket+remote+"/", local)
		},
	}
}

// S3Rclone is rclone's S3 backend, its remote set in the environment.
func (b *Bench) S3Rclone(t *testing.T) Client {
	env := []string{"RCLONE_CONFIG=/dev/null", "RCLONE_CONFIG_TD_TYPE=s3", "RCLONE_CONFIG_TD_PROVIDER=Other",
		"RCLONE_CONFIG_TD_ENDPOINT=" + b.Creds.S3Endpoint, "RCLONE_CONFIG_TD_REGION=us-east-1", "RCLONE_CONFIG_TD_FORCE_PATH_STYLE=true",
		"RCLONE_CONFIG_TD_ACCESS_KEY_ID=" + b.Creds.S3AccessKey, "RCLONE_CONFIG_TD_SECRET_ACCESS_KEY=" + b.Creds.S3SecretKey}
	rclone := func(ctx context.Context, args ...string) error {
		_, err := b.Run(ctx, env, "rclone", args...)
		return err
	}
	return Client{Protocol: "s3", Name: "rclone",
		Put: func(ctx context.Context, local, remote string, names []string) error {
			return rclone(ctx, "copy", local, "td:"+b.Creds.Share+"/"+remote)
		},
		Get: func(ctx context.Context, remote, local string, names []string) error {
			return rclone(ctx, "copy", "td:"+b.Creds.Share+"/"+remote, local)
		},
	}
}
