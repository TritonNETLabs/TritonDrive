package vfs

import (
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
	"time"
)

// TestUploadInPieces: a file uploaded in pieces shows only once it is
// whole, where it was meant to go, as its uploader made it.
func TestUploadInPieces(t *testing.T) {
	v := staffFolder(t)
	u, err := v.StartUpload(asAlice, "d/big.bin", 10, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/d/big.bin" || u.Size != 10 || u.Have != 0 || u.By != "alice" {
		t.Errorf("started = %+v", u)
	}
	if got := names(t, v, "d"); len(got) != 1 {
		t.Errorf("d lists %v while uploading", got)
	}
	got, err := v.WriteUpload(asAlice, u.ID, 0, strings.NewReader("hello"))
	if err != nil || got.Have != 5 {
		t.Fatalf("first piece = %+v, %v", got, err)
	}
	if got, err := v.Upload(ctx, u.ID); err != nil || got.Have != 5 || got.Path != "/d/big.bin" {
		t.Errorf("upload = %+v, %v", got, err)
	}
	if _, err := v.WriteUpload(asAlice, u.ID, 3, strings.NewReader("lo")); !errors.Is(err, ErrUploadOffset) {
		t.Errorf("a piece not where the upload is: %v", err)
	}
	if _, err := v.FinishUpload(asAlice, u.ID, ExistsFail, "alice"); !errors.Is(err, ErrUploadIncomplete) {
		t.Errorf("finish half an upload: %v", err)
	}
	if got, err := v.WriteUpload(asAlice, u.ID, 5, strings.NewReader("world and more")); !errors.Is(err, ErrUploadSize) || got.Have != 10 {
		t.Errorf("a piece past the size = %+v, %v", got, err)
	}
	to, err := v.FinishUpload(asAlice, u.ID, ExistsFail, "alice")
	if err != nil || to != "/d/big.bin" {
		t.Fatalf("finish = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAlice, to); string(b) != "helloworld" {
		t.Errorf("uploaded content = %q", b)
	}
	if e, _ := v.Stat(ctx, to); e.Owner != aliceID || e.Group != staffID {
		t.Errorf("uploaded file = %+v; want alice's, in staff", e)
	}
	if noted(t, v, to) {
		t.Errorf("the uploaded file keeps the upload's note")
	}
	if _, err := v.Upload(ctx, u.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the upload is still there: %v", err)
	}
	if _, err := v.StartUpload(asBob, "d/bob.bin", 1, "bob"); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("bob, who may only read, starts an upload: %v", err)
	}
	if _, err := v.StartUpload(asAlice, "d/missing/x", 1, "alice"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an upload into a missing folder: %v", err)
	}
	if _, err := v.Upload(ctx, "../d/a.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an upload by a path: %v", err)
	}
}

// noted says whether the entry at p still has a server's note on it, as
// entries of the hidden areas have.
func noted(t *testing.T, v *Volume, p string) bool {
	t.Helper()
	n, err := v.lookup(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := n.Xattrs[noteXattr]
	return ok
}

// cutShort reads n bytes of s, then fails as a dropped connection does.
type cutShort struct {
	r io.Reader
}

func (c *cutShort) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

// TestUploadCutShort: what came of a piece cut short is kept, and the
// upload goes on from there.
func TestUploadCutShort(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	u, err := v.StartUpload(asAdmin, "f", 8, "admin")
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.WriteUpload(asAdmin, u.ID, 0, &cutShort{strings.NewReader("abc")})
	if !errors.Is(err, io.ErrUnexpectedEOF) || got.Have != 3 {
		t.Errorf("a piece cut short = %+v, %v", got, err)
	}
	if got, _ := v.Upload(ctx, u.ID); got.Have != 3 {
		t.Errorf("the node has %d bytes; want 3", got.Have)
	}
	if _, err := v.WriteUpload(asAdmin, u.ID, 3, strings.NewReader("defgh")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.FinishUpload(asAdmin, u.ID, ExistsFail, "admin"); err != nil {
		t.Fatal(err)
	}
	if b, _ := v.ReadFile(asAdmin, "f"); string(b) != "abcdefgh" {
		t.Errorf("content = %q", b)
	}
}

// whole uploads content to p in one piece, ready to finish.
func whole(t *testing.T, v *Volume, p, content string) Upload {
	t.Helper()
	u, err := v.StartUpload(asAdmin, p, int64(len(content)), "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.WriteUpload(asAdmin, u.ID, 0, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	return u
}

// TestFinishUploadOverAFile: a file where the upload goes fails it, is
// replaced and kept in the trash, or stays beside it, as asked.
func TestFinishUploadOverAFile(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "a file", v.WriteFile(asAdmin, "a.txt", []byte("old"), 0o644))

	u := whole(t, v, "a.txt", "new")
	if _, err := v.FinishUpload(asAdmin, u.ID, ExistsFail, "admin"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("finish over a file: %v", err)
	}
	if to, err := v.FinishUpload(asAdmin, u.ID, ExistsKeepBoth, "admin"); err != nil || to != "/a (2).txt" {
		t.Errorf("keep both = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAdmin, "a.txt"); string(b) != "old" {
		t.Errorf("kept file = %q", b)
	}
	if noted(t, v, "/a (2).txt") {
		t.Errorf("the file kept beside keeps the upload's note")
	}

	u = whole(t, v, "a.txt", "newer")
	if to, err := v.FinishUpload(asAdmin, u.ID, ExistsReplace, "carol"); err != nil || to != "/a.txt" {
		t.Fatalf("replace = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAdmin, "a.txt"); string(b) != "newer" {
		t.Errorf("replaced content = %q", b)
	}
	if noted(t, v, "/a.txt") {
		t.Errorf("the replacing file keeps the upload's note")
	}
	items, _ := v.TrashItems(ctx)
	if len(items) != 1 || items[0].Path != "/a.txt" || items[0].By != "carol" || items[0].Size != 3 {
		t.Fatalf("trash = %+v; want the replaced file", items)
	}
	if to, err := v.Untrash(asAdmin, items[0].ID); err != nil || to != "/a (3).txt" {
		t.Errorf("put the replaced file back = %q, %v", to, err)
	}
	if b, _ := v.ReadFile(asAdmin, "a (3).txt"); string(b) != "old" {
		t.Errorf("the replaced file = %q", b)
	}

	ok(t, "a folder", v.Mkdir(asAdmin, "dir", 0o755))
	u = whole(t, v, "dir", "x")
	if _, err := v.FinishUpload(asAdmin, u.ID, ExistsReplace, "admin"); !errors.Is(err, ErrIsDir) {
		t.Errorf("replace a folder: %v", err)
	}
	if _, err := v.FinishUpload(asAdmin, u.ID, ExistsFail, "admin"); !errors.Is(err, ErrIsDir) {
		t.Errorf("finish over a folder: %v", err)
	}
	if items, _ := v.TrashItems(ctx); len(items) != 0 {
		t.Errorf("a refused replace left %+v in the trash", items)
	}
	ok(t, "cancel", v.CancelUpload(asAdmin, u.ID))
	if _, err := v.Upload(ctx, u.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a cancelled upload: %v", err)
	}
}

// TestFinishUploadReplaceHeldToLocks: a replace another protocol's lock
// stops leaves nothing in the trash.
func TestFinishUploadReplaceHeldToLocks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/f")
	if err := v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 0, End: 9}, false); err != nil {
		t.Fatal(err)
	}
	u := whole(t, v, "f", "new")
	web := WithActor(ctx, Actor{System: true, Protocol: "web"})
	if _, err := v.FinishUpload(web, u.ID, ExistsReplace, "admin"); !errors.Is(err, ErrLockConflict) {
		t.Errorf("replace a file SMB has locked: %v", err)
	}
	if items, _ := v.TrashItems(ctx); len(items) != 0 {
		t.Errorf("trash = %+v", items)
	}
}

// TestSweepUploads: uploads no piece came to for a while go; S3's are its
// own.
func TestSweepUploads(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	stale := whole(t, v, "stale", "abc")
	area, err := v.Uploads(sysCtx)
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "an S3 upload", area.MkdirAll(sysCtx, "mp-1", 0o700))
	x.clock.advance(25 * time.Hour)
	fresh := whole(t, v, "fresh", "abc")
	if n, err := v.SweepUploads(sysCtx, x.clock.now().Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("sweep = %d, %v; want the stale one", n, err)
	}
	if _, err := v.Upload(ctx, stale.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the stale upload: %v", err)
	}
	if _, err := v.Upload(ctx, fresh.ID); err != nil {
		t.Errorf("the fresh upload: %v", err)
	}
	if _, err := area.Stat(sysCtx, "mp-1"); err != nil {
		t.Errorf("S3's upload: %v", err)
	}
}
