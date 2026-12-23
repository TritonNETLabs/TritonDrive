package scenarios

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeSMBShareAfterUserDeleted: a user with an SMB password is deleted,
// and a share made for the bench's user straight after, while Samba is
// still told of the first change. The new share mounts over SMB within 10
// s, not at Samba's next minute, and the file in it reads right. Three
// times, as it is a matter of timing, each on a connection of its own.
func TestSmokeSMBShareAfterUserDeleted(t *testing.T) {
	r := bench.Start(t, "smoke", "smb", "a share made after a user is deleted")
	ctx := r.Ctx
	for i := range 3 {
		gone := s3User(r, fmt.Sprintf("smb-gone-%d", i))
		if err := gone.NewSMBPassword(ctx); err != nil {
			r.Fatalf("making %s an SMB password: %v", gone.Creds.User, err)
		}
		time.Sleep(3 * time.Second) // Samba knows the user, and is idle
		share := fmt.Sprintf("smb-new-%d", i)
		folder := "/" + share
		data := random(10 << 10)
		if err := r.B.VolumeFiles().Mkdir(ctx, folder); err != nil {
			r.Fatalf("making the share's folder: %v", err)
		}
		t.Cleanup(func() { r.B.VolumeFiles().Remove(context.Background(), folder) })
		if _, err := r.B.VolumeFiles().Put(ctx, folder+"/file.bin", data, "fail"); err != nil {
			r.Fatalf("writing the share's file: %v", err)
		}
		dropShare(r, share)

		if err := r.B.API(ctx, "DELETE", "/api/users/"+gone.Creds.User, nil, nil); err != nil {
			r.Fatalf("deleting %s: %v", gone.Creds.User, err)
		}
		if err := r.B.API(ctx, "POST", "/api/shares", map[string]any{"name": share, "volume": r.B.Creds.Volume, "path": folder,
			"access": []map[string]any{{"user": r.B.Creds.User, "writable": true}}}, nil); err != nil {
			r.Fatalf("making the share: %v", err)
		}
		c := r.B.OnShare(share).SMBKernel(t)
		var dir string
		var off func() error
		r.Measure("a share made after a user is deleted, until it mounts over SMB", 0, 0, func() (runner.Ops, error) {
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				var err error
				if dir, off, err = c.Mount(ctx); err == nil {
					return nil, nil
				}
				if time.Now().After(deadline) {
					return nil, fmt.Errorf("it doesn't mount 10 s on: %w", err)
				}
			}
		})
		if got, err := os.ReadFile(filepath.Join(dir, "file.bin")); err != nil || !bytes.Equal(got, data) {
			r.Errorf("the new share's file over SMB: %d bytes %v, want the %d written", len(got), err, len(data))
		}
		if err := off(); err != nil {
			r.Fatalf("unmounting the new share: %v", err)
		}
	}
}

// TestSmokeSMBShareMadeWhileConnected: with the bench's share mounted over
// SMB, a second share is made for the same user. It mounts within 10 s on
// the connection the client has, as Linux's client shares one between
// mounts; its file reads right, and the first mount works on.
func TestSmokeSMBShareMadeWhileConnected(t *testing.T) {
	r := bench.Start(t, "smoke", "smb", "a share made while connected")
	ctx := r.Ctx
	const share, folder = "smb-later", "/smb-later"
	data := random(10 << 10)
	files := r.B.VolumeFiles()
	if err := files.Mkdir(ctx, folder); err != nil {
		r.Fatalf("making the share's folder: %v", err)
	}
	t.Cleanup(func() { files.Remove(context.Background(), folder) })
	if _, err := files.Put(ctx, folder+"/file.bin", data, "fail"); err != nil {
		r.Fatalf("writing the share's file: %v", err)
	}
	first, err := r.B.MountedHand(ctx, t, r.B.SMBKernel(t))
	if err != nil {
		r.Fatalf("mounting the bench's share: %v", err)
	}
	const before = "smb-connected.txt"
	if _, err := files.Put(ctx, path.Join(r.B.Creds.Folder, before), data, "replace"); err != nil {
		r.Fatalf("writing a file to the bench's share: %v", err)
	}
	t.Cleanup(func() { files.Remove(context.Background(), path.Join(r.B.Creds.Folder, before)) })
	if _, err := first.Read(ctx, before); err != nil {
		r.Fatalf("reading over the first mount: %v", err)
	}

	dropShare(r, share)
	if err := r.B.API(ctx, "POST", "/api/shares", map[string]any{"name": share, "volume": r.B.Creds.Volume, "path": folder,
		"access": []map[string]any{{"user": r.B.Creds.User, "writable": true}}}, nil); err != nil {
		r.Fatalf("making the share: %v", err)
	}
	later := r.B.OnShare(share).SMBKernelAs(t, "later")
	var second runner.Hand
	r.Measure("a share made while connected, until it mounts over SMB", 0, 0, func() (runner.Ops, error) {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			var err error
			if second, err = r.B.MountedHand(ctx, t, later); err == nil {
				return nil, nil
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("it doesn't mount 10 s on: %w", err)
			}
		}
	})
	if got, err := second.Read(ctx, "file.bin"); err != nil || !bytes.Equal(got, data) {
		r.Errorf("the new share's file over SMB: %d bytes %v, want the %d written", len(got), err, len(data))
	}
	if got, err := first.Read(ctx, before); err != nil || !bytes.Equal(got, data) {
		r.Errorf("the first mount once the second is there: %d bytes %v, want the %d written", len(got), err, len(data))
	}
}
