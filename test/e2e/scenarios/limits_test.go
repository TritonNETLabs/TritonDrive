package scenarios

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/test/e2e/runner"
)

// TestSmokeDailyUploadCap: a Google Drive account past its daily upload cap
// refuses uploads the way Google does -- a 403 rate limit with no
// Retry-After. TritonDrive rests the account, puts new data on the others
// meanwhile, and takes it back once the cap lifts, with every block whole
// again (ADR-0037).
func TestSmokeDailyUploadCap(t *testing.T) {
	ctx := context.Background()
	res := runner.Result{Scenario: t.Name(), Group: "smoke", Protocol: "clouds", Client: "tritond"}
	defer func() {
		res.Passed = !t.Failed()
		bench.Results.Add(res)
	}()
	fail := func(format string, args ...any) {
		t.Helper()
		res.Error = bench.Redact(fmt.Sprintf(format, args...))
		t.Fatal(res.Error)
	}
	clouds, err := bench.CloudAccounts(ctx)
	if err != nil {
		fail("cloudsim's accounts: %v", err)
	}
	drive := ""
	for _, c := range clouds {
		if c.Kind == "drive" {
			drive = c.Name
			break
		}
	}
	if drive == "" {
		t.Skip("the topology has no Drive account")
	}
	// Capped at a byte: everything it has taken today is over.
	if err := bench.SetConditions(ctx, drive, map[string]any{"daily_upload": 1}); err != nil {
		fail("capping %s: %v", drive, err)
	}
	capped := true
	t.Cleanup(func() {
		if capped {
			bench.ClearConditions(context.Background(), drive)
		}
	})

	type account struct {
		Name string `json:"name"`
		Rest *struct {
			Reason string    `json:"reason"`
			Until  time.Time `json:"until"`
		} `json:"rest"`
	}
	type poolStatus struct {
		Accounts       []account `json:"accounts"`
		DegradedBlocks int64     `json:"degraded_blocks"`
	}
	var pool poolStatus
	rest := func() (*account, error) {
		// A fresh value each time: decoding leaves a field the answer
		// leaves out -- rest, once over -- as it was.
		pool = poolStatus{}
		if err := bench.API(ctx, "GET", "/api/pool", nil, &pool); err != nil {
			return nil, err
		}
		for i := range pool.Accounts {
			if pool.Accounts[i].Name == drive {
				return &pool.Accounts[i], nil
			}
		}
		return nil, fmt.Errorf("%s is not in the pool", drive)
	}

	// Write until Drive is asked for a shard and refuses: blocks are spread
	// by hashing, so a few rounds may go elsewhere entirely.
	work := t.TempDir()
	web := bench.WebApp()
	start := time.Now()
	var a *account
	for round := 0; ; round++ {
		sizes := map[string]int64{}
		for i := range 8 {
			sizes[fmt.Sprintf("capped-%02d-%d.bin", round, i)] = 5 << 20
		}
		set, err := runner.MakeSet(filepath.Join(work, fmt.Sprint(round)), sizes)
		if err != nil {
			fail("making the files: %v", err)
		}
		remote := fmt.Sprintf("limits/%d", round)
		if _, err := web.Put(ctx, runner.Job{Local: set.Dir, Remote: remote, Names: set.Names()}); err != nil {
			fail("writing while %s is capped: %v", drive, err)
		}
		back := filepath.Join(work, fmt.Sprint(round, "-read"))
		os.MkdirAll(back, 0o755)
		if _, err := web.Get(ctx, runner.Job{Local: back, Remote: remote, Names: set.Names()}); err != nil {
			fail("reading back: %v", err)
		}
		if err := set.Verify(back); err != nil {
			fail("read back: %v", err)
		}
		res.Files += len(set.Files)
		res.Bytes += set.Bytes()
		if a, err = rest(); err != nil {
			fail("the pool: %v", err)
		}
		if a.Rest != nil {
			break
		}
		if round == 9 {
			fail("after %d files, %s never rested for refusing uploads", res.Files, drive)
		}
	}
	res.Write = time.Since(start).Seconds()
	if a.Rest.Reason != "refusing" || !a.Rest.Until.After(time.Now()) {
		fail("%s rests %+v, want refusing for a while", drive, *a.Rest)
	}
	clouds, _ = bench.CloudAccounts(ctx)
	for _, c := range clouds {
		if c.Name == drive && c.Counters.Faults["daily_upload"] == 0 {
			fail("cloudsim refused nothing of %s's", drive)
		}
	}

	// The cap lifts, as Google's does the next day: the account takes data
	// again once its rest ends, and the blocks written meanwhile are whole.
	if err := bench.ClearConditions(ctx, drive); err != nil {
		fail("lifting the cap: %v", err)
	}
	capped = false
	start = time.Now()
	deadline := start.Add(5 * time.Minute)
	for {
		if a, err = rest(); err != nil {
			fail("the pool: %v", err)
		}
		if a.Rest == nil && pool.DegradedBlocks == 0 {
			break
		}
		if time.Now().After(deadline) {
			fail("5 minutes after the cap lifted: rest %+v, %d blocks degraded", a.Rest, pool.DegradedBlocks)
		}
		time.Sleep(5 * time.Second)
	}
	t.Logf("%s took data again %.0f s after the cap lifted", drive, time.Since(start).Seconds())
}
