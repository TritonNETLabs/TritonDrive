//go:build linux

package fuse

import (
	"slices"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Names in another case (ADR-0033), as Samba's glusterfs_fuse module asks
// for them: an extended attribute of the folder, named after the name typed.
func TestRealNames(t *testing.T) {
	e := newEnv(t)
	e.vol.WriteFile(ctx, "media/Report.TXT", []byte("r"), 0o644)
	e.vol.WriteFile(ctx, "media/Übung", []byte("u"), 0o644)
	ask := func(dir, name string) string {
		return "getfattr --only-values -n '" + realNameAttr + name + "' " + dir
	}
	// The value is a C string, NUL included: Samba does not end it.
	for _, typed := range []string{"report.txt", "REPORT.TXT", "Report.TXT"} {
		if got := e.must(bob, ask("media", typed)); got != "Report.TXT\x00" {
			t.Fatalf("%s = %q", typed, got)
		}
	}
	e.refused(bob, ask("media", "nothing.txt"), "No such attribute")
	e.refused(bob, ask("media/sub", "report.txt"), "No such attribute")
	// Beyond ASCII, and in snapshots, Samba reads the folder itself.
	e.refused(bob, ask("media", "übung"), "Operation not supported")
	s, err := e.f.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	snap := "media/" + adapter.SnapshotDir + "/" + s.Created.UTC().Format(gmtFormat)
	e.refused(bob, ask(snap, "report.txt"), "Operation not supported")
	// A caller the share is not granted to learns nothing.
	e.refused(nobody, ask("media", "report.txt"), "")

	if !slices.ContainsFunc(e.obs.Requests(), func(r string) bool { return strings.HasSuffix(r, " real_name ok") }) {
		t.Fatalf("no lookup recorded: %q", e.obs.Requests())
	}
}
