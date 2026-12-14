package s3

import (
	"bytes"
	"crypto/rand"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
)

// Parts of one size are written in place, in one staging file the upload's
// parts share, and completing parts 1 to n puts that file in place without
// copying (ADR-0035).
func TestMultipartInPlace(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	upload := func(key string, parts [][]byte) (*string, []string) {
		t.Helper()
		cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String(key)})
		if err != nil {
			t.Fatal(err)
		}
		etags := make([]string, len(parts))
		var wg sync.WaitGroup
		for i, data := range parts { // all at once, as clients send them
			wg.Add(1)
			go func() {
				defer wg.Done()
				up, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String(key), UploadId: cm.UploadId,
					PartNumber: aws.Int32(int32(i + 1)), Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data)))})
				if err != nil {
					t.Errorf("part %d: %v", i+1, err)
					return
				}
				etags[i] = *up.ETag
			}()
		}
		wg.Wait()
		return cm.UploadId, etags
	}
	complete := func(key string, id *string, nums []int32, etags []string) error {
		var ps []types.CompletedPart
		for _, n := range nums {
			ps = append(ps, types.CompletedPart{PartNumber: aws.Int32(n), ETag: aws.String(etags[n-1])})
		}
		_, err := a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String(key), UploadId: id,
			MultipartUpload: &types.CompletedMultipartUpload{Parts: ps}})
		return err
	}
	parts := make([][]byte, 4)
	for i := range parts {
		parts[i] = make([]byte, 5<<20)
		rand.Read(parts[i])
	}
	parts[3] = parts[3][:1<<20+77] // the last, shorter

	// Parts 1 to 4: in place. Only the last part is a file of its own.
	// What completing stores: in place, the last part and the cut end; a
	// copy, every block again.
	id, etags := upload("inplace.bin", parts)
	area, err := e.vol.Uploads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for n, wantSize := range map[int32]int64{1: 0, 2: 0, 3: 0, 4: int64(len(parts[3]))} {
		if st, err := area.Stat(ctx, partName(*id, n)); err != nil || st.Size != wantSize {
			t.Fatalf("part %d's file: %d bytes, %v; want %d", n, st.Size, err, wantSize)
		}
	}
	before := e.fsys.Stats().BlocksWritten
	if err := complete("inplace.bin", id, []int32{1, 2, 3, 4}, etags); err != nil {
		t.Fatal(err)
	}
	inPlace := e.fsys.Stats().BlocksWritten - before
	body, g, err := get(t, a, "docs", "inplace.bin")
	if want := bytes.Join(parts, nil); err != nil || body != string(want) || *g.ETag == "" {
		t.Fatalf("in place: %d bytes, %v", len(body), err)
	}

	// Parts 1, 2 and 4 -- not 1 to n -- are copied, from the staging file
	// and the last part's.
	id, etags = upload("copied.bin", parts)
	before = e.fsys.Stats().BlocksWritten
	if err := complete("copied.bin", id, []int32{1, 2, 4}, etags); err != nil {
		t.Fatal(err)
	}
	copied := e.fsys.Stats().BlocksWritten - before
	body, _, err = get(t, a, "docs", "copied.bin")
	if want := bytes.Join([][]byte{parts[0], parts[1], parts[3]}, nil); err != nil || body != string(want) {
		t.Fatalf("copied: %d bytes, %v", len(body), err)
	}
	// In bytes: the staging file has small blocks, a copy the engine's
	// (ADR-0071). In place stores at most a small block's bytes a block; a
	// copy, every byte again.
	small := int64(crypto.DefaultSmallBlockFrames * (crypto.FrameSize - crypto.TagOverhead))
	copiedBytes := int64(len(parts[0]) + len(parts[1]) + len(parts[3]))
	if int64(inPlace)*small >= copiedBytes || copied == 0 {
		t.Fatalf("completing in place stored %d blocks of at most %d bytes, a copy %d blocks of %d bytes: no saving", inPlace, small, copied, copiedBytes)
	}

	// A part sent again, of the same size, replaces the first in place.
	id, etags = upload("again.bin", parts[:2])
	parts2 := make([]byte, 5<<20)
	rand.Read(parts2)
	up, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("again.bin"), UploadId: id,
		PartNumber: aws.Int32(1), Body: bytes.NewReader(parts2), ContentLength: aws.Int64(5 << 20)})
	if err != nil {
		t.Fatal(err)
	}
	etags[0] = *up.ETag
	if err := complete("again.bin", id, []int32{1, 2}, etags); err != nil {
		t.Fatal(err)
	}
	if body, _, _ := get(t, a, "docs", "again.bin"); body != string(parts2)+string(parts[1]) {
		t.Fatal("the part sent again did not replace the first")
	}

	// A failed condition leaves the upload to be completed again.
	id, etags = upload("cond.bin", parts[:2])
	_, err = a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("cond.bin"), UploadId: id,
		IfMatch: aws.String(`"nothing-like-it"`),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: aws.String(etags[0])}, {PartNumber: aws.Int32(2), ETag: aws.String(etags[1])}}}})
	if err == nil {
		t.Fatal("a failed condition completed the upload")
	}
	if err := complete("cond.bin", id, []int32{1, 2}, etags); err != nil {
		t.Fatalf("completing again after a failed condition: %v", err)
	}
	if body, _, _ := get(t, a, "docs", "cond.bin"); body != string(parts[0])+string(parts[1]) {
		t.Fatal("the upload completed after a failed condition differs")
	}
}

// Many parts at once, as the AWS CLI sends ten, each sharing blocks with
// its neighbours: a block is stored once it is complete, and once more at
// most where two parts meet -- not each time some part syncs.
func TestMultipartPartsAtOnce(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	const parts, size = 12, 5 << 20
	want := make([]byte, parts*size)
	rand.Read(want)
	cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("many.bin")})
	if err != nil {
		t.Fatal(err)
	}
	before := e.fsys.Stats().BlocksWritten
	ps := make([]types.CompletedPart, parts)
	var wg sync.WaitGroup
	for i := range parts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A slow body, so the parts arrive interleaved.
			body := &trickle{data: want[i*size : (i+1)*size], step: 64 << 10}
			up, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("many.bin"), UploadId: cm.UploadId,
				PartNumber: aws.Int32(int32(i + 1)), Body: body, ContentLength: aws.Int64(size)})
			if err != nil {
				t.Errorf("part %d: %v", i+1, err)
				return
			}
			ps[i] = types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: up.ETag}
		}()
	}
	wg.Wait()
	if _, err := a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("many.bin"),
		UploadId: cm.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: ps}}); err != nil {
		t.Fatal(err)
	}
	stored := e.fsys.Stats().BlocksWritten - before
	if body, _, err := get(t, a, "docs", "many.bin"); err != nil || body != string(want) {
		t.Fatalf("%d bytes, %v", len(body), err)
	}
	block := int64(crypto.DefaultSmallBlockFrames * (crypto.FrameSize - crypto.TagOverhead)) // the staging file's
	blocks := (int64(len(want)) + block - 1) / block
	if stored > uint64(blocks)+parts {
		t.Fatalf("%d blocks stored for an object of %d", stored, blocks)
	}
}

// trickle is a body that yields step bytes a read. It seeks, as the SDK
// needs of a body it checksums.
type trickle struct {
	data []byte
	step int
	off  int
}

func (r *trickle) Read(p []byte) (int, error) {
	if r.off == len(r.data) {
		return 0, io.EOF
	}
	n := copy(p[:min(len(p), r.step)], r.data[r.off:])
	r.off += n
	time.Sleep(time.Millisecond)
	return n, nil
}

func (r *trickle) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += int64(r.off)
	case io.SeekEnd:
		off += int64(len(r.data))
	}
	r.off = int(off)
	return off, nil
}
