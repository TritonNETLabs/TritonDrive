//go:build unix

package folder

import "golang.org/x/sys/unix"

// diskSpace reports the size of the filesystem holding path and the bytes
// available to an unprivileged writer.
func diskSpace(path string) (total, avail int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * int64(st.Bsize), int64(st.Bavail) * int64(st.Bsize), nil
}
