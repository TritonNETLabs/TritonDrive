package redundancy

import (
	"bytes"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/blockstoretest"
)

// subsets calls fn with every subset of {0..n-1} of size at most k.
func subsets(n, k int, fn func([]int)) {
	var rec func(start int, cur []int)
	rec = func(start int, cur []int) {
		fn(cur)
		if len(cur) == k {
			return
		}
		for i := start; i < n; i++ {
			rec(i+1, append(cur, i))
		}
	}
	rec(0, nil)
}

func TestRSSurvivesEveryErasureUpToParity(t *testing.T) {
	for _, g := range [][2]int{{1, 1}, {2, 1}, {3, 2}, {4, 2}, {6, 3}} {
		k, m := g[0], g[1]
		cd, err := codecFor(SchemeReedSolomon, k, m)
		if err != nil {
			t.Fatal(err)
		}
		for _, size := range []int{1, k, k + 1, 1000, 256*1024 + 17} {
			_, data := blockstoretest.NewBlock(uint64(size*k+m), size)
			shards, err := cd.encode(data)
			if err != nil {
				t.Fatalf("%d+%d size %d: encode: %v", k, m, size, err)
			}
			if len(shards) != k+m {
				t.Fatalf("%d+%d: %d shards", k, m, len(shards))
			}
			for _, s := range shards {
				if len(s) != len(shards[0]) {
					t.Fatalf("%d+%d: unequal shard lengths", k, m)
				}
			}
			subsets(k+m, m, func(lost []int) {
				work := make([][]byte, len(shards))
				for i := range shards {
					work[i] = bytes.Clone(shards[i])
				}
				for _, i := range lost {
					work[i] = nil
				}
				if err := cd.reconstruct(work); err != nil {
					t.Fatalf("%d+%d size %d lost %v: reconstruct: %v", k, m, size, lost, err)
				}
				for i := range shards {
					if !bytes.Equal(work[i], shards[i]) {
						t.Fatalf("%d+%d size %d lost %v: shard %d rebuilt wrong", k, m, size, lost, i)
					}
				}
				got, err := cd.join(work, int64(size))
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("%d+%d size %d lost %v: join wrong (%v)", k, m, size, lost, err)
				}
			})
		}
	}
}

func TestRSFailsBeyondParity(t *testing.T) {
	cd, _ := codecFor(SchemeReedSolomon, 3, 2)
	_, data := blockstoretest.NewBlock(1, 5000)
	shards, _ := cd.encode(data)
	shards[0], shards[2], shards[4] = nil, nil, nil
	if err := cd.reconstruct(shards); err == nil {
		t.Fatal("reconstruct succeeded with 3 of 5 shards lost on 3+2")
	}
}

func TestRSDataShardLayout(t *testing.T) {
	// Range reads depend on data shard i holding block bytes [i*S, (i+1)*S).
	cd, _ := codecFor(SchemeReedSolomon, 4, 2)
	_, data := blockstoretest.NewBlock(2, 10_001)
	shards, _ := cd.encode(data)
	S := len(shards[0])
	for i := 0; i < 4; i++ {
		lo, hi := i*S, min((i+1)*S, len(data))
		if !bytes.Equal(shards[i][:hi-lo], data[lo:hi]) {
			t.Fatalf("data shard %d does not hold bytes [%d,%d)", i, lo, hi)
		}
	}
	for _, b := range shards[3][len(data)-3*S:] {
		if b != 0 {
			t.Fatal("last data shard padding is not zero")
		}
	}
}

func TestRSEncodeDoesNotTouchInput(t *testing.T) {
	cd, _ := codecFor(SchemeReedSolomon, 3, 2)
	_, data := blockstoretest.NewBlock(3, 1000)
	// Spare capacity is what klauspost/reedsolomon would write parity into.
	buf := make([]byte, len(data), len(data)*3)
	copy(buf, data)
	spare := buf[:cap(buf)]
	for i := len(data); i < len(spare); i++ {
		spare[i] = 0xee
	}
	if _, err := cd.encode(buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, data) {
		t.Fatal("encode modified the input")
	}
	for i := len(data); i < len(spare); i++ {
		if spare[i] != 0xee {
			t.Fatal("encode wrote into the input's spare capacity")
		}
	}
}

func TestReplicaCodec(t *testing.T) {
	cd, _ := codecFor(SchemeReplica, 1, 2)
	data := []byte("replicated")
	shards, _ := cd.encode(data)
	if len(shards) != 3 {
		t.Fatalf("%d replicas", len(shards))
	}
	shards[0], shards[1] = nil, nil
	if err := cd.reconstruct(shards); err != nil {
		t.Fatal(err)
	}
	got, err := cd.join(shards, int64(len(data)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("join = %q, %v", got, err)
	}
	if err := cd.reconstruct(make([][]byte, 3)); err == nil {
		t.Fatal("reconstruct with no replicas succeeded")
	}
}

func TestCodecForUnknownScheme(t *testing.T) {
	if _, err := codecFor("raid5", 2, 1); err == nil {
		t.Fatal("unknown scheme accepted")
	}
}

func FuzzRSRoundTrip(f *testing.F) {
	f.Add([]byte("hello"), uint8(2), uint8(1), uint8(0))
	f.Add(bytes.Repeat([]byte{7}, 4097), uint8(4), uint8(2), uint8(5))
	f.Fuzz(func(t *testing.T, data []byte, k, m, lose uint8) {
		if len(data) == 0 {
			return
		}
		dk, dm := int(k%8)+1, int(m%4)+1
		cd, err := codecFor(SchemeReedSolomon, dk, dm)
		if err != nil {
			t.Fatal(err)
		}
		shards, err := cd.encode(data)
		if err != nil {
			t.Fatal(err)
		}
		// Lose up to dm shards, chosen from the bits of lose.
		lost := 0
		for i := range shards {
			if lost < dm && lose&(1<<(i%8)) != 0 {
				shards[i] = nil
				lost++
			}
		}
		if err := cd.reconstruct(shards); err != nil {
			t.Fatal(err)
		}
		got, err := cd.join(shards, int64(len(data)))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("round trip failed: %v", err)
		}
	})
}
