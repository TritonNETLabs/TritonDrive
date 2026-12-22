package scenarios

import (
	"fmt"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeTrafficMatchesTheClouds: what TritonDrive counts of each
// account's traffic today is what the account's cloud saw: the uploads of
// files written, and the downloads of the same files read back cold, after
// a restart -- which today's counts outlive (ADR-0037).
//
// The counts differ by what TritonDrive does not count as data: requests
// that list, look up or fail, and their small answers. Each request may
// differ by 8 KiB, on top of 1% of the bytes.
func TestSmokeTrafficMatchesTheClouds(t *testing.T) {
	r := bench.Start(t, "smoke", "clouds", "tritond")
	ctx := r.Ctx
	// Today's counts start again at midnight UTC: not close before it.
	if t := time.Now().UTC(); t.Add(10*time.Minute).Day() != t.Day() {
		time.Sleep(time.Until(t.Truncate(24 * time.Hour).Add(24*time.Hour + time.Second)))
	}
	day := time.Now().UTC().Format(time.DateOnly)
	if _, err := bench.Settle(ctx, 5*time.Minute); err != nil {
		r.Fatalf("before: %v", err)
	}
	type counts struct {
		tritond map[string]runner.Day
		cloud   map[string]runner.CloudAccount
	}
	now := func() counts {
		c := counts{tritond: map[string]runner.Day{}, cloud: map[string]runner.CloudAccount{}}
		clouds, err := bench.CloudAccounts(ctx)
		if err != nil {
			r.Fatalf("cloudsim's accounts: %v", err)
		}
		for _, a := range clouds {
			if a.Spare {
				continue
			}
			days, err := bench.Traffic(ctx, a.Name, 1)
			if err != nil || len(days) != 1 {
				r.Fatalf("%s's traffic today: %v", a.Name, err)
			}
			c.tritond[a.Name] = days[0]
			if a.Kind != "disk" { // TritonDrive reaches a folder without cloudsim
				c.cloud[a.Name] = a
			}
		}
		return c
	}
	before := now()

	sizes := map[string]int64{}
	for i := range 32 {
		sizes[fmt.Sprintf("traffic-%02d.bin", i)] = 4 << 20
	}
	set, err := runner.MakeSet(r.Dir("files"), sizes)
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	web := bench.WebApp()
	job := runner.Job{Local: set.Dir, Remote: "traffic", Names: set.Names()}
	r.Measure("write", len(set.Files), set.Bytes(), func() (runner.Ops, error) { return web.Put(ctx, job) })
	r.Measure("settle", 0, 0, func() (runner.Ops, error) { _, err := bench.Settle(ctx, 5*time.Minute); return nil, err })
	r.RestartCold()
	back := runner.Job{Local: r.Dir("back"), Remote: "traffic", Names: set.Names()}
	r.Measure("read cold", len(set.Files), set.Bytes(), func() (runner.Ops, error) { return web.Get(ctx, back) })
	if err := set.Verify(back.Local); err != nil {
		r.Fatalf("read back: %v", err)
	}
	r.Res.Files, r.Res.Bytes = len(set.Files), set.Bytes()
	after := now()
	if today := time.Now().UTC().Format(time.DateOnly); today != day {
		bench.Skipf(t, "the UTC day changed during the scenario, from %s to %s", day, today)
	}

	for name, c := range after.cloud {
		b, td, tdb := before.cloud[name], after.tritond[name], before.tritond[name]
		requests := c.Counters.Requests - b.Counters.Requests
		check := func(what string, tritond, cloud int64) {
			if diff := tritond - cloud; diff > slack(cloud, requests) || -diff > slack(cloud, requests) {
				r.Errorf("%s: TritonDrive counted %s %s, the cloud %s, over %d requests", name, mib(tritond), what, mib(cloud), requests)
			}
		}
		check("up", td.BytesUp-tdb.BytesUp, c.Counters.BytesIn-b.Counters.BytesIn)
		check("down", td.BytesDown-tdb.BytesDown, c.Counters.BytesOut-b.Counters.BytesOut)
	}
	// Over every account, disks included: the files went up with their
	// parity, half as much again, and came down cold, their data shards.
	var up, down int64
	for name, td := range after.tritond {
		up += td.BytesUp - before.tritond[name].BytesUp
		down += td.BytesDown - before.tritond[name].BytesDown
		if td.Day != day {
			r.Errorf("%s's today is %s, want %s", name, td.Day, day)
		}
	}
	if up < set.Bytes()*3/2 || down < set.Bytes() {
		r.Errorf("TritonDrive counted %s up and %s down for %s of files", mib(up), mib(down), mib(set.Bytes()))
	}
}

// slack is how far TritonDrive's count of n bytes over requests may be from
// the cloud's.
func slack(n, requests int64) int64 { return n/100 + requests*8<<10 }
