//go:build linux

package fuse

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// inotify watches a folder of the mount, as Samba does for an SMB client
// that asked to be told of changes.
type inotify struct {
	t   *testing.T
	f   *os.File
	got []string
}

func watchFolder(t *testing.T, dir string) *inotify {
	t.Helper()
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "inotify")
	t.Cleanup(func() { f.Close() })
	mask := uint32(syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO | syscall.IN_ATTRIB | syscall.IN_MODIFY | syscall.IN_CLOSE_WRITE)
	if _, err := syscall.InotifyAddWatch(fd, dir, mask); err != nil {
		t.Fatal(err)
	}
	return &inotify{t: t, f: f}
}

var eventNames = []struct {
	mask uint32
	name string
}{{syscall.IN_CREATE, "CREATE"}, {syscall.IN_DELETE, "DELETE"}, {syscall.IN_MOVED_FROM, "MOVED_FROM"}, {syscall.IN_MOVED_TO, "MOVED_TO"},
	{syscall.IN_ATTRIB, "ATTRIB"}, {syscall.IN_MODIFY, "MODIFY"}, {syscall.IN_CLOSE_WRITE, "CLOSE_WRITE"}, {syscall.IN_ISDIR, "ISDIR"}}

// read adds the events that come before deadline.
func (w *inotify) read(deadline time.Time) {
	w.f.SetReadDeadline(deadline)
	buf := make([]byte, 64<<10)
	n, err := w.f.Read(buf)
	if err != nil {
		return
	}
	for off := 0; off+syscall.SizeofInotifyEvent <= n; {
		ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
		name := buf[off+syscall.SizeofInotifyEvent : off+syscall.SizeofInotifyEvent+int(ev.Len)]
		var kinds []string
		for _, k := range eventNames {
			if ev.Mask&k.mask != 0 {
				kinds = append(kinds, k.name)
			}
		}
		w.got = append(w.got, strings.Join(kinds, ",")+" "+string(bytes.TrimRight(name, "\x00")))
		off += syscall.SizeofInotifyEvent + int(ev.Len)
	}
}

// expect waits for the events wanted, and then a little longer: those
// are all that come, each once -- but a file's attributes, which change
// more than once with some changes.
func (w *inotify) expect(what string, want ...string) {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !w.has(want) && time.Now().Before(deadline) {
		w.read(deadline)
	}
	w.read(time.Now().Add(150 * time.Millisecond))
	var got []string
	for _, x := range slices.Sorted(slices.Values(w.got)) {
		if len(got) == 0 || x != got[len(got)-1] || !strings.HasPrefix(x, "ATTRIB ") {
			got = append(got, x)
		}
	}
	w.got = nil
	if !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		w.t.Fatalf("%s: events %q, want %q", what, got, want)
	}
}

func (w *inotify) has(want []string) bool {
	for _, x := range want {
		if !slices.Contains(w.got, x) {
			return false
		}
	}
	return true
}

// TestOtherProtocolsChangesAreTold: what other protocols change in a folder
// the kernel knows reaches inotify -- and Samba's change notifications for
// Explorer -- as if made through the mount: files and folders made,
// renamed, moved away, changed and deleted, links made and dropped,
// whether or not the kernel knew the entry; each once, and with nothing
// done twice. The mount's own changes the kernel told already (ADR-0030).
func TestOtherProtocolsChangesAreTold(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CacheFor = time.Hour })
	e.vol.WriteFile(ctx, "media/known.txt", []byte("known"), 0o644)
	e.must(alice, "ls -l media >/dev/null")
	// Made over SMB -- the mount's own protocol -- so the kernel does not
	// know them.
	e.vol.WriteFile(viaSMB, "media/quiet.txt", []byte("quiet"), 0o644)
	e.vol.Mkdir(viaSMB, "media/quiet", 0o755)
	w := watchFolder(t, e.dir+"/media")

	if err := e.vol.WriteFile(viaWebDAV, "media/new.txt", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.expect("a file made", "CREATE new.txt", "ATTRIB new.txt")
	if err := e.vol.WriteFile(viaWebDAV, "media/known.txt", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.expect("a file changed", "ATTRIB known.txt")
	if err := e.vol.WriteFile(viaWebDAV, "media/quiet.txt", []byte("louder"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.expect("a file the kernel does not know changed", "ATTRIB quiet.txt")
	if err := e.vol.Mkdir(viaWebDAV, "media/dir", 0o755); err != nil {
		t.Fatal(err)
	}
	w.expect("a folder made", "CREATE,ISDIR dir")
	if err := e.vol.Rename(viaWebDAV, "media/new.txt", "media/renamed.txt"); err != nil {
		t.Fatal(err)
	}
	w.expect("a file renamed", "MOVED_FROM new.txt", "MOVED_TO renamed.txt")
	if err := e.vol.Rename(viaWebDAV, "media/renamed.txt", "media/sub/moved.txt"); err != nil {
		t.Fatal(err)
	}
	w.expect("a file moved to another folder", "MOVED_FROM renamed.txt")
	if err := e.vol.Rename(viaWebDAV, "media/sub/moved.txt", "media/back.txt"); err != nil {
		t.Fatal(err)
	}
	w.expect("a file moved here", "MOVED_TO back.txt")
	if err := e.vol.Symlink(viaWebDAV, "back.txt", "media/link"); err != nil {
		t.Fatal(err)
	}
	w.expect("a symbolic link made", "CREATE link")
	if err := e.vol.Link(viaWebDAV, "media/back.txt", "media/hard.txt"); err != nil {
		t.Fatal(err)
	}
	w.expect("a hard link made", "CREATE hard.txt")
	if err := e.vol.Remove(viaWebDAV, "media/hard.txt"); err != nil {
		t.Fatal(err)
	}
	w.expect("a hard link dropped", "DELETE hard.txt")
	for _, name := range []string{"known.txt", "quiet.txt", "link"} {
		if err := e.vol.Remove(viaWebDAV, "media/"+name); err != nil {
			t.Fatal(err)
		}
		w.expect("deleted: "+name, "DELETE "+name)
	}
	for _, name := range []string{"dir", "quiet"} {
		if err := e.vol.RemoveAll(viaWebDAV, "media/"+name); err != nil {
			t.Fatal(err)
		}
		w.expect("deleted: "+name, "DELETE,ISDIR "+name)
	}

	// The mount's own changes are not told again.
	if err := e.vol.WriteFile(viaSMB, "media/smb.txt", []byte("smb"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.expect("a change over SMB")

	// Replaying changed nothing more: what is there is what the changes made.
	if got := e.must(alice, "ls media | tr '\\n' ' '"); got != "back.txt hello.txt smb.txt sub" {
		t.Fatalf("after replays: %q", got)
	}
	if got := e.must(alice, "cat media/back.txt; stat -c ' %h' media/back.txt"); got != "new 1" {
		t.Fatalf("the file renamed, moved and linked: %q", got)
	}
	list, _ := e.vol.List(ctx, "media")
	if len(list) != 4 {
		t.Fatalf("the volume after replays: %+v", list)
	}
}

// TestReplayAnswersOnlyItsThread: a replay's answers go to the replaying
// thread's calls, for the names replayed, and to nobody else's -- Samba's
// lookups of the same name at the same moment get the truth (ADR-0030).
func TestReplayAnswersOnlyItsThread(t *testing.T) {
	c := &config{}
	c.replays.thread.Store(4242)
	dir := &node{c: c, shareID: 3, id: 9}
	c.replays.answers = map[replayed]answer{{3, 9, "new.txt"}: {}}
	call := func(pid uint32) context.Context {
		return fuse.NewContext(context.Background(), &fuse.Caller{Pid: pid})
	}
	if _, ok := c.replaying(call(4242), dir, "new.txt"); !ok {
		t.Fatal("the replaying thread's call was not answered")
	}
	if _, ok := c.replaying(call(4242), dir, "other.txt"); ok {
		t.Fatal("a name not replayed was answered")
	}
	if _, ok := c.replaying(call(4243), dir, "new.txt"); ok {
		t.Fatal("another thread's call was answered")
	}
	if _, ok := c.replaying(context.Background(), dir, "new.txt"); ok {
		t.Fatal("a call with no caller was answered")
	}
}
