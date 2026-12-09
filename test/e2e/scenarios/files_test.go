package scenarios

import (
	"archive/zip"
	"bytes"
	"crypto/rand"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The file browser's everyday work (ADR-0060): the trash, uploads that ask
// before replacing and go on after a dropped connection, zip downloads and
// search by name, through the web app's file API. What the web app does is
// checked from another client -- WebDAV, as the share's user -- or byte for
// byte against what was sent.

// TestSmokeTrashAndRestore: what the web app deletes, or an upload
// replaces, goes to the trash. An upload over a file asks first: 409
// exists, then replace or keep both. A WebDAV client sees a deleted file
// go, and come back as it was when it is restored; restored beside a file
// now there, it is numbered. The share's user sees in their trash what was
// deleted in the share, but not who did it, and restores a folder with
// what was in it. Deleted forever, an item is gone from the trash.
func TestSmokeTrashAndRestore(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "trash")
	ctx := r.Ctx
	files, dav := r.B.VolumeFiles(), r.B.WebDAVCurl(t)
	const remote = "trash" // in the share
	dir := path.Join(r.B.Creds.Folder, remote)
	at := func(name string) string { return path.Join(dir, name) }
	v1, v2, v3 := []byte("the first report\n"), []byte("the second, longer report\n"), []byte("the third report\n")

	if err := files.Mkdir(ctx, at("old")); err != nil {
		r.Fatalf("making the folders: %v", err)
	}
	for name, data := range map[string][]byte{"report.txt": v1, "old/notes.txt": v1} {
		if _, err := files.Put(ctx, at(name), data, "fail"); err != nil {
			r.Fatalf("uploading %s: %v", name, err)
		}
	}
	// Over a file, an upload asks first.
	if _, err := files.Put(ctx, at("report.txt"), v2, "fail"); !answered(err, 409, "exists") {
		r.Fatalf("uploading over the report: %v, want 409 exists", err)
	}
	if _, err := files.Put(ctx, at("report.txt"), v2, "replace"); err != nil {
		r.Fatalf("replacing the report: %v", err)
	}
	if to, err := files.Put(ctx, at("report.txt"), v3, "keep"); err != nil || to != at("report (2).txt") {
		r.Fatalf("keeping both reports: %q, %v; want %s", to, err, at("report (2).txt"))
	}
	if got := davRead(r, dav, remote, "report.txt"); !bytes.Equal(got, v2) {
		r.Fatalf("WebDAV reads the report as %q, want the second", got)
	}

	// Deleted, the report goes from WebDAV's listing, to the trash.
	if err := files.Remove(ctx, at("report.txt")); err != nil {
		r.Fatalf("deleting the report: %v", err)
	}
	if names := davList(r, dav, remote); slices.Contains(names, "report.txt") {
		r.Fatalf("WebDAV lists %q after the report was deleted", names)
	}
	trash := trashed(r, files, dir)
	if len(trash) != 2 {
		r.Fatalf("the trash has %d of the folder's items, want the deleted report and the replaced one", len(trash))
	}
	for i, size := range []int{len(v2), len(v1)} {
		it := trash[i]
		if it.Path != at("report.txt") || it.Dir || it.Size != int64(size) || it.By != r.B.Creds.Admin {
			r.Fatalf("trash item %d: %s, %d bytes, by %q; want the report, %d bytes, by %s", i, it.Path, it.Size, it.By, size, r.B.Creds.Admin)
		}
	}

	// Restored, each comes back: the second beside the first.
	if to, err := files.Restore(ctx, trash[0].ID); err != nil || to != at("report.txt") {
		r.Fatalf("restoring the deleted report: %q, %v", to, err)
	}
	if to, err := files.Restore(ctx, trash[1].ID); err != nil || to != at("report (3).txt") {
		r.Fatalf("restoring the replaced report: %q, %v; want %s", to, err, at("report (3).txt"))
	}
	if got := davRead(r, dav, remote, "report.txt"); !bytes.Equal(got, v2) {
		r.Fatalf("WebDAV reads the restored report as %q, want the second", got)
	}
	if got := davRead(r, dav, remote, "report (3).txt"); !bytes.Equal(got, v1) {
		r.Fatalf("WebDAV reads the restored first report as %q", got)
	}
	if left := trashed(r, files, dir); len(left) != 0 {
		r.Fatalf("the trash still has %d of the folder's items after both were restored", len(left))
	}

	// The share's user: what was deleted in the share, but not by whom.
	u, err := r.B.SignIn(ctx, r.B.Creds.User, r.B.Creds.Password)
	if err != nil {
		r.Fatalf("signing the share's user in: %v", err)
	}
	mine := u.ShareFiles(r.B.Creds.Share)
	if err := files.Remove(ctx, at("old")); err != nil {
		r.Fatalf("deleting the folder: %v", err)
	}
	theirs := trashed(r, mine, "/"+remote)
	if len(theirs) != 1 || theirs[0].Path != "/"+remote+"/old" || !theirs[0].Dir || theirs[0].By != "" {
		r.Fatalf("the user's trash: %+v; want the folder, at the share's path, without who deleted it", theirs)
	}
	if to, err := mine.Restore(ctx, theirs[0].ID); err != nil || to != "/"+remote+"/old" {
		r.Fatalf("the user restoring the folder: %q, %v", to, err)
	}
	if got := davRead(r, dav, remote+"/old", "notes.txt"); !bytes.Equal(got, v1) {
		r.Fatalf("WebDAV reads the restored folder's file as %q", got)
	}

	// Deleted forever, by the user.
	if err := mine.Remove(ctx, "/"+remote+"/report (3).txt"); err != nil {
		r.Fatalf("the user deleting a report: %v", err)
	}
	theirs = trashed(r, mine, "/"+remote)
	if len(theirs) != 1 || theirs[0].By != r.B.Creds.User {
		r.Fatalf("the user's trash: %+v; want the report they deleted, by them", theirs)
	}
	if err := mine.DeleteForever(ctx, theirs[0].ID); err != nil {
		r.Fatalf("the user deleting the report forever: %v", err)
	}
	if left := trashed(r, files, dir); len(left) != 0 {
		r.Fatalf("the trash still has %d of the folder's items after the last was deleted forever", len(left))
	}
	if names := davList(r, dav, remote); slices.Contains(names, "report (3).txt") {
		r.Fatalf("WebDAV lists %q after the report was deleted forever", names)
	}
}

// TestSmokeUploadResumed: a big file goes up in pieces, as the web app
// sends a file over 32 MiB. The connection drops in the middle of a piece;
// the upload keeps what came, says how much, and goes on from there. A
// piece from the wrong place, or finishing early, is refused. A WebDAV
// client reads what was sent, byte for byte. A cancelled upload is gone.
func TestSmokeUploadResumed(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "upload resumed")
	ctx := r.Ctx
	files, dav := r.B.VolumeFiles(), r.B.WebDAVCurl(t)
	const remote, piece, cut = "resumed", 8 << 20, 3 << 20
	dir := path.Join(r.B.Creds.Folder, remote)
	data := random(20 << 20)
	r.Res.Files, r.Res.Bytes = 1, int64(len(data))
	if err := files.Mkdir(ctx, dir); err != nil {
		r.Fatalf("making the folder: %v", err)
	}

	start := time.Now()
	up, err := files.StartUpload(ctx, path.Join(dir, "big.bin"), int64(len(data)), "fail")
	if err != nil {
		r.Fatalf("starting the upload: %v", err)
	}
	if up, err = files.SendPiece(ctx, up.ID, 0, data[:piece]); err != nil || up.Have != piece {
		r.Fatalf("the first piece: has %d, %v", up.Have, err)
	}
	if _, err := files.SendPiece(ctx, up.ID, 0, data[:piece]); !answered(err, 409, "offset") {
		r.Fatalf("the first piece again: %v, want 409 offset", err)
	}
	if _, err := files.FinishUpload(ctx, up.ID, "fail"); !answered(err, 409, "incomplete") {
		r.Fatalf("finishing early: %v, want 409 incomplete", err)
	}
	// The connection drops 3 MiB into the second piece.
	if err := files.CutPiece(ctx, up.ID, piece, data[piece:2*piece], cut); err != nil {
		r.Fatalf("cutting the second piece short: %v", err)
	}
	have := settled(r, files, up.ID)
	if have < piece || have > piece+cut {
		r.Fatalf("after the dropped piece the upload has %d bytes, want %d to %d", have, piece, piece+cut)
	}
	if up, err = files.SendPiece(ctx, up.ID, have, data[have:]); err != nil || up.Have != int64(len(data)) {
		r.Fatalf("the rest, from %d: has %d, %v", have, up.Have, err)
	}
	if to, err := files.FinishUpload(ctx, up.ID, "fail"); err != nil || to != path.Join(dir, "big.bin") {
		r.Fatalf("finishing: %q, %v", to, err)
	}
	r.Res.Write = time.Since(start).Seconds()
	start = time.Now()
	if got := davRead(r, dav, remote, "big.bin"); !bytes.Equal(got, data) {
		r.Fatalf("WebDAV reads %d bytes that are not what was sent", len(got))
	}
	r.Res.Read = time.Since(start).Seconds()
	if _, err := files.UploadStatus(ctx, up.ID); !answered(err, 404, "") {
		r.Fatalf("the finished upload: %v, want 404", err)
	}

	// A cancelled upload is gone, and what came of it.
	c, err := files.StartUpload(ctx, path.Join(dir, "cancelled.bin"), int64(len(data)), "fail")
	if err != nil {
		r.Fatalf("starting the upload to cancel: %v", err)
	}
	if _, err := files.SendPiece(ctx, c.ID, 0, data[:piece]); err != nil {
		r.Fatalf("its first piece: %v", err)
	}
	if err := files.CancelUpload(ctx, c.ID); err != nil {
		r.Fatalf("cancelling: %v", err)
	}
	if _, err := files.UploadStatus(ctx, c.ID); !answered(err, 404, "") {
		r.Fatalf("the cancelled upload: %v, want 404", err)
	}
	if names := davList(r, dav, remote); !slices.Equal(names, []string{"big.bin"}) {
		r.Fatalf("WebDAV lists %q, want the big file only", names)
	}
}

// TestSmokeZipDownload: a folder uploaded as the web app does one -- its
// folders first, an empty one too, then its files -- comes back as one
// zip: every file byte for byte, stored, not compressed, and the empty
// folder there. A zip of some of a folder's entries has those only.
func TestSmokeZipDownload(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "zip")
	ctx := r.Ctx
	files := r.B.VolumeFiles()
	dir := path.Join(r.B.Creds.Folder, "zipped")
	tree := map[string][]byte{
		"photos/":              nil,
		"photos/2026/":         nil,
		"photos/beach.jpg":     random(1 << 20),
		"photos/2026/hill.jpg": random(300 << 10),
		"notes/":               nil,
		"notes/to do.txt":      []byte("buy milk\n"),
		"notes/empty.txt":      {},
		"empty/":               nil,
		"readme.txt":           []byte("what is here\n"),
	}
	names := slices.Sorted(maps.Keys(tree))
	for _, n := range names { // folders first: "photos/" before "photos/2026/"
		if strings.HasSuffix(n, "/") {
			if err := files.Mkdir(ctx, path.Join(dir, n)); err != nil {
				r.Fatalf("making %s: %v", n, err)
			}
		}
	}
	for _, n := range names {
		if !strings.HasSuffix(n, "/") {
			if _, err := files.Put(ctx, path.Join(dir, n), tree[n], "fail"); err != nil {
				r.Fatalf("uploading %s: %v", n, err)
			}
			r.Res.Files++
			r.Res.Bytes += int64(len(tree[n]))
		}
	}

	start := time.Now()
	whole, err := files.Zip(ctx, dir)
	if err != nil {
		r.Fatalf("downloading the folder as a zip: %v", err)
	}
	r.Res.Read = time.Since(start).Seconds()
	if got := unzipped(r, whole); !maps.EqualFunc(got, tree, bytes.Equal) {
		r.Fatalf("the zip has %q, want %q, each file as it was sent", slices.Sorted(maps.Keys(got)), names)
	}

	some, err := files.Zip(ctx, dir, "notes", "readme.txt")
	if err != nil {
		r.Fatalf("downloading two entries as a zip: %v", err)
	}
	want := map[string][]byte{"notes/": nil, "notes/to do.txt": tree["notes/to do.txt"], "notes/empty.txt": {}, "readme.txt": tree["readme.txt"]}
	if got := unzipped(r, some); !maps.EqualFunc(got, want, bytes.Equal) {
		r.Fatalf("the zip of two entries has %q, want %q", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}

// TestSmokeSearchByName: a search finds, below a folder, the files and
// folders whose names have every word asked for, in any case, each with
// the folder it is in. The share's user searches the same way and sees
// the share's paths.
func TestSmokeSearchByName(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "search")
	ctx := r.Ctx
	files := r.B.VolumeFiles()
	const remote = "searched"
	dir := path.Join(r.B.Creds.Folder, remote)
	if err := files.Mkdir(ctx, path.Join(dir, "reports/2026")); err != nil {
		r.Fatalf("making the folders: %v", err)
	}
	for _, n := range []string{"Quarterly Report 2026.pdf", "notes.txt", "reports/q1 report.txt", "reports/2026/summary.txt"} {
		if _, err := files.Put(ctx, path.Join(dir, n), []byte(n), "fail"); err != nil {
			r.Fatalf("uploading %s: %v", n, err)
		}
	}

	if got := found(r, files, dir, "REPORT"); !slices.Equal(got, []string{dir + "/Quarterly Report 2026.pdf", dir + "/reports", dir + "/reports/q1 report.txt"}) {
		r.Fatalf("a search for REPORT found %q", got)
	}
	if got := found(r, files, dir, "report 2026"); !slices.Equal(got, []string{dir + "/Quarterly Report 2026.pdf"}) {
		r.Fatalf("a search for report 2026 found %q", got)
	}
	if got := found(r, files, dir+"/reports", "2026"); !slices.Equal(got, []string{dir + "/reports/2026"}) {
		r.Fatalf("a search for 2026 in reports found %q", got)
	}

	u, err := r.B.SignIn(ctx, r.B.Creds.User, r.B.Creds.Password)
	if err != nil {
		r.Fatalf("signing the share's user in: %v", err)
	}
	if got := found(r, u.ShareFiles(r.B.Creds.Share), "/"+remote, "report 2026"); !slices.Equal(got, []string{"/" + remote + "/Quarterly Report 2026.pdf"}) {
		r.Fatalf("the user's search for report 2026 found %q", got)
	}
}

// random is n bytes no two runs share.
func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// trashed lists the trash's items that were below dir, the newest first.
func trashed(r *runner.Run, f *runner.FileAPI, dir string) []runner.TrashItem {
	r.T.Helper()
	items, err := f.Trash(r.Ctx)
	if err != nil {
		r.Fatalf("listing the trash: %v", err)
	}
	var below []runner.TrashItem
	for _, it := range items {
		if strings.HasPrefix(it.Path, dir+"/") {
			below = append(below, it)
		}
	}
	return below
}

// settled waits for an upload whose piece was cut short to stop growing,
// as the web app waits before it asks, and says how much it has.
func settled(r *runner.Run, f *runner.FileAPI, id string) int64 {
	r.T.Helper()
	last, same := int64(-1), 0
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		up, err := f.UploadStatus(r.Ctx, id)
		if err != nil {
			r.Fatalf("asking how much of the upload came: %v", err)
		}
		if up.Have == last {
			if same++; same == 2 {
				return last
			}
		} else {
			last, same = up.Have, 0
		}
	}
	r.Fatalf("the upload was still growing 10 s after its piece was cut short")
	return 0
}

// found searches below dir and returns the paths found, sorted.
func found(r *runner.Run, f *runner.FileAPI, dir, q string) []string {
	r.T.Helper()
	results, more, err := f.Search(r.Ctx, dir, q)
	if err != nil || more {
		r.Fatalf("searching %s for %q: more %v, %v", dir, q, more, err)
	}
	var paths []string
	for _, e := range results {
		paths = append(paths, path.Join(e.Folder, e.Name))
	}
	slices.Sort(paths)
	return paths
}

// unzipped is a zip's entries, folders ending in "/" with no data. Every
// entry must be stored, not compressed.
func unzipped(r *runner.Run, data []byte) map[string][]byte {
	r.T.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		r.Fatalf("reading the zip: %v", err)
	}
	got := map[string][]byte{}
	for _, f := range zr.File {
		if f.Method != zip.Store {
			r.Fatalf("the zip's %s is compressed (method %d), not stored", f.Name, f.Method)
		}
		if strings.HasSuffix(f.Name, "/") {
			got[f.Name] = nil
			continue
		}
		rc, err := f.Open()
		if err == nil {
			got[f.Name], err = io.ReadAll(rc)
			rc.Close()
		}
		if err != nil {
			r.Fatalf("reading the zip's %s: %v", f.Name, err)
		}
	}
	return got
}

// davRead reads a file of the share over WebDAV.
func davRead(r *runner.Run, c runner.Client, remote, name string) []byte {
	r.T.Helper()
	local := r.T.TempDir()
	if _, err := c.Get(r.Ctx, runner.Job{Local: local, Remote: remote, Names: []string{name}}); err != nil {
		r.Fatalf("reading %s/%s over WebDAV: %v", remote, name, err)
	}
	data, err := os.ReadFile(filepath.Join(local, name))
	if err != nil {
		r.Fatalf("reading what WebDAV wrote: %v", err)
	}
	return data
}

// davList lists a folder of the share over WebDAV, sorted.
func davList(r *runner.Run, c runner.Client, remote string) []string {
	r.T.Helper()
	names, err := c.List(r.Ctx, remote)
	if err != nil {
		r.Fatalf("listing %s over WebDAV: %v", remote, err)
	}
	slices.Sort(names)
	return names
}
