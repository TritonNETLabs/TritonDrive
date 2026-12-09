package server

import (
	"context"
	"sync"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestGuardFiles: a guard is called before every change to the volumes, on
// whichever filesystem the pool opens. One registered before the pool is
// made is called for every file as it opens, then for the files each
// change touches; one registered with the pool open is called from then
// on; stopped, neither is called again (ADR-0043).
func TestGuardFiles(t *testing.T) {
	x := newFixture(t)
	type calls struct{ all, some int }
	var mu sync.Mutex
	got := map[string]*calls{}
	guard := func(name string) vfs.GuardFunc {
		got[name] = &calls{}
		return func(_ context.Context, ids []int64) (func(), error) {
			mu.Lock()
			defer mu.Unlock()
			if ids == nil {
				got[name].all++
			} else {
				got[name].some++
			}
			return func() {}, nil
		}
	}
	count := func(name string) calls {
		mu.Lock()
		defer mu.Unlock()
		return *got[name]
	}

	early := x.s.GuardFiles(guard("early"))
	x.pool(1)
	if c := count("early"); c.all != 1 {
		t.Fatalf("the pool opened: %d calls for every file", c.all)
	}
	late := x.s.GuardFiles(guard("late"))
	if _, err := x.s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	v, err := x.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	web := vfs.WithActor(ctx, vfs.Actor{System: true, Protocol: "web"})
	if err := v.WriteFile(web, "/a", []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"early", "late"} {
		if c := count(name); c.some == 0 || c.all != map[string]int{"early": 1, "late": 0}[name] {
			t.Errorf("%s, a file written: %+v", name, c)
		}
	}

	early()
	late()
	before := map[string]calls{"early": count("early"), "late": count("late")}
	if err := v.Chmod(web, "/a", 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range before {
		if count(name) != c {
			t.Errorf("%s called once stopped", name)
		}
	}
}
