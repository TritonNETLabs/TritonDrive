package driver

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Mounter mounts shares on the node and unmounts them.
type Mounter interface {
	// Mounted says whether something is mounted at target. It reads the
	// mount table and does not look at target itself: a share whose
	// volume is locked would hold that look until the volume opens.
	Mounted(target string) (bool, error)
	// Mount mounts an NFS share, server:/share, at target.
	Mount(ctx context.Context, source, target string, options []string) error
	// Unmount unmounts what is mounted at target.
	Unmount(ctx context.Context, target string) error
}

// System mounts with mount(8) and the NFS helpers in the driver's image,
// in the node's mount namespace: the driver's pod shares kubelet's pods
// folder with bidirectional mount propagation.
type System struct{}

func (System) Mounted(target string) (bool, error) {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	return mountedIn(table, filepath.Clean(target)), nil
}

// mountTimeout bounds a mount: kubelet gives up on a call after two
// minutes, and calls again.
const mountTimeout = 110 * time.Second

func (System) Mount(ctx context.Context, source, target string, options []string) error {
	ctx, cancel := context.WithTimeout(ctx, mountTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "mount", "-t", "nfs", "-o", strings.Join(options, ","), source, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Unmount unmounts target, or, if that fails or does not end within 30
// seconds -- a share whose server is gone, or whose volume is locked, can
// hold it -- detaches it at once and lets it go when nothing uses it. The
// pod using it has stopped by now.
func (System) Unmount(ctx context.Context, target string) error {
	uctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(uctx, "umount", target).CombinedOutput()
	if err == nil {
		return nil
	}
	forced, ferr := exec.CommandContext(ctx, "umount", "-f", "-l", target).CombinedOutput()
	if ferr != nil {
		return fmt.Errorf("umount: %v: %s; umount -f -l: %v: %s", err, strings.TrimSpace(string(out)), ferr, strings.TrimSpace(string(forced)))
	}
	return nil
}

// mountedIn says whether a mount table, as /proc/self/mountinfo has it
// (proc(5)), has a mount at target.
func mountedIn(table []byte, target string) bool {
	for line := range bytes.Lines(table) {
		f := strings.Fields(string(line))
		if len(f) > 4 && unescape(f[4]) == target {
			return true
		}
	}
	return false
}

// unescape undoes the mount table's octal escapes: \040 for a space, \011
// a tab, \012 a newline and \134 a backslash.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if c, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(c))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
