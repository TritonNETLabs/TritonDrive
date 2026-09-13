package blockstore

import "errors"

// Errors shared by every BlockStore implementation. Implementations wrap them
// with context, so callers compare with errors.Is.
var (
	// ErrNotFound means no block with that id is stored.
	ErrNotFound = errors.New("blockstore: block not found")

	// ErrIDMismatch means the data handed to Put does not hash to the id it
	// was put under.
	ErrIDMismatch = errors.New("blockstore: data does not match block id")

	// ErrEmptyBlock means Put was called with no data. An empty file has no
	// blocks; it never needs an empty one.
	ErrEmptyBlock = errors.New("blockstore: empty block")

	// ErrTooLarge means a block exceeds MaxBlockSize.
	ErrTooLarge = errors.New("blockstore: block too large")

	// ErrInvalidRange means a Get range is negative or extends past the end
	// of the block.
	ErrInvalidRange = errors.New("blockstore: invalid range")

	// ErrUnavailable means the block exists but cannot be read or written
	// right now: too few shards or backends are reachable. Retrying later may
	// succeed.
	ErrUnavailable = errors.New("blockstore: block unavailable")

	// ErrNoSpace means the pool cannot take the block: too few failure
	// domains have room for its shards. Like ENOSPC on a disk, it does not
	// heal by retrying; space must be freed or added.
	ErrNoSpace = errors.New("blockstore: no space left in pool")

	// ErrCorrupt means the block exists but every copy that could be reached
	// failed verification, so it cannot be returned. Unlike ErrUnavailable
	// this does not heal on its own.
	ErrCorrupt = errors.New("blockstore: block corrupt")

	// ErrLost means too few of the block's shards are left anywhere --
	// gone, or failing verification -- to rebuild it: it is lost for good,
	// unless missing shards come back. It is a kind of ErrCorrupt.
	ErrLost error = lost{}
)

type lost struct{}

func (lost) Error() string        { return "blockstore: block lost" }
func (lost) Is(target error) bool { return target == ErrCorrupt }
