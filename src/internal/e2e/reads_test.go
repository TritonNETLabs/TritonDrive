package e2e

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/cache"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
)

// getCalls sums every provider's Get requests.
func (e *env) getCalls() int {
	n := 0
	for _, p := range e.providers {
		n += p.Calls(memory.OpGet)
	}
	return n
}

// network makes every provider answer after latency, its downloads sharing
// link (nil: unlimited).
func (e *env) network(latency time.Duration, link *memory.Link) {
	for _, p := range e.providers {
		p.SetLatency(latency)
		p.SetDownload(link)
	}
}

// readMeasure is one run of reads from a cold cache.
type readMeasure struct {
	big, small         time.Duration
	bigGets, smallGets int
	blocks             int         // blocks of the large file
	cache              cache.Stats // after both
	packsReadWhole     uint64
}

func (m readMeasure) String() string {
	return fmt.Sprintf("48 MiB file %v (%.1f MB/s, %d requests, %d blocks fetched ahead, %d used); 150 small files %v (%d requests, %d packs read whole, %d neighbours kept)",
		m.big.Round(time.Millisecond), 48*(1<<20)/m.big.Seconds()/1e6, m.bigGets, m.cache.Prefetched, m.cache.AheadUsed,
		m.small.Round(time.Millisecond), m.smallGets, m.packsReadWhole, m.cache.Kept)
}

// measureReads writes a 48 MiB file and 150 small files, empties the cache,
// puts the providers behind latency and link, and reads everything back:
// the large file from start to end in 32 KiB pieces, as HTTP servers and
// io.Copy read; then the small files one after another, as a folder is
// copied out. Real block sizes; small files packed.
func measureReads(t *testing.T, latency time.Duration, link *memory.Link) readMeasure {
	e := newEnv(t, 3,
		withL2(func(o *crypto.Options) { o.FrameSize, o.BlockFrames = 0, 0 }),
		withCache(cache.Options{MaxBytes: 1 << 30, Pack: &cache.PackOptions{}}))
	big := payload(1, 48<<20)
	bigMeta := e.write(big)
	var smalls [][]byte
	var smallMetas []crypto.FileMeta
	for i := range 150 {
		data := payload(uint64(100+i), 4<<10+(i*997)%(36<<10))
		smalls = append(smalls, data)
		smallMetas = append(smallMetas, e.write(data))
	}
	if err := e.stack.Cache.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	e.dropCache()
	e.network(latency, link)
	var m readMeasure

	gets := e.getCalls()
	start := time.Now()
	f, err := e.l2.Open(ctx, bigMeta)
	if err != nil {
		t.Fatal(err)
	}
	r := f.ReadAhead()
	defer r.Close()
	var got bytes.Buffer
	buf := make([]byte, 32<<10)
	for off := int64(0); ; {
		n, err := r.ReadAtContext(ctx, buf, off)
		got.Write(buf[:n])
		off += int64(n)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	m.big, m.bigGets = time.Since(start), e.getCalls()-gets
	if !bytes.Equal(got.Bytes(), big) {
		t.Fatal("the large file read back wrong")
	}
	m.blocks = len(bigMeta.Blocks)

	gets = e.getCalls()
	start = time.Now()
	for i, meta := range smallMetas {
		data, err := e.l2.Read(ctx, meta, 0, -1)
		if err != nil || !bytes.Equal(data, smalls[i]) {
			t.Fatalf("small file %d: %v", i, err)
		}
	}
	m.small, m.smallGets = time.Since(start), e.getCalls()-gets
	m.cache, m.packsReadWhole = e.stack.Cache.Stats(), e.stack.Redundancy.Stats().PacksReadWhole
	return m
}

// TestReadSpeedOverASlowProvider measures reads where cloud latency shows,
// over two networks: 50 ms a request with unlimited bandwidth, and 150 ms
// a request with the three accounts sharing a 100 Mbit/s line (ADR-0023).
//
// It checks what fetching ahead does -- blocks fetched before they are read
// and none wasted, a pack read whole for the small files, in three requests
// instead of 150 -- and, without the race detector, times against bounds
// that reading one block after another cannot beat: a reader that fetched
// each block only when it got there would wait the latency once per block
// at least, on top of the time the line takes to carry the file; small
// files read one by one would wait it once per file. Under the race
// detector, decrypting the file alone takes longer than those bounds.
func TestReadSpeedOverASlowProvider(t *testing.T) {
	if testing.Short() {
		t.Skip("measures time")
	}
	for _, n := range []struct {
		name    string
		latency time.Duration
		link    *memory.Link
		carry   time.Duration // the line's time for 48 MiB
	}{
		{"50 ms, unlimited:  ", 50 * time.Millisecond, nil, 0},
		{"150 ms, 100 Mbit/s:", 150 * time.Millisecond, memory.NewLink(12_500_000), time.Duration(48 << 20 * int64(time.Second) / 12_500_000)},
	} {
		m := measureReads(t, n.latency, n.link)
		t.Logf("%s %v", n.name, m)
		if m.cache.Prefetched == 0 || m.cache.AheadUnused != 0 {
			t.Errorf("%s fetched %d blocks ahead, %d of them evicted unread", n.name, m.cache.Prefetched, m.cache.AheadUnused)
		}
		if m.smallGets > 10 || m.packsReadWhole == 0 || m.cache.Kept == 0 {
			t.Errorf("%s the small files took %d requests, %d packs read whole, %d neighbours kept", n.name, m.smallGets, m.packsReadWhole, m.cache.Kept)
		}
		if raceEnabled {
			continue
		}
		if serial := time.Duration(m.blocks)*n.latency + n.carry; m.big >= serial {
			t.Errorf("%s the large file took %v; one block after another takes %v at least", n.name, m.big, serial)
		}
		if serial := 150 * n.latency; m.small*5 >= serial {
			t.Errorf("%s the small files took %v; one by one takes %v at least", n.name, m.small, serial)
		}
	}
}
