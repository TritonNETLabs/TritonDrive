package crypto

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
)

// takeGets returns the requests the store has seen and the ciphertext bytes
// they asked for, and starts counting afresh.
func (s *memStore) takeGets() (gets int, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gets, bytes = s.rangeGets+s.wholeGets, s.bytesRequested
	s.rangeGets, s.wholeGets, s.bytesRequested = 0, 0, 0
	return gets, bytes
}

// readAll reads r from off to the end in pieces of n bytes.
func readAll(t *testing.T, r *ReadAhead, off int64, n int) []byte {
	t.Helper()
	var out []byte
	buf := make([]byte, n)
	for {
		k, err := r.ReadAtContext(ctx, buf, off)
		out = append(out, buf[:k]...)
		off += int64(k)
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatalf("read at %d: %v", off, err)
		}
	}
}

func TestReadAheadSequential(t *testing.T) {
	f := newFixture(t)
	data := payload(1, 10*tBlock+30) // 11 blocks, the last one short
	m := f.write(data)
	file, err := f.e.Open(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := newGeometry(tFrame, tFrames)
	var cipher int64
	for i := range g.blocks(m.Size) {
		cipher += g.cipherLen(g.blockPlain(m.Size, i))
	}

	for _, piece := range []int{1, 16, tPlain, 100, tBlock, tBlock + 50, len(data)} {
		f.store.takeGets()
		if got := readAll(t, file.ReadAhead(), 0, piece); !bytes.Equal(got, data) {
			t.Fatalf("pieces of %d: wrong data", piece)
		}
		// The window grows 1, 2, 4 frames in the first block; every block
		// after is one request. Each byte is fetched once.
		gets, asked := f.store.takeGets()
		if gets > 11+2 || asked > cipher {
			t.Errorf("pieces of %d: %d requests for %d bytes; want at most 13 for %d", piece, gets, asked, cipher)
		}
	}

	// Without read-ahead, every small read is a request of its own.
	f.store.takeGets()
	buf := make([]byte, 16)
	for off := int64(0); off < m.Size; off += 16 {
		file.ReadAtContext(ctx, buf, off)
	}
	if gets, _ := f.store.takeGets(); gets < len(data)/16 {
		t.Fatalf("plain reads made only %d requests; the comparison is off", gets)
	}
}

func TestReadAheadRandomAccessFetchesOnlyWhatIsRead(t *testing.T) {
	f := newFixture(t)
	data := payload(2, 20*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	// Far apart and backwards: each read is random access.
	offsets := []int64{19*tBlock + 5, 15*tBlock + 40, 11 * tBlock, 7*tBlock + 100, 3*tBlock + 7, 30}
	read := func(read func([]byte, int64) (int, error)) (int, int64) {
		f.store.takeGets()
		for _, off := range offsets {
			buf := make([]byte, 20)
			if _, err := read(buf, off); err != nil || !bytes.Equal(buf, data[off:off+20]) {
				t.Fatalf("read at %d: %v", off, err)
			}
		}
		return f.store.takeGets()
	}
	plainGets, plainBytes := read(func(p []byte, off int64) (int, error) { return file.ReadAtContext(ctx, p, off) })
	aheadGets, aheadBytes := read(func(p []byte, off int64) (int, error) { return r.ReadAtContext(ctx, p, off) })
	if aheadGets != plainGets || aheadBytes != plainBytes {
		t.Fatalf("random reads: %d requests for %d bytes, plain reads %d for %d", aheadGets, aheadBytes, plainGets, plainBytes)
	}

	// After a seek, the reads that follow are sequential again.
	f.store.takeGets()
	if got := readAll(t, r, 12*tBlock+10, 16); !bytes.Equal(got, data[12*tBlock+10:]) {
		t.Fatal("read after a seek differs")
	}
	if gets, _ := f.store.takeGets(); gets > 8+3 {
		t.Fatalf("%d requests to read 8 blocks after a seek", gets)
	}
}

func TestReadAheadConcurrentReadsOutOfOrder(t *testing.T) {
	f := newFixture(t)
	data := payload(3, 16*tBlock+7)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()
	f.store.takeGets()
	const piece = 16
	pieces := (len(data) + piece - 1) / piece
	readPiece := func(k int) {
		buf := make([]byte, piece)
		off := int64(k * piece)
		n, err := r.ReadAtContext(ctx, buf, off)
		if (err != nil && err != io.EOF) || !bytes.Equal(buf[:n], data[off:off+int64(n)]) {
			t.Errorf("piece %d: %v", k, err)
		}
	}
	// Like an SFTP client: eight reads outstanding at a time, in order
	// overall, served in any order.
	for k := 0; k < pieces; k += 8 {
		var wg sync.WaitGroup
		for j := k; j < min(k+8, pieces); j++ {
			wg.Add(1)
			go func() { defer wg.Done(); readPiece(j) }()
		}
		wg.Wait()
	}
	// Reads served out of order sometimes fetch a frame twice: how often
	// depends on scheduling, and under the race detector runs here take
	// 35-53 requests. Four per block still catches thrashing (spans evicting
	// each other took 141) and is far below one per piece.
	if gets, _ := f.store.takeGets(); gets > 4*17 {
		t.Fatalf("%d requests for %d pieces of 17 blocks", gets, pieces)
	}

	// Readers running freely, however far apart, still read the right bytes.
	r = file.ReadAhead()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := g; k < pieces; k += 8 {
				readPiece(k)
			}
		}()
	}
	wg.Wait()
}

func TestReadAheadErrorsAndEnds(t *testing.T) {
	f := newFixture(t)
	data := payload(4, 3*tBlock)
	m := f.write(data)
	file, _ := f.e.Open(ctx, m)
	r := file.ReadAhead()

	// A failed fetch leaves nothing behind; the next read fetches again.
	f.store.set(func(s *memStore) { s.getErr = errors.New("offline") })
	if _, err := r.ReadAtContext(ctx, make([]byte, 10), 0); err == nil {
		t.Fatal("read through a failing store")
	}
	f.store.set(func(s *memStore) { s.getErr = nil })
	if got := readAll(t, r, 0, 10); !bytes.Equal(got, data) {
		t.Fatal("read after a failure differs")
	}

	// Frames that fail authentication fall back to the verified block.
	f.store.set(func(s *memStore) { s.rangeTamper = func(_ blockstore.BlockID, b []byte) []byte { return flip(b, 1) } })
	if got := readAll(t, file.ReadAhead(), 0, 10); !bytes.Equal(got, data) {
		t.Fatal("read with tampered ranges differs")
	}
	if st := f.e.Stats(); st.RangeFallbacks == 0 || st.AuthFailures != 0 {
		t.Fatalf("stats = %+v", st)
	}
	f.store.set(func(s *memStore) { s.rangeTamper = nil })

	buf := make([]byte, 50)
	if n, err := r.ReadAtContext(ctx, buf, int64(len(data))-20); n != 20 || err != io.EOF || !bytes.Equal(buf[:20], data[len(data)-20:]) {
		t.Fatalf("read over the end = %d, %v", n, err)
	}
	if n, err := r.ReadAtContext(ctx, buf, int64(len(data))); n != 0 || err != io.EOF {
		t.Fatalf("read at the end = %d, %v", n, err)
	}
	if _, err := r.ReadAtContext(ctx, buf, -1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset: %v", err)
	}
	if r.File() != file {
		t.Fatal("File")
	}
}

// A reader's first fetch is marked as such (ADR-0034), so a cache may fetch
// just its frames; the fetches after it, and random reads, are not.
func TestReadAheadMarksTheFirstFetch(t *testing.T) {
	f := newFixture(t)
	data := payload(3, 3*tBlock)
	m := f.write(data)
	file, err := f.e.Open(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	firsts := func() int {
		f.store.mu.Lock()
		defer f.store.mu.Unlock()
		n := f.store.firstReads
		f.store.firstReads = 0
		return n
	}
	firsts()
	if got := readAll(t, file.ReadAhead(), 0, 100); !bytes.Equal(got, data) {
		t.Fatal("wrong data")
	}
	if n := firsts(); n != 1 {
		t.Fatalf("%d fetches marked first for one reader, want 1", n)
	}
	// A head alone.
	head := make([]byte, 64)
	if _, err := file.ReadAhead().ReadAtContext(ctx, head, 0); err != nil || !bytes.Equal(head, data[:64]) {
		t.Fatalf("head: %v", err)
	}
	if n := firsts(); n != 1 {
		t.Fatalf("%d fetches marked first for a head, want 1", n)
	}
	// Random reads are not marked: a block read at random is fetched whole
	// and kept, as before.
	r := file.ReadAhead()
	r.ReadAtContext(ctx, head, 0)
	firsts()
	if _, err := r.ReadAtContext(ctx, head, 2*tBlock+7); err != nil {
		t.Fatal(err)
	}
	if n := firsts(); n != 0 {
		t.Fatalf("%d random reads marked first", n)
	}
	// Reading on after the seek starts a new run: its first fetch is marked
	// -- a program that reads a file's head and its tail reads each once.
	if _, err := r.ReadAtContext(ctx, head, 2*tBlock+7+64); err != nil {
		t.Fatal(err)
	}
	if n := firsts(); n != 1 {
		t.Fatalf("%d fetches marked first after a seek, want 1", n)
	}
}
