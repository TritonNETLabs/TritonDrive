// Package pool makes a Layer 1 pool self-describing, so it can be imported on
// new hardware from the cloud alone (R7 in docs/architecture/layer1.md).
//
// Two kinds of object live in each backend under td/<pool-id>/:
//
//	sb                         the superblock: pool identity, backends,
//	                           profiles and the latest metadata snapshot
//	m/<gen>/<part>/<chunk>     metadata snapshot chunks: gzip-compressed,
//	                           checksummed, replicated to every backend
//
// Both are replicated to every backend, like the labels ZFS writes to every
// disk: any surviving account is enough to find and restore the pool. The
// changes made since a snapshot follow it in the journal (journal.go).
package pool

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/redundancy"
)

// FormatVersion is the pool format this build writes and the newest it reads.
const FormatVersion = 1

// ErrNoPool means no valid superblock for the pool was found on any backend.
var ErrNoPool = errors.New("pool: no pool found")

// NewID returns a fresh random pool id: 16 lowercase hex digits.
func NewID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("pool: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// BackendRef identifies one backend in a superblock. Credentials and other
// settings are never recorded: the superblock is readable by every provider.
type BackendRef struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Domain   string `json:"domain"`
}

// Superblock describes a pool. It is small, written whole to every backend,
// and self-checksummed.
type Superblock struct {
	Format         int                  `json:"format"`
	PoolID         string               `json:"pool_id"`
	Name           string               `json:"name"`
	Generation     uint64               `json:"generation"`
	Created        time.Time            `json:"created"`
	Updated        time.Time            `json:"updated"`
	Backends       []BackendRef         `json:"backends"`
	Profiles       []redundancy.Profile `json:"profiles"`
	DefaultProfile string               `json:"default_profile"`
	Snapshot       *SnapshotRef         `json:"snapshot,omitempty"`
	Checksum       string               `json:"checksum"`
}

// SnapshotRef locates one metadata snapshot.
type SnapshotRef struct {
	Generation uint64    `json:"generation"`
	Taken      time.Time `json:"taken"`
	Parts      []PartRef `json:"parts"`
}

// Part returns the named part, or false.
func (r SnapshotRef) Part(name string) (PartRef, bool) {
	for _, p := range r.Parts {
		if p.Name == name {
			return p, true
		}
	}
	return PartRef{}, false
}

// PartRef is one file in a snapshot: the placement database, or an
// attachment such as Layer 3's metadata database.
type PartRef struct {
	Name   string   `json:"name"`
	Size   int64    `json:"size"`   // bytes of the original file
	SHA256 string   `json:"sha256"` // of the original file
	Chunks []string `json:"chunks"` // SHA-256 of each stored, compressed chunk
}

func superblockObject(poolID string) backend.ObjectID {
	return backend.ObjectID(redundancy.PoolPrefix(poolID) + "sb")
}

func chunkObject(poolID string, gen uint64, part string, i int) backend.ObjectID {
	return backend.ObjectID(fmt.Sprintf("%sm/%d/%s/%d", redundancy.PoolPrefix(poolID), gen, part, i))
}

// sum computes the superblock's checksum: SHA-256 of its JSON with the
// checksum field empty.
func (sb Superblock) sum() string {
	sb.Checksum = ""
	raw, _ := json.Marshal(sb)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func (sb Superblock) marshal() []byte {
	sb.Checksum = sb.sum()
	raw, _ := json.MarshalIndent(sb, "", "  ")
	return raw
}

func parseSuperblock(raw []byte, poolID string) (Superblock, error) {
	var sb Superblock
	if err := json.Unmarshal(raw, &sb); err != nil {
		return Superblock{}, fmt.Errorf("superblock: %w", err)
	}
	if sb.Checksum != sb.sum() {
		return Superblock{}, fmt.Errorf("superblock: checksum mismatch")
	}
	if sb.PoolID != poolID {
		return Superblock{}, fmt.Errorf("superblock: belongs to pool %q, not %q", sb.PoolID, poolID)
	}
	if sb.Format < 1 || sb.Format > FormatVersion {
		return Superblock{}, fmt.Errorf("superblock: pool format %d; this build reads up to %d", sb.Format, FormatVersion)
	}
	return sb, nil
}

func validPartName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}
