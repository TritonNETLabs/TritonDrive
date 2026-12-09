package server

import (
	"errors"
	"io/fs"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// waitCopy waits for a copy to another volume to end, and returns its
// record.
func waitCopy(t *testing.T, x *fixture, id string) CopyJob {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		jobs, err := x.s.Copies(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			if j.ID == id && j.State != CopyRunning {
				return j
			}
		}
	}
	t.Fatalf("copy %s did not end", id)
	return CopyJob{}
}

// TestCopyJobs: copies to another volume run in the background, and their
// records say how they ended -- a restart included.
func TestCopyJobs(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(1)
	for _, name := range []string{"v", "w"} {
		if _, err := x.s.CreateVolume(ctx, name, "single", 0); err != nil {
			t.Fatal(err)
		}
	}
	v, err := x.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	admin := vfs.WithActor(ctx, vfs.Actor{User: UIDBase, System: true})
	v.MkdirAll(admin, "docs/sub", 0o755)
	v.WriteFile(admin, "docs/sub/a.txt", []byte("alpha"), 0o644)
	v.WriteFile(admin, "b.txt", []byte("bravo"), 0o644)

	job, err := x.s.StartCopy(admin, "admin", v, []string{"docs", "/b.txt"}, "w", "/")
	if err != nil || job.State != CopyRunning || job.From != "v" || job.To != "w" {
		t.Fatalf("StartCopy = %+v, %v", job, err)
	}
	done := waitCopy(t, x, job.ID)
	if done.State != CopyDone || done.Error != "" || !slices.Equal(done.Copied, []string{"/docs", "/b.txt"}) ||
		done.Files != 2 || done.TotalFiles != 2 || done.Bytes != 10 || done.Finished == nil {
		t.Errorf("the finished copy = %+v", done)
	}
	w, _ := x.s.Volume(ctx, "w")
	if b, err := w.ReadFile(admin, "docs/sub/a.txt"); err != nil || string(b) != "alpha" {
		t.Errorf("the copy = %q, %v", b, err)
	}

	for name, c := range map[string]struct {
		sources  []string
		to, into string
		want     error
	}{
		"nothing to copy":  {nil, "w", "/", ErrInvalid},
		"the same volume":  {[]string{"b.txt"}, "v", "/", ErrInvalid},
		"a whole volume":   {[]string{"/"}, "w", "/", ErrInvalid},
		"no such volume":   {[]string{"b.txt"}, "nope", "/", fs.ErrNotExist},
		"into a file":      {[]string{"b.txt"}, "w", "/b.txt", ErrInvalid},
		"no such folder":   {[]string{"b.txt"}, "w", "/nope", fs.ErrNotExist},
		"no such source":   {[]string{"nope"}, "w", "/", fs.ErrNotExist},
		"a source missing": {[]string{"b.txt", "nope"}, "w", "/", fs.ErrNotExist},
	} {
		if _, err := x.s.StartCopy(admin, "admin", v, c.sources, c.to, c.into); !errors.Is(err, c.want) {
			t.Errorf("%s: %v; want %v", name, err, c.want)
		}
	}
	if err := x.s.CancelCopy(ctx, job.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("cancelling a finished copy: %v", err)
	}

	// A copy the node stopped reads as stopped after a restart.
	x.s.copies.mu.Lock()
	err = x.s.saveCopy(ctx, CopyJob{ID: "cut", From: "v", To: "w", Started: time.Now(), State: CopyRunning})
	x.s.copies.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	x.reopen()
	jobs, err := x.s.Copies(ctx)
	if err != nil || len(jobs) != 2 || jobs[0].ID != "cut" || jobs[0].State != CopyStopped || jobs[1].ID != job.ID || jobs[1].State != CopyDone {
		t.Errorf("after a restart = %+v, %v", jobs, err)
	}

	// Followed closely as they end, copies read as running, then done:
	// never stopped, as a node restarting would leave them.
	v, _ = x.s.Volume(ctx, "v")
	w, _ = x.s.Volume(ctx, "w")
	w.MkdirAll(admin, "again", 0o755)
	for range 20 {
		job, err := x.s.StartCopy(admin, "admin", v, []string{"/b.txt"}, "w", "/again")
		if err != nil {
			t.Fatal(err)
		}
		for state := CopyRunning; state == CopyRunning; {
			jobs, err := x.s.Copies(ctx)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(jobs, func(j CopyJob) bool { return j.ID == job.ID })
			if i < 0 {
				t.Fatalf("copy %s isn't listed", job.ID)
			}
			if state = jobs[i].State; state != CopyRunning && state != CopyDone {
				t.Fatalf("a copy just ending read as %s", state)
			}
		}
	}
}
