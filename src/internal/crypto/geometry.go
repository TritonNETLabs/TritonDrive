package crypto

import (
	"fmt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// geometry is the frame and block layout of a file.
type geometry struct {
	frame  int64 // bytes of one full frame on the wire
	plain  int64 // plaintext bytes in one full frame
	frames int64 // frames in one full block
	block  int64 // plaintext bytes in one full block
}

func newGeometry(frameSize, blockFrames int) (geometry, error) {
	if frameSize < MinFrameSize || frameSize > FrameSize {
		return geometry{}, fmt.Errorf("frame size %d outside [%d, %d]", frameSize, MinFrameSize, FrameSize)
	}
	if blockFrames < 1 || int64(blockFrames)*int64(frameSize) > blockstore.MaxBlockSize {
		return geometry{}, fmt.Errorf("%d frames of %d bytes do not fit a block (1..%d bytes)",
			blockFrames, frameSize, blockstore.MaxBlockSize)
	}
	g := geometry{frame: int64(frameSize), plain: int64(frameSize - TagOverhead), frames: int64(blockFrames)}
	g.block = g.plain * g.frames
	return g, nil
}

// blocks is how many blocks a file of size bytes has.
func (g geometry) blocks(size int64) int64 { return (size + g.block - 1) / g.block }

// blockPlain is the plaintext length of block i of a file of size bytes.
func (g geometry) blockPlain(size, i int64) int64 { return min(g.block, size-i*g.block) }

// framesIn is how many frames hold plain bytes.
func (g geometry) framesIn(plain int64) int64 { return (plain + g.plain - 1) / g.plain }

// framePlain is the plaintext length of frame f of a block holding plain bytes.
func (g geometry) framePlain(plain, f int64) int64 { return min(g.plain, plain-f*g.plain) }

// cipherLen is the stored length of a block holding plain bytes.
func (g geometry) cipherLen(plain int64) int64 { return plain + g.framesIn(plain)*TagOverhead }
