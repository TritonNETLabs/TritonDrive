// Package crypto is Layer 2: the boundary where plaintext becomes ciphertext
// and back again. Specification: docs/architecture/layer2.md.
//
// Data flows through this layer in both directions. Writes are encrypted here
// before Layer 1 ever sees them; reads are decrypted here after Layer 1 hands
// the bytes back. Nothing below this line ever holds plaintext.
//
// # Construction (ADR-0010)
//
// Envelope encryption: every file gets a random 256-bit data key (DEK), stored
// only wrapped by a key-encryption key (KEK) -- see the keys sub-package.
// Rotating the KEK re-wraps DEKs, a small metadata update, rather than
// re-encrypting stored data.
//
// A file is a sequence of independently sealed AES-256-GCM frames, so any
// byte range can be fetched and verified on its own. Every block write draws a
// random salt, and the block's key is derived from the DEK and that salt, so a
// copy-on-write rewrite never reuses a key and nonce. Nonces are derived from
// the frame index and never stored. The salt is kept in Layer 3's trusted
// metadata (FileMeta), not in the block, so a provider cannot replay an old
// version of a block: its frames would fail authentication.
//
// # Geometry
//
// A frame is FrameSize (256 KiB) on the wire -- a multiple of Google's 256 KiB
// resumable-upload chunk -- holding FramePlaintextSize bytes of plaintext and
// a 16-byte tag. A block holds BlockFrames frames (64 by default: exactly
// 16 MiB on the wire; 16, 4 MiB, in files made before ADR-0071 and in
// files of small blocks). Every block but a file's last is full, so offsets map to
// blocks and frames by integer arithmetic.
package crypto

import "errors"

const (
	// FrameSize is the size of one sealed frame as stored.
	FrameSize = 256 * 1024

	// TagOverhead is the AES-GCM authentication tag appended to each frame.
	// The nonce is derived, not stored, so it costs nothing on the wire.
	TagOverhead = 16

	// FramePlaintextSize is how much plaintext fits in one frame.
	FramePlaintextSize = FrameSize - TagOverhead

	// DefaultBlockFrames is how many frames make a new file's block by
	// default: 64 x 256 KiB = 16 MiB on the wire (ADR-0071). Files from
	// before it keep the 4 MiB blocks they were made with.
	DefaultBlockFrames = 64

	// DefaultSmallBlockFrames is how many make a small block by default:
	// 16 x 256 KiB = 4 MiB, for files written in small scattered pieces or
	// by several writers at once (Options.SmallBlockFrames).
	DefaultSmallBlockFrames = 16

	// MinFrameSize is the smallest frame size the format accepts. Production
	// always writes FrameSize; smaller frames exist so tests can exercise
	// many frames and blocks with little data.
	MinFrameSize = 64

	// FormatVersion is the file format this build writes and reads.
	FormatVersion = 1

	// SaltSize, KeyIDSize and DEKSize are the sizes of a block salt, a file
	// key id and a data key.
	SaltSize  = 32
	KeyIDSize = 16
	DEKSize   = 32
)

// Errors returned by Layer 2, wrapped with detail. Errors from Layer 1 and
// from key management are passed through, so errors.Is works on them too.
var (
	// ErrAuth means ciphertext failed authentication even after re-reading
	// the whole, verified block: the metadata, the key or every stored copy
	// is wrong.
	ErrAuth = errors.New("crypto: authentication failed")

	// ErrInvalidMeta means file metadata is malformed or inconsistent.
	ErrInvalidMeta = errors.New("crypto: invalid file metadata")

	// ErrInvalidRange means a read range is negative or past the end of the
	// file.
	ErrInvalidRange = errors.New("crypto: invalid range")

	// ErrClosed means a Writer was used after Close or Abort.
	ErrClosed = errors.New("crypto: writer closed")

	// ErrBlob means a sealed blob is malformed: bad header, truncated, or
	// followed by extra bytes.
	ErrBlob = errors.New("crypto: invalid sealed blob")

	// ErrNoStore means a file operation was asked of an engine built without
	// a block store.
	ErrNoStore = errors.New("crypto: no block store")
)
