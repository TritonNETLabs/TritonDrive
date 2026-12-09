package scenarios

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// Public links (ADR-0061): a file or folder anyone with its address may
// see and download, with no account. What a link opens is checked byte
// for byte against what was put there, by a visitor with no session.

// TestSmokePublicLinks: links are off until an administrator turns them
// on, and then a share's users make them only in shares that allow them.
// The share's user links a folder: a visitor lists it, downloads a file in
// two ranges, and the folder as one zip, and the downloads are counted;
// nothing can be changed through the link. An administrator links a file
// of the volume with a password: without it, or with a wrong one, the
// file isn't sent; with it, it is, to that visitor only. The link's page
// is at /l/{code}, not to be indexed. A link expires; a removed link and
// one whose file is in the trash open nothing; turning links off stops
// them all, and turning them on again brings them back.
func TestSmokePublicLinks(t *testing.T) {
	r := bench.Start(t, "smoke", "webapp", "public links")
	ctx := r.Ctx
	files := r.B.VolumeFiles()
	const share = "linked"
	dir := path.Join(r.B.Creds.Folder, "linked")
	tree := map[string][]byte{
		"trip/photo.bin": random(1 << 20),
		"trip/notes.txt": []byte("what to bring\n"),
		"report.pdf":     random(300 << 10),
	}
	for _, d := range []string{dir, path.Join(dir, "trip")} {
		if err := files.Mkdir(ctx, d); err != nil {
			r.Fatalf("making %s: %v", d, err)
		}
	}
	for n, data := range tree {
		if _, err := files.Put(ctx, path.Join(dir, n), data, "fail"); err != nil {
			r.Fatalf("uploading %s: %v", n, err)
		}
		r.Res.Files++
		r.Res.Bytes += int64(len(data))
	}
	err := r.B.API(ctx, "POST", "/api/shares", map[string]any{"name": share, "volume": r.B.Creds.Volume, "path": dir,
		"access": []map[string]any{{"user": r.B.Creds.User, "writable": true}}}, nil)
	if err != nil {
		r.Fatalf("making the share: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		r.B.SetLinksOn(ctx, false)
		r.B.API(ctx, "DELETE", "/api/shares/"+share, nil, nil)
	})
	u, err := r.B.SignIn(ctx, r.B.Creds.User, r.B.Creds.Password)
	if err != nil {
		r.Fatalf("signing the share's user in: %s", r.B.Redact(err.Error()))
	}

	// Off, and then in a share that doesn't allow them, nobody makes links.
	if _, err := u.MakeLink(ctx, map[string]any{"share": share, "path": "/trip"}); !answered(err, 409, "conflict") {
		r.Fatalf("a link while links are off: %v, want 409 conflict", err)
	}
	if err := r.B.SetLinksOn(ctx, true); err != nil {
		r.Fatalf("turning links on: %v", err)
	}
	if _, err := u.MakeLink(ctx, map[string]any{"share": share, "path": "/trip"}); !answered(err, 403, "denied") {
		r.Fatalf("a link in a share that allows none: %v, want 403 denied", err)
	}
	err = r.B.API(ctx, "PUT", "/api/shares/"+share, map[string]any{"volume": r.B.Creds.Volume, "path": dir,
		"access": []map[string]any{{"user": r.B.Creds.User, "writable": true}}, "links": true}, nil)
	if err != nil {
		r.Fatalf("letting the share's users make links: %v", err)
	}

	// The user links a folder; a visitor browses and downloads it.
	folder, err := u.MakeLink(ctx, map[string]any{"share": share, "path": "/trip"})
	if err != nil || folder.State != "open" || !folder.Dir || folder.Password || folder.Expires.IsZero() {
		r.Fatalf("the folder's link: %+v, %v; want an open folder link with no password that expires", folder, err)
	}
	if days := time.Until(folder.Expires).Hours() / 24; days < 29.9 || days > 30.1 {
		r.Errorf("the folder's link expires in %.1f days, want 30", days)
	}
	code := folder.Code()
	visitor := r.B.Visitor()
	got := visit(r, visitor, runner.LinkPath(code, "", ""), "")
	if got.Status != 200 || !strings.Contains(string(got.Body), `"name":"trip"`) {
		r.Fatalf("opening the folder's link: %d %s", got.Status, got.Body)
	}
	got = visit(r, visitor, runner.LinkPath(code, "/files", "/"), "")
	for _, n := range []string{"photo.bin", "notes.txt"} {
		if !strings.Contains(string(got.Body), `"name":"`+n+`"`) {
			r.Fatalf("the folder's link lists %d %s, without %s", got.Status, got.Body, n)
		}
	}
	photo := tree["trip/photo.bin"]
	first := visit(r, visitor, runner.LinkPath(code, "/content", "/photo.bin"), "bytes=0-99999")
	rest := visit(r, visitor, runner.LinkPath(code, "/content", "/photo.bin"), "bytes=100000-")
	if first.Status != 206 || rest.Status != 206 || !bytes.Equal(append(first.Body, rest.Body...), photo) {
		r.Fatalf("the photo in two ranges: %d and %d, %d bytes; want 206s and the photo's %d", first.Status, rest.Status, len(first.Body)+len(rest.Body), len(photo))
	}
	got = visit(r, visitor, runner.LinkPath(code, "/zip", "/"), "")
	if got.Status != 200 {
		r.Fatalf("the folder as a zip: %d %s", got.Status, got.Body)
	}
	zr, err := zip.NewReader(bytes.NewReader(got.Body), int64(len(got.Body)))
	if err != nil {
		r.Fatalf("reading the zip: %v", err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, path.Base(f.Name))
		rc, err := f.Open()
		if err != nil {
			r.Fatalf("opening %s in the zip: %v", f.Name, err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		if want := tree["trip/"+path.Base(f.Name)]; !bytes.Equal(data, want) {
			r.Errorf("%s in the zip: %d bytes, want %d", f.Name, len(data), len(want))
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"notes.txt", "photo.bin"}) {
		r.Errorf("the zip holds %q, want the folder's two files", names)
	}
	// One download of the photo, from its first byte, and the zip.
	waitDownloads(r, u, folder.ID, 2)
	// Read-only: nothing changes through a link, and a path can't climb out.
	for _, m := range []string{"PUT", "DELETE", "POST"} {
		if got, err := visitor.Send(ctx, m, runner.LinkPath(code, "/content", "/new.txt"), nil); err != nil || got.Status/100 == 2 {
			r.Errorf("%s through the link: %d, %v; want it refused", m, got.Status, err)
		}
	}
	if got := visit(r, visitor, runner.LinkPath(code, "/content", "/../report.pdf"), ""); got.Status == 200 {
		r.Errorf("a path out of the linked folder answered %d", got.Status)
	}

	// The link's page: the web app, not to be indexed.
	got = visit(r, visitor, "/l/"+code, "")
	if got.Status != 200 || !strings.Contains(got.Header.Get("Content-Type"), "text/html") || got.Header.Get("X-Robots-Tag") != "noindex, nofollow" {
		r.Errorf("the link's page: %d %q, X-Robots-Tag %q", got.Status, got.Header.Get("Content-Type"), got.Header.Get("X-Robots-Tag"))
	}

	// An administrator links a file of the volume, with a password.
	const pw = "a bench link password"
	file, err := r.B.MakeLink(ctx, map[string]any{"volume": r.B.Creds.Volume, "path": path.Join(dir, "report.pdf"), "password": pw, "never": true})
	if err != nil || file.Dir || !file.Password || !file.Expires.IsZero() {
		r.Fatalf("the report's link: %+v, %v; want a file link with a password that never expires", file, err)
	}
	report := runner.LinkPath(file.Code(), "/content", "/")
	if got := visit(r, visitor, report, ""); got.Status != 401 || got.Code() != "link_password" {
		r.Fatalf("the report with no password: %d %s, want 401 link_password", got.Status, got.Body)
	}
	if got, err := visitor.Send(ctx, "POST", runner.LinkPath(file.Code(), "/password", ""), map[string]string{"password": "not it"}); err != nil || got.Status != 401 || got.Code() != "link_wrong" {
		r.Fatalf("a wrong password: %d %s, %v; want 401 link_wrong", got.Status, got.Body, err)
	}
	if got, err := visitor.Send(ctx, "POST", runner.LinkPath(file.Code(), "/password", ""), map[string]string{"password": pw}); err != nil || got.Status != 204 {
		r.Fatalf("the right password: %d %s, %v; want 204", got.Status, got.Body, err)
	}
	if got := visit(r, visitor, report, ""); got.Status != 200 || !bytes.Equal(got.Body, tree["report.pdf"]) {
		r.Fatalf("the report with its password: %d, %d bytes; want 200 and the report", got.Status, len(got.Body))
	}
	if got := visit(r, r.B.Visitor(), report, ""); got.Status != 401 {
		r.Errorf("another visitor, who gave no password: %d, want 401", got.Status)
	}
	all, err := r.B.AllLinks(ctx)
	if err != nil || len(all) < 2 {
		r.Fatalf("every link: %d, %v", len(all), err)
	}
	for _, l := range all {
		if l.URL != "" && l.By != r.B.Creds.Admin {
			r.Errorf("the administrators' list shows %s's link's address", l.By)
		}
	}

	// A link expires.
	soon := time.Now().Add(4 * time.Second)
	if _, err := u.ChangeLink(ctx, folder.ID, map[string]any{"expires": soon}); err != nil {
		r.Fatalf("making the folder's link expire soon: %v", err)
	}
	for time.Now().Before(soon.Add(10 * time.Second)) {
		if got = visit(r, visitor, runner.LinkPath(code, "", ""), ""); got.Status != 200 {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if got.Status != 410 || got.Code() != "link_expired" {
		r.Fatalf("the expired link: %d %s, want 410 link_expired", got.Status, got.Body)
	}
	if _, err := u.ChangeLink(ctx, folder.ID, map[string]any{"never": true}); err != nil {
		r.Fatalf("making the folder's link never expire: %v", err)
	}
	if got := visit(r, visitor, runner.LinkPath(code, "", ""), ""); got.Status != 200 {
		r.Fatalf("the folder's link once it never expires: %d %s", got.Status, got.Body)
	}

	// Off, every link stops; on again, they come back.
	if err := r.B.SetLinksOn(ctx, false); err != nil {
		r.Fatalf("turning links off: %v", err)
	}
	if got := visit(r, visitor, runner.LinkPath(code, "", ""), ""); got.Status != 404 || got.Code() != "link_gone" {
		r.Errorf("the folder's link while links are off: %d %s, want 404 link_gone", got.Status, got.Body)
	}
	if err := r.B.SetLinksOn(ctx, true); err != nil {
		r.Fatalf("turning links on again: %v", err)
	}
	if got := visit(r, visitor, runner.LinkPath(code, "/content", "/notes.txt"), ""); got.Status != 200 || !bytes.Equal(got.Body, tree["trip/notes.txt"]) {
		r.Errorf("the notes once links are on again: %d %q", got.Status, got.Body)
	}

	// In the trash, a file's link opens nothing; removed, a link is gone.
	if err := files.Remove(ctx, path.Join(dir, "report.pdf")); err != nil {
		r.Fatalf("deleting the report: %v", err)
	}
	if got := visit(r, visitor, report, ""); got.Status != 404 || got.Code() != "link_gone" {
		r.Errorf("the report's link once it is in the trash: %d %s, want 404 link_gone", got.Status, got.Body)
	}
	if err := u.RemoveLink(ctx, folder.ID); err != nil {
		r.Fatalf("removing the folder's link: %v", err)
	}
	if got := visit(r, visitor, runner.LinkPath(code, "/files", "/"), ""); got.Status != 404 || got.Code() != "link_gone" {
		r.Errorf("the removed link: %d %s, want 404 link_gone", got.Status, got.Body)
	}
	if mine, err := u.Links(ctx); err != nil || len(mine) != 0 {
		r.Errorf("the user's links once theirs is removed: %d, %v", len(mine), err)
	}
}

// visit gets a path as a visitor with no account.
func visit(r *runner.Run, v *runner.Visitor, p, rng string) runner.Reply {
	r.T.Helper()
	got, err := v.Get(r.Ctx, p, rng)
	if err != nil {
		r.Fatalf("getting %s: %v", p, err)
	}
	return got
}

// waitDownloads waits for the user's link to have counted n downloads.
func waitDownloads(r *runner.Run, u *runner.User, id int64, n int64) {
	r.T.Helper()
	var got int64
	for range 20 {
		mine, err := u.Links(r.Ctx)
		if err != nil {
			r.Fatalf("the user's links: %v", err)
		}
		for _, l := range mine {
			if l.ID == id {
				got = l.Downloads
			}
		}
		if got == n {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	r.Errorf("the link counted %d downloads, want %d", got, n)
}
