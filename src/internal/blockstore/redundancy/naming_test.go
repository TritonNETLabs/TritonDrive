package redundancy

import (
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

func TestShardNameRoundTrip(t *testing.T) {
	id := blockstore.Sum([]byte("x"))
	for _, n := range []shardName{
		{Block: id, Gen: 0, Scheme: SchemeReedSolomon, K: 2, M: 1, Size: 4 << 20, Index: 0},
		{Block: id, Gen: 3, Scheme: SchemeReedSolomon, K: 8, M: 2, Size: 1, Index: 9},
		{Block: id, Gen: 12, Scheme: SchemeReplica, K: 1, M: 2, Size: 777, Index: 2},
		{Block: id, Gen: 0, Scheme: SchemeReplica, K: 1, M: 0, Size: blockstore.MaxBlockSize, Index: 0},
	} {
		obj := shardObject("pool-1", n)
		if !strings.HasPrefix(string(obj), "td/pool-1/b/") {
			t.Fatalf("%s is not under the pool's shard prefix", obj)
		}
		got, ok := parseShardName("pool-1", obj)
		if !ok || got != n {
			t.Fatalf("round trip of %+v: %+v %v", n, got, ok)
		}
	}
}

func TestShardNameRejectsWhatWeNeverWrite(t *testing.T) {
	id := blockstore.Sum([]byte("x")).String()
	pre := "td/p/b/"
	for _, obj := range []string{
		"readme.txt",
		"td/other/b/" + id + "_0_rs_2_1_100_0", // another pool
		"td/p/m/" + id + "_0_rs_2_1_100_0",     // not the shard prefix
		pre + id,
		pre + id + "_0_rs_2_1_100",     // too few parts
		pre + id + "_0_rs_2_1_100_0_9", // too many
		pre + "zz" + id[2:] + "_0_rs_2_1_100_0",
		pre + id + "_00_rs_2_1_100_0",     // non-canonical number
		pre + id + "_-1_rs_2_1_100_0",     // negative
		pre + id + "_0_raid_2_1_100_0",    // unknown scheme
		pre + id + "_0_replica_2_1_100_0", // replica must have k = 1
		pre + id + "_0_rs_2_0_100_0",      // rs needs parity
		pre + id + "_0_rs_0_1_100_0",      // rs needs data
		pre + id + "_0_rs_2_1_100_3",      // index out of range
		pre + id + "_0_rs_2_1_0_0",        // empty block
		pre + id + "_0_rs_200_57_100_0",   // too many shards
		pre + id + "_0_rs_2_1_99999999999_0",
	} {
		if n, ok := parseShardName("p", backend.ObjectID(obj)); ok {
			t.Errorf("parseShardName(%q) accepted it: %+v", obj, n)
		}
	}
}

func TestValidatePoolID(t *testing.T) {
	for _, ok := range []string{"a", "pool-1", "0123456789abcdef", strings.Repeat("a", 64)} {
		if err := ValidatePoolID(ok); err != nil {
			t.Errorf("ValidatePoolID(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Pool", "a/b", "a_b", "a b", strings.Repeat("a", 65)} {
		if err := ValidatePoolID(bad); err == nil {
			t.Errorf("ValidatePoolID(%q) accepted", bad)
		}
	}
}
