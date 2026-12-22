package scenarios

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The pool suite (run.sh pool, topologies/pool.yaml): four Google Drive
// accounts of 4 GiB, which report their size the way Google does, and a
// fifth of 12 GiB registered but kept out of the pool. With the owner's
// reserve of 1 GiB on each, data fills them fast enough for rebalancing to
// matter (ADR-0037).
//
// Each scenario writes its own files and makes its own room to gain -- an
// account added, or one grown as when its owner buys storage -- and works
// from the pool's figures as it finds them, whatever the scenarios before
// it left.

// TestPoolRebalanceAfterAddingAnAccount: a new, larger account joins a pool
// whose accounts are filling up. Rebalance now moves data to it until the
// free space is even, the room for data grows as the estimate said, the old
// copies are gone from the clouds, and every file reads back. A second run
// has nothing to move. The account stays in the pool afterwards: draining
// it out again would take as long as the scenario.
func TestPoolRebalanceAfterAddingAnAccount(t *testing.T) {
	r := bench.Start(t, "pool", "clouds", "tritond")
	spare := spareDrive(r)
	set := writeFiles(r, "pool/added", 64, 32<<20) // 2 GiB
	if _, ok := pool(r).Account(spare); ok {
		r.Fatalf("%s is in the pool already", spare)
	}
	if err := bench.API(r.Ctx, "POST", "/api/pool/accounts", map[string]string{"account": spare}, nil); err != nil {
		r.Fatalf("adding %s to the pool: %v", spare, err)
	}
	before := pool(r)
	if a, ok := before.Account(spare); !ok || a.Stored != 0 || a.Target <= 0 {
		r.Fatalf("%s in the pool: %+v, want empty with data to take", spare, a)
	}
	rebalanceNow(r, before)
	readBack(r, set, "pool/added")
}

// TestPoolRebalanceAfterAnAccountGrows: an account in the pool grows by
// 8 GiB, as when its owner buys storage or deletes their own files, and a
// refresh shows the pool at once. Rebalance now fills it as the estimate
// said, and every file reads back. The account shrinks back by as much
// afterwards, keeping what it took.
func TestPoolRebalanceAfterAnAccountGrows(t *testing.T) {
	r := bench.Start(t, "pool", "clouds", "tritond")
	set := writeFiles(r, "pool/grown", 32, 32<<20) // 1 GiB
	grow(r, "drive-1", 8<<30)
	before := pool(r)
	if a, _ := before.Account("drive-1"); a.Target-a.Stored < 64<<20 {
		r.Fatalf("drive-1 grew but is to take %s", mib(a.Target-a.Stored))
	}
	rebalanceNow(r, before)
	readBack(r, set, "pool/grown")
}

// TestPoolRebalancePausesAtDailyLimits: the accounts rebalancing fills have
// daily upload limits that let half the move through today. Rebalance now
// stops at 90% of each limit, keeping the rest for files, and waits for the
// next UTC day; when the limits rise it goes on at once and finishes.
func TestPoolRebalancePausesAtDailyLimits(t *testing.T) {
	r := bench.Start(t, "pool", "clouds", "tritond")
	ctx := r.Ctx
	set := writeFiles(r, "pool/limited", 16, 32<<20) // 512 MiB
	grow(r, "drive-2", 8<<30)
	before := pool(r)
	sp := *before.Space
	if sp.Gain() < 256<<20 {
		r.Fatalf("nothing to gain: %s of room, %s after rebalancing", mib(sp.Room), mib(sp.After))
	}
	// Each account rebalancing fills may take half its share today:
	// 90% of the limit, less what it took today already.
	limits := map[string]int64{}
	var half int64
	for _, a := range before.Accounts {
		if take := a.Target - a.Stored; take >= 64<<20 {
			limits[a.Name] = (a.Today.BytesUp + take/2) * 10 / 9
			half += take / 2
			if err := bench.UpdateAccount(ctx, a.Name, map[string]any{"daily_upload": limits[a.Name]}); err != nil {
				r.Fatalf("limiting %s: %v", a.Name, err)
			}
			was := a.DailyUpload
			t.Cleanup(func() { bench.UpdateAccount(context.Background(), a.Name, map[string]any{"daily_upload": was}) })
		}
	}
	if _, ok := limits["drive-2"]; !ok {
		r.Fatalf("drive-2 grew but rebalancing would not fill it: %+v", before.Accounts)
	}
	t.Cleanup(func() { bench.API(context.Background(), "DELETE", "/api/pool/rebalance", nil, nil) })

	start := time.Now()
	if err := bench.API(ctx, "POST", "/api/pool/rebalance", nil, nil); err != nil {
		r.Fatalf("Rebalance now: %v", err)
	}
	paused, err := bench.WaitRebalance(ctx, 15*time.Minute, func(run runner.RebalanceRun) bool {
		return run.Started.After(start.Add(-2*time.Second)) && (run.PausedUntil != nil || !run.Running)
	})
	if err != nil {
		r.Fatalf("waiting for the run to pause: %v", err)
	}
	run := *paused.Space.Rebalance
	r.Record(runner.Measure{What: "rebalance to the limits", Bytes: run.Moved, Seconds: time.Since(start).Seconds()})
	if !run.Running || run.PausedUntil == nil || !run.PausedUntil.Equal(runner.NextUTCDay(time.Now())) {
		r.Fatalf("the run is %+v, want paused until %s", run, runner.NextUTCDay(time.Now()))
	}
	if run.Moved < half/2 || run.Moved > half+64<<20 {
		r.Errorf("it moved %s before pausing, want about %s", mib(run.Moved), mib(half))
	}
	for name, limit := range limits {
		a, _ := paused.Account(name)
		if a.Today.BytesUp > limit*9/10+16<<20 {
			r.Errorf("%s took %s today, past 90%% of its %s limit", name, mib(a.Today.BytesUp), mib(limit))
		}
		if a.Rest != nil {
			r.Errorf("%s rests %+v: rebalancing left nothing for files", name, *a.Rest)
		}
	}

	// The limits rise: the run goes on without waiting for the day.
	start = time.Now()
	for name := range limits {
		a, _ := before.Account(name)
		if err := bench.UpdateAccount(ctx, name, map[string]any{"daily_upload": a.DailyUpload}); err != nil {
			r.Fatalf("raising %s's limit: %v", name, err)
		}
	}
	done, err := bench.WaitRebalance(ctx, 15*time.Minute, func(run runner.RebalanceRun) bool { return !run.Running })
	if err != nil {
		r.Fatalf("waiting for the run to finish: %v", err)
	}
	run = *done.Space.Rebalance
	r.Record(runner.Measure{What: "rebalance the rest", Bytes: run.Moved, Seconds: time.Since(start).Seconds()})
	if run.Stopped != "balanced" || run.Error != "" || run.Moved < run.ToMove*8/10 {
		r.Errorf("after the limits rose the run ended %+v", run)
	}
	readBack(r, set, "pool/limited")
}

// TestPoolAutoRebalance: an account grows, and three accounts -- the grown
// one among them -- are ticked for automatic rebalancing. Ticking starts a
// check at once, not on the hour; it moves data between the ticked
// accounts only, and adds at least the 1 GiB of room it waits for.
func TestPoolAutoRebalance(t *testing.T) {
	r := bench.Start(t, "pool", "clouds", "tritond")
	ctx := r.Ctx
	set := writeFiles(r, "pool/auto", 16, 32<<20) // 512 MiB
	grow(r, "drive-3", 8<<30)
	// The grown account last: between the other two there is no room to
	// gain, so one run starts, once all three are ticked.
	ticked := []string{"drive-1", "drive-4", "drive-3"}
	before := pool(r)
	stored := cloudStored(r)
	t.Cleanup(func() {
		for _, name := range ticked {
			bench.UpdateAccount(context.Background(), name, map[string]any{"auto_rebalance": false})
		}
	})
	start := time.Now()
	for _, name := range ticked {
		if err := bench.UpdateAccount(ctx, name, map[string]any{"auto_rebalance": true}); err != nil {
			r.Fatalf("ticking %s: %v", name, err)
		}
	}
	p, err := bench.WaitRebalance(ctx, time.Minute, func(run runner.RebalanceRun) bool {
		return run.Auto && run.Started.After(start.Add(-2*time.Second))
	})
	if err != nil {
		gain := int64(0)
		if p.Space != nil {
			gain = p.Space.AutoGain()
		}
		r.Fatalf("no automatic run a minute after ticking %v (it would add %s of room): %v", ticked, mib(gain), err)
	}
	if p, err = bench.WaitRebalance(ctx, 15*time.Minute, func(run runner.RebalanceRun) bool { return !run.Running }); err != nil {
		r.Fatalf("waiting for the automatic run: %v", err)
	}
	run := *p.Space.Rebalance
	r.Record(runner.Measure{What: "automatic rebalance", Bytes: run.Moved, Seconds: time.Since(start).Seconds()})
	if !run.Auto || run.Stopped != "balanced" || run.Error != "" || run.Moved == 0 {
		r.Fatalf("the automatic run ended %+v", run)
	}
	if grew := p.Space.Room - before.Space.Room; grew < 1<<30 {
		r.Errorf("the room grew by %s, less than the 1 GiB automatic rebalancing waits for", mib(grew))
	}
	// Only the ticked accounts' clouds hold more or less; 32 MiB allows
	// for snapshots.
	now := cloudStored(r)
	var gained, lost int64
	for name, s := range now {
		d := s - stored[name]
		switch {
		case isIn(name, ticked) && d > 0:
			gained += d
		case isIn(name, ticked):
			lost -= d
		case d > 32<<20 || -d > 32<<20:
			r.Errorf("%s is not ticked, yet its cloud holds %s more", name, mib(d))
		}
	}
	if !near(gained, run.Moved) || !near(lost, run.Moved) {
		r.Errorf("the ticked accounts' clouds gained %s and lost %s; the run moved %s", mib(gained), mib(lost), mib(run.Moved))
	}
	readBack(r, set, "pool/auto")
}

// Changing a volume's protection (ADR-0052). Each scenario makes a volume
// of a single copy of its own, writes to it, and deletes it when it ends.

// TestPoolProtectionChangeThenAnAccountWiped: a volume of a single copy --
// large files, and small ones TritonDrive packs together -- is changed to
// Mirror. Its card shows the move, which stores the volume again at Mirror
// and keeps the old copies for the grace. Once it ends every block is on
// two accounts: a Drive account then wiped loses no file of the volume,
// and repair rebuilds what was there.
func TestPoolProtectionChangeThenAnAccountWiped(t *testing.T) {
	r := bench.Start(t, "pool", "protection change", "an account wiped")
	ctx := r.Ctx
	const name = "protect-wiped"
	v, set := singleVolume(r, name)
	stored := cloudStored(r)
	if err := r.B.ChangeProtection(ctx, name, "mirror"); err != nil {
		r.Fatalf("changing the protection to Mirror: %v", err)
	}
	s, err := r.B.VolumeState(ctx, name)
	if err != nil || s.Profile != "mirror" || s.Moving == nil || s.Moving.From != "single" || s.Moving.To != "mirror" {
		r.Fatalf("after the change the volume is %+v, %s (%v); want Mirror, moving from Single copy", s, s.Moving, err)
	}
	m := r.Measure("move to Mirror", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		_, err := r.B.WaitVolume(ctx, name, 20*time.Minute, func(s runner.VolumeState) bool { return s.Moving == nil })
		return nil, err
	})
	// Every block stored again, twice, and once only; the old copies kept.
	if up := m.Usage.BytesUp; up < 2*set.Bytes()*9/10 || up > 2*set.Bytes()*12/10+64<<20 {
		r.Errorf("the move uploaded %s; the volume at Mirror is %s", mib(up), mib(2*set.Bytes()))
	}
	var grew int64
	for n, got := range cloudStored(r) {
		grew += got - stored[n]
	}
	if grew < 2*set.Bytes()*9/10 {
		r.Errorf("the clouds hold %s more after the move, want the volume at Mirror, %s, with the old copies kept", mib(grew), mib(2*set.Bytes()))
	}

	damage(r, "drive-1", runner.FaultWipe, runner.Selection{All: true})
	readVolume(r, v, set, "read every file, drive-1 wiped")
	rewrote(r, "after the reads and a light scrub", r.LastMeasure(), repair(r, "light scrub and repair"))
	readVolume(r, v, set, "read every file, repaired")
}

// TestPoolProtectionChangeThroughARestart: a volume of a single copy is
// changed to Mirror with every account's uploads slowed to 40 Mbit/s, and
// TritonDrive is killed a quarter of the way through the move. When it
// starts again the card shows the move under way, from where it was. With
// the clouds fast again it ends, having stored the volume at Mirror about
// once, not again from the start, and every file reads back.
func TestPoolProtectionChangeThroughARestart(t *testing.T) {
	r := bench.Start(t, "pool", "protection change", "a restart")
	ctx := r.Ctx
	const name = "protect-restart"
	v, set := singleVolume(r, name)
	if err := r.B.SetConditions(ctx, "all", map[string]any{"up": "40Mbit"}); err != nil {
		r.Fatalf("slowing the clouds: %v", err)
	}
	t.Cleanup(func() { r.B.ClearConditions(context.Background(), "all") })

	var before, after runner.VolumeState
	m := r.Measure("move to Mirror through a restart", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		if err := r.B.ChangeProtection(ctx, name, "mirror"); err != nil {
			return nil, fmt.Errorf("changing the protection to Mirror: %w", err)
		}
		var err error
		before, err = r.B.WaitVolume(ctx, name, 10*time.Minute, func(s runner.VolumeState) bool {
			return s.Moving == nil || s.Moving.Total > 0 && s.Moving.Done >= s.Moving.Total/4
		})
		if err != nil {
			return nil, err
		}
		if before.Moving == nil {
			return nil, fmt.Errorf("the move ended before TritonDrive could be killed in the middle")
		}
		r.Record(runner.Measure{What: "before the kill: " + before.Moving.String()})
		if err := r.B.KillAndRestart(ctx); err != nil {
			return nil, fmt.Errorf("killing TritonDrive and starting it again: %w", err)
		}
		after, err = r.B.WaitVolume(ctx, name, 5*time.Minute, func(s runner.VolumeState) bool {
			return s.Moving == nil || s.Moving.Total > 0
		})
		if err != nil {
			return nil, err
		}
		r.Record(runner.Measure{What: "after the restart: " + after.Moving.String()})
		if err := r.B.ClearConditions(ctx, "all"); err != nil {
			return nil, err
		}
		_, err = r.B.WaitVolume(ctx, name, 20*time.Minute, func(s runner.VolumeState) bool { return s.Moving == nil })
		return nil, err
	})
	if a := after.Moving; a == nil || a.From != "single" || a.To != "mirror" || after.Profile != "mirror" {
		r.Errorf("after the restart the volume is %+v, %s; want Mirror, moving from Single copy", after, a)
	} else if a.Done < before.Moving.Done/2 {
		r.Errorf("after the restart the move is at %s of %s; before it, %s", mib(a.Done), mib(a.Total), mib(before.Moving.Done))
	}
	if up := m.Usage.BytesUp; up < 2*set.Bytes()*9/10 || up > 2*set.Bytes()*12/10+64<<20 {
		r.Errorf("the move uploaded %s; the volume at Mirror is %s", mib(up), mib(2*set.Bytes()))
	}
	readVolume(r, v, set, "read every file")
}

// TestPoolProtectionChangePausesAtDailyLimits: a volume of a single copy is
// changed to Mirror on accounts whose daily upload limits let about half
// the move through today. The move stops at 90% of each limit, keeping the
// rest for files, and its card says it waits for the next UTC day; when
// the limits rise it goes on at once and ends, and every file reads back.
func TestPoolProtectionChangePausesAtDailyLimits(t *testing.T) {
	r := bench.Start(t, "pool", "protection change", "daily limits")
	ctx := r.Ctx
	const name = "protect-limited"
	v, set := singleVolume(r, name)
	before := pool(r)
	// The move uploads the volume twice over the pool's accounts: each may
	// take half its share of that today, at 90% of its limit.
	share := 2 * set.Bytes() / int64(len(before.Accounts))
	limits := map[string]int64{}
	for _, a := range before.Accounts {
		limits[a.Name] = (a.Today.BytesUp + share/2) * 10 / 9
		if err := r.B.UpdateAccount(ctx, a.Name, map[string]any{"daily_upload": limits[a.Name]}); err != nil {
			r.Fatalf("limiting %s: %v", a.Name, err)
		}
		was := a.DailyUpload
		t.Cleanup(func() { r.B.UpdateAccount(context.Background(), a.Name, map[string]any{"daily_upload": was}) })
	}

	start := time.Now()
	if err := r.B.ChangeProtection(ctx, name, "mirror"); err != nil {
		r.Fatalf("changing the protection to Mirror: %v", err)
	}
	paused, err := r.B.WaitVolume(ctx, name, 15*time.Minute, func(s runner.VolumeState) bool {
		return s.Moving == nil || s.Moving.Paused == "limits"
	})
	if err != nil {
		r.Fatalf("waiting for the move to pause: %v", err)
	}
	mv := paused.Moving
	if mv == nil {
		r.Fatalf("the move ended: the limits did not stop it")
	}
	r.Record(runner.Measure{What: "move to the limits: " + mv.String(), Bytes: mv.Done, Seconds: time.Since(start).Seconds()})
	if next := runner.NextUTCDay(time.Now()); mv.PausedUntil == nil || !mv.PausedUntil.Equal(next) {
		r.Errorf("the move is %s, want paused until %s", mv, next.Format(time.RFC3339))
	}
	if mv.Done <= 0 || mv.Done >= mv.Total {
		r.Errorf("it moved %s of %s before pausing", mib(mv.Done), mib(mv.Total))
	}
	for _, a := range pool(r).Accounts {
		if limit, ok := limits[a.Name]; ok && a.Today.BytesUp > limit*9/10+16<<20 {
			r.Errorf("%s took %s today, past 90%% of its %s limit", a.Name, mib(a.Today.BytesUp), mib(limit))
		}
		if a.Rest != nil {
			r.Errorf("%s rests %+v: the move left nothing for files", a.Name, *a.Rest)
		}
	}

	// The limits rise: the move goes on without waiting for the day.
	r.Measure("the rest of the move", 0, mv.Total-mv.Done, func() (runner.Ops, error) {
		for _, a := range before.Accounts {
			if err := r.B.UpdateAccount(ctx, a.Name, map[string]any{"daily_upload": a.DailyUpload}); err != nil {
				return nil, fmt.Errorf("raising %s's limit: %w", a.Name, err)
			}
		}
		_, err := r.B.WaitVolume(ctx, name, 15*time.Minute, func(s runner.VolumeState) bool { return s.Moving == nil })
		return nil, err
	})
	readVolume(r, v, set, "read every file")
}

// TestPoolOneDriveDeletesLeaveNoRecycleBin: a OneDrive account joins the
// pool, takes some of the shards of files written next, and is drained:
// TritonDrive deletes what it moves off for good, so nothing lands in the
// account's recycle bin, which counts against its space (ADR-0053). Where
// OneDrive refuses to delete for good, the same drain puts what it moves
// off in the recycle bin, and TritonDrive's page for the account says how
// much the bin holds. Every file reads back. It runs last: the account
// leaves the pool, but the pool's figures move.
func TestPoolOneDriveDeletesLeaveNoRecycleBin(t *testing.T) {
	r := bench.Start(t, "pool", "clouds", "tritond")
	const name = "onedrive-1"
	if c := cloudAccount(r, name); !c.Spare || c.Kind != "onedrive" {
		r.Fatalf("%s: %+v, want a spare OneDrive account", name, c)
	}

	// fillAndDrain adds the account to the pool, writes files, some of
	// whose shards it takes, and drains it. It reports the files, the
	// shards' bytes it held and the deletes the drain sent it. The account
	// is left in the pool, drained: the pool's superblock stays on it
	// until it leaves.
	fillAndDrain := func(what, remote string) (set runner.Set, held, deletes int64) {
		r.T.Helper()
		if err := bench.API(r.Ctx, "POST", "/api/pool/accounts", map[string]string{"account": name}, nil); err != nil {
			r.Fatalf("%s: adding %s to the pool: %v", what, name, err)
		}
		set = writeFiles(r, remote, 16, 16<<20) // 256 MiB
		a, ok := pool(r).Account(name)
		if !ok || a.Shards == 0 {
			r.Fatalf("%s: the files put nothing on %s: %+v", what, name, a)
		}
		held, start := a.Stored, cloudAccount(r, name).Counters.Deletes
		r.Measure(what+": drain "+name, 0, 0, func() (runner.Ops, error) {
			if err := bench.API(r.Ctx, "POST", "/api/pool/accounts/"+name+"/drain", map[string]bool{"draining": true}, nil); err != nil {
				return nil, err
			}
			deadline := time.Now().Add(20 * time.Minute)
			for {
				if a, ok := pool(r).Account(name); ok && a.Shards == 0 {
					return nil, nil
				}
				if time.Now().After(deadline) {
					return nil, fmt.Errorf("%s still holds shards after 20 minutes of draining", name)
				}
				time.Sleep(2 * time.Second)
			}
		})
		return set, held, cloudAccount(r, name).Counters.Deletes - start
	}
	// leave takes the drained account out of the pool.
	leave := func() {
		r.T.Helper()
		if err := bench.API(r.Ctx, "DELETE", "/api/pool/accounts/"+name, nil, nil); err != nil {
			r.Fatalf("taking %s out of the pool: %v", name, err)
		}
	}

	good, held, deletes := fillAndDrain("deleted for good", "pool/onedrive-good")
	c := cloudAccount(r, name)
	r.Record(runner.Measure{What: fmt.Sprintf("deleted for good: %s held %d bytes of shards; drained, %d bytes in the recycle bin, after %d deletes",
		name, held, c.Bin, deletes)})
	if c.Bin != 0 || deletes == 0 {
		r.Errorf("drained, %s holds %d bytes in its recycle bin after %d deletes; want none there, and deletes", name, c.Bin, deletes)
	}
	if a := shown(r, name); a.Bin != 0 {
		r.Errorf("TritonDrive's page for %s says its recycle bin holds %d bytes", name, a.Bin)
	}
	leave()

	if err := r.B.SetConditions(r.Ctx, name, map[string]any{"recycle_only": true}); err != nil {
		r.Fatalf("making %s refuse to delete for good: %v", name, err)
	}
	t.Cleanup(func() { bench.ClearConditions(context.Background(), name) })
	binned, held, deletes := fillAndDrain("to the recycle bin", "pool/onedrive-bin")
	c = cloudAccount(r, name)
	r.Record(runner.Measure{What: fmt.Sprintf("to the recycle bin: %s held %d bytes of shards; drained, %d bytes in the recycle bin, after %d deletes",
		name, held, c.Bin, deletes)})
	if c.Bin < held || deletes == 0 {
		r.Errorf("drained, %s holds %d bytes in its recycle bin after %d deletes; want the %d of shards it held", name, c.Bin, deletes, held)
	}
	if err := r.B.RefreshAccount(r.Ctx, name); err != nil {
		r.Fatalf("refreshing %s: %v", name, err)
	}
	if a := shown(r, name); a.Bin != c.Bin || a.Used < c.Bin {
		r.Errorf("TritonDrive's page for %s says the recycle bin holds %d of %d used; cloudsim, %d", name, a.Bin, a.Used, c.Bin)
	}
	leave()
	readBack(r, good, "pool/onedrive-good")
	readBack(r, binned, "pool/onedrive-bin")
}

// shownAccount is an account as TritonDrive's Accounts page shows it.
type shownAccount struct {
	Name string `json:"name"`
	Used int64  `json:"used"`
	// Bin is the part of Used in a OneDrive account's recycle bin.
	Bin int64 `json:"bin"`
}

// shown is an account as TritonDrive's Accounts page shows it now.
func shown(r *runner.Run, name string) shownAccount {
	r.T.Helper()
	var list []shownAccount
	if err := r.B.API(r.Ctx, "GET", "/api/accounts", nil, &list); err != nil {
		r.Fatalf("the accounts: %v", err)
	}
	for _, a := range list {
		if a.Name == name {
			return a
		}
	}
	r.Fatalf("TritonDrive has no account %s", name)
	return shownAccount{}
}

// singleVolume makes a volume of a single copy for the scenario, and writes
// 256 MiB of large files and 2 MiB of small ones to it through the web app,
// waiting until they are in the clouds. The volume goes when the scenario
// ends.
func singleVolume(r *runner.Run, name string) (*runner.Bench, runner.Set) {
	r.T.Helper()
	v, err := r.B.Volume(r.Ctx, name, "single")
	if err != nil {
		r.Fatalf("the volume: %v", err)
	}
	r.T.Cleanup(func() { r.B.DropVolume(context.Background(), name) })
	sizes := numbered("large", 8, 32<<20)
	for n, s := range numbered("small", 100, 20<<10) {
		sizes[n] = s
	}
	set, err := runner.MakeSet(r.Dir(name), sizes)
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	r.Measure("write", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return v.WebApp().Put(r.Ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(r.Ctx, 10*time.Minute); err != nil {
		r.Fatalf("after writing: %v", err)
	}
	r.Res.Files, r.Res.Bytes = len(set.Files), set.Bytes()
	return v, set
}

// readVolume reads a set back from a volume's folder data through the web
// app, cold, and checks every byte.
func readVolume(r *runner.Run, v *runner.Bench, set runner.Set, what string) {
	r.T.Helper()
	r.RestartCold()
	back := r.Dir("back")
	r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return v.WebApp().Get(r.Ctx, runner.Job{Local: back, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if err := set.Verify(back); err != nil {
		r.Fatalf("%s: %v", what, err)
	}
}

// logAccounts logs each account's figures as the pool gives them, to the
// byte: what a run that does not end balanced leaves to explain.
func logAccounts(r *runner.Run, what string, p runner.Pool) {
	r.T.Helper()
	for _, a := range p.Accounts {
		r.T.Logf("%s: %s: %d shards, stored %d, target %d (%+d), reports %d of %d used, reserve %d",
			what, a.Name, a.Shards, a.Stored, a.Target, a.Stored-a.Target, a.Used, a.Total, a.Reserve)
	}
	if p.Space != nil {
		r.T.Logf("%s: room %d, after %d, to move %d", what, p.Space.Room, p.Space.After, p.Space.ToMove)
	}
}

// rebalanceNow runs Rebalance now on a pool that has room to gain, as
// before shows it, and checks the run: it ends balanced, having moved about
// what the estimate said, from the accounts over their target to those
// under it, in the clouds too; the room is what the estimate said; no block
// is degraded; nothing is left to gain; and a second run has next to
// nothing to move.
func rebalanceNow(r *runner.Run, before runner.Pool) {
	r.T.Helper()
	sp := *before.Space
	if sp.Gain() < 256<<20 || sp.ToMove <= 0 {
		r.Fatalf("nothing to gain: %s of room, %s after rebalancing, %s to move", mib(sp.Room), mib(sp.After), mib(sp.ToMove))
	}
	under := map[string]bool{}
	for _, a := range before.Accounts {
		under[a.Name] = a.Target > a.Stored
	}
	stored := cloudStored(r)
	logAccounts(r, "before", before)
	run := rebalance(r, "rebalance")
	if run.Stopped != "balanced" || run.Error != "" {
		logAccounts(r, "after", pool(r))
		r.Fatalf("the run ended %+v", run)
	}
	if run.Moved < sp.ToMove*8/10 || run.Moved > sp.ToMove+sp.ToMove/10 {
		r.Errorf("it moved %s, %s estimated", mib(run.Moved), mib(sp.ToMove))
	}
	after := pool(r)
	r.T.Logf("moved %s of %s estimated; room %s -> %s (%s estimated); left: %s to gain, %s to move",
		mib(run.Moved), mib(sp.ToMove), mib(sp.Room), mib(after.Space.Room), mib(sp.After), mib(after.Space.Gain()), mib(after.Space.ToMove))
	if d := after.Space.Room - sp.After; d > slack(sp.After, 0)+64<<20 || -d > slack(sp.After, 0)+64<<20 {
		r.Errorf("the room is %s, %s estimated", mib(after.Space.Room), mib(sp.After))
	}
	if after.DegradedBlocks != 0 {
		r.Errorf("%d blocks degraded after rebalancing", after.DegradedBlocks)
	}
	// The Space card offers what is more than 1 MiB.
	if after.Space.Gain() > 1<<20 {
		r.Errorf("after the run the pool still has %s to gain, %s to move", mib(after.Space.Gain()), mib(after.Space.ToMove))
	}
	var gained, lost int64
	for name, s := range cloudStored(r) {
		if d := s - stored[name]; under[name] {
			gained += d
		} else {
			lost -= d
		}
	}
	if !near(gained, run.Moved) || !near(lost, run.Moved) {
		r.Errorf("the clouds under target gained %s and those over it lost %s; the run moved %s", mib(gained), mib(lost), mib(run.Moved))
	}
	if again := rebalance(r, "rebalance again"); again.Stopped != "balanced" || again.Moved > 16<<20 {
		r.Errorf("a second run ended %+v", again)
	}
}

// rebalance starts Rebalance now and waits for the run to end.
func rebalance(r *runner.Run, what string) runner.RebalanceRun {
	r.T.Helper()
	var run runner.RebalanceRun
	m := r.Measure(what, 0, 0, func() (runner.Ops, error) {
		start := time.Now()
		if err := r.B.API(r.Ctx, "POST", "/api/pool/rebalance", nil, nil); err != nil {
			return nil, err
		}
		p, err := r.B.WaitRebalance(r.Ctx, 20*time.Minute, func(run runner.RebalanceRun) bool {
			return !run.Running && run.Started.After(start.Add(-2*time.Second))
		})
		if err == nil {
			run = *p.Space.Rebalance
		}
		return nil, err
	})
	m.Bytes = run.Moved
	return run
}

// grow makes a Drive account larger in cloudsim, as when its owner buys
// storage or deletes their own files, and refreshes it in TritonDrive so
// the pool sees the new size at once. Afterwards it shrinks back by as
// much: the account keeps what rebalancing moved to it, and has that much
// less free space than before.
func grow(r *runner.Run, name string, by int64) {
	r.T.Helper()
	c := cloudAccount(r, name)
	quota := sizeOf(c.Conditions["quota"])
	if quota <= 0 {
		r.Fatalf("%s has no size to grow", name)
	}
	if err := r.B.SetConditions(r.Ctx, name, map[string]any{"quota": quota + by}); err != nil {
		r.Fatalf("growing %s: %v", name, err)
	}
	r.T.Cleanup(func() { r.B.SetConditions(context.Background(), name, map[string]any{"quota": quota}) })
	if err := r.B.RefreshAccount(r.Ctx, name); err != nil {
		r.Fatalf("refreshing %s: %v", name, err)
	}
	if a := poolAccount(r, name); a.Total != quota+by {
		r.Fatalf("after a refresh TritonDrive sees %s at %s, want %s", name, mib(a.Total), mib(quota+by))
	}
}

// writeFiles writes n files of size through the web app to remote, and
// waits until they are all in the clouds.
func writeFiles(r *runner.Run, remote string, n int, size int64) runner.Set {
	r.T.Helper()
	sizes := map[string]int64{}
	for i := range n {
		sizes[fmt.Sprintf("file-%03d.bin", i)] = size
	}
	set, err := runner.MakeSet(r.Dir("files"), sizes)
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	web := r.B.WebApp()
	r.Measure("write", n, set.Bytes(), func() (runner.Ops, error) {
		return web.Put(r.Ctx, runner.Job{Local: set.Dir, Remote: remote, Names: set.Names()})
	})
	if _, err := r.B.Settle(r.Ctx, 10*time.Minute); err != nil {
		r.Fatalf("after writing: %v", err)
	}
	r.Res.Files, r.Res.Bytes = n, set.Bytes()
	return set
}

// readBack reads a set back through the web app, cold, and checks every
// byte: the cache holds none of it after the restart.
func readBack(r *runner.Run, set runner.Set, remote string) {
	r.T.Helper()
	r.RestartCold()
	back := r.Dir("back")
	r.Measure("read cold", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return r.B.WebApp().Get(r.Ctx, runner.Job{Local: back, Remote: remote, Names: set.Names()})
	})
	if err := set.Verify(back); err != nil {
		r.Fatalf("read back: %v", err)
	}
}

// spareDrive is the Drive account the topology keeps out of the pool.
func spareDrive(r *runner.Run) string {
	r.T.Helper()
	clouds, err := r.B.CloudAccounts(r.Ctx)
	if err != nil {
		r.Fatalf("cloudsim's accounts: %v", err)
	}
	for _, c := range clouds {
		if c.Spare && c.Kind == "drive" {
			return c.Name
		}
	}
	r.B.Skipf(r.T, "the topology has no spare Drive account")
	return ""
}

func pool(r *runner.Run) runner.Pool {
	r.T.Helper()
	p, err := r.B.Pool(r.Ctx)
	if err != nil || p.Space == nil {
		r.Fatalf("the pool: %+v, %v", p.Space, err)
	}
	return p
}

// cloudStored is what each Drive account's cloud holds now.
func cloudStored(r *runner.Run) map[string]int64 {
	r.T.Helper()
	clouds, err := r.B.CloudAccounts(r.Ctx)
	if err != nil {
		r.Fatalf("cloudsim's accounts: %v", err)
	}
	out := map[string]int64{}
	for _, c := range clouds {
		out[c.Name] = c.Stored
	}
	return out
}

// sizeOf reads a size from cloudsim's conditions: bytes, as a string.
func sizeOf(v any) int64 {
	switch v := v.(type) {
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	case float64:
		return int64(v)
	}
	return 0
}

// near reports whether a cloud's count of bytes moved is the run's, give or
// take 2% and 32 MiB for snapshots.
func near(cloud, moved int64) bool {
	d := cloud - moved
	return d <= moved/50+32<<20 && -d <= moved/50+32<<20
}

func isIn(name string, names []string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
