package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Hand is one client's way of working on single files of a share, one
// change at a time, for scenarios that check which changes are refused.
// Paths are the share's.
type Hand struct {
	Name string
	Read func(ctx context.Context, p string) ([]byte, error)
	// Write writes over a file that is there.
	Write  func(ctx context.Context, p string, data []byte) error
	Rename func(ctx context.Context, from, to string) error
	Remove func(ctx context.Context, p string) error
	// Refused says whether an error is the client being told no, rather
	// than something else going wrong.
	Refused func(err error) bool
}

// MountedHand works on a mounted share, as programs on the machine do. The
// share stays mounted until the scenario ends.
func (b *Bench) MountedHand(ctx context.Context, t *testing.T, c Client) (Hand, error) {
	dir, off, err := c.Mount(ctx)
	if err != nil {
		return Hand{}, err
	}
	t.Cleanup(func() { off() })
	at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
	return Hand{Name: c.Label(),
		Read: func(_ context.Context, p string) ([]byte, error) { return os.ReadFile(at(p)) },
		Write: func(_ context.Context, p string, data []byte) error {
			f, err := os.OpenFile(at(p), os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				return err
			}
			_, err = f.Write(data)
			return errors.Join(err, f.Sync(), f.Close())
		},
		Rename:  func(_ context.Context, from, to string) error { return os.Rename(at(from), at(to)) },
		Remove:  func(_ context.Context, p string) error { return os.Remove(at(p)) },
		Refused: func(err error) bool { return errors.Is(err, fs.ErrPermission) },
	}, nil
}

// WebDAVHand works over WebDAV, with the share user's password.
func (b *Bench) WebDAVHand() Hand {
	do := func(ctx context.Context, method, p string, body []byte, hdr ...string) ([]byte, error) {
		status, _, got, err := b.davCall(ctx, method, p, body, hdr...)
		if err == nil && status/100 != 2 {
			err = &APIError{Method: method, Path: p, Status: status, Body: string(got)}
		}
		return got, err
	}
	return Hand{Name: "webdav",
		Read: func(ctx context.Context, p string) ([]byte, error) { return do(ctx, "GET", p, nil) },
		Write: func(ctx context.Context, p string, data []byte) error {
			_, err := do(ctx, "PUT", p, data)
			return err
		},
		Rename: func(ctx context.Context, from, to string) error {
			_, err := do(ctx, "MOVE", from, nil, "Destination", b.davURL(to), "Overwrite", "F")
			return err
		},
		Remove: func(ctx context.Context, p string) error {
			_, err := do(ctx, "DELETE", p, nil)
			return err
		},
		// The WebDAV library answers a change it can't make with 403, 404
		// or 405, by the method.
		Refused: func(err error) bool {
			var e *APIError
			return errors.As(err, &e) && (e.Status == http.StatusForbidden || e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed)
		},
	}
}

// SFTPHand works with OpenSSH's sftp, a session for each change.
func (b *Bench) SFTPHand(t *testing.T) Hand {
	at := func(p string) string { return `"/` + b.Creds.Share + "/" + p + `"` }
	run := func(ctx context.Context, format string, args ...any) error {
		_, err := b.sftpBatch(ctx, t, fmt.Sprintf(format, args...)+"\n")
		return err
	}
	return Hand{Name: "sftp openssh",
		Read: func(ctx context.Context, p string) ([]byte, error) {
			local := filepath.Join(t.TempDir(), "read")
			if err := run(ctx, "get %s %s", at(p), local); err != nil {
				return nil, err
			}
			return os.ReadFile(local)
		},
		Write: func(ctx context.Context, p string, data []byte) error {
			return run(ctx, "put %s %s", private(t, "write", string(data)), at(p))
		},
		Rename: func(ctx context.Context, from, to string) error { return run(ctx, "rename %s %s", at(from), at(to)) },
		Remove: func(ctx context.Context, p string) error { return run(ctx, "rm %s", at(p)) },
		Refused: func(err error) bool {
			return err != nil && strings.Contains(strings.ToLower(err.Error()), "permission denied")
		},
	}
}

// Hand works in the web app's file browser. Refused is TritonDrive's
// answer that the file is kept by a retention or a legal hold.
func (f *FileAPI) Hand(name string) Hand {
	return Hand{Name: name, Read: f.Get, Remove: f.Remove,
		Write: func(ctx context.Context, p string, data []byte) error {
			_, err := f.Put(ctx, p, data, "replace")
			return err
		},
		Rename: func(ctx context.Context, from, to string) error {
			return f.call(ctx, "POST", "/move", map[string]string{"from": from, "to": to}, nil)
		},
		Refused: func(err error) bool {
			var e *APIError
			return errors.As(err, &e) && e.Status == http.StatusForbidden && strings.Contains(e.Body, `"code":"retained"`)
		},
	}
}
