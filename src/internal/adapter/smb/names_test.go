//go:build linux

package smb

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/adaptertest"
)

// Names in another case (ADR-0033): a name a client types in another case
// is found, and Samba asks the mount for it -- one extended attribute --
// instead of reading the folder, as it would for every file it creates.
func TestSMBNamesInAnotherCase(t *testing.T) {
	obs := &adaptertest.Recorder{}
	e := newEnv(t, func(e *env) { e.obs = obs })
	if err := e.vol.WriteFile(ctx, "media/Report.TXT", []byte("the report"), 0o644); err != nil {
		t.Fatal(err)
	}
	back := filepath.Join(t.TempDir(), "back")
	if out, err := e.smbclient("bob", e.pw["bob"], "media", "get REPORT.txt "+back); err != nil {
		t.Fatalf("get REPORT.txt: %v\n%s\nrequests: %q", err, out, obs.Requests())
	}
	if got, _ := os.ReadFile(back); string(got) != "the report" {
		t.Fatalf("read %q", got)
	}
	asked := slices.ContainsFunc(obs.Requests(), func(r string) bool { return strings.Contains(r, " real_name ok") })
	if !asked {
		t.Fatalf("Samba did not ask the mount for the name; requests: %q", obs.Requests())
	}

	// A new file keeps the name typed; one that differs only in case is
	// the same file, as Windows has it.
	local := filepath.Join(t.TempDir(), "up")
	os.WriteFile(local, []byte("new"), 0o644)
	e.must("alice", "put "+local+" New.txt; put "+local+" report.txt")
	if got, err := e.vol.ReadFile(ctx, "media/New.txt"); err != nil || string(got) != "new" {
		t.Fatalf("New.txt = %q, %v", got, err)
	}
	if got, _ := e.vol.ReadFile(ctx, "media/Report.TXT"); string(got) != "new" {
		t.Fatalf("Report.TXT = %q: writing report.txt should have replaced it", got)
	}
	if _, err := e.vol.Stat(ctx, "media/report.txt"); err == nil {
		t.Fatal("a second file differing only in case was made")
	}
	if strings.Contains(strings.Join(obs.Requests(), "\n"), "real_name error") {
		t.Fatalf("a lookup failed: %q", obs.Requests())
	}
}
