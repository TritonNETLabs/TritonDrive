package server

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// codeOf is the code in a link's address.
func codeOf(t *testing.T, l Link) string {
	t.Helper()
	m := regexp.MustCompile(`^https://nas\.example\.com/l/([A-Za-z0-9_-]{22})$`).FindStringSubmatch(l.URL)
	if m == nil {
		t.Fatalf("the link's address is %q", l.URL)
	}
	return m[1]
}

// linkOf finds a link in a list.
func linkOf(t *testing.T, ls []Link, id int64) Link {
	t.Helper()
	for _, l := range ls {
		if l.ID == id {
			return l
		}
	}
	t.Fatalf("link %d isn't listed: %+v", id, ls)
	return Link{}
}

func (x *fixture) linkState(user string, id int64) Link {
	x.t.Helper()
	ls, err := x.s.Links(ctx, user, false)
	if err != nil {
		x.t.Fatal(err)
	}
	return linkOf(x.t, ls, id)
}

// opens checks what a link opens, and reads a file through it.
func (x *fixture) opens(code, cookie, want string, content []byte) LinkEntry {
	x.t.Helper()
	e, err := x.s.OpenLink(ctx, code, cookie)
	if err != nil || e.Path != want {
		x.t.Fatalf("OpenLink = %+v, %v; want %s", e, err, want)
	}
	if content != nil {
		got, err := e.Volume.ReadFile(e.Context(ctx), e.Path)
		if err != nil || !bytes.Equal(got, content) {
			x.t.Fatalf("reading through the link: %q, %v", got, err)
		}
	}
	return e
}

func (x *fixture) shareDocs(links bool, users ...string) {
	x.t.Helper()
	var access []Access
	for _, u := range users {
		access = append(access, Access{User: u})
	}
	if _, err := x.s.UpdateShare(ctx, "docs", ShareRequest{Volume: "v", Path: "/docs", Access: access, Links: &links}); err != nil {
		x.t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

// uid is a user's id.
func (x *fixture) uid(name string) int64 {
	x.t.Helper()
	var u systemstore.User
	if err := x.s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(name); return err }); err != nil {
		x.t.Fatal(err)
	}
	return u.UID
}

// TestLinks (ADR-0061): links are off until turned on, and made only in
// shares that allow them. A link opens what its maker can read, as they
// see it now: it follows renames, needs its password, expires, and shows
// nothing once the entry is in the trash, moved out of the share, or its
// maker loses access -- or when links are turned off.
func TestLinks(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"bob", "carol"} {
		if _, err := x.s.CreateUser(ctx, u, u+" password", false); err != nil {
			t.Fatal(err)
		}
	}
	v, _ := x.s.Volume(ctx, "v")
	admin := vfs.WithActor(ctx, vfs.Actor{User: UIDBase, System: true})
	v.MkdirAll(admin, "docs/photos", 0o755)
	v.WriteFile(admin, "docs/report.pdf", []byte("the report"), 0o644)
	v.WriteFile(admin, "docs/photos/a.jpg", []byte("a picture"), 0o644)
	v.WriteFile(admin, "other.txt", []byte("other"), 0o644)
	if _, err := x.s.CreateShare(ctx, ShareRequest{Name: "docs", Volume: "v", Path: "/docs", Access: []Access{{User: "bob"}, {User: "carol"}}}); err != nil {
		t.Fatal(err)
	}
	report := LinkRequest{Share: "docs", Path: "/report.pdf"}

	// Off, then on; on, only in a share that allows them.
	if _, err := x.s.CreateLink(ctx, "bob", report); !errors.Is(err, ErrConflict) {
		t.Fatalf("a link while links are off: %v", err)
	}
	if err := x.s.SetLinksOn(ctx, true); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "links.on" {
		t.Errorf("turning links on was recorded as %+v", e)
	}
	if _, err := x.s.CreateLink(ctx, "bob", report); !errors.Is(err, ErrDenied) {
		t.Fatalf("a link in a share that allows none: %v", err)
	}
	if sh, _ := x.s.SharesFor(ctx, "bob"); len(sh) != 1 || sh[0].Links {
		t.Errorf("bob's shares = %+v", sh)
	}
	x.shareDocs(true, "bob", "carol")
	if sh, _ := x.s.SharesFor(ctx, "bob"); len(sh) != 1 || !sh[0].Links {
		t.Errorf("bob's shares = %+v", sh)
	}

	l, err := x.s.CreateLink(ctx, "bob", report)
	if err != nil {
		t.Fatal(err)
	}
	code := codeOf(t, l)
	if l.By != "bob" || l.Share != "docs" || l.Volume != "" || l.Path != "/report.pdf" || l.Name != "report.pdf" || l.Dir || l.Password ||
		l.State != "open" || !l.Expires.Equal(x.clock.now().Add(LinkDays*24*time.Hour)) {
		t.Fatalf("CreateLink = %+v", l)
	}
	if e := x.latest(); e.Action != "link.add" || e.About != "bob" || e.Text != "Made a public link to /report.pdf in share docs." {
		t.Errorf("making a link was recorded as %+v", e)
	}
	x.s.view(ctx, func(tx systemstore.Tx) error {
		sl, err := tx.Link(l.ID)
		if err != nil || bytes.Contains(sl.Code, []byte(code)) {
			t.Errorf("the stored code %x is not sealed: %v", sl.Code, err)
		}
		return nil
	})
	for _, bad := range []LinkRequest{
		{Path: "/report.pdf"},
		{Share: "docs", Path: "/report.pdf", Expires: ptr(x.clock.now().Add(-time.Hour))},
		{Share: "docs", Path: "/report.pdf", Password: ptr("short")},
	} {
		if _, err := x.s.CreateLink(ctx, "bob", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("CreateLink(%+v): %v", bad, err)
		}
	}
	if _, err := x.s.CreateLink(ctx, "bob", LinkRequest{Share: "docs", Path: "/nope"}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a link to nothing: %v", err)
	}
	if _, err := x.s.CreateLink(ctx, "bob", LinkRequest{Share: "nope", Path: "/"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a link in no share: %v", err)
	}
	if _, err := x.s.CreateLink(ctx, "bob", LinkRequest{Volume: "v", Path: "/other.txt"}); !errors.Is(err, ErrDenied) {
		t.Errorf("bob's link in a volume: %v", err)
	}

	// It opens as bob sees it, and follows a rename.
	x.opens(code, "", "/docs/report.pdf", []byte("the report"))
	if err := v.Rename(admin, "docs/report.pdf", "docs/final.pdf"); err != nil {
		t.Fatal(err)
	}
	if e := x.opens(code, "", "/docs/final.pdf", []byte("the report")); e.Name != "final.pdf" || e.Dir {
		t.Errorf("the renamed link opens %+v", e)
	}
	if got := x.linkState("bob", l.ID); got.Path != "/final.pdf" || got.State != "open" {
		t.Errorf("the renamed link is listed as %+v", got)
	}
	for _, bad := range []string{"", "x", strings.Repeat("A", 22), code + "A"} {
		if _, err := x.s.OpenLink(ctx, bad, ""); !errors.Is(err, ErrLinkGone) {
			t.Errorf("OpenLink(%q): %v", bad, err)
		}
	}

	// Uses and downloads are counted.
	x.s.LinkDownloaded(ctx, l.ID)
	x.s.LinkDownloaded(ctx, l.ID)
	if got := x.linkState("bob", l.ID); got.Downloads != 2 || !got.LastUsed.Equal(x.clock.now()) {
		t.Errorf("after two downloads: %+v", got)
	}

	// A folder, with a password: wrong ones count towards sign-in
	// protection, by address.
	folder, err := x.s.CreateLink(ctx, "bob", LinkRequest{Share: "docs", Path: "photos", Password: ptr("link password"), Never: true})
	if err != nil || !folder.Dir || !folder.Password || !folder.Expires.IsZero() || folder.Path != "/photos" {
		t.Fatalf("a folder's link = %+v, %v", folder, err)
	}
	fcode := codeOf(t, folder)
	if _, err := x.s.OpenLink(ctx, fcode, ""); !errors.Is(err, ErrLinkPassword) {
		t.Fatalf("without its password: %v", err)
	}
	if _, _, err := x.s.LinkPassword(ctx, fcode, "wrong password"); !errors.Is(err, ErrLinkWrong) {
		t.Fatalf("a wrong password: %v", err)
	}
	cookie, until, err := x.s.LinkPassword(ctx, fcode, "link password")
	if err != nil || cookie == "" || !until.Equal(x.clock.now().Add(12*time.Hour)) {
		t.Fatalf("LinkPassword = %q, %v, %v", cookie, until, err)
	}
	x.opens(fcode, cookie, "/docs/photos", nil)
	if _, err := x.s.OpenLink(ctx, code, ""); err != nil {
		t.Errorf("a link without a password, opened with no cookie: %v", err)
	}
	if _, err := x.s.OpenLink(ctx, fcode, cookie[:len(cookie)-1]+"A"); !errors.Is(err, ErrLinkPassword) {
		t.Errorf("a forged cookie: %v", err)
	}
	x.clock.advance(13 * time.Hour)
	if _, err := x.s.OpenLink(ctx, fcode, cookie); !errors.Is(err, ErrLinkPassword) {
		t.Errorf("a cookie 13 hours old: %v", err)
	}
	cookie, _, _ = x.s.LinkPassword(ctx, fcode, "link password")
	if _, err := x.s.ChangeLink(ctx, "bob", folder.ID, LinkRequest{Password: ptr("another password")}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenLink(ctx, fcode, cookie); !errors.Is(err, ErrLinkPassword) {
		t.Errorf("a cookie for the old password: %v", err)
	}
	if e := x.latest(); e.Action != "link.change" || len(e.Changes) != 1 || e.Changes[0].To != "a new one" {
		t.Errorf("changing the password was recorded as %+v", e)
	}
	guesser := from("192.0.2.66", "web")
	for i := range 10 {
		x.s.LinkPassword(guesser, fcode, fmt.Sprintf("guess %d", i))
	}
	_, _, err = x.s.LinkPassword(guesser, fcode, "another password")
	tooMany(t, "the right password after ten wrong ones", err, false)
	if _, _, err := x.s.LinkPassword(from("192.0.2.7", "web"), fcode, "another password"); err != nil {
		t.Errorf("from another address: %v", err)
	}
	if _, err := x.s.ChangeLink(ctx, "bob", folder.ID, LinkRequest{Password: ptr("")}); err != nil {
		t.Fatal(err)
	}
	x.opens(fcode, "", "/docs/photos", nil)
	if _, err := x.s.ChangeLink(ctx, "carol", folder.ID, LinkRequest{Never: true}); !errors.Is(err, ErrNotFound) {
		t.Errorf("carol changed bob's link: %v", err)
	}

	// Expiry.
	soon, _ := x.s.CreateLink(ctx, "carol", LinkRequest{Share: "docs", Path: "/final.pdf", Expires: ptr(x.clock.now().Add(time.Hour))})
	x.clock.advance(2 * time.Hour)
	if _, err := x.s.OpenLink(ctx, codeOf(t, soon), ""); !errors.Is(err, ErrLinkExpired) {
		t.Errorf("an expired link: %v", err)
	}
	if got := x.linkState("carol", soon.ID); got.State != "expired" {
		t.Errorf("an expired link is listed as %+v", got)
	}
	if got, err := x.s.ChangeLink(ctx, "carol", soon.ID, LinkRequest{Never: true}); err != nil || got.State != "open" || !got.Expires.IsZero() {
		t.Errorf("an expired link made to last: %+v, %v", got, err)
	}

	// In the trash it's gone; back, it works again.
	item, err := v.Trash(admin, "docs/final.pdf", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenLink(ctx, code, ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link to the trash: %v", err)
	}
	if got := x.linkState("bob", l.ID); got.State != "gone" || got.Path != "" {
		t.Errorf("a link to the trash is listed as %+v", got)
	}
	if _, err := v.Untrash(admin, item.ID); err != nil {
		t.Fatal(err)
	}
	x.opens(code, "", "/docs/final.pdf", nil)

	// What bob may not read he can't share, and his links show nothing
	// once he can't read it.
	bobID := x.uid("bob")
	secret := &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: bobID, Mask: acl.All}}}
	v.WriteFile(admin, "docs/secret.txt", []byte("secret"), 0o644)
	if err := v.SetACL(admin, "docs/secret.txt", secret); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateLink(ctx, "carol", LinkRequest{Share: "docs", Path: "/secret.txt"}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("carol's link to what she can't read: %v", err)
	}
	sl, err := x.s.CreateLink(ctx, "bob", LinkRequest{Share: "docs", Path: "/secret.txt"})
	if err != nil {
		t.Fatal(err)
	}
	x.opens(codeOf(t, sl), "", "/docs/secret.txt", []byte("secret"))
	if err := v.SetACL(admin, "docs/secret.txt", &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: x.uid("carol"), Mask: acl.All}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenLink(ctx, codeOf(t, sl), ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link to what its maker can no longer read: %v", err)
	}

	// Moved out of the share, it's gone.
	if err := v.Rename(admin, "docs/photos", "photos"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenLink(ctx, fcode, ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link moved out of its share: %v", err)
	}
	v.Rename(admin, "photos", "docs/photos")
	x.opens(fcode, "", "/docs/photos", nil)

	// Administrators make links anywhere.
	al, err := x.s.CreateLink(ctx, "admin", LinkRequest{Volume: "v", Path: "/other.txt"})
	if err != nil || al.Volume != "v" || al.Share != "" || al.Path != "/other.txt" {
		t.Fatalf("the administrator's link = %+v, %v", al, err)
	}
	x.opens(codeOf(t, al), "", "/other.txt", []byte("other"))
	all, err := x.s.Links(ctx, "admin", true)
	if err != nil || len(all) != 5 || linkOf(t, all, l.ID).URL != "" || linkOf(t, all, al.ID).URL == "" {
		t.Errorf("everyone's links, as the administrator sees them: %+v, %v", all, err)
	}

	// Losing access to the share, or its switch, stops a link; so does
	// turning links off.
	x.shareDocs(true, "carol")
	if _, err := x.s.OpenLink(ctx, code, ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link of someone who lost access: %v", err)
	}
	x.shareDocs(false, "bob", "carol")
	if _, err := x.s.OpenLink(ctx, code, ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link in a share that no longer allows them: %v", err)
	}
	if got := x.linkState("bob", l.ID); got.State != "off" {
		t.Errorf("a link in a share that no longer allows them is listed as %+v", got)
	}
	x.shareDocs(true, "bob", "carol")
	x.opens(code, "", "/docs/final.pdf", nil)
	if err := x.s.SetLinksOn(ctx, false); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "links.off" {
		t.Errorf("turning links off was recorded as %+v", e)
	}
	if _, err := x.s.OpenLink(ctx, codeOf(t, al), ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a link while links are off: %v", err)
	}
	if got := x.linkState("bob", l.ID); got.State != "off" {
		t.Errorf("a link while links are off is listed as %+v", got)
	}
	if sh, _ := x.s.SharesFor(ctx, "bob"); sh[0].Links {
		t.Error("bob's share allows links while they are off")
	}
	x.s.SetLinksOn(ctx, true)

	// A restart keeps the links, and forgets passwords given.
	pl, _ := x.s.CreateLink(ctx, "carol", LinkRequest{Share: "docs", Path: "/final.pdf", Password: ptr("carol's link")})
	cookie, _, _ = x.s.LinkPassword(ctx, codeOf(t, pl), "carol's link")
	x.reopen()
	if got := x.linkState("carol", pl.ID); got.URL != pl.URL {
		t.Errorf("after a restart: %+v", got)
	}
	if _, err := x.s.OpenLink(ctx, codeOf(t, pl), cookie); !errors.Is(err, ErrLinkPassword) {
		t.Errorf("a cookie from before a restart: %v", err)
	}

	// Removing.
	if err := x.s.DeleteLink(ctx, "carol", l.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("carol removed bob's link: %v", err)
	}
	if err := x.s.DeleteLink(ctx, "", l.ID); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "link.delete" || e.About != "bob" {
		t.Errorf("removing a link was recorded as %+v", e)
	}
	if _, err := x.s.OpenLink(ctx, code, ""); !errors.Is(err, ErrLinkGone) {
		t.Errorf("a removed link: %v", err)
	}
	// And a user's links go with them.
	if err := x.s.DeleteUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if ls, _ := x.s.Links(ctx, "admin", true); len(ls) != 3 {
		t.Errorf("after bob went: %+v", ls)
	}
}

// TestLinkLockedVolume: a link into a private volume that is locked isn't
// available now.
func TestLinkLockedVolume(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	x.write("secret", "plans.txt", []byte("plans"))
	x.s.SetLinksOn(ctx, true)
	l, err := x.s.CreateLink(ctx, "admin", LinkRequest{Volume: "secret", Path: "/plans.txt"})
	if err != nil {
		t.Fatal(err)
	}
	x.opens(codeOf(t, l), "", "/plans.txt", []byte("plans"))
	if _, err := x.s.LockVolume(ctx, tok, "secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.OpenLink(ctx, codeOf(t, l), ""); !errors.Is(err, ErrLinkUnavailable) {
		t.Errorf("a link into a locked volume: %v", err)
	}
	if got := x.linkState("admin", l.ID); got.State != "unavailable" {
		t.Errorf("a link into a locked volume is listed as %+v", got)
	}
}
