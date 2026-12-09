package vfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // the decoders image.Decode reads with, as well as JPEG's
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Thumbnails (ADR-0062): small JPEGs of pictures, made when someone looks
// at them, kept in a hidden area of the volume. Encrypted like everything
// else, they move with the pool and stay locked with a private volume.

// ThumbArea is the hidden folder at the top of every volume where
// thumbnails are kept, named after their file's inode and content.
const ThumbArea = ".tritondrive-thumbnails"

const (
	// ThumbSize is the most pixels a thumbnail has on a side.
	ThumbSize = 256
	// MaxThumbSource is the largest file that gets a thumbnail.
	MaxThumbSource = 50 << 20
	// maxThumbPixels bounds the pictures decoded, against a small file
	// that claims a huge picture.
	maxThumbPixels = 100_000_000
	// thumbSlots is how many thumbnails a node makes at a time.
	thumbSlots = 2
	// thumbQuality is the thumbnails' JPEG quality.
	thumbQuality = 80
)

// ErrNoThumbnail means the file gets no thumbnail: not a picture of a kind
// this package reads, too big, or not readable as one.
var ErrNoThumbnail = errors.New("vfs: no thumbnail")

// thumbKinds are the names' extensions of the pictures that get one.
var thumbKinds = map[string]bool{".jpg": true, ".jpeg": true, ".jpe": true, ".png": true, ".gif": true, ".webp": true, ".bmp": true}

// Thumbnailable reports whether a file named name may get a thumbnail.
func Thumbnailable(name string) bool { return thumbKinds[strings.ToLower(path.Ext(name))] }

// Thumbnail returns a JPEG thumbnail of the picture at p, and a tag that
// changes when the picture does. It needs the right to read p. One made
// before for the file as it is now is read from the volume; otherwise it
// is made now -- two at a time per node -- and kept. A snapshot's view
// makes none: it has those its live volume has for the same content.
func (v *Volume) Thumbnail(ctx context.Context, p string) (data []byte, tag string, err error) {
	if !Thumbnailable(p) {
		return nil, "", pathErr("thumbnail", p, ErrNoThumbnail)
	}
	f, err := v.OpenFile(ctx, p, os.O_RDONLY, 0)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	size := f.Size()
	if size == 0 || size > MaxThumbSource || f.content == nil {
		return nil, "", pathErr("thumbnail", p, ErrNoThumbnail)
	}
	tag, err = thumbTag(size, f.content)
	if err != nil {
		return nil, "", pathErr("thumbnail", p, err)
	}
	name := strconv.FormatInt(f.ino, 10) + "-" + tag
	sys := WithActor(ctx, Actor{System: true, Protocol: ActorOf(ctx).Protocol})
	live := v
	if v.at != nil {
		live = &Volume{fs: v.fs, rec: v.rec, wait: v.wait}
	}
	cached := func(area *Volume) ([]byte, error) {
		if area == nil {
			return nil, ErrNoThumbnail
		}
		if b, err := area.ReadFile(sys, "/"+name+".jpg"); err == nil {
			return b, nil
		}
		if _, err := area.Stat(sys, "/"+name+".none"); err == nil {
			return nil, ErrNoThumbnail // tried before
		}
		return nil, fs.ErrNotExist
	}
	if v.at != nil {
		area, err := live.madeArea(sys, ThumbArea)
		if err == nil {
			data, err = cached(area)
		}
		if err != nil {
			return nil, "", pathErr("thumbnail", p, ErrNoThumbnail)
		}
		return data, tag, nil
	}
	area, err := live.areaView(sys, ThumbArea)
	if err != nil {
		return nil, "", pathErr("thumbnail", p, err)
	}
	if data, err = cached(area); !errors.Is(err, fs.ErrNotExist) {
		return data, tag, pathErr("thumbnail", p, err)
	}

	select {
	case v.fs.thumbs <- struct{}{}:
		defer func() { <-v.fs.thumbs }()
	case <-ctx.Done():
		return nil, "", ctx.Err()
	}
	// Another request may have made it while this one waited.
	if data, err = cached(area); !errors.Is(err, fs.ErrNotExist) {
		return data, tag, pathErr("thumbnail", p, err)
	}
	src := make([]byte, size)
	if n, err := f.ReadAtContext(ctx, src, 0); n < len(src) && err != nil && !errors.Is(err, io.EOF) {
		return nil, "", err
	}
	data, err = makeThumb(src)
	if err != nil {
		// Kept, so the picture isn't read again until it changes. As
		// everything kept here, it is best effort.
		area.WriteFile(sys, "/"+name+".none", nil, 0o600)
		return nil, "", pathErr("thumbnail", p, ErrNoThumbnail)
	}
	area.WriteFile(sys, "/"+name+".jpg", data, 0o600)
	return data, tag, nil
}

// thumbTag identifies a file's content: its size and blocks, which a new
// key wrapping leaves alone.
func thumbTag(size int64, content []byte) (string, error) {
	ids, err := blocksOf(content)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	binary.Write(h, binary.BigEndian, size)
	for _, id := range ids {
		h.Write(id[:])
	}
	return hex.EncodeToString(h.Sum(nil)[:12]), nil
}

// thumbName reads a thumbnail's name: its file's inode and tag.
func thumbName(name string) (ino int64, tag string, ok bool) {
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".jpg"), ".none")
	i, t, found := strings.Cut(base, "-")
	if !found || base == name {
		return 0, "", false
	}
	ino, err := strconv.ParseInt(i, 10, 64)
	return ino, t, err == nil
}

// SweepThumbnails removes the thumbnails of files that changed or are
// gone, and says how many went.
func (v *Volume) SweepThumbnails(ctx context.Context) (int, error) {
	sys := WithActor(ctx, System)
	area, err := v.madeArea(sys, ThumbArea)
	if err != nil || area == nil {
		return 0, err
	}
	kids, err := v.fs.meta.Children(ctx, area.rec.Root)
	if err != nil {
		return 0, mapErr(err)
	}
	gone := 0
	var errs []error
	for _, k := range kids {
		ino, tag, ok := thumbName(k.Name)
		if ok {
			n, err := v.fs.meta.Get(ctx, ino)
			switch {
			case err == nil && n.Kind == meta.File && n.Content != nil:
				if t, err := thumbTag(n.Size, n.Content); err == nil && t == tag {
					continue
				}
			case !errors.Is(err, fs.ErrNotExist):
				continue // can't tell: kept
			}
		}
		if err := area.RemoveAll(sys, "/"+k.Name); err != nil {
			errs = append(errs, err)
			continue
		}
		gone++
	}
	return gone, errors.Join(errs...)
}

// makeThumb decodes a picture and encodes its thumbnail.
func makeThumb(src []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxThumbPixels {
		return nil, fmt.Errorf("a %dx%d picture", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	b := img.Bounds()
	w, h := fit(b.Dx(), b.Dy(), ThumbSize)
	// White under what is transparent: JPEG has no transparency.
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.BiLinear.Scale(out, out.Bounds(), img, b, draw.Over, nil)
	if format == "jpeg" {
		out = orient(out, jpegOrientation(src))
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: thumbQuality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fit scales w by h down to at most most on a side, keeping its shape.
func fit(w, h, most int) (int, int) {
	if w <= most && h <= most {
		return w, h
	}
	if w >= h {
		return most, max(1, h*most/w)
	}
	return max(1, w*most/h), most
}

// orient turns a picture the way its EXIF orientation o says it was
// taken: 1 as stored, 2-8 mirrored and turned.
func orient(src *image.RGBA, o int) *image.RGBA {
	if o < 2 || o > 8 {
		return src
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			}
			dst.SetRGBA(x, y, src.RGBAAt(sx, sy))
		}
	}
	return dst
}

// jpegOrientation reads a JPEG's EXIF orientation: 1, as stored, if it
// says none.
func jpegOrientation(b []byte) int {
	if len(b) < 4 || b[0] != 0xFF || b[1] != 0xD8 {
		return 1
	}
	for i := 2; i+4 <= len(b); {
		if b[i] != 0xFF {
			return 1
		}
		marker := b[i+1]
		switch {
		case marker == 0xFF: // fill
			i++
			continue
		case marker == 0x01 || marker >= 0xD0 && marker <= 0xD8: // no length
			i += 2
			continue
		case marker == 0xDA || marker == 0xD9: // the picture itself: no EXIF before it
			return 1
		}
		n := int(b[i+2])<<8 | int(b[i+3])
		if n < 2 || i+2+n > len(b) {
			return 1
		}
		if seg := b[i+4 : i+2+n]; marker == 0xE1 && len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
			return exifOrientation(seg[6:])
		}
		i += 2 + n
	}
	return 1
}

// exifOrientation finds the orientation in EXIF's TIFF structure.
func exifOrientation(t []byte) int {
	if len(t) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(t[2:]) != 42 {
		return 1
	}
	off := int(bo.Uint32(t[4:]))
	if off < 8 || off+2 > len(t) {
		return 1
	}
	for k := range int(bo.Uint16(t[off:])) {
		e := off + 2 + 12*k
		if e+12 > len(t) {
			return 1
		}
		if bo.Uint16(t[e:]) != 0x0112 {
			continue
		}
		if bo.Uint16(t[e+2:]) != 3 { // a SHORT, in the entry
			return 1
		}
		if o := int(bo.Uint16(t[e+8:])); o >= 1 && o <= 8 {
			return o
		}
		return 1
	}
	return 1
}
