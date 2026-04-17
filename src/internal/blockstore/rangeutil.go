package blockstore

import "fmt"

// ResolveRange turns a Get(offset, length) request against a block of size
// bytes into the half-open byte interval [start, end).
//
// length -1 means "to the end". The range must lie entirely inside the block;
// a zero-length range at any offset up to size is allowed.
func ResolveRange(size, offset, length int64) (start, end int64, err error) {
	if offset < 0 || offset > size {
		return 0, 0, fmt.Errorf("%w: offset %d in block of %d bytes", ErrInvalidRange, offset, size)
	}
	if length == -1 {
		return offset, size, nil
	}
	if length < 0 {
		return 0, 0, fmt.Errorf("%w: length %d", ErrInvalidRange, length)
	}
	if length > size-offset {
		return 0, 0, fmt.Errorf("%w: %d bytes at offset %d in block of %d bytes", ErrInvalidRange, length, offset, size)
	}
	return offset, offset + length, nil
}

// IsWhole reports whether [start, end) covers a whole block of size bytes.
func IsWhole(size, start, end int64) bool {
	return start == 0 && end == size
}

// Slice applies a Get(offset, length) request to a whole block held in memory
// and returns a copy of the requested bytes.
func Slice(block []byte, offset, length int64) ([]byte, error) {
	start, end, err := ResolveRange(int64(len(block)), offset, length)
	if err != nil {
		return nil, err
	}
	out := make([]byte, end-start)
	copy(out, block[start:end])
	return out, nil
}
