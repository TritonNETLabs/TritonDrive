//go:build linux

package smb

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/fuse"
)

// TestChangeWhileUpdating: a share made while Samba is told of the change
// before -- here while the sessions of a deleted user are listed -- is in
// Samba's configuration right after, not at the next change or minute. It
// runs no Samba: a script stands in for smbstatus.
func TestChangeWhileUpdating(t *testing.T) {
	tmp := t.TempDir()
	at := func(name string) string { return filepath.Join(tmp, name) }
	write := func(name, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(at(name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("passwd", "", 0o644)
	write("group", "", 0o644)
	// It says that it was asked, and answers once let go.
	write("smbstatus", "#!/bin/sh\ntouch '"+at("asked")+"'\nwhile [ ! -e '"+at("go")+"' ]; do sleep 0.01; done\necho '{\"sessions\":{}}'\n", 0o755)
	d := &dir{
		users:    map[string]adapter.SMBUser{"alice": {Name: "alice", UID: 100001, NT: ntHash("a")}, "bob": {Name: "bob", UID: 100002, NT: ntHash("b")}},
		shares:   map[string]map[string]bool{"media": {"alice": true}},
		changeCh: make(chan struct{}),
	}
	s := &Server{cfg: Config{Directory: d, Logger: testLogger(t), Port: 445, Smbstatus: at("smbstatus"), Smbcontrol: "true", Passwd: at("passwd"), Group: at("group")},
		paths: paths{dir: tmp}, mount: &fuse.Mount{}, smbd: &daemon{}, start: time.Now(), hashes: map[string]samba{}, done: make(chan struct{})}
	for _, p := range []string{s.paths.conf(), s.paths.passdb(), s.paths.usermap()} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	changed := d.Changed()
	if _, _, err := s.sync(s.ctx); err != nil {
		t.Fatal(err)
	}
	go s.watch(changed)
	t.Cleanup(func() {
		s.cancel()
		<-s.done
	})
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("after 10 s, not yet: %s", what)
			}
		}
	}

	d.change(func() { d.users = map[string]adapter.SMBUser{"alice": d.users["alice"]} })
	until("the deleted user's sessions listed", func() bool { _, err := os.Stat(at("asked")); return err == nil })
	d.change(func() { d.shares = map[string]map[string]bool{"media": {"alice": true}, "later": {"alice": true}} })
	write("go", "", 0o644)
	until("the share made meanwhile in Samba's configuration", func() bool {
		conf, _ := os.ReadFile(s.paths.conf())
		return strings.Contains(string(conf), "[later]")
	})
}
