// Package crypto defines Layer 2: the boundary where plaintext becomes
// ciphertext and back again.
//
// Data flows through this layer in both directions. Writes are encrypted here
// before Layer 1 ever sees them; reads are decrypted here after Layer 1 hands
// the bytes back. Nothing below this line ever holds plaintext.
//
// # Construction
//
// Envelope encryption. Every file gets a random 32-byte data key (DEK) that
// encrypts its contents with AES-256-GCM. The DEK is wrapped by a long-lived
// key-encryption key (KEK) held in a KMS or HSM -- see the keys sub-package.
// Rotating the KEK re-wraps DEKs, a small metadata update, rather than
// re-encrypting stored data.
//
// # Framing
//
// A file is not one AEAD stream. It is a sequence of independently sealed
// frames, which is what makes range reads and media seeking possible: only the
// frames covering the requested byte range are fetched and opened. Each frame
// is authenticated separately, and its additional data binds the file
// identity, the frame index and the total frame count, so frames cannot be
// reordered, swapped between files, or silently truncated.
package crypto

// Frame geometry.
//
// FrameSize is 256 KiB on the wire, which is deliberate: Google's resumable
// upload protocol requires chunk sizes to be multiples of 256 KiB, so frames
// tile upload chunks exactly.
//
// Frames nest inside Layer 1 blocks. A block is a whole number of frames, so
// mapping a plaintext byte range to frames, and frames to blocks, stays exact
// arithmetic with no partial-frame edge cases.
const (
	// FrameSize is the size of one sealed frame as stored.
	FrameSize = 256 * 1024

	// TagOverhead is the AES-GCM authentication tag appended to each frame.
	// The nonce is derived, not stored, so it costs nothing on the wire.
	TagOverhead = 16

	// FramePlaintextSize is how much plaintext fits in one frame.
	FramePlaintextSize = FrameSize - TagOverhead
)
