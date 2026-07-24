//go:build linux

package smb

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestChangeNotifications: an SMB client watching a folder -- as Explorer
// watches every folder window -- is told of the changes other protocols
// make there, as of its own: files made, changed -- though nothing over
// SMB looked at them -- renamed and deleted, folders made (ADR-0030).
func TestChangeNotifications(t *testing.T) {
	needImpacket(t)
	e := newEnv(t)
	e.vol.WriteFile(ctx, "media/old.txt", []byte("old"), 0o644)
	c := exec.Command("python3", "testdata/smbc.py", "notify", fmt.Sprint(e.port), "alice", e.pw["alice"], "", "3")
	out, _ := c.StdoutPipe()
	c.Stderr = os.Stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewScanner(out)
	if !r.Scan() || r.Text() != "ready" {
		c.Wait()
		t.Fatalf("watching the share: %q", r.Text())
	}
	time.Sleep(500 * time.Millisecond) // the request reaches Samba, which starts watching
	step := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	step(e.vol.WriteFile(viaWebDAV, "media/new.txt", []byte("new"), 0o644))
	step(e.vol.WriteFile(viaWebDAV, "media/old.txt", []byte("changed"), 0o644))
	step(e.vol.Mkdir(viaWebDAV, "media/dir", 0o755))
	step(e.vol.Rename(viaWebDAV, "media/new.txt", "media/renamed.txt"))
	step(e.vol.Remove(viaWebDAV, "media/old.txt"))
	var told []string
	for r.Scan() {
		told = append(told, r.Text())
	}
	c.Wait()
	// Each change is told, in order, as a rename made over SMB is; with a
	// modification or two besides, and a deletion maybe twice, as Samba
	// tells them.
	want := []string{"ADDED new.txt", "MODIFIED old.txt", "ADDED dir", "OLD_NAME new.txt", "NEW_NAME renamed.txt", "REMOVED old.txt"}
	at := 0
	for _, x := range told {
		if at < len(want) && x == want[at] {
			at++
		}
	}
	if at < len(want) {
		t.Fatalf("an SMB client was told %q; want %q among them, in order", told, want)
	}
	for _, x := range told {
		if !slices.Contains(want, x) && !strings.HasPrefix(x, "MODIFIED ") {
			t.Errorf("an SMB client was told %q", x)
		}
	}
}
