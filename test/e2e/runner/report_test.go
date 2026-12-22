package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSkippedIsNotPassed: a scenario that skips is in the report as
// skipped, with its reason, and not counted as passed or failed -- one
// that skips before it started a result too.
func TestSkippedIsNotPassed(t *testing.T) {
	b := &Bench{Results: &Results{Scale: 1}}
	t.Run("Passes", func(t *testing.T) { b.Start(t, "recovery", "nfs", "kernel") })
	t.Run("Skips", func(t *testing.T) {
		b.Start(t, "disks", "nvme", "kernel")
		b.Skipf(t, "no %s module", "nvme-tcp")
	})
	t.Run("SkipsEarly", func(t *testing.T) { b.Skipf(t, "no module, before it started") })
	dir := t.TempDir()
	if err := b.Results.Write(dir); err != nil {
		t.Fatal(err)
	}
	if b.Results.Failed() {
		t.Error("a skip counts as a failure")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 of 3 scenarios passed", "**2 skipped.**",
		"| TestSkippedIsNotPassed/Skips | nvme kernel | skipped |",
		"**TestSkippedIsNotPassed/Skips** was skipped: no nvme-tcp module",
		"**TestSkippedIsNotPassed/SkipsEarly** was skipped: no module, before it started",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the summary lacks %q:\n%s", want, raw)
		}
	}
}
