package sftp

import (
	"errors"
	"os"
	"testing"

	"github.com/pkg/sftp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestOtherProtocolsLocks: another protocol's lock refuses SFTP reads and
// writes over its range, and renaming or deleting its file, with
// permission denied (ADR-0028).
func TestOtherProtocolsLocks(t *testing.T) {
	e := newEnv(t)
	if err := e.vol.WriteFile(ctx, "docs/a.txt", []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	a, _ := e.vol.Stat(ctx, "docs/a.txt")
	smb := vfs.LockOwner{Protocol: "smb", ID: 1}
	if err := e.vol.Lock(ctx, a.ID, vfs.Lock{Owner: smb, Kind: vfs.ExclusiveLock, Start: 0, End: 4}, false); err != nil {
		t.Fatal(err)
	}
	denied := func(what string, err error) {
		t.Helper()
		// The client makes the status os.ErrPermission, where it can.
		var se *sftp.StatusError
		if !errors.Is(err, os.ErrPermission) && !(errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxPermissionDenied) {
			t.Fatalf("%s: %v, want permission denied", what, err)
		}
	}
	alice := e.client("alice", "pw-a")
	f, err := alice.OpenFile("/docs/a.txt", os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_, err = f.ReadAt(buf, 0)
	denied("a read of the locked range", err)
	if n, err := f.ReadAt(buf, 6); err != nil || string(buf[:n]) != "world" {
		t.Fatalf("a read past the lock = %q, %v", buf[:n], err)
	}
	_, err = f.WriteAt([]byte("x"), 4)
	denied("a write in the locked range", err)
	if _, err := f.WriteAt([]byte("W"), 6); err != nil {
		t.Fatalf("a write past the lock: %v", err)
	}
	f.Close()
	denied("a rename", alice.Rename("/docs/a.txt", "/docs/b.txt"))
	denied("a delete", alice.Remove("/docs/a.txt"))
	e.vol.Unlock(a.ID, smb, 0, vfs.MaxOffset)
	if err := alice.Remove("/docs/a.txt"); err != nil {
		t.Fatalf("a delete once unlocked: %v", err)
	}
}
