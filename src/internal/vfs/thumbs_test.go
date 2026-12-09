package vfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io/fs"
	"testing"

	"golang.org/x/image/bmp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Thumbnails (ADR-0062).

var (
	red  = color.RGBA{255, 0, 0, 255}
	blue = color.RGBA{0, 0, 255, 255}
)

// halves is a w by h picture, its left half red and its right half blue.
func halves(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			if x < w/2 {
				img.SetRGBA(x, y, red)
			} else {
				img.SetRGBA(x, y, blue)
			}
		}
	}
	return img
}

func encoded(t *testing.T, enc func(*bytes.Buffer) error) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := enc(&buf); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// withOrientation puts an EXIF orientation into a JPEG.
func withOrientation(jpg []byte, o byte) []byte {
	tiff := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, o, 0, 0, 0, 0, 0, 0}
	seg := append([]byte("Exif\x00\x00"), tiff...)
	n := len(seg) + 2
	out := []byte{0xFF, 0xD8, 0xFF, 0xE1, byte(n >> 8), byte(n)}
	return append(append(out, seg...), jpg[2:]...)
}

// thumb reads a thumbnail back.
func thumb(t *testing.T, v *Volume, p string) (image.Image, string) {
	t.Helper()
	data, tag, err := v.Thumbnail(ctx, p)
	if err != nil {
		t.Fatalf("Thumbnail(%s): %v", p, err)
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil || format != "jpeg" {
		t.Fatalf("Thumbnail(%s) is %s: %v", p, format, err)
	}
	return img, tag
}

// near reports whether c is about want: JPEG is lossy.
func near(c color.Color, want color.RGBA) bool {
	r, g, b, _ := c.RGBA()
	d := func(x uint32, y uint8) bool { return int(x>>8)-int(y) < 40 && int(y)-int(x>>8) < 40 }
	return d(r, want.R) && d(g, want.G) && d(b, want.B)
}

func thumbsKept(t *testing.T, v *Volume) []string {
	t.Helper()
	area, err := v.madeArea(sysCtx, ThumbArea)
	if err != nil || area == nil {
		t.Fatalf("the thumbnails' area: %v", err)
	}
	ls, err := area.List(sysCtx, "/")
	if err != nil {
		t.Fatal(err)
	}
	return entryNames(ls)
}

func TestThumbnail(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	pic := halves(400, 200)
	v.WriteFile(ctx, "a.png", encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, pic) }), 0o644)
	v.WriteFile(ctx, "b.gif", encoded(t, func(b *bytes.Buffer) error { return gif.Encode(b, pic, nil) }), 0o644)
	v.WriteFile(ctx, "c.BMP", encoded(t, func(b *bytes.Buffer) error { return bmp.Encode(b, pic) }), 0o644)
	jpg := encoded(t, func(b *bytes.Buffer) error { return jpeg.Encode(b, pic, nil) })
	v.WriteFile(ctx, "d.jpg", jpg, 0o644)
	v.WriteFile(ctx, "turned.jpg", withOrientation(jpg, 6), 0o644)
	v.WriteFile(ctx, "small.png", encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, halves(40, 20)) }), 0o644)
	v.WriteFile(ctx, "clear.png", encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, image.NewRGBA(image.Rect(0, 0, 10, 10))) }), 0o644)

	for _, p := range []string{"a.png", "b.gif", "c.BMP", "d.jpg"} {
		img, _ := thumb(t, v, p)
		if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 128 {
			t.Errorf("%s's thumbnail is %v", p, b)
		}
		if !near(img.At(10, 64), red) || !near(img.At(245, 64), blue) {
			t.Errorf("%s's thumbnail: %v, %v", p, img.At(10, 64), img.At(245, 64))
		}
	}
	// Turned the way the camera saved it: a quarter turn clockwise.
	img, _ := thumb(t, v, "turned.jpg")
	if b := img.Bounds(); b.Dx() != 128 || b.Dy() != 256 || !near(img.At(64, 10), red) || !near(img.At(64, 245), blue) {
		t.Errorf("the turned thumbnail is %v: %v at the top, %v at the bottom", b, img.At(64, 10), img.At(64, 245))
	}
	// Small pictures keep their size; what is clear turns white.
	if img, _ := thumb(t, v, "small.png"); img.Bounds().Dx() != 40 {
		t.Errorf("the small picture's thumbnail is %v", img.Bounds())
	}
	if img, _ := thumb(t, v, "clear.png"); !near(img.At(5, 5), color.RGBA{255, 255, 255, 255}) {
		t.Errorf("a clear picture's thumbnail: %v", img.At(5, 5))
	}

	// Kept: asked again, it is read back, not made again.
	kept := len(thumbsKept(t, v))
	first, tag, _ := v.Thumbnail(ctx, "a.png")
	if again, tag2, _ := v.Thumbnail(ctx, "a.png"); !bytes.Equal(first, again) || tag != tag2 || len(thumbsKept(t, v)) != kept {
		t.Error("a thumbnail asked for again was made again")
	}
	if ls, _ := v.List(ctx, "/"); len(ls) != 7 {
		t.Errorf("the volume shows %v", entryNames(ls))
	}

	// A snapshot's view has the thumbnails the volume has, and makes none.
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	view, _ := v.Snapshot(ctx, s.ID)
	if b, tag2, err := view.Thumbnail(ctx, "a.png"); err != nil || !bytes.Equal(b, first) || tag2 != tag {
		t.Errorf("the snapshot's thumbnail: %v", err)
	}

	// Changed or gone, a picture's old thumbnail goes with the sweep.
	v.WriteFile(ctx, "a.png", encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, halves(100, 100)) }), 0o644)
	if _, tag2 := thumb(t, v, "a.png"); tag2 == tag {
		t.Error("a changed picture kept its tag")
	}
	if _, _, err := view.Thumbnail(ctx, "a.png"); err != nil {
		t.Errorf("the snapshot's thumbnail, before the sweep: %v", err)
	}
	v.Remove(ctx, "b.gif")
	if n, err := v.SweepThumbnails(ctx); err != nil || n != 2 {
		t.Errorf("SweepThumbnails = %d, %v; want the old a.png's and b.gif's", n, err)
	}
	if n, _ := v.SweepThumbnails(ctx); n != 0 {
		t.Errorf("a second sweep removed %d", n)
	}
	if _, _, err := view.Thumbnail(ctx, "a.png"); !errors.Is(err, ErrNoThumbnail) {
		t.Errorf("the snapshot's thumbnail, once swept: %v", err)
	}
}

// claiming is a tiny PNG whose header claims a w by h picture.
func claiming(t *testing.T, w, h uint32) []byte {
	b := encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, image.NewGray(image.Rect(0, 0, 1, 1))) })
	binary.BigEndian.PutUint32(b[16:], w)
	binary.BigEndian.PutUint32(b[20:], h)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	return b
}

func TestNoThumbnail(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "notes.txt", []byte("words"), 0o644)
	v.WriteFile(ctx, "bad.png", []byte("not a picture at all"), 0o644)
	v.WriteFile(ctx, "empty.jpg", nil, 0o644)
	v.WriteFile(ctx, "huge.png", claiming(t, 20000, 6000), 0o644)
	for _, p := range []string{"notes.txt", "bad.png", "empty.jpg", "huge.png", "bad.png"} {
		if _, _, err := v.Thumbnail(ctx, p); !errors.Is(err, ErrNoThumbnail) {
			t.Errorf("%s: %v", p, err)
		}
	}
	// What could not be read is noted, so it isn't read again.
	if got := thumbsKept(t, v); len(got) != 2 {
		t.Errorf("kept %v", got)
	}
	if _, _, err := v.Thumbnail(ctx, "nope.png"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing picture: %v", err)
	}

	// Only who may read a picture sees its thumbnail.
	v.WriteFile(asAdmin, "mine.png", encoded(t, func(b *bytes.Buffer) error { return png.Encode(b, halves(10, 10)) }), 0o644)
	ok(t, "mine's ACL", v.SetACL(asAdmin, "mine.png", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	_, _, err := v.Thumbnail(asCarol, "mine.png")
	denied(t, "carol's thumbnail", err)
	if _, _, err := v.Thumbnail(asAlice, "mine.png"); err != nil {
		t.Errorf("alice's thumbnail: %v", err)
	}
}

// TestOrient: each EXIF orientation, by where two corners go.
func TestOrient(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	src.SetRGBA(0, 0, red)  // top left
	src.SetRGBA(2, 0, blue) // top right
	for o, want := range map[int]struct{ red, blue image.Point }{
		1: {image.Pt(0, 0), image.Pt(2, 0)},
		2: {image.Pt(2, 0), image.Pt(0, 0)},
		3: {image.Pt(2, 1), image.Pt(0, 1)},
		4: {image.Pt(0, 1), image.Pt(2, 1)},
		5: {image.Pt(0, 0), image.Pt(0, 2)},
		6: {image.Pt(1, 0), image.Pt(1, 2)},
		7: {image.Pt(1, 2), image.Pt(1, 0)},
		8: {image.Pt(0, 2), image.Pt(0, 0)},
	} {
		got := orient(src, o)
		if got.RGBAAt(want.red.X, want.red.Y) != red || got.RGBAAt(want.blue.X, want.blue.Y) != blue {
			t.Errorf("orientation %d: %v", o, got.Pix)
		}
	}
	if jpegOrientation([]byte("not a jpeg")) != 1 || jpegOrientation(withOrientation([]byte{0xFF, 0xD8, 0xFF, 0xD9}, 9)) != 1 {
		t.Error("orientation of nothing")
	}
}

// BenchmarkMakeThumb: a 12-megapixel photo, as a camera saves it.
func BenchmarkMakeThumb(b *testing.B) {
	img := image.NewYCbCr(image.Rect(0, 0, 4000, 3000), image.YCbCrSubsampleRatio420)
	for i := range img.Y {
		img.Y[i] = byte(i * 7)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(buf.Len()))
	for b.Loop() {
		if _, err := makeThumb(buf.Bytes()); err != nil {
			b.Fatal(err)
		}
	}
}
