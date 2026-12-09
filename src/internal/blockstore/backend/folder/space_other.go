//go:build !unix

package folder

import "github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"

// diskSpace is not implemented off Unix; the daemon runs on Linux. Usage then
// reports "not supported" and the pool relies on a configured quota.
func diskSpace(string) (int64, int64, error) { return 0, 0, backend.ErrNotSupported }
