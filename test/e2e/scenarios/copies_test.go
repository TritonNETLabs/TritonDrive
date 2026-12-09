package scenarios

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// Copies and thumbnails (ADR-0062). A copy in a volume shares the blocks
// of what it copies, so it sends nothing to the clouds, whichever client
// makes it: the web app, WebDAV's COPY or S3's CopyObject. A copy to
// another volume runs in the background and reads back byte for byte.
// Pictures get thumbnails.

// TestSmokeCopiesShareBlocks: a 24 MiB file, once in the clouds, is copied
// four times -- by the web app as an administrator and as the share's
// user, with WebDAV's COPY and with S3's CopyObject -- and a folder once.
// The clouds take next to nothing for it all: not the 100 MiB the copies
// hold. Every copy reads back over WebDAV as the file; a copy changed
// leaves the file as it was.
func TestSmokeCopiesShareBlocks(t *testing.T) {
	r := bench.Start(t, "smoke", "copies", "in a volume")
	ctx := r.Ctx
	files, dav := r.B.VolumeFiles(), r.B.WebDAVCurl(t)
	const remote = "copies" // in the share
	dir := path.Join(r.B.Creds.Folder, remote)
	big := random(24 << 20)
	album := map[string][]byte{"one.bin": random(2 << 20), "two.bin": random(2 << 20)}
	for _, d := range []string{dir, path.Join(dir, "album"), path.Join(dir, "web")} {
		if err := files.Mkdir(ctx, d); err != nil {
			r.Fatalf("making %s: %v", d, err)
		}
	}
	if _, err := files.Put(ctx, path.Join(dir, "big.bin"), big, "fail"); err != nil {
		r.Fatalf("uploading the file: %v", err)
	}
	for n, data := range album {
		if _, err := files.Put(ctx, path.Join(dir, "album", n), data, "fail"); err != nil {
			r.Fatalf("uploading %s: %v", n, err)
		}
	}
	r.Settle("the file and the album reach the clouds")
	before, err := r.B.CloudBytesIn(ctx)
	if err != nil {
		r.Fatalf("cloudsim's counters: %v", err)
	}

	start := time.Now()
	if to, err := files.Copy(ctx, path.Join(dir, "big.bin"), path.Join(dir, "web")); err != nil || to != path.Join(dir, "web", "big.bin") {
		r.Fatalf("the web app's copy: %q, %v", to, err)
	}
	if to, err := files.Copy(ctx, path.Join(dir, "album"), path.Join(dir, "web")); err != nil || to != path.Join(dir, "web", "album") {
		r.Fatalf("the web app's copy of the album: %q, %v", to, err)
	}
	u, err := r.B.SignIn(ctx, r.B.Creds.User, r.B.Creds.Password)
	if err != nil {
		r.Fatalf("signing the share's user in: %s", r.B.Redact(err.Error()))
	}
	// Into the same folder, the copy is numbered.
	if to, err := u.ShareFiles(r.B.Creds.Share).Copy(ctx, "/copies/big.bin", "/copies"); err != nil || to != "/copies/big (2).bin" {
		r.Fatalf("the share user's copy: %q, %v; want /copies/big (2).bin", to, err)
	}
	if code, err := r.B.DAVCopy(ctx, t, "copies/big.bin", "copies/dav.bin"); err != nil || code != "201" {
		r.Fatalf("WebDAV's COPY: %s, %v; want 201", code, err)
	}
	if out, err := r.B.S3Copy(ctx, t, "copies/big.bin", "copies/s3.bin"); err != nil || !strings.Contains(out, "CopyObjectResult") {
		r.Fatalf("S3's CopyObject: %s, %v", out, err)
	}
	r.Res.Write = time.Since(start).Seconds()
	r.Res.Files, r.Res.Bytes = 6, 4*int64(len(big))+4<<20

	r.Settle("after the copies")
	after, err := r.B.CloudBytesIn(ctx)
	if err != nil {
		r.Fatalf("cloudsim's counters: %v", err)
	}
	// 4 MiB allows for the pool's records, which the clouds keep too.
	took := after - before
	t.Logf("the clouds took %.2f MiB for copies holding %d MiB", float64(took)/(1<<20), r.Res.Bytes>>20)
	if took > 4<<20 {
		r.Errorf("the clouds took %.1f MiB for the copies, want next to nothing", float64(took)/(1<<20))
	}
	for _, name := range []string{"web/big.bin", "big (2).bin", "dav.bin", "s3.bin"} {
		if got := davRead(r, dav, path.Join(remote, path.Dir(name)), path.Base(name)); !bytes.Equal(got, big) {
			r.Errorf("the copy %s reads %d bytes over WebDAV, not the file", name, len(got))
		}
	}
	for n, data := range album {
		if got := davRead(r, dav, remote+"/web/album", n); !bytes.Equal(got, data) {
			r.Errorf("the album's copy of %s reads %d bytes, not the file", n, len(got))
		}
	}

	// A copy changed is the copy's own: the file stays as it was.
	if _, err := files.Put(ctx, path.Join(dir, "dav.bin"), []byte("changed\n"), "replace"); err != nil {
		r.Fatalf("changing the WebDAV copy: %v", err)
	}
	if got := davRead(r, dav, remote, "big.bin"); !bytes.Equal(got, big) {
		r.Errorf("the file reads %d bytes once a copy of it changed, not as it was", len(got))
	}
}

// TestSmokeCopyToVolume: a folder of files is copied to another volume in
// the background. The copy ends done, with every file and byte counted,
// and the other volume's share reads it back byte for byte over WebDAV.
func TestSmokeCopyToVolume(t *testing.T) {
	r := bench.Start(t, "smoke", "copies", "to another volume")
	ctx := r.Ctx
	files := r.B.VolumeFiles()
	const other = "copy-target"
	dir := path.Join(r.B.Creds.Folder, "outgoing")
	tree := map[string][]byte{"a.bin": random(3 << 20), "sub/b.txt": []byte("a note\n"), "sub/c.bin": random(1 << 20)}
	var total int64
	for _, d := range []string{dir, path.Join(dir, "sub")} {
		if err := files.Mkdir(ctx, d); err != nil {
			r.Fatalf("making %s: %v", d, err)
		}
	}
	for n, data := range tree {
		if _, err := files.Put(ctx, path.Join(dir, n), data, "fail"); err != nil {
			r.Fatalf("uploading %s: %v", n, err)
		}
		total += int64(len(data))
	}
	there, err := r.B.Volume(ctx, other, profile)
	if err != nil {
		r.Fatalf("the other volume: %v", err)
	}
	t.Cleanup(func() { r.B.DropVolume(context.Background(), other) })

	start := time.Now()
	job, err := files.CopyToVolume(ctx, []string{dir}, other, "/files")
	if err != nil || job.ID == "" {
		r.Fatalf("starting the copy: %+v, %v", job, err)
	}
	done, err := r.B.CopyDone(ctx, job.ID, 5*time.Minute)
	if err != nil {
		r.Fatalf("waiting for the copy: %v", err)
	}
	r.Res.Write = time.Since(start).Seconds()
	r.Res.Files, r.Res.Bytes = len(tree), total
	if done.State != "done" || done.Files != int64(len(tree)) || done.Bytes != total || done.TotalBytes != total {
		r.Fatalf("the copy ended %s (%s): %d files, %d of %d bytes; want done, %d files, %d bytes", done.State, done.Error, done.Files, done.Bytes, done.TotalBytes, len(tree), total)
	}
	dav := there.WebDAVCurl(t)
	for n, data := range tree {
		remote := path.Join("outgoing", path.Dir(n))
		if got := davRead(r, dav, remote, path.Base(n)); !bytes.Equal(got, data) {
			r.Errorf("%s in the other volume reads %d bytes, want %d", n, len(got), len(data))
		}
	}
}

// TestSmokeThumbnails: pictures get thumbnails at most 256 pixels a side,
// in their shape, for an administrator and for the share's user alike. A
// file that isn't a picture has none. A picture changed gets a new one.
func TestSmokeThumbnails(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "thumbnails")
	ctx := r.Ctx
	files := r.B.VolumeFiles()
	dir := path.Join(r.B.Creds.Folder, "pictures")
	if err := files.Mkdir(ctx, dir); err != nil {
		r.Fatalf("making the folder: %v", err)
	}
	put := func(name string, data []byte, exists string) {
		if _, err := files.Put(ctx, path.Join(dir, name), data, exists); err != nil {
			r.Fatalf("uploading %s: %v", name, err)
		}
	}
	put("wide.jpg", picture(r, 1600, 900, "jpeg"), "fail")
	put("tall.png", picture(r, 300, 600, "png"), "fail")
	put("notes.txt", []byte("not a picture\n"), "fail")

	start := time.Now()
	sized(r, files, path.Join(dir, "wide.jpg"), 256, 144)
	r.Res.Write = time.Since(start).Seconds()
	sized(r, files, path.Join(dir, "tall.png"), 128, 256)
	u, err := r.B.SignIn(ctx, r.B.Creds.User, r.B.Creds.Password)
	if err != nil {
		r.Fatalf("signing the share's user in: %s", r.B.Redact(err.Error()))
	}
	sized(r, u.ShareFiles(r.B.Creds.Share), "/pictures/wide.jpg", 256, 144)
	var apiErr *runner.APIError
	if _, err := files.Thumbnail(ctx, path.Join(dir, "notes.txt")); !errors.As(err, &apiErr) || apiErr.Status != 404 || !strings.Contains(apiErr.Body, "no_thumbnail") {
		r.Errorf("the notes' thumbnail: %v, want 404 no_thumbnail", err)
	}
	put("wide.jpg", picture(r, 900, 1600, "jpeg"), "replace")
	sized(r, files, path.Join(dir, "wide.jpg"), 144, 256)
	r.Res.Files = 2
}

// picture is a picture of w by h in a format: a gradient, so it isn't all
// one colour.
func picture(r *runner.Run, w, h int, format string) []byte {
	r.T.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 255 / w), uint8(y * 255 / h), 128, 255})
		}
	}
	var buf bytes.Buffer
	var err error
	if format == "png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		r.Fatalf("making a picture: %v", err)
	}
	return buf.Bytes()
}

// sized checks a picture's thumbnail is a JPEG of w by h.
func sized(r *runner.Run, f *runner.FileAPI, p string, w, h int) {
	r.T.Helper()
	data, err := f.Thumbnail(r.Ctx, p)
	if err != nil {
		r.Fatalf("the thumbnail of %s: %v", p, err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "jpeg" || cfg.Width != w || cfg.Height != h {
		r.Errorf("the thumbnail of %s: %s %dx%d, %v; want a JPEG %dx%d", p, format, cfg.Width, cfg.Height, err, w, h)
	}
}
