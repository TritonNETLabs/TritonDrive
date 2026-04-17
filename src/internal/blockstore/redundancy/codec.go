package redundancy

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/klauspost/reedsolomon"
)

// codec turns a block into shards and back. Shards always have equal length.
type codec interface {
	// encode splits data into TotalShards shards. It does not modify or
	// retain data.
	encode(data []byte) ([][]byte, error)

	// reconstruct fills every nil entry of shards in place. At least
	// RequiredShards entries must be non-nil and intact.
	reconstruct(shards [][]byte) error

	// join reassembles the first size bytes of the block from complete
	// data shards.
	join(shards [][]byte, size int64) ([]byte, error)
}

func codecFor(scheme Scheme, dataShards, parityShards int) (codec, error) {
	switch scheme {
	case SchemeReplica:
		return replicaCodec{copies: dataShards + parityShards}, nil
	case SchemeReedSolomon:
		enc, err := rsEncoder(dataShards, parityShards)
		if err != nil {
			return nil, err
		}
		return rsCodec{enc: enc, data: dataShards}, nil
	default:
		return nil, fmt.Errorf("unknown scheme %q", scheme)
	}
}

// replicaCodec: every shard is the whole block.
type replicaCodec struct{ copies int }

func (c replicaCodec) encode(data []byte) ([][]byte, error) {
	shards := make([][]byte, c.copies)
	for i := range shards {
		shards[i] = data // backends copy on Put; nothing writes through this
	}
	return shards, nil
}

func (c replicaCodec) reconstruct(shards [][]byte) error {
	var good []byte
	for _, s := range shards {
		if s != nil {
			good = s
			break
		}
	}
	if good == nil {
		return fmt.Errorf("no replica available")
	}
	for i := range shards {
		if shards[i] == nil {
			shards[i] = good
		}
	}
	return nil
}

func (c replicaCodec) join(shards [][]byte, size int64) ([]byte, error) {
	for _, s := range shards {
		if s != nil {
			if int64(len(s)) < size {
				return nil, fmt.Errorf("replica is %d bytes, block is %d", len(s), size)
			}
			return bytes.Clone(s[:size]), nil
		}
	}
	return nil, fmt.Errorf("no replica available")
}

// rsCodec is Reed-Solomon via klauspost/reedsolomon: SIMD-accelerated, the
// library MinIO uses. Data shard i holds block bytes [i*S, (i+1)*S), which is
// what lets a range read fetch only the data shards it overlaps.
type rsCodec struct {
	enc  reedsolomon.Encoder
	data int
}

func (c rsCodec) encode(data []byte) ([][]byte, error) {
	// Split slices its input and may use spare capacity for parity, so give
	// it a private copy rather than the caller's buffer.
	buf := bytes.Clone(data)
	shards, err := c.enc.Split(buf)
	if err != nil {
		return nil, err
	}
	if err := c.enc.Encode(shards); err != nil {
		return nil, err
	}
	return shards, nil
}

func (c rsCodec) reconstruct(shards [][]byte) error {
	return c.enc.Reconstruct(shards)
}

func (c rsCodec) join(shards [][]byte, size int64) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(int(size))
	if err := c.enc.Join(&out, shards, int(size)); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Encoders build Galois-field matrices on creation; reuse one per geometry.
var (
	rsMu    sync.Mutex
	rsCache = map[[2]int]reedsolomon.Encoder{}
)

func rsEncoder(data, parity int) (reedsolomon.Encoder, error) {
	rsMu.Lock()
	defer rsMu.Unlock()
	key := [2]int{data, parity}
	if enc, ok := rsCache[key]; ok {
		return enc, nil
	}
	enc, err := reedsolomon.New(data, parity)
	if err != nil {
		return nil, fmt.Errorf("reed-solomon %d+%d: %w", data, parity, err)
	}
	rsCache[key] = enc
	return enc, nil
}
