//go:build linux

package smb

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSMBLinks: Samba follows symbolic links inside a share, and none that
// leads out of it (ADR-0024).
func TestSMBLinks(t *testing.T) {
	e := newEnv(t)
	e.vol.MkdirAll(ctx, "media/sub", 0o755)
	e.vol.WriteFile(ctx, "media/sub/inner.txt", []byte("inner"), 0o644)
	e.vol.WriteFile(ctx, "secret.txt", []byte("not shared"), 0o644)
	for p, target := range map[string]string{
		"media/l":   "hello.txt",
		"media/dl":  "sub",
		"media/out": "../secret.txt",
		"media/abs": "/etc/hostname",
	} {
		if err := e.vol.Symlink(ctx, target, p); err != nil {
			t.Fatal(err)
		}
	}
	back := filepath.Join(t.TempDir(), "back")
	e.must("bob", "get l "+back)
	if got, _ := os.ReadFile(back); string(got) != "hello" {
		t.Fatalf("through a link: %q", got)
	}
	e.must("bob", "get dl\\inner.txt "+back)
	if got, _ := os.ReadFile(back); string(got) != "inner" {
		t.Fatalf("through a link to a folder: %q", got)
	}
	if out := e.must("bob", "ls dl\\*"); !strings.Contains(out, "inner.txt") {
		t.Fatalf("listing through a link:\n%s", out)
	}
	for _, name := range []string{"out", "abs"} {
		os.Remove(back)
		out, err := e.smbclient("bob", e.pw["bob"], "media", "get "+name+" "+back)
		if err == nil && !strings.Contains(out, "NT_STATUS_") {
			t.Fatalf("%s: followed out of the share:\n%s", name, out)
		}
		if got, _ := os.ReadFile(back); len(got) > 0 {
			t.Fatalf("%s: read %q from outside the share", name, got)
		}
	}
}

// afpInfo is a Mac's Finder info as the AFP_AfpInfo stream carries it: a
// signature, a version, and 32 bytes of Finder info (here, file type TEXT
// and creator ttxt), 60 bytes in all.
func afpInfo() []byte {
	b := make([]byte, 60)
	copy(b, "AFP\x00\x00\x00\x01\x00")  // signature, version 0x00000100
	copy(b[12:], []byte{0x80, 0, 0, 0}) // no backup time
	copy(b[16:], "TEXTttxt")
	return b
}

// TestSMBAttributes: DOS attributes, Windows streams and Mac metadata are
// kept in the files' extended attributes (ADR-0024), so nothing appears
// beside the files; a Mac's resource fork is the exception, in a ._ file
// that SMB clients never see.
func TestSMBAttributes(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	local := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	back := filepath.Join(dir, "back")
	read := func(user, remote string) string {
		t.Helper()
		os.Remove(back)
		e.must(user, fmt.Sprintf("get \"%s\" %s", remote, back))
		got, _ := os.ReadFile(back)
		return string(got)
	}

	// DOS attributes.
	e.must("alice", "setmode hello.txt +h")
	if out := e.must("bob", "allinfo hello.txt"); !strings.Contains(out, "attributes: H (2)") {
		t.Fatalf("after setting hidden:\n%s", out)
	}
	if names, _ := e.vol.ListXattrs(ctx, "media/hello.txt"); !slices.Contains(names, "user.DOSATTRIB") {
		t.Fatalf("attributes stored: %q", names)
	}

	// A Windows stream (as Windows marks downloaded files).
	zone := "[ZoneTransfer]\r\nZoneId=3\r\n"
	e.must("alice", fmt.Sprintf("put %s \"hello.txt:Zone.Identifier\"", local("zone", []byte(zone))))
	if got := read("bob", "hello.txt:Zone.Identifier"); got != zone {
		t.Fatalf("stream reads %q", got)
	}
	if out := e.must("bob", "allinfo hello.txt"); !strings.Contains(out, ":Zone.Identifier:$DATA") {
		t.Fatalf("streams not listed:\n%s", out)
	}
	if got := read("bob", "hello.txt"); got != "hello" {
		t.Fatalf("the file itself reads %q", got)
	}

	// Mac Finder info, then a resource fork.
	e.must("alice", fmt.Sprintf("put %s \"hello.txt:AFP_AfpInfo\"", local("afp", afpInfo())))
	if got := read("bob", "hello.txt:AFP_AfpInfo"); !bytes.Equal([]byte(got)[16:24], []byte("TEXTttxt")) {
		t.Fatalf("Finder info reads %q", got)
	}
	if es, _ := e.vol.List(ctx, "media"); len(es) != 1 {
		t.Fatalf("something appeared beside the file: %+v", es)
	}
	fork := strings.Repeat("resource fork ", 100)
	e.must("alice", fmt.Sprintf("put %s \"hello.txt:AFP_Resource\"", local("rsrc", []byte(fork))))
	if got := read("bob", "hello.txt:AFP_Resource"); got != fork {
		t.Fatalf("resource fork reads %d bytes", len(got))
	}
	if _, err := e.vol.Stat(ctx, "media/._hello.txt"); err != nil {
		t.Fatalf("the resource fork is not in a ._ file: %v", err)
	}
	if out := e.must("bob", "ls"); strings.Contains(out, "._hello.txt") {
		t.Fatalf("SMB clients see the ._ file:\n%s", out)
	}

	// A reader changes none of it.
	if out, err := e.smbclient("bob", e.pw["bob"], "media", "setmode hello.txt -h"); err == nil && !strings.Contains(out, "NT_STATUS_") {
		t.Fatalf("bob changed attributes:\n%s", out)
	}
	if out, err := e.smbclient("bob", e.pw["bob"], "media", fmt.Sprintf("put %s \"hello.txt:Zone.Identifier\"", local("z2", []byte("x")))); err == nil && !strings.Contains(out, "NT_STATUS_") {
		t.Fatalf("bob wrote a stream:\n%s", out)
	}
	if got := read("bob", "hello.txt:Zone.Identifier"); got != zone {
		t.Fatalf("stream after bob: %q", got)
	}
}

// TestSMBHardLinks: an SMB client makes a hard link (Windows' CreateHardLink,
// here smbclient's hardlink): one file under two names (ADR-0025).
func TestSMBHardLinks(t *testing.T) {
	e := newEnv(t)
	e.must("alice", "hardlink hello.txt again.txt")
	a, _ := e.vol.Stat(ctx, "media/hello.txt")
	b, err := e.vol.Stat(ctx, "media/again.txt")
	if err != nil || a.ID != b.ID || b.Links != 2 {
		t.Fatalf("stored: %+v, %+v, %v", a, b, err)
	}
	e.must("alice", "del hello.txt")
	back := filepath.Join(t.TempDir(), "back")
	e.must("bob", "get again.txt "+back)
	if got, _ := os.ReadFile(back); string(got) != "hello" {
		t.Fatalf("the other name reads %q", got)
	}
	if out, err := e.smbclient("bob", e.pw["bob"], "media", "hardlink again.txt bobs.txt"); err == nil && !strings.Contains(out, "NT_STATUS_") {
		t.Fatalf("bob made a hard link:\n%s", out)
	}
	if e, _ := e.vol.Stat(ctx, "media/again.txt"); e.Links != 1 {
		t.Fatalf("%d links after the delete and bob's attempt", e.Links)
	}
}
