package scenarios

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeDailyUploadCap: a Google Drive account past its daily upload cap
// refuses uploads the way Google does -- a 403 rate limit with no
// Retry-After. TritonDrive rests the account, puts new data on the others
// meanwhile, and takes it back once the cap lifts, with every block whole
// again (ADR-0037).
func TestSmokeDailyUploadCap(t *testing.T) {
	r := bench.Start(t, "smoke", "clouds", "tritond")
	ctx := r.Ctx
	drive := firstDrive(r)
	// Capped at a byte: everything it has taken today is over.
	if err := bench.SetConditions(ctx, drive, map[string]any{"daily_upload": 1}); err != nil {
		r.Fatalf("capping %s: %v", drive, err)
	}
	capped := true
	t.Cleanup(func() {
		if capped {
			bench.ClearConditions(context.Background(), drive)
		}
	})

	// Write until Drive is asked for a shard and refuses: blocks are spread
	// by hashing, so a few rounds may go elsewhere entirely.
	work := r.Dir("capped")
	start := time.Now()
	var a runner.PoolAccount
	for round := 0; ; round++ {
		writeRound(r, work, "capped", round)
		a = poolAccount(r, drive)
		if a.Rest != nil {
			break
		}
		if round == 9 {
			r.Fatalf("after %d files, %s never rested for refusing uploads", r.Res.Files, drive)
		}
	}
	r.Res.Write = time.Since(start).Seconds()
	if a.Rest.Reason != "refusing" || !a.Rest.Until.After(time.Now()) {
		r.Fatalf("%s rests %+v, want refusing for a while", drive, *a.Rest)
	}
	if c := cloudAccount(r, drive); c.Counters.Faults["daily_upload"] == 0 {
		r.Fatalf("cloudsim refused nothing of %s's", drive)
	}

	// The cap lifts, as Google's does the next day: the account takes data
	// again once its rest ends, and the blocks written meanwhile are whole.
	if err := bench.ClearConditions(ctx, drive); err != nil {
		r.Fatalf("lifting the cap: %v", err)
	}
	capped = false
	start = time.Now()
	deadline := start.Add(5 * time.Minute)
	for {
		p, err := bench.Pool(ctx)
		if err != nil {
			r.Fatalf("the pool: %v", err)
		}
		a, _ = p.Account(drive)
		if a.Rest == nil && p.DegradedBlocks == 0 {
			break
		}
		if time.Now().After(deadline) {
			r.Fatalf("5 minutes after the cap lifted: rest %+v, %d blocks degraded", a.Rest, p.DegradedBlocks)
		}
		time.Sleep(5 * time.Second)
	}
	t.Logf("%s took data again %.0f s after the cap lifted", drive, time.Since(start).Seconds())
}

// TestSmokeDailyUploadLimit: an account reaches the daily upload limit set
// for it in TritonDrive before its cloud refuses anything. It rests until
// the next UTC day while new data goes to the other accounts, nothing goes
// to it meanwhile, and raising the limit ends the rest at once (ADR-0037).
func TestSmokeDailyUploadLimit(t *testing.T) {
	r := bench.Start(t, "smoke", "clouds", "tritond")
	ctx := r.Ctx
	drive := lastDrive(r)
	a := poolAccount(r, drive)
	was := a.DailyUpload
	// 16 MiB more than it took today, the rest of the bench's writes
	// included.
	limit := a.Today.BytesUp + 16<<20
	if err := bench.UpdateAccount(ctx, drive, map[string]any{"daily_upload": limit}); err != nil {
		r.Fatalf("setting %s's daily upload limit: %v", drive, err)
	}
	limited := true
	t.Cleanup(func() {
		if limited {
			bench.UpdateAccount(context.Background(), drive, map[string]any{"daily_upload": was})
		}
	})
	refused := a.Today.Throttled

	work := r.Dir("limited")
	start := time.Now()
	for round := 0; ; round++ {
		writeRound(r, work, "limited", round)
		a = poolAccount(r, drive)
		if a.Rest != nil {
			break
		}
		if round == 9 {
			r.Fatalf("after %d files, %s never rested: %s up today of a %s limit", r.Res.Files, drive, mib(a.Today.BytesUp), mib(limit))
		}
	}
	r.Res.Write = time.Since(start).Seconds()
	if next := runner.NextUTCDay(time.Now()); a.Rest.Reason != "daily-limit" || !a.Rest.Until.Equal(next) {
		r.Fatalf("%s rests %+v, want daily-limit until %s", drive, *a.Rest, next)
	}
	if a.Today.BytesUp < limit {
		r.Errorf("%s rests with %s up today, under its %s limit", drive, mib(a.Today.BytesUp), mib(limit))
	}
	if a.Today.Throttled != refused {
		r.Errorf("%s refused %d uploads: TritonDrive went past the limit to the cloud", drive, a.Today.Throttled-refused)
	}

	// While it rests, writes go on and nothing goes to it: 2 MiB allows for
	// a snapshot, which every account keeps a copy of.
	in := cloudAccount(r, drive).Counters.BytesIn
	writeRound(r, work, "limited", 100)
	if got := cloudAccount(r, drive).Counters.BytesIn - in; got > 2<<20 {
		r.Errorf("%s took %s while it rested", drive, mib(got))
	}
	if p, err := bench.Pool(ctx); err != nil || p.DegradedBlocks != 0 {
		r.Errorf("while %s rested: %d blocks degraded, %v", drive, p.DegradedBlocks, err)
	}

	// The limit rises: the rest ends at once, and the account takes data
	// again.
	if err := bench.UpdateAccount(ctx, drive, map[string]any{"daily_upload": was}); err != nil {
		r.Fatalf("raising %s's limit: %v", drive, err)
	}
	limited = false
	if a = poolAccount(r, drive); a.Rest != nil {
		r.Fatalf("%s still rests %+v after its limit rose", drive, *a.Rest)
	}
	in = cloudAccount(r, drive).Counters.BytesIn
	for round := 101; ; round++ {
		writeRound(r, work, "limited", round)
		if cloudAccount(r, drive).Counters.BytesIn > in {
			break
		}
		if round == 103 {
			r.Fatalf("%s took nothing in three rounds after its limit rose", drive)
		}
	}
}

// writeRound writes eight files of 5 MiB through the web app to
// limits/<name>/<round>, reads them back and checks every byte.
func writeRound(r *runner.Run, work, name string, round int) {
	r.T.Helper()
	sizes := map[string]int64{}
	for i := range 8 {
		sizes[fmt.Sprintf("%s-%02d-%d.bin", name, round, i)] = 5 << 20
	}
	set, err := runner.MakeSet(filepath.Join(work, fmt.Sprint(round)), sizes)
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	web := r.B.WebApp()
	remote := fmt.Sprintf("limits/%s/%d", name, round)
	if _, err := web.Put(r.Ctx, runner.Job{Local: set.Dir, Remote: remote, Names: set.Names()}); err != nil {
		r.Fatalf("writing round %d: %v", round, err)
	}
	back := filepath.Join(work, fmt.Sprint(round, "-read"))
	os.MkdirAll(back, 0o755)
	if _, err := web.Get(r.Ctx, runner.Job{Local: back, Remote: remote, Names: set.Names()}); err != nil {
		r.Fatalf("reading round %d back: %v", round, err)
	}
	if err := set.Verify(back); err != nil {
		r.Fatalf("round %d read back: %v", round, err)
	}
	r.Res.Files += len(set.Files)
	r.Res.Bytes += set.Bytes()
}

// firstDrive and lastDrive are the first and last Drive accounts in the
// bench's pool; a scenario is skipped without one.
func firstDrive(r *runner.Run) string { return drives(r)[0] }

func lastDrive(r *runner.Run) string {
	d := drives(r)
	return d[len(d)-1]
}

func drives(r *runner.Run) []string {
	r.T.Helper()
	clouds, err := r.B.CloudAccounts(r.Ctx)
	if err != nil {
		r.Fatalf("cloudsim's accounts: %v", err)
	}
	var out []string
	for _, c := range clouds {
		if c.Kind == "drive" && !c.Spare {
			out = append(out, c.Name)
		}
	}
	if len(out) == 0 {
		r.B.Skipf(r.T, "the topology has no Drive account")
	}
	return out
}

// poolAccount is TritonDrive's view of an account in the pool now.
func poolAccount(r *runner.Run, name string) runner.PoolAccount {
	r.T.Helper()
	p, err := r.B.Pool(r.Ctx)
	if err != nil {
		r.Fatalf("the pool: %v", err)
	}
	a, ok := p.Account(name)
	if !ok {
		r.Fatalf("%s is not in the pool", name)
	}
	return a
}

// cloudAccount is cloudsim's view of an account now.
func cloudAccount(r *runner.Run, name string) runner.CloudAccount {
	r.T.Helper()
	clouds, err := r.B.CloudAccounts(r.Ctx)
	if err != nil {
		r.Fatalf("cloudsim's accounts: %v", err)
	}
	for _, c := range clouds {
		if c.Name == name {
			return c
		}
	}
	r.Fatalf("cloudsim has no account %s", name)
	return runner.CloudAccount{}
}

func mib(n int64) string { return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20)) }
