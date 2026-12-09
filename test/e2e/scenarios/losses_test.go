package scenarios

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The losses suite (run.sh losses, topologies/losses.yaml; PLAN.md, phase
// 4): what the clouds lose, damage and refuse, and TritonDrive killed.
// Eight accounts hold a volume of the parity profile -- two data shards
// and one parity a block, each on another account -- so one account can be
// lost.
//
// Each scenario starts once the pool is healthy, what the one before it
// did repaired, and reads the data set back -- one written at the suite's
// start -- after an empty cache, so the reads come from the clouds as they
// are. Every file read back is right, failed with an error, or wrong; a
// wrong one fails the run whatever the scenario. Cleanups undo what a
// scenario did to the clouds without waiting; the next scenario waits.
//
// TestLossBeyondTolerance loses more than the profile can, for files of its
// own, and leaves them lost: it runs last.

// lossData is the data set every losses scenario reads back: small files,
// which TritonDrive packs together; middling ones of a block or so; and two
// large ones. It is written once, by the first scenario to need it.
var lossData struct {
	once sync.Once
	set  runner.Set
	err  error
}

const lossFolder = "losses/data"

// lossStart starts a losses scenario: the pool healthy, the data set in
// the clouds.
func lossStart(t *testing.T, client string) (*runner.Run, runner.Set) {
	t.Helper()
	r := bench.Start(t, "losses", "clouds", client)
	if _, h, err := bench.WaitHealthy(r.Ctx, 20*time.Minute); err != nil {
		r.Fatalf("before the scenario: %v (%s)", err, h)
	}
	lossData.once.Do(func() {
		sizes := map[string]int64{"large-1.bin": bench.Size(64 << 20), "large-2.bin": bench.Size(64 << 20)}
		for i := range bench.Count(300) {
			sizes[fmt.Sprintf("small-%03d.bin", i)] = 20 << 10
		}
		for i := range bench.Count(20) {
			sizes[fmt.Sprintf("middle-%02d.bin", i)] = bench.Size(3 << 20)
		}
		lossData.set, lossData.err = writeSet(r, lossFolder, sizes)
	})
	if lossData.err != nil {
		r.Fatalf("the data set: %v", lossData.err)
	}
	return r, lossData.set
}

// writeSet writes files through the web app and waits until they are in the
// clouds.
func writeSet(r *runner.Run, remote string, sizes map[string]int64) (runner.Set, error) {
	r.T.Helper()
	set, err := runner.MakeSet(r.Dir(path.Base(remote)), sizes)
	if err != nil {
		return set, err
	}
	r.Measure("write "+remote, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return r.B.WebApp().Put(r.Ctx, runner.Job{Local: set.Dir, Remote: remote, Names: set.Names(), Streams: 4})
	})
	_, err = r.B.Settle(r.Ctx, 10*time.Minute)
	return set, err
}

// numbered is count files of size, named prefix-NNN.bin.
func numbered(prefix string, count int, size int64) map[string]int64 {
	m := map[string]int64{}
	for i := range count {
		m[fmt.Sprintf("%s-%03d.bin", prefix, i)] = size
	}
	return m
}

// readCold empties TritonDrive's cache and reads every file of set back
// through the web app, measured; none may be wrong, and with all set none
// may fail either.
func readCold(r *runner.Run, set runner.Set, remote, what string, all bool) runner.Outcome {
	r.T.Helper()
	r.RestartCold()
	var o runner.Outcome
	r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		var ops runner.Ops
		o, ops = r.B.ReadEach(r.Ctx, set, remote)
		return ops, nil
	})
	if len(o.Wrong) > 0 {
		r.Errorf("%s: %s: files read back WRONG, with no error", what, o)
	}
	if all && len(o.Failed) > 0 {
		r.Errorf("%s: %s", what, o)
	}
	return o
}

// shards is the prefix of the pool's block shards in every account: data
// faults that take it leave the superblock and metadata snapshots alone.
func shards(r *runner.Run) string {
	r.T.Helper()
	h, err := r.B.Health(r.Ctx)
	if err != nil || h.ID == "" {
		r.Fatalf("the pool's id: %v", err)
	}
	return "td/" + h.ID + "/b/"
}

// damage applies a data fault, which must touch something.
func damage(r *runner.Run, target, fault string, sel runner.Selection) int {
	r.T.Helper()
	ds, err := r.B.Damage(r.Ctx, target, fault, sel)
	if err != nil {
		r.Fatalf("%s %s: %v", fault, target, err)
	}
	n := 0
	for _, d := range ds {
		n += d.Affected
	}
	if n == 0 {
		r.Fatalf("%s %s touched nothing (%+v)", fault, target, sel)
	}
	r.Record(runner.Measure{What: fmt.Sprintf("%s: %s %d objects", target, fault, n)})
	return n
}

// repair has a light scrub find what reads did not, and waits until
// everything is repaired.
func repair(r *runner.Run, what string) *runner.Measure {
	r.T.Helper()
	return r.Measure(what, 0, 0, func() (runner.Ops, error) {
		if err := r.B.Scrub(r.Ctx, false, 15*time.Minute); err != nil {
			return nil, err
		}
		_, _, err := r.B.WaitHealthy(r.Ctx, 20*time.Minute)
		return nil, err
	})
}

// deepScrub reads and verifies every shard, and waits until anything it
// found is repaired. With clean set, it must find nothing: it uploads
// nothing. A metadata snapshot first keeps the scheduled one from falling
// within it. Disks are written directly, not through cloudsim, so only the
// cloud accounts' uploads count.
func deepScrub(r *runner.Run, what string, clean bool) *runner.Measure {
	r.T.Helper()
	if err := r.B.API(r.Ctx, "POST", "/api/pool/snapshot", nil, nil); err != nil {
		r.Fatalf("a metadata snapshot: %v", err)
	}
	m := r.Measure(what, 0, 0, func() (runner.Ops, error) {
		if err := r.B.Scrub(r.Ctx, true, 20*time.Minute); err != nil {
			return nil, err
		}
		_, _, err := r.B.WaitHealthy(r.Ctx, 20*time.Minute)
		return nil, err
	})
	if clean && m.Usage != nil && m.Usage.BytesUp > 64<<10 {
		r.Errorf("%s: it uploaded %s, rewriting shards it found bad, after everything was repaired", what, mib(m.Usage.BytesUp))
	}
	return m
}

// rewrote checks the measures together uploaded something: repairs wrote
// shards back to the clouds.
func rewrote(r *runner.Run, what string, ms ...*runner.Measure) {
	r.T.Helper()
	var up int64
	for _, m := range ms {
		if m != nil && m.Usage != nil {
			up += m.Usage.BytesUp
		}
	}
	if up == 0 {
		r.Errorf("%s: nothing was written back to the clouds", what)
	}
}

// health is the pool's page now.
func health(r *runner.Run) runner.PoolHealth {
	r.T.Helper()
	h, err := r.B.Health(r.Ctx)
	if err != nil {
		r.Fatalf("the pool's page: %v", err)
	}
	return h
}

// waitAccount waits until the pool page shows an account as ok says.
func waitAccount(r *runner.Run, name string, within time.Duration, ok func(runner.AccountHealth) bool) runner.PoolHealth {
	r.T.Helper()
	deadline := time.Now().Add(within)
	for {
		h := health(r)
		if a, found := h.Account(name); found && ok(a) {
			return h
		}
		if time.Now().After(deadline) {
			r.Fatalf("after %s the pool page shows %s", within, h)
		}
		time.Sleep(time.Second)
	}
}

// TestLossShardsWithinTolerance: half of one S3 account's shards are
// deleted. Every file still reads, more slowly; a light scrub finds what
// the reads did not, the repairs write the shards back, and a deep scrub
// then finds nothing.
func TestLossShardsWithinTolerance(t *testing.T) {
	r, set := lossStart(t, "s3-1 loses half its shards")
	readCold(r, set, lossFolder, "read every file, healthy", true)
	damage(r, "s3-1", runner.FaultDelete, runner.Selection{Percent: 50, Prefix: shards(r)})
	readCold(r, set, lossFolder, "read every file, degraded", true)
	rewrote(r, "after the reads and a light scrub", r.LastMeasure(), repair(r, "light scrub and repair"))
	readCold(r, set, lossFolder, "read every file, repaired", true)
	deepScrub(r, "deep scrub after repair", true)
}

// TestLossAccountWiped: a Drive account loses everything: its shards, the
// pool's superblock and its metadata snapshots. Every file still reads;
// repair rebuilds what was there, and the account holds the pool's data
// again.
func TestLossAccountWiped(t *testing.T) {
	r, set := lossStart(t, "drive-1 wiped")
	before, err := r.B.CloudAccount(r.Ctx, "drive-1")
	if err != nil {
		r.Fatalf("drive-1: %v", err)
	}
	damage(r, "drive-1", runner.FaultWipe, runner.Selection{All: true})
	readCold(r, set, lossFolder, "read every file, one account wiped", true)
	rewrote(r, "after the reads and a light scrub", r.LastMeasure(), repair(r, "light scrub and repair"))
	if err := r.B.API(r.Ctx, "POST", "/api/pool/snapshot", nil, nil); err != nil {
		r.Fatalf("a metadata snapshot: %v", err)
	}
	after, err := r.B.CloudAccount(r.Ctx, "drive-1")
	if err != nil {
		r.Fatalf("drive-1: %v", err)
	}
	r.Record(runner.Measure{What: fmt.Sprintf("drive-1 held %d objects, %d after repair", before.Objects, after.Objects)})
	if after.Objects == 0 {
		r.Errorf("drive-1 holds nothing after the repair, where it held %d objects", before.Objects)
	}
	readCold(r, set, lossFolder, "read every file, repaired", true)
	deepScrub(r, "deep scrub after repair", true)
}

// TestLossCorruptedBytes: an S3 account's shards are damaged in place --
// a third have bytes flipped, a sixth lose their second half -- with their
// times kept, so nothing shows from outside. Every file still reads right;
// a light scrub finds the shortened ones, a deep scrub the rest, the
// repairs write them back, and a second deep scrub finds nothing.
func TestLossCorruptedBytes(t *testing.T) {
	r, set := lossStart(t, "s3-2's shards corrupted")
	prefix := shards(r)
	damage(r, "s3-2", runner.FaultCorrupt, runner.Selection{Percent: 33, Prefix: prefix, Seed: 1})
	damage(r, "s3-2", runner.FaultTruncate, runner.Selection{Percent: 17, Prefix: prefix, Seed: 2})
	readCold(r, set, lossFolder, "read every file, damaged", true)
	read := r.LastMeasure()
	rewrote(r, "after the reads and both scrubs", read, repair(r, "light scrub and repair"), deepScrub(r, "deep scrub and repair", false))
	readCold(r, set, lossFolder, "read every file, repaired", true)
	deepScrub(r, "second deep scrub", true)
}

// TestLossAccountDownDuringUploads: an S3 account stops answering --
// requests hang -- while files are written. The writes go on, waiting out
// one request deadline at most (ADR-0041: 20 s, and a second a 256 KiB);
// the pool page says at once which account is not answering, and once it
// is back nothing is left degraded and everything reads.
func TestLossAccountDownDuringUploads(t *testing.T) {
	r, _ := lossStart(t, "s3-2 down")
	if _, err := writeSet(r, "losses/up", numbered("up", 40, 1<<20)); err != nil {
		r.Fatalf("with every account up: %v", err)
	}
	up := r.LastMeasure()
	if err := r.B.Outage(r.Ctx, "s3-2", runner.OutageHang, 30*time.Minute); err != nil {
		r.Fatalf("taking s3-2 down: %v", err)
	}
	t.Cleanup(func() { bench.EndOutage(context.Background(), "s3-2") })
	set, err := writeSet(r, "losses/down", numbered("down", 40, 1<<20))
	if err != nil {
		r.Fatalf("with s3-2 down: %v", err)
	}
	// Shards of a 1 MiB file are 512 KiB: a deadline of 22 s. Writes in
	// flight together wait out the same one; then s3-2 is left behind.
	if down := r.LastMeasure(); down.Seconds > up.Seconds+45 {
		r.Errorf("with s3-2 not answering, writing took %.1f s, against %.1f s with every account up: more than a request deadline", down.Seconds, up.Seconds)
	}
	h := waitAccount(r, "s3-2", time.Minute, func(a runner.AccountHealth) bool {
		return !a.Healthy && a.Problem != nil && a.Problem.Kind == "unreachable"
	})
	r.Record(runner.Measure{What: "the pool page, s3-2 down: " + h.String()})
	if h.Health != "attention" {
		r.Errorf("with s3-2 not answering the pool page says %q, not attention: %s", h.Health, h)
	}
	if err := r.B.EndOutage(r.Ctx, "s3-2"); err != nil {
		r.Fatalf("bringing s3-2 back: %v", err)
	}
	r.Measure("until healthy, s3-2 back", 0, 0, func() (runner.Ops, error) {
		_, _, err := r.B.WaitHealthy(r.Ctx, 20*time.Minute)
		return nil, err
	})
	readCold(r, set, "losses/down", "read the files written while s3-2 was down", true)
}

// TestLossThrottlingStorm: half of every request is throttled, with a
// Retry-After of a second, while files are written and the data set read.
// TritonDrive backs off and finishes; no client sees an error. Measured:
// how much slower.
func TestLossThrottlingStorm(t *testing.T) {
	r, set := lossStart(t, "every account throttling half its requests")
	if _, err := writeSet(r, "losses/calm", numbered("calm", 40, 1<<20)); err != nil {
		r.Fatalf("before the storm: %v", err)
	}
	if err := r.B.SetConditions(r.Ctx, "all", map[string]any{"throttle": 0.5, "retry_after": "1s"}); err != nil {
		r.Fatalf("the storm: %v", err)
	}
	t.Cleanup(func() { bench.ClearConditions(context.Background(), "all") })
	if _, err := writeSet(r, "losses/storm", numbered("storm", 40, 1<<20)); err != nil {
		r.Fatalf("in the storm: %v", err)
	}
	readCold(r, set, lossFolder, "read every file in the storm", true)
}

// TestLossAccountFull: an S3 account refuses writes as full. Files go on
// being written, to the others, and the pool page says which account is
// full.
func TestLossAccountFull(t *testing.T) {
	r, _ := lossStart(t, "s3-3 full")
	a, err := r.B.CloudAccount(r.Ctx, "s3-3")
	if err != nil {
		r.Fatalf("s3-3: %v", err)
	}
	if err := r.B.SetConditions(r.Ctx, "s3-3", map[string]any{"quota": a.Stored}); err != nil {
		r.Fatalf("filling s3-3: %v", err)
	}
	t.Cleanup(func() { bench.ClearConditions(context.Background(), "s3-3") })
	set, err := writeSet(r, "losses/full", numbered("full", 40, 1<<20))
	if err != nil {
		r.Fatalf("with s3-3 full: %v", err)
	}
	h := health(r)
	r.Record(runner.Measure{What: "the pool page, s3-3 full: " + h.String()})
	if s3, _ := h.Account("s3-3"); !s3.Full || h.Health != "attention" {
		r.Errorf("with s3-3 full the pool page does not say so: %s", h)
	}
	readCold(r, set, "losses/full", "read the files written while s3-3 was full", true)
}

// TestLossDriveCredentialsRevoked: Google revokes TritonDrive's access to
// a Drive account -- its user removed the app, say -- and answers
// invalid_grant, for good. The pool page says Google refuses it
// (ADR-0041); files go on being written to the others, and the data set
// reads, rebuilt from them. Refreshing the account does not end the
// refusal, and signing it in again as another Google account is refused
// and changes nothing. Signed in again as itself, the Google account
// TritonDrive suggests, it is healthy at once, the files written meanwhile
// read, and it takes new data again (ADR-0042). The administrators are told
// it refuses its sign-in, then "Fixed:", each measured (ADR-0050).
func TestLossDriveCredentialsRevoked(t *testing.T) {
	r, set := lossStart(t, "drive-2 revoked")
	const name = "drive-2"
	own, err := r.B.CloudAccount(r.Ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	other, err := r.B.CloudAccount(r.Ctx, "drive-1")
	if err != nil {
		r.Fatalf("drive-1: %v", err)
	}
	hook := alertHook(r)
	revoked := time.Now()
	if err := r.B.Revoke(r.Ctx, name, true); err != nil {
		r.Fatalf("revoking %s: %v", name, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			bench.SignInDriveAgain(context.Background(), name, "")
		}
	})
	written := refused(r, set, name)
	refusedAlert(r, hook, name, revoked, "Google refuses TritonDrive's access to it.")

	hint, err := r.B.SignInDriveAgain(r.Ctx, name, other.Email)
	if hint != own.Email {
		r.Errorf("signing %s in again, TritonDrive suggests the Google account %q, not its own, %s", name, hint, own.Email)
	}
	if err == nil || !strings.Contains(err.Error(), own.Email) {
		r.Errorf("signing %s in again as another Google account, %s: %v; want refused, naming %s", name, other.Email, err, own.Email)
	}
	stillRefused(r, name, "signed in again as another Google account")

	back := time.Now()
	if _, err := r.B.SignInDriveAgain(r.Ctx, name, ""); err != nil {
		r.Fatalf("signing %s in again: %v", name, err)
	}
	renewed(r, name, written)
	alerted(r, hook, "Fixed: Account "+name+" works again", back, name+" was signed in again", 2*time.Minute)
}

// TestLossS3CredentialsRevoked: an S3 account's key is replaced at the
// provider, the old one deleted: S3 answers InvalidAccessKeyId to it. As
// for Drive, TritonDrive works on without the account and says S3 refuses
// it, and refreshing the account does not end that. The new key mistyped
// is refused and changes nothing; the new key given, the account is
// healthy at once, the files written meanwhile read, and it takes new data
// again (ADR-0042). As for Drive, the administrators are told (ADR-0050).
func TestLossS3CredentialsRevoked(t *testing.T) {
	r, set := lossStart(t, "s3-1 revoked")
	const name = "s3-1"
	hook := alertHook(r)
	revoked := time.Now()
	key, err := r.B.NewS3Key(r.Ctx, name)
	if err != nil {
		r.Fatalf("a new key for %s: %v", name, err)
	}
	newKey := map[string]string{"access_key": key.AccessKey, "secret_key": key.SecretKey}
	t.Cleanup(func() {
		if t.Failed() {
			bench.ChangeCredentials(context.Background(), name, newKey)
		}
	})
	written := refused(r, set, name)
	refusedAlert(r, hook, name, revoked, "Its storage refuses TritonDrive's key.")

	mistyped := map[string]string{"access_key": key.AccessKey, "secret_key": key.SecretKey[1:] + "x"}
	if err := r.B.ChangeCredentials(r.Ctx, name, mistyped); err == nil {
		r.Errorf("%s's new key, mistyped, accepted", name)
	}
	stillRefused(r, name, "given the new key mistyped")

	back := time.Now()
	if err := r.B.ChangeCredentials(r.Ctx, name, newKey); err != nil {
		r.Fatalf("giving %s its new key: %v", name, err)
	}
	renewed(r, name, written)
	alerted(r, hook, "Fixed: Account "+name+" works again", back, name+" was given its new key", 2*time.Minute)
}

// TestLossOneDriveSignInRevoked: the owner of a OneDrive account removes
// TritonDrive's access at Microsoft, and its refresh tokens stop working
// for good, as Drive's do when Google revokes them. The pool page says
// Microsoft refuses it (ADR-0041); files go on being written to the others,
// and the data set reads. Refreshing the account does not end it. Signed
// in again as itself, the Microsoft account TritonDrive suggests, it is
// healthy at once, the files written meanwhile read, and it takes new data
// again (ADR-0042, ADR-0053). The administrators are told it refuses its
// sign-in, then "Fixed:", each measured (ADR-0050).
func TestLossOneDriveSignInRevoked(t *testing.T) {
	r, set := lossStart(t, "onedrive-1 revoked")
	const name = "onedrive-1"
	own, err := r.B.CloudAccount(r.Ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	hook := alertHook(r)
	revoked := time.Now()
	if err := r.B.Revoke(r.Ctx, name, true); err != nil {
		r.Fatalf("revoking %s: %v", name, err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			bench.SignInOneDriveAgain(context.Background(), name, "")
		}
	})
	written := refused(r, set, name)
	refusedAlert(r, hook, name, revoked, "Microsoft refuses TritonDrive's access to it.")

	back := time.Now()
	hint, err := r.B.SignInOneDriveAgain(r.Ctx, name, "")
	if err != nil {
		r.Fatalf("signing %s in again: %v", name, err)
	}
	if hint != own.Email {
		r.Errorf("signing %s in again, TritonDrive suggests the Microsoft account %q, not its own, %s", name, hint, own.Email)
	}
	renewed(r, name, written)
	alerted(r, hook, "Fixed: Account "+name+" works again", back, name+" was signed in again", 2*time.Minute)
}

// TestLossMicrosoftClientSecretExpired: the client secret of the Microsoft
// app TritonDrive signs OneDrive accounts in with expires -- two years at
// most after it was made -- and its administrator adds a new one in
// Microsoft Entra. Microsoft refuses the old one, so once a OneDrive
// account's access token runs out TritonDrive gets no other. The pool page
// says Microsoft refuses the app's secret, and the administrators are told
// to enter a new one in Settings; files go on being written to the others,
// and the data set reads. Refreshing the account does not end it. The new
// secret entered in Settings, the account is healthy at once, with no new
// sign-in; the files written meanwhile read, it takes new data again, and
// the administrators are told it works again (ADR-0053).
func TestLossMicrosoftClientSecretExpired(t *testing.T) {
	r, set := lossStart(t, "the Microsoft app's secret expired")
	const name = "onedrive-1"
	hook := alertHook(r)
	expired := time.Now()
	app, err := r.B.NewMicrosoftSecret(r.Ctx)
	if err != nil {
		r.Fatalf("a new secret for the Microsoft app: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			bench.SetMicrosoftApp(context.Background(), app)
		}
	})
	// The access token TritonDrive holds lasts a minute (losses.yaml).
	r.Measure("until the access token runs out", 0, 0, func() (runner.Ops, error) {
		select {
		case <-r.Ctx.Done():
			return nil, r.Ctx.Err()
		case <-time.After(70 * time.Second):
			return nil, nil
		}
	})
	written := refused(r, set, name)
	if a, _ := health(r).Account(name); a.Problem == nil || !strings.Contains(a.Problem.Message, "client secret") {
		r.Errorf("the pool page does not say Microsoft refuses the app's secret: %+v", a.Problem)
	}
	refusedAlert(r, hook, name, expired, "Microsoft refuses the app's client secret")

	back := time.Now()
	if err := r.B.SetMicrosoftApp(r.Ctx, app); err != nil {
		r.Fatalf("entering the new secret: %v", err)
	}
	renewed(r, name, written)
	alerted(r, hook, "Fixed: Account "+name+" works again", back, "the new secret was entered", 2*time.Minute)
}

// refused checks TritonDrive works on without an account the provider
// refuses the credentials of, and says so within a minute: the data set
// reads, files are written, to the others, and the pool page shows the
// account refused. Refreshing the account does not end it. It returns the
// files written.
func refused(r *runner.Run, set runner.Set, name string) runner.Set {
	r.T.Helper()
	readCold(r, set, lossFolder, "read every file, "+name+" revoked", true)
	written, err := writeSet(r, "losses/"+name+"-revoked", numbered("revoked", 20, 1<<20))
	if err != nil {
		r.Fatalf("writing with %s revoked: %v", name, err)
	}
	h := waitAccount(r, name, time.Minute, func(a runner.AccountHealth) bool {
		return !a.Healthy && a.Problem != nil && a.Problem.Kind == "refused"
	})
	r.Record(runner.Measure{What: "the pool page, " + name + " revoked: " + h.String()})
	if h.Health != "attention" {
		r.Errorf("with %s refusing its credentials the pool page says %q, not attention: %s", name, h.Health, h)
	}
	if err := r.B.RefreshAccount(r.Ctx, name); err != nil {
		r.Fatalf("refreshing %s: %v", name, err)
	}
	stillRefused(r, name, "refreshed")
	return written
}

// stillRefused checks the pool page still shows an account refused.
func stillRefused(r *runner.Run, name, when string) {
	r.T.Helper()
	h := health(r)
	if a, _ := h.Account(name); a.Healthy || a.Problem == nil || a.Problem.Kind != "refused" {
		r.Errorf("%s, %s is not shown refused: %s", when, name, h)
	}
}

// refusedAlert checks the administrators were told an account refuses its
// sign-in, and how soon after since (ADR-0050). how is what the alert says
// of the provider.
func refusedAlert(r *runner.Run, hook *runner.AlertHook, name string, since time.Time, how string) {
	r.T.Helper()
	a := alerted(r, hook, "Account "+name+" refuses its sign-in", since, name+" was revoked", 3*time.Minute)
	if a.Title != "" && (!a.Urgent || a.Subject != name || !strings.HasPrefix(a.Text, how) || a.Link != r.B.URL+"/#/accounts") {
		r.Errorf("the alert: %+v", a)
	}
}

// renewed checks an account given new credentials is healthy at once,
// then the pool; that the files written while it was refused read; and
// that it takes new data again.
func renewed(r *runner.Run, name string, written runner.Set) {
	r.T.Helper()
	h := health(r)
	r.Record(runner.Measure{What: "the pool page, " + name + " given new credentials: " + h.String()})
	if a, _ := h.Account(name); !a.Healthy || a.Problem != nil || a.Error != "" {
		r.Errorf("given new credentials, %s is not healthy at once: %s", name, h)
	}
	r.Measure("until healthy, "+name+" back", 0, 0, func() (runner.Ops, error) {
		_, _, err := r.B.WaitHealthy(r.Ctx, 20*time.Minute)
		return nil, err
	})
	readCold(r, written, "losses/"+name+"-revoked", "read the files written while "+name+" was revoked", true)
	before, err := r.B.CloudAccount(r.Ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	if _, err := writeSet(r, "losses/"+name+"-renewed", numbered("renewed", 20, 1<<20)); err != nil {
		r.Fatalf("writing with %s given new credentials: %v", name, err)
	}
	after, err := r.B.CloudAccount(r.Ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	took := after.Counters.BytesIn - before.Counters.BytesIn
	r.Record(runner.Measure{What: fmt.Sprintf("%s given new credentials took %d bytes of the files written after", name, took)})
	if took <= 0 {
		r.Errorf("given new credentials, %s took none of the files written after", name)
	}
}

// TestLossKilledMidUpload: TritonDrive's process is killed -- no shutdown --
// while three clients write: WebDAV and S3, each file acknowledged by a
// 2xx reply, and NFS 4.2, each file acknowledged once fsync returns. Once
// it is started again, every acknowledged file is there, right, and goes
// to the clouds. The SMB mount made before works again without mounting
// anew, and the lock an NFS 4.2 client held is still held: reclaimed, not
// released when the grace period ends.
func TestLossKilledMidUpload(t *testing.T) {
	r, set := lossStart(t, "tritond killed")
	ctx := r.Ctx
	nfs, smb := bench.NFSKernel(t, "4.2"), bench.SMBKernel(t)
	nfsDir, unmountNFS, err := nfs.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting NFS 4.2: %v", err)
	}
	defer unmountNFS()
	smbDir, unmountSMB, err := smb.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting SMB: %v", err)
	}
	defer unmountSMB()

	// The NFS 4.2 client takes a lock and holds it.
	lockFile := filepath.Join(nfsDir, "losses", "lock.txt")
	if err := os.WriteFile(lockFile, []byte("locked"), 0o644); err != nil {
		r.Fatalf("the lock's file: %v", err)
	}
	// flock holds the lock itself (-o: the command it runs does not inherit
	// it), in a process group of its own, so killing the group lets go.
	holder := exec.Command("flock", "-o", "-x", lockFile, "sleep", "3600")
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := holder.Start(); err != nil {
		r.Fatalf("taking the lock: %v", err)
	}
	var letGo sync.Once
	release := func() {
		letGo.Do(func() {
			syscall.Kill(-holder.Process.Pid, syscall.SIGKILL)
			holder.Wait()
		})
	}
	defer release()
	lockPath := path.Join(r.B.Creds.Folder, "losses", "lock.txt")
	held := func() bool {
		locks, err := r.B.Locks(ctx)
		if err != nil {
			r.Fatalf("the locks: %v", err)
		}
		for _, l := range locks {
			if l.Path == lockPath {
				return true
			}
		}
		return false
	}
	waitFor(r, "the NFS 4.2 lock", time.Minute, held)

	// Three writers, each until a write fails.
	files, err := runner.MakeSet(r.Dir("killed"), numbered("killed", 60, 512<<10))
	if err != nil {
		r.Fatalf("making the files: %v", err)
	}
	clients := map[string]runner.Client{"webdav": bench.WebDAVCurl(t), "s3": bench.S3Curl(t)}
	var acked sync.Map // remote path: the file
	var total atomic.Int64
	var wg sync.WaitGroup
	write := func(name string, put func(f runner.File) error) {
		defer wg.Done()
		for _, f := range files.Files {
			if put(f) != nil {
				return
			}
			acked.Store(name+"/"+f.Name, f)
			total.Add(1)
		}
	}
	for name, c := range clients {
		wg.Add(1)
		go write(name, func(f runner.File) error {
			_, err := c.Put(ctx, runner.Job{Local: files.Dir, Remote: "losses/killed/" + name, Names: []string{f.Name}})
			return err
		})
	}
	nfsTarget := filepath.Join(nfsDir, "losses", "killed", "nfs")
	if err := os.MkdirAll(nfsTarget, 0o755); err != nil {
		r.Fatalf("NFS's folder: %v", err)
	}
	wg.Add(1)
	go write("nfs", func(f runner.File) error {
		data, err := os.ReadFile(filepath.Join(files.Dir, f.Name))
		if err != nil {
			return err
		}
		out, err := os.Create(filepath.Join(nfsTarget, f.Name))
		if err != nil {
			return err
		}
		_, err = out.Write(data)
		if err == nil {
			err = out.Sync()
		}
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	})
	waitFor(r, "files acknowledged before the kill", 5*time.Minute, func() bool { return total.Load() >= 30 })
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	wg.Wait()

	// Every acknowledged file is there, right.
	var byFolder = map[string]*runner.Set{}
	acked.Range(func(k, v any) bool {
		folder, _ := path.Split(k.(string))
		s := byFolder[folder]
		if s == nil {
			s = &runner.Set{}
			byFolder[folder] = s
		}
		s.Files = append(s.Files, v.(runner.File))
		return true
	})
	r.Record(runner.Measure{What: fmt.Sprintf("files acknowledged: %d", total.Load())})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("after the restart: %v", err)
	}
	for folder, s := range byFolder {
		readCold(r, *s, path.Join("losses/killed", folder), "read the acknowledged files written over "+strings.TrimSuffix(folder, "/"), true)
	}

	// The SMB mount works again; the NFS lock is still held after the grace
	// period, then released when its holder lets go.
	waitFor(r, "the SMB mount after the restart", 3*time.Minute, func() bool {
		data, err := os.ReadFile(filepath.Join(smbDir, filepath.FromSlash(lossFolder), set.Files[0].Name))
		return err == nil && set.Files[0].Check(data) == nil
	})
	time.Sleep(2 * time.Minute) // past the grace period
	if !held() {
		r.Errorf("the NFS 4.2 lock is gone after the restart's grace period: the client did not reclaim it, or it was released")
	}
	release()
	waitFor(r, "the lock released by its holder", 2*time.Minute, func() bool { return !held() })
}

// waitFor waits until ok, failing the scenario after within.
func waitFor(r *runner.Run, what string, within time.Duration, ok func() bool) {
	r.T.Helper()
	deadline := time.Now().Add(within)
	for !ok() {
		if time.Now().After(deadline) {
			r.Fatalf("%s: not after %s", what, within)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestLossBeyondTolerance: two accounts lose the shards of files written in
// one window -- more than the parity profile can rebuild for a block with a
// shard on each. Read over every protocol, every file is right or fails
// with an error, never wrong, each protocol failing the same files; and the
// pool page says blocks are lost, not being repaired, and lists exactly the
// files that failed (ADR-0040). The administrators are told files can't be
// read, measured from the damage (ADR-0050). The files stay lost: it runs
// last.
func TestLossBeyondTolerance(t *testing.T) {
	r, _ := lossStart(t, "s3-1 and drive-2 lose the same window")
	hook := alertHook(r)
	since := time.Now().Add(-time.Second)
	set, err := writeSet(r, "losses/beyond", func() map[string]int64 {
		m := numbered("block", 60, 2<<20)
		for name, size := range numbered("small", 30, 20<<10) {
			m[name] = size
		}
		return m
	}())
	if err != nil {
		r.Fatalf("writing: %v", err)
	}
	until := time.Now().Add(time.Second)
	sel := runner.Selection{Prefix: shards(r), Since: since, Until: until}
	damage(r, "s3-1", runner.FaultDelete, sel)
	damage(r, "drive-2", runner.FaultDelete, sel)
	damaged := time.Now()

	web := readCold(r, set, "losses/beyond", "read every file, two accounts' shards gone", false)
	if len(web.Failed) == 0 {
		r.Fatalf("no file failed: %s; the damage was meant to lose blocks", web)
	}
	r.Measure("light scrub and repair what can be", 0, 0, func() (runner.Ops, error) {
		if err := r.B.Scrub(r.Ctx, false, 15*time.Minute); err != nil {
			return nil, err
		}
		for start := time.Now(); time.Since(start) < 15*time.Minute; time.Sleep(time.Second) {
			if h, err := r.B.Health(r.Ctx); err != nil || h.RepairQueue == 0 {
				return nil, err
			}
		}
		return nil, fmt.Errorf("repairs still queued after 15 minutes: %s", health(r))
	})
	h := health(r)
	r.Record(runner.Measure{What: "the pool page: " + h.String()})
	if h.Health != "lost" || h.LostBlocks == 0 {
		r.Errorf("with blocks lost for good the pool page says %q, not lost: %s", h.Health, h)
	}
	if a := alerted(r, hook, "Some files can't be read", damaged, "the shards were deleted", 3*time.Minute); a.Title != "" &&
		(!a.Urgent || a.Pool == "" || a.Link != r.B.URL+"/#/pool") {
		r.Errorf("the alert: %+v", a)
	}
	// The pool page lists exactly the files that failed (ADR-0040).
	lost, err := r.B.LostFiles(r.Ctx)
	if err != nil {
		r.Fatalf("the lost files: %v", err)
	}
	var listed, failed []string
	for _, f := range lost {
		listed = append(listed, f.Volume+":"+f.Path)
	}
	for _, name := range web.FailedNames() {
		failed = append(failed, bench.Creds.Volume+":"+path.Join(bench.Creds.Folder, "losses/beyond", name))
	}
	slices.Sort(listed)
	r.Record(runner.Measure{What: fmt.Sprintf("the pool page lists %d lost files", len(listed))})
	if !slices.Equal(listed, failed) {
		r.Errorf("the pool page lists the lost files\n%s\nwhere these failed\n%s", strings.Join(listed, "\n"), strings.Join(failed, "\n"))
	}
	for _, c := range []runner.Client{bench.SMBKernel(t), bench.NFSKernel(t, "4.2"), bench.NFSKernel(t, "3"),
		bench.WebDAVCurl(t), bench.SFTP(t), bench.S3Curl(t), bench.WebApp()} {
		o, err := r.B.ReadEachWith(r.Ctx, c, set, "losses/beyond")
		if err != nil {
			r.Errorf("%s: %v", c.Label(), err)
			continue
		}
		r.Record(runner.Measure{What: c.Label() + ": " + o.String()})
		if len(o.Wrong) > 0 {
			r.Errorf("%s read files WRONG, with no error: %s", c.Label(), o)
		}
		if !runner.Same(o, web) {
			r.Errorf("%s failed other files than the web app: %s against %s", c.Label(), o, web)
		}
	}
}
