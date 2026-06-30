package sftp

import (
	"io"
	"io/fs"
	"slices"
	"testing"
)

// TestSymlinks: SFTP clients make and read symbolic links, and the server
// follows them as OpenSSH would, but never out of the share (ADR-0024).
func TestSymlinks(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "docs/dir", 0o755)
	e.vol.WriteFile(ctx, "docs/dir/f.txt", []byte("in the share"), 0o644)
	e.vol.WriteFile(ctx, "public/p.txt", []byte("another share"), 0o644)
	c := e.client("alice", "pw-a")

	// Made by the client, stored as sent.
	if err := c.Symlink("dir/f.txt", "/docs/l"); err != nil {
		t.Fatal(err)
	}
	if err := c.Symlink("dir", "/docs/dl"); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.Readlink(ctx, "docs/l"); err != nil || got != "dir/f.txt" {
		t.Fatalf("stored link = %q, %v", got, err)
	}
	if got, err := c.ReadLink("/docs/l"); err != nil || got != "dir/f.txt" {
		t.Fatalf("ReadLink = %q, %v", got, err)
	}
	fi, err := c.Lstat("/docs/l")
	if err != nil || fi.Mode()&fs.ModeSymlink == 0 || fi.Name() != "l" || fi.Size() != 9 {
		t.Fatalf("Lstat = %v, %v", fi, err)
	}
	if fi, err := c.Stat("/docs/l"); err != nil || fi.Mode()&fs.ModeSymlink != 0 || fi.Size() != 12 || fi.Name() != "l" {
		t.Fatalf("Stat follows: %v, %v", fi, err)
	}
	if es, err := c.ReadDir("/docs"); err != nil || !slices.Equal(names(es), []string{"dir", "dl", "l"}) {
		t.Fatalf("ReadDir = %v, %v", names(es), err)
	}

	// Followed for reading, writing, listing and creating.
	read := func(p string) string {
		t.Helper()
		f, err := c.Open(p)
		if err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	if got := read("/docs/l"); got != "in the share" {
		t.Fatalf("through a link: %q", got)
	}
	if es, err := c.ReadDir("/docs/dl"); err != nil || !slices.Equal(names(es), []string{"f.txt"}) {
		t.Fatalf("listing through a link: %v, %v", names(es), err)
	}
	f, err := c.Create("/docs/dl/new.txt")
	if err != nil {
		t.Fatal(err)
	}
	f.Write([]byte("made through a link"))
	f.Close()
	if got, err := e.vol.ReadFile(ctx, "docs/dir/new.txt"); err != nil || string(got) != "made through a link" {
		t.Fatalf("written through a link: %q, %v", got, err)
	}
	if err := c.Mkdir("/docs/dl/sub"); err != nil {
		t.Fatal(err)
	}
	if e, err := e.vol.Stat(ctx, "docs/dir/sub"); err != nil || !e.IsDir {
		t.Fatalf("made through a link: %v", err)
	}

	// Never out of the share: not up into another share's folder, nor to
	// an absolute path.
	for p, target := range map[string]string{"docs/up": "../public/p.txt", "docs/abs": "/public/p.txt", "docs/top": "../secret.txt"} {
		if err := e.vol.Symlink(ctx, target, p); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"/docs/up", "/docs/abs", "/docs/top"} {
		if _, err := c.Open(p); err == nil {
			t.Errorf("%s: followed out of the share", p)
		}
		if _, err := c.Stat(p); err == nil {
			t.Errorf("%s: stat followed out of the share", p)
		}
		if got, err := c.ReadLink(p); err != nil || got == "" {
			t.Errorf("%s: ReadLink = %q, %v", p, got, err)
		}
	}

	// Removing and renaming act on the link itself.
	if err := c.Rename("/docs/l", "/docs/dir/l2"); err != nil {
		t.Fatal(err)
	}
	if got, err := e.vol.Readlink(ctx, "docs/dir/l2"); err != nil || got != "dir/f.txt" {
		t.Fatalf("moved link = %q, %v", got, err)
	}
	if err := c.Remove("/docs/dl"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.vol.Stat(ctx, "docs/dir/f.txt"); err != nil {
		t.Fatalf("removing a link removed its target's contents: %v", err)
	}

	// A reader reads links and makes none.
	b := e.client("bob", "pw-b")
	if got, err := b.ReadLink("/docs/up"); err != nil || got != "../public/p.txt" {
		t.Fatalf("bob's ReadLink = %q, %v", got, err)
	}
	if err := b.Symlink("dir", "/docs/bobs"); err == nil {
		t.Fatal("bob made a link")
	}
	if err := c.Symlink("x", "/new-top-level"); err == nil {
		t.Fatal("a link beside the shares")
	}
}

// TestHardLinks: OpenSSH's hard link extension makes another name of a
// file, in the same share only (ADR-0025).
func TestHardLinks(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "docs/f.txt", []byte("one file"), 0o644)
	c := e.client("alice", "pw-a")
	if err := c.Link("/docs/f.txt", "/docs/g.txt"); err != nil {
		t.Fatal(err)
	}
	a, _ := e.vol.Stat(ctx, "docs/f.txt")
	b, err := e.vol.Stat(ctx, "docs/g.txt")
	if err != nil || a.ID != b.ID || b.Links != 2 {
		t.Fatalf("stored: %+v, %+v, %v", a, b, err)
	}
	if err := c.Remove("/docs/f.txt"); err != nil {
		t.Fatal(err)
	}
	f, err := c.Open("/docs/g.txt")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(f)
	f.Close()
	if string(got) != "one file" {
		t.Fatalf("the other name reads %q", got)
	}
	for _, tc := range []struct{ from, to, why string }{
		{"/docs/g.txt", "/pub/g.txt", "another share"},
		{"/docs/g.txt", "/g.txt", "beside the shares"},
		{"/docs", "/docs/d2", "the share's folder"},
		{"/docs/nothing", "/docs/x", "nothing"},
		{"/docs/g.txt", "/docs/g.txt", "its own name"},
	} {
		if err := c.Link(tc.from, tc.to); err == nil {
			t.Errorf("a hard link from %s: %s", tc.why, tc.to)
		}
	}
	e.vol.MkdirAll(ctx, "docs/dir", 0o755)
	if err := c.Link("/docs/dir", "/docs/dir2"); err == nil {
		t.Fatal("a hard link of a folder")
	}
	if err := e.client("bob", "pw-b").Link("/docs/g.txt", "/docs/bobs.txt"); err == nil {
		t.Fatal("bob made a hard link")
	}
}
