package scenarios

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The recovery suite (run.sh recovery, topologies/recovery.yaml; PLAN.md,
// phase 4): a machine lost, and a new one set up from the recovery key and
// the clouds, as the operations guide has it.

// TestRecoveryOneDriveTokenRotatedThroughARestart: Microsoft gives a new
// refresh token each time TritonDrive renews its access to a OneDrive
// account, and each one lapses in time -- 90 days on; here, at once, those
// from before the scenario. TritonDrive keeps the newest (ADR-0053): killed
// and started again once the older ones have lapsed, it still reaches the
// account, and never offers Microsoft a lapsed one. The pool is healthy,
// every file reads, and the account takes new data. It runs first, before
// the security level is changed or the machine lost.
func TestRecoveryOneDriveTokenRotatedThroughARestart(t *testing.T) {
	r := bench.Start(t, "recovery", "a OneDrive token replaced", "a restart")
	ctx := r.Ctx
	const name = "onedrive-1"
	since := time.Now()
	var sets []runner.Set
	// Access tokens last a minute (recovery.yaml): files are written until
	// TritonDrive has renewed its access, and Microsoft replaced the
	// refresh token.
	r.Measure("write until Microsoft replaces the refresh token", 0, 0, func() (runner.Ops, error) {
		deadline := time.Now().Add(5 * time.Minute)
		for i := 0; ; i++ {
			set, err := writeSet(r, fmt.Sprintf("recovery/rotated-%d", i), numbered("rotated", 2, 1<<20))
			if err != nil {
				return nil, err
			}
			sets = append(sets, set)
			c, err := r.B.CloudAccount(ctx, name)
			if err != nil {
				return nil, err
			}
			if c.RefreshIssued.After(since) {
				return nil, nil
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("after 5 minutes Microsoft has given %s no new refresh token (the newest is from %s)", name, c.RefreshIssued.Format(time.RFC3339))
			}
			time.Sleep(10 * time.Second)
		}
	})
	time.Sleep(5 * time.Second) // TritonDrive saves the new token in the background
	if err := r.B.LapseRefreshTokens(ctx, name, since); err != nil {
		r.Fatalf("lapsing %s's refresh tokens from before %s: %v", name, since.Format(time.RFC3339), err)
	}
	before, err := r.B.CloudAccount(ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	r.Measure("kill TritonDrive and start it again, the older refresh tokens lapsed", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	after, err := writeSet(r, "recovery/rotated-after", numbered("after", 20, 1<<20))
	if err != nil {
		r.Fatalf("writing after the restart: %v", err)
	}
	h := waitAccount(r, name, 2*time.Minute, func(a runner.AccountHealth) bool { return a.Healthy && a.Problem == nil })
	r.Record(runner.Measure{What: "the pool page after the restart: " + h.String()})
	c, err := r.B.CloudAccount(ctx, name)
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	if lapsed := c.Counters.Faults["lapsed"] - before.Counters.Faults["lapsed"]; lapsed > 0 {
		r.Errorf("after the restart TritonDrive offered Microsoft a lapsed refresh token %d times", lapsed)
	}
	if took := c.Counters.BytesIn - before.Counters.BytesIn; took <= 0 {
		r.Errorf("after the restart %s took none of the files written", name)
	}
	if !c.RefreshIssued.After(before.RefreshIssued) {
		r.Errorf("after the restart TritonDrive did not renew its access to %s", name)
	}
	for i, set := range sets {
		readCold(r, set, fmt.Sprintf("recovery/rotated-%d", i), fmt.Sprintf("read the files written before the restart (%d)", i), true)
	}
	readCold(r, after, "recovery/rotated-after", "read the files written after the restart", true)
}

// TestRecoveryPrivateVolumeAfterARestart: a private volume (ADR-0045) with a
// share the bench user may write, from NFS clients too. Files are written
// to it through the web app, then TritonDrive is killed and started again.
// The volume is locked: the web app, SMB and NFS are refused its files. The
// share user signs in over WebDAV, which opens it, and reads every file;
// then SMB and NFS read every file too. Locked again from the web app, NFS
// is refused; the administrator's password opens it, and NFS reads every
// file. It runs before TestRecoveryFromTheClouds, which loses the machine.
func TestRecoveryPrivateVolumeAfterARestart(t *testing.T) {
	r := bench.Start(t, "recovery", "private volume", "a restart")
	ctx := r.Ctx
	p, err := r.B.PrivateVolume(ctx, "private", profile)
	if err != nil {
		r.Fatalf("the private volume: %v", err)
	}
	set, err := runner.MakeSet(r.Dir("private"), numbered("private", 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the private volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	locked := func(want bool, when string) {
		r.T.Helper()
		got, err := r.B.VolumeLocked(ctx, "private")
		if err != nil || got != want {
			r.Errorf("%s the volume is locked: %v, %v; want %v", when, got, err, want)
		}
	}
	// refused: a client is refused every file of the locked volume, when it
	// mounts the share or as it reads.
	refused := func(c runner.Client) {
		r.T.Helper()
		o, err := p.ReadEachWith(ctx, c, set, "data")
		why := ""
		switch {
		case err != nil:
			why = err.Error()
		case len(o.Failed) > 0:
			why = o.Failed[set.Files[0].Name]
		}
		r.Record(runner.Measure{What: fmt.Sprintf("%s, locked: %s; %s", c.Label(), o, r.B.Redact(why))})
		if len(o.Right) > 0 || len(o.Wrong) > 0 || why == "" {
			r.Errorf("%s with the volume locked: %s, %v; want every file refused", c.Label(), o, err)
		}
	}
	// reads: a client reads every file right.
	reads := func(c runner.Client, what string) {
		r.T.Helper()
		var o runner.Outcome
		r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
			var err error
			o, err = p.ReadEachWith(ctx, c, set, "data")
			return nil, err
		})
		if len(o.Right) != len(set.Files) {
			r.Errorf("%s: %s", what, o)
		}
	}

	locked(true, "after the restart")
	_, err = p.Download(ctx, "/files/data/"+set.Files[0].Name)
	r.Record(runner.Measure{What: fmt.Sprintf("web app, locked: %v", err)})
	if err == nil || !strings.HasPrefix(err.Error(), "403") || !strings.Contains(err.Error(), "volume_locked") {
		r.Errorf("the web app with the volume locked: %v; want 403, volume_locked", err)
	}
	for _, c := range []runner.Client{p.SMBKernel(t), p.NFSKernel(t, "4.2"), p.NFSKernel(t, "3")} {
		refused(c)
	}
	locked(true, "after the clients were refused")

	reads(p.WebDAVCurl(t), "the share user signs in over WebDAV and reads every file")
	locked(false, "after the share user's sign-in")
	for _, c := range []runner.Client{p.SMBKernel(t), p.NFSKernel(t, "4.2"), p.NFSKernel(t, "3")} {
		reads(c, c.Label()+" reads every file, the volume open")
	}

	if err := r.B.LockVolume(ctx, "private"); err != nil {
		r.Fatalf("locking the volume: %v", err)
	}
	locked(true, "after locking it")
	refused(p.NFSKernel(t, "4.2"))
	if err := r.B.OpenVolume(ctx, "private"); err != nil {
		r.Fatalf("opening the volume with the administrator's password: %v", err)
	}
	locked(false, "after the administrator opened it")
	reads(p.NFSKernel(t, "4.2"), "NFS 4.2 reads every file, opened by the administrator")
}

// TestRecoverySyncedSmallWritesSurviveAKill: four writers, as a database's,
// write 4 KiB at random places in one file over NFS 3, each write synced,
// on a volume with faster saves (ADR-0067). TritonDrive keeps such writes
// in its write log and merges them into the file's blocks a second later
// (ADR-0054). It is killed straight after the last write, before that
// merge, and started again. It takes the writes back from its log: fio
// reads back every write it was told was stable, over NFS 3 at once and
// over NFS 4.2 once they are merged. It runs before the machine is lost.
func TestRecoverySyncedSmallWritesSurviveAKill(t *testing.T) {
	r := bench.Start(t, "recovery", "synced small writes", "a kill")
	if err := r.B.FastSaves(r.Ctx, r.B.Creds.Volume, true); err != nil {
		r.Fatalf("turning on faster saves: %v", err)
	}
	t.Cleanup(func() {
		if err := bench.FastSaves(context.Background(), bench.Creds.Volume, false); err != nil {
			t.Errorf("turning faster saves off again: %v", err)
		}
	})
	syncedWritesThroughAKill(r, "synced", bench.Size(2<<20), true)
}

// TestRecoverySyncedWritesWaitForTheClouds: the same on a volume as made,
// without faster saves: each synced write returns once it is in the
// accounts (ADR-0067), so nothing is left in the write log for TritonDrive
// to take back, and every write is there after the kill. Each write stores
// its block of the file again, so there are fewer of them.
func TestRecoverySyncedWritesWaitForTheClouds(t *testing.T) {
	r := bench.Start(t, "recovery", "synced small writes, no faster saves", "a kill")
	syncedWritesThroughAKill(r, "synced-clouds", bench.Size(128<<10), false)
}

// syncedWritesThroughAKill is the synced small writes scenarios' work, in
// recovery/<folder>: each of the four writers writes that many bytes. With
// logged, the kill must find writes in the write log; without, none.
func syncedWritesThroughAKill(r *runner.Run, folder string, writes int64, logged bool) {
	t, ctx := r.T, r.Ctx
	t.Helper()
	// fio's verify_only reads back each job's writes, in the same random
	// order, and checks the header fio wrote in each: its place and a hash.
	const jobs, region = 4, 16 << 20
	job := filepath.Join(r.Dir("fio"), "synced.fio")
	// fio runs the job file on a client's mount; jobOn writes it for one.
	jobOn := func(dir string) {
		r.T.Helper()
		work := filepath.Join(dir, "recovery", folder)
		if err := os.MkdirAll(work, 0o755); err != nil {
			r.Fatalf("%v", err)
		}
		text := fmt.Sprintf(syncedJob, work, region, region, jobs, writes)
		if err := os.WriteFile(job, []byte(text), 0o644); err != nil {
			r.Fatalf("%v", err)
		}
	}
	// fio runs the job; check says whether it reads back what it wrote
	// rather than write.
	fio := func(check bool, args ...string) error {
		env := []string{"FIO_DO_VERIFY=0"}
		if check {
			env, args = []string{"FIO_DO_VERIFY=1"}, append(args, "--verify_only")
		}
		_, err := r.B.Run(ctx, env, "fio", append(args, job)...)
		return err
	}
	n, size := int(jobs*writes/(4<<10)), int64(jobs*writes)

	nfs3 := bench.NFSKernel(t, "3")
	dir, unmount, err := nfs3.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting over NFS 3: %v", err)
	}
	defer unmount()
	jobOn(dir)
	// sized checks the file is whole, as the mount and TritonDrive itself
	// (through the web app) see it.
	sized := func(when string) {
		r.T.Helper()
		fi, err := os.Stat(filepath.Join(dir, "recovery", folder, "synced.data"))
		var mounted int64
		if err == nil {
			mounted = fi.Size()
		}
		got, derr := r.B.Download(ctx, r.B.Creds.Folder+"/recovery/"+folder+"/synced.data")
		r.Record(runner.Measure{What: fmt.Sprintf("%s: %d bytes over NFS 3 (%v), %d through the web app (%v)", when, mounted, err, len(got), derr)})
		if err != nil || derr != nil || mounted != jobs*region || len(got) != jobs*region {
			r.Errorf("%s: the file is %d bytes over NFS 3 (%v) and %d through the web app (%v); want %d", when, mounted, err, len(got), derr, jobs*region)
		}
	}
	r.Measure("lay out a 64 MiB file over NFS 3", 1, jobs*region, func() (runner.Ops, error) {
		return nil, fio(false, "--create_only=1")
	})
	sized("laid out")
	r.Measure("four writers write 4 KiB at random places, each synced", n, size, func() (runner.Ops, error) {
		return nil, fio(false)
	})
	// The kill comes straight after the last write: a file's logged writes
	// are merged once it has been quiet a second, and the scenario needs
	// them still in the log.
	r.Measure("kill TritonDrive at once and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	sized("after the restart")
	took, err := r.B.Metric(ctx, "write_log_recovered_bytes")
	dropped, _ := r.B.Metric(ctx, "write_log_dropped_records")
	r.Record(runner.Measure{What: fmt.Sprintf("taken back from the write log at the start: %.0f bytes, %.0f records dropped", took, dropped)})
	switch {
	case err != nil:
		r.Errorf("the write log's figures: %v", err)
	case !logged && took != 0:
		r.Errorf("%.0f bytes taken back from the write log on a volume without faster saves: its saves returned before they were in the accounts", took)
	case logged && took <= 0:
		r.Errorf("nothing taken back from the write log: the writes were merged before the kill, so the scenario proves nothing")
	case dropped != 0:
		r.Errorf("%.0f records of the write log dropped at the start; want none", dropped)
	}
	r.Measure("NFS 3 reads back every write and checks it", n, size, func() (runner.Ops, error) {
		return nil, fio(true)
	})

	if err := pendingMerged(r); err != nil {
		r.Errorf("%v", err)
	}
	nfs4 := bench.NFSKernel(t, "4.2")
	dir4, unmount4, err := nfs4.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting over NFS 4.2: %v", err)
	}
	defer unmount4()
	jobOn(dir4)
	r.Measure("merged: NFS 4.2 reads back every write and checks it", n, size, func() (runner.Ops, error) {
		return nil, fio(true)
	})
}

// syncedJob is syncedWritesThroughAKill's fio job: jobs
// writers, each in its own part of one file, writing 4 KiB at random
// places, every write stable (O_SYNC) before the next, and each place
// written once. fio checks what it wrote only in the run FIO_DO_VERIFY=1
// says to: the writing run ends with the last write. overwrite=1 makes
// fio lay the file out whole; without it, a writing job deletes a file
// smaller than it needs and starts an empty one -- in the checking run
// too, which then finds nothing. verify_state_save=0 keeps fio from
// leaving its state files in the scenarios folder: the check goes over
// every write anyway.
const syncedJob = `[global]
directory=%s
filename=synced.data
size=%d
offset_increment=%d
numjobs=%d
io_size=%d
overwrite=1
direct=1
ioengine=psync
sync=1
bs=4k
randrepeat=1
verify=crc32c
verify_fatal=1
verify_state_save=0
do_verify=${FIO_DO_VERIFY}

[synced]
rw=randwrite
`

// pendingMerged waits until the write log has merged everything it holds.
func pendingMerged(r *runner.Run) error {
	r.T.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		left, err := r.B.Metric(r.Ctx, "write_log_pending_bytes")
		if err == nil && left == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the write log still holds %.0f bytes not merged after 2 minutes: %v", left, err)
		}
		select {
		case <-r.Ctx.Done():
			return r.Ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// The bench's client can't wait for Linux to reconnect a disk by itself:
// Linux makes the first connection in the client container's network,
// but its reconnects from a kernel thread in its own, which doesn't
// reach the bench network (Docker Desktop's kernel, 6.6: "failed to
// connect socket: -110" until it gives up). So the disk scenarios connect
// again themselves, as nvme connect does on a machine. That TritonDrive
// tells a machine to try again while a disk's volume is locked is
// nvme.TestLockedVolume's.

// TestRecoveryDiskFlushedWritesSurviveAKill: a machine writes 64 MiB to a
// disk, across two of its pieces, and flushes it, as a database commits
// (ADR-0056). TritonDrive is killed at once and started again. The
// machine connects again and reads back every byte. It runs before the
// machine is lost.
func TestRecoveryDiskFlushedWritesSurviveAKill(t *testing.T) {
	r := bench.Start(t, "recovery", "disk flushed writes", "a kill")
	ctx := r.Ctx
	d := disk(t, r.B, "flushed", 1<<30)
	if _, err := d.Connect(ctx); err != nil {
		r.Fatalf("connecting: %v", err)
	}
	data := make([]byte, 64<<20)
	rand.Read(data)
	const at = 32 << 20 // across the end of the first piece, of about 64 MiB
	r.Measure("write 64 MiB and flush it", 1, int64(len(data)), func() (runner.Ops, error) {
		return nil, d.WriteAt(ctx, data, at)
	})
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	r.Measure("connect again", 0, 0, func() (runner.Ops, error) {
		if err := d.Disconnect(ctx); err != nil {
			return nil, err
		}
		_, err := d.Connect(ctx)
		return nil, err
	})
	var back []byte
	r.Measure("read it back", 1, int64(len(data)), func() (runner.Ops, error) {
		var err error
		back, err = d.ReadAt(ctx, at, int64(len(data)))
		return nil, err
	})
	if !bytes.Equal(back, data) {
		r.Errorf("read back %d bytes, not the %d written", len(back), len(data))
	}
}

// TestRecoveryDiskOnALockedVolume: a disk in a private volume, in use, 8
// MiB written and flushed. Locking the volume lets go of the disk, after
// writing what it holds (ADR-0056). While it is locked, the machine can't
// connect again: TritonDrive tells it to wait. Once the volume is opened,
// it connects and reads back every byte as written.
func TestRecoveryDiskOnALockedVolume(t *testing.T) {
	r := bench.Start(t, "recovery", "disk", "a locked volume")
	ctx := r.Ctx
	r.B.NeedNVMe(t)
	p, err := r.B.PrivateVolume(ctx, "vault", profile)
	if err != nil {
		r.Fatalf("the private volume: %v", err)
	}
	t.Cleanup(func() {
		if err := r.B.DropVolume(context.Background(), "vault"); err != nil {
			t.Logf("deleting the private volume: %s", r.B.Redact(err.Error()))
		}
	})
	d := disk(t, p, "locked", 1<<30)
	if _, err := d.Connect(ctx); err != nil {
		r.Fatalf("connecting: %v", err)
	}
	data := make([]byte, 8<<20)
	rand.Read(data)
	r.Measure("write 8 MiB and flush it", 1, int64(len(data)), func() (runner.Ops, error) {
		return nil, d.WriteAt(ctx, data, 0)
	})
	r.Measure("lock the volume", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.LockVolume(ctx, "vault")
	})
	if _, err := d.WaitUser(ctx, false, 10*time.Second); err != nil {
		r.Errorf("after the lock: %v", err)
	}
	if err := d.Disconnect(ctx); err != nil {
		r.Fatalf("disconnecting: %v", err)
	}
	_, err = d.Connect(ctx)
	if err == nil {
		r.Fatalf("connected while the volume is locked")
	}
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	r.Record(runner.Measure{What: "connecting while the volume is locked is refused: " + lines[len(lines)-1]})

	if err := r.B.OpenVolume(ctx, "vault"); err != nil {
		r.Fatalf("opening the volume: %v", err)
	}
	var back []byte
	r.Measure("connect once the volume is open, and read it back", 1, int64(len(data)), func() (runner.Ops, error) {
		if _, err := d.Connect(ctx); err != nil {
			return nil, err
		}
		var err error
		back, err = d.ReadAt(ctx, 0, int64(len(data)))
		return nil, err
	})
	if !bytes.Equal(back, data) {
		r.Errorf("read back %d bytes, not the %d written", len(back), len(data))
	}
}

// TestRecoveryVolumeMadePrivateAfterARestart: a volume with files in it is
// made private (ADR-0052), and its files read on. TritonDrive is killed and
// started again: the volume is locked, and the web app and SMB are refused
// its files. The share user signs in over WebDAV, which opens it, and
// reads every file; then SMB reads every file too. It runs before
// TestRecoveryFromTheClouds, which loses the machine.
func TestRecoveryVolumeMadePrivateAfterARestart(t *testing.T) {
	r := bench.Start(t, "recovery", "volume made private", "a restart")
	ctx := r.Ctx
	const name = "made-private"
	p, err := r.B.Volume(ctx, name, profile)
	if err != nil {
		r.Fatalf("the volume: %v", err)
	}
	t.Cleanup(func() { r.B.DropVolume(context.Background(), name) })
	set, err := runner.MakeSet(r.Dir(name), numbered(name, 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}
	r.Measure("make it private", 0, 0, func() (runner.Ops, error) {
		s, err := r.B.MakePrivate(ctx, name)
		if err == nil && (!s.Private || s.Locked) {
			err = fmt.Errorf("made private, the volume is %+v; want private and open", s)
		}
		return nil, err
	})
	// reads: a client reads every file right.
	reads := func(c runner.Client, what string) {
		r.T.Helper()
		var o runner.Outcome
		r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
			var err error
			o, err = p.ReadEachWith(ctx, c, set, "data")
			return nil, err
		})
		if len(o.Right) != len(set.Files) {
			r.Errorf("%s: %s", what, o)
		}
	}
	reads(p.WebApp(), "the web app reads every file, the volume made private")

	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	if locked, err := r.B.VolumeLocked(ctx, name); err != nil || !locked {
		r.Errorf("after the restart the volume is locked: %v, %v; want true", locked, err)
	}
	_, err = p.Download(ctx, "/files/data/"+set.Files[0].Name)
	r.Record(runner.Measure{What: fmt.Sprintf("web app, locked: %v", err)})
	if err == nil || !strings.HasPrefix(err.Error(), "403") || !strings.Contains(err.Error(), "volume_locked") {
		r.Errorf("the web app with the volume locked: %v; want 403, volume_locked", err)
	}
	smb := p.SMBKernel(t)
	o, err := p.ReadEachWith(ctx, smb, set, "data")
	r.Record(runner.Measure{What: fmt.Sprintf("%s, locked: %s; %v", smb.Label(), o, err)})
	if len(o.Right) > 0 || len(o.Wrong) > 0 || err == nil && len(o.Failed) == 0 {
		r.Errorf("%s with the volume locked: %s, %v; want every file refused", smb.Label(), o, err)
	}

	reads(p.WebDAVCurl(t), "the share user signs in over WebDAV and reads every file")
	if locked, err := r.B.VolumeLocked(ctx, name); err != nil || locked {
		r.Errorf("after the share user's sign-in the volume is locked: %v, %v; want false", locked, err)
	}
	reads(smb, smb.Label()+" reads every file, the volume open")
}

// TestRecoveryServiceAccountAfterARestart: a private volume whose share's
// NFS clients act as a service account and wait while the volume is locked
// (ADR-0046), as a Kubernetes cluster's would. Files are written through
// the web app, and NFS 4.2 and NFS 3 clients mount the share, as running
// pods have; then TritonDrive is killed and started again: the volume is
// locked. Both read through their mounts, and another NFS 4.2 client
// mounts the share and reads it, as a pod starting would; half a minute
// later all three are still waiting, not failed, and the volume is still
// locked. (A new NFS 3 mount is recorded: Linux does not wait at an NFS 3
// mount.) The service account's token opens the volume, with nobody
// signing in, and the waiting clients go on to read every file right.
func TestRecoveryServiceAccountAfterARestart(t *testing.T) {
	r := bench.Start(t, "recovery", "service account", "a restart")
	ctx := r.Ctx
	p, err := r.B.ServiceVolume(ctx, "unattended", profile, "bench-k8s")
	if err != nil {
		r.Fatalf("the service account's volume: %v", err)
	}
	set, err := runner.MakeSet(r.Dir("unattended"), numbered("unattended", 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the private volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}
	v3 := p.NFSKernelAs(t, "3", "before")
	v3dir, v3unmount, err := v3.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting over NFS 3 before the restart: %v", err)
	}
	v4 := p.NFSKernelAs(t, "4.2", "before")
	v4dir, v4unmount, err := v4.Mount(ctx)
	if err != nil {
		r.Fatalf("mounting over NFS 4.2 before the restart: %v", err)
	}
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	locked := func(want bool, when string) {
		r.T.Helper()
		got, err := r.B.VolumeLocked(ctx, "unattended")
		if err != nil || got != want {
			r.Errorf("%s the volume is locked: %v, %v; want %v", when, got, err, want)
		}
	}
	locked(true, "after the restart")

	type result struct {
		label string
		o     runner.Outcome
		err   error
		at    time.Time
	}
	done := make(chan result, 3)
	go func() {
		o := runner.ReadEachIn(v4dir, set, "data")
		done <- result{v4.Label() + ", mounted before the restart", o, nil, time.Now()}
	}()
	go func() {
		c := p.NFSKernel(t, "4.2")
		o, err := p.ReadEachWith(ctx, c, set, "data")
		done <- result{c.Label() + ", mounting while locked", o, err, time.Now()}
	}()
	go func() {
		o := runner.ReadEachIn(v3dir, set, "data")
		done <- result{v3.Label() + ", mounted before the restart", o, nil, time.Now()}
	}()
	waited := 30 * time.Second
	select {
	case res := <-done:
		r.Errorf("%s finished while the volume was locked: %s, %v; want it to wait", res.label, res.o, res.err)
		done <- res // counted below
	case <-time.After(waited):
		r.Record(runner.Measure{What: fmt.Sprintf("NFS 4.2 and NFS 3 reading, NFS 4.2 mounting, the volume locked: all still waiting after %s", waited)})
	}
	locked(true, "while the clients wait")
	func() {
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		c := p.NFSKernel(t, "3")
		_, unmount, err := c.Mount(mctx)
		if err == nil {
			unmount()
		}
		r.Record(runner.Measure{What: fmt.Sprintf("a new NFS 3 mount, the volume locked: %v", p.Redact(fmt.Sprint(err)))})
	}()

	opened := time.Now()
	var shares []runner.ServiceShare
	r.Measure("the service account's token opens the volume", 0, 0, func() (runner.Ops, error) {
		var err error
		shares, err = p.ServiceOpen(ctx)
		return nil, err
	})
	if len(shares) != 1 || shares[0].Share != "unattended" || shares[0].Locked {
		r.Errorf("the service account's shares after opening: %+v", shares)
	}
	locked(false, "after the token opened it")
	for range 3 {
		select {
		case res := <-done:
			why := ""
			if res.err != nil {
				why = "; " + p.Redact(res.err.Error())
			}
			r.Record(runner.Measure{What: fmt.Sprintf("%s, waiting since before the volume opened: %s, done %.1f s after it opened%s",
				res.label, res.o, res.at.Sub(opened).Seconds(), why)})
			if res.err != nil || len(res.o.Right) != len(set.Files) {
				r.Errorf("%s, waiting since before the volume opened: %s, %v", res.label, res.o, res.err)
			}
		case <-time.After(3 * time.Minute):
			r.Errorf("a waiting NFS client had not finished 3 minutes after the volume opened")
			return
		}
	}
	for _, unmount := range []func() error{v4unmount, v3unmount} {
		if err := unmount(); err != nil {
			r.Errorf("unmounting: %v", err)
		}
	}
}

// TestRecoveryTangAfterARestart: a private volume a Tang server opens
// (ADR-0048) -- the bench's tang service, which the administrator adds
// after comparing its thumbprint with tang-show-keys on it. Files are
// written through the web app, then TritonDrive is killed and started
// again: the server's answer opens the volume with nobody signing in,
// measured from the restart, and NFS reads every file. With the Tang
// server stopped, a restart leaves the volume locked a minute and a half
// on, and Settings says the server does not answer; started again, the
// server opens it at TritonDrive's next asking. The server's keys rotated
// with tangd-rotate-keys, TritonDrive trusts the new ones at its next
// asking, signed by the old; with the old ones deleted, a restart still
// opens the volume.
func TestRecoveryTangAfterARestart(t *testing.T) {
	r := bench.Start(t, "recovery", "Tang", "a restart")
	ctx := r.Ctx
	p, err := r.B.PrivateVolume(ctx, "bound", profile)
	if err != nil {
		r.Fatalf("the private volume: %v", err)
	}
	set, err := runner.MakeSet(r.Dir("bound"), numbered("bound", 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the private volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	ts, err := r.B.AddTang(ctx)
	if err != nil {
		r.Fatalf("adding the Tang server: %v", err)
	}
	r.Record(runner.Measure{What: fmt.Sprintf("Tang server %s added, its signing key %s as tang-show-keys prints it", ts.URL, ts.Thumbprints)})
	if err := r.B.OpenThroughTang(ctx, "bound", ts.ID); err != nil {
		r.Fatalf("choosing the Tang server for the volume: %v", err)
	}
	server := func() runner.TangServer {
		r.T.Helper()
		list, err := r.B.TangServers(ctx)
		if err != nil || len(list) != 1 {
			r.Fatalf("the Tang servers: %+v, %v", list, err)
		}
		return list[0]
	}
	if got := server(); len(got.Volumes) != 1 || !got.Volumes[0].Bound {
		r.Fatalf("the Tang server after choosing it: %+v", got)
	}
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}

	locked := func(want bool, when string) {
		r.T.Helper()
		got, err := r.B.VolumeLocked(ctx, "bound")
		if err != nil || got != want {
			r.Errorf("%s the volume is locked: %v, %v; want %v", when, got, err, want)
		}
	}
	// opens waits for the volume to open, and records how long after since.
	opens := func(since time.Time, what string) {
		r.T.Helper()
		for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(time.Second) {
			if l, err := r.B.VolumeLocked(ctx, "bound"); err == nil && !l {
				r.Record(runner.Measure{What: fmt.Sprintf("%s: opened through Tang %.1f s after it, nobody signing in", what, time.Since(since).Seconds())})
				return
			}
		}
		r.Errorf("%s: the volume was still locked 3 minutes after it", what)
	}
	reads := func(what string) {
		r.T.Helper()
		var o runner.Outcome
		r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
			var err error
			o, err = p.ReadEachWith(ctx, p.NFSKernel(t, "4.2"), set, "data")
			return nil, err
		})
		if len(o.Right) != len(set.Files) {
			r.Errorf("%s: %s", what, o)
		}
	}

	restarted := time.Now()
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	opens(restarted, "the restart")
	reads("NFS 4.2 reads every file, the volume opened through Tang")

	// The Tang server stopped: the volume stays locked, and Settings says
	// why, until the server is back.
	if err := r.B.StopTang(ctx); err != nil {
		r.Fatalf("stopping the Tang server: %v", err)
	}
	r.Measure("kill TritonDrive and start it again, the Tang server stopped", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	time.Sleep(90 * time.Second)
	locked(true, "a minute and a half after the restart, the Tang server stopped,")
	got := server()
	r.Record(runner.Measure{What: fmt.Sprintf("Settings, the Tang server stopped: %q, the volume locked: %v", p.Redact(got.Error), got.Volumes[0].Locked)})
	if got.Error == "" || !got.Volumes[0].Locked {
		r.Errorf("Settings with the Tang server stopped: %+v", got)
	}
	if err := r.B.StartTang(ctx); err != nil {
		r.Fatalf("starting the Tang server again: %v", err)
	}
	opens(time.Now(), "the Tang server started again")
	reads("NFS 4.2 reads every file, the volume opened once the Tang server was back")

	// Its keys rotated: TritonDrive follows, and once the old keys are
	// deleted a restart still opens the volume.
	old := got.Thumbprints
	if err := r.B.RotateTang(ctx); err != nil {
		r.Fatalf("rotating the Tang server's keys: %v", err)
	}
	rotated := time.Now()
	thp, err := r.B.TangThumbprint(ctx)
	if err != nil {
		r.Fatalf("the new thumbprint: %v", err)
	}
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
		got = server()
		if len(got.Thumbprints) == 1 && got.Thumbprints[0] == thp && got.Error == "" {
			r.Record(runner.Measure{What: fmt.Sprintf("the Tang server's keys rotated, %s to %s: trusted %.1f s later, signed by the old", old, thp, time.Since(rotated).Seconds())})
			break
		}
		if time.Now().After(deadline) {
			r.Fatalf("TritonDrive did not move to the Tang server's new keys in 3 minutes: %+v", got)
		}
	}
	if err := r.B.ForgetTang(ctx); err != nil {
		r.Fatalf("deleting the Tang server's old keys: %v", err)
	}
	restarted = time.Now()
	r.Measure("kill TritonDrive and start it again, the Tang server's old keys deleted", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	opens(restarted, "the restart after the rotation")
	reads("NFS 4.2 reads every file, the volume opened with the Tang server's new keys")
	if got := server(); got.Error != "" || got.Untrusted || !got.Volumes[0].Bound {
		r.Errorf("Settings at the end: %+v", got)
	}
}

// TestRecoveryLevels: the security level (ADR-0049). Files are written to
// the bench's share, set up through the API alone and so at Automatic. A
// recovery key is added and the level raised to Your network, with the
// bench's Tang server: the key file's slot goes and the master key is
// replaced. Killed and started again, TritonDrive unlocks through Tang with
// nobody there, measured from the restart, and NFS 4.2 reads every file.
// Then the Tang server is stopped and TritonDrive killed and started again:
// it stays locked, the API refuses with node_locked, and an NFS 4.2 read
// started meanwhile waits. The administrator's sign-in unlocks it, as the
// locked page does: the read finishes, every file right, measured from the
// sign-in. Back at Automatic, a restart unlocks by itself again.
//
// Alerts go to the bench's webhook (ADR-0050): none for the restart Tang
// unlocked; "TritonDrive is locked" for the one it couldn't, once the Tang
// server was asked, measured from the restart; and "Fixed:" once the
// administrator signed in, measured from the sign-in.
func TestRecoveryLevels(t *testing.T) {
	r := bench.Start(t, "recovery", "security level", "restarts")
	ctx := r.Ctx
	set, err := runner.MakeSet(r.Dir("levels"), numbered("levels", 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the share through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return r.B.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "levels", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}
	sec, err := r.B.SecurityLevel(ctx)
	if err != nil || sec.Level != "automatic" || sec.Env {
		r.Fatalf("the level of a node set up through the API: %+v, %v", sec, err)
	}
	slots := func(when string, want ...string) {
		r.T.Helper()
		got, err := r.B.SlotKinds(ctx)
		r.Record(runner.Measure{What: fmt.Sprintf("key slots %s: %s", when, strings.Join(got, ", "))})
		if err != nil || !slices.Equal(got, want) {
			r.Errorf("key slots %s: %v, %v; want %v", when, got, err, want)
		}
	}
	reads := func(what string, c runner.Client) {
		r.T.Helper()
		var o runner.Outcome
		r.Measure(what, len(set.Files), set.Bytes(), func() (runner.Ops, error) {
			var err error
			o, err = r.B.ReadEachWith(ctx, c, set, "levels")
			return nil, err
		})
		if len(o.Right) != len(set.Files) {
			r.Errorf("%s: %s", what, o)
		}
	}

	// Your network, with the Tang server TestRecoveryTangAfterARestart
	// added: refused without a recovery key, then taken.
	if list, err := r.B.TangServers(ctx); err != nil || len(list) == 0 {
		if _, err := r.B.AddTang(ctx); err != nil {
			r.Fatalf("adding the Tang server: %v", err)
		}
	}
	if _, err := r.B.SetSecurity(ctx, "network"); err == nil || !strings.Contains(err.Error(), "save a recovery key first") {
		r.Errorf("Your network with no recovery key: %v", err)
	}
	if _, err := r.B.AddRecoveryKey(ctx); err != nil {
		r.Fatalf("adding a recovery key: %v", err)
	}
	r.Measure("raise the level to Your network, the master key replaced", 0, 0, func() (runner.Ops, error) {
		_, err := r.B.SetSecurity(ctx, "network")
		return nil, err
	})
	if sec, err := r.B.SecurityLevel(ctx); err != nil || sec.Level != "network" || sec.Wanted != nil {
		r.Fatalf("after raising it: %+v, %v", sec, err)
	}
	slots("at Your network", "admin", "recovery", "tang")
	hook := alertHook(r)

	restarted := time.Now()
	if err := r.B.KillAndStart(ctx); err != nil {
		r.Fatalf("killing TritonDrive and starting it again: %v", err)
	}
	if took, err := r.B.WaitUnlocked(ctx, 3*time.Minute); err != nil {
		r.Errorf("unlocking through Tang: %v", err)
	} else {
		r.Record(runner.Measure{What: fmt.Sprintf("killed and started again at Your network: unlocked through Tang %.1f s after the restart (%.1f s after it answered), nobody signing in",
			time.Since(restarted).Seconds(), took.Seconds())})
	}
	reads("NFS 4.2 reads every file, unlocked through Tang", r.B.NFSKernel(t, "4.2"))
	// Nobody needed to do anything: nobody was told.
	got := hook.Titles(restarted)
	r.Record(runner.Measure{What: fmt.Sprintf("alerts after the restart the Tang server unlocked: %d %q", len(got), got)})
	if slices.Contains(got, "TritonDrive is locked") {
		r.Errorf("the restart the Tang server unlocked was alerted: %q", got)
	}

	// The Tang server stopped: locked until the administrator signs in. An
	// NFS client waits meanwhile.
	if err := r.B.StopTang(ctx); err != nil {
		r.Fatalf("stopping the Tang server: %v", err)
	}
	restarted = time.Now()
	if err := r.B.KillAndStart(ctx); err != nil {
		r.Fatalf("killing TritonDrive and starting it again, the Tang server stopped: %v", err)
	}
	time.Sleep(30 * time.Second)
	st, err := r.B.State(ctx)
	r.Record(runner.Measure{What: fmt.Sprintf("30 s after the restart, the Tang server stopped: locked %v, level %s", st.Locked, st.Level)})
	if err != nil || !st.Locked || st.Level != "network" {
		r.Errorf("with the Tang server stopped: %+v, %v", st, err)
	}
	var apiErr *runner.APIError
	if err := r.B.API(ctx, "GET", "/api/volumes", nil, nil); !errors.As(err, &apiErr) || apiErr.Status != 503 || !strings.Contains(apiErr.Body, "node_locked") {
		r.Errorf("the API while locked: %v", err)
	}
	if a := alerted(r, hook, "TritonDrive is locked", restarted, "the restart, the Tang server stopped", time.Minute); a.Title != "" &&
		(!a.Urgent || !strings.Contains(a.Text, "when a Tang server answers")) {
		r.Errorf("the locked alert: %+v", a)
	}
	type result struct {
		o   runner.Outcome
		err error
	}
	done := make(chan result, 1)
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	nfs := r.B.NFSKernelAs(t, "4.2", "locked")
	go func() {
		o, err := r.B.ReadEachWith(readCtx, nfs, set, "levels")
		done <- result{o, err}
	}()
	select {
	case got := <-done:
		r.Errorf("an NFS 4.2 read while locked finished: %s, %v", got.o, got.err)
	case <-time.After(20 * time.Second):
		r.Record(runner.Measure{What: "an NFS 4.2 read started while locked: still waiting 20 s on"})
	}
	unlocked := time.Now()
	if err := r.B.Unlock(ctx); err != nil {
		r.Fatalf("the administrator's sign-in: %v", err)
	}
	if _, err := r.B.WaitUnlocked(ctx, time.Minute); err != nil {
		r.Errorf("after the sign-in: %v", err)
	}
	select {
	case got := <-done:
		r.Record(runner.Measure{What: fmt.Sprintf("the waiting NFS 4.2 read: %s, %.1f s after the administrator signed in", got.o, time.Since(unlocked).Seconds())})
		if got.err != nil || len(got.o.Right) != len(set.Files) {
			r.Errorf("the NFS 4.2 read that waited: %s, %v", got.o, got.err)
		}
	case <-readCtx.Done():
		r.Errorf("the NFS 4.2 read that waited did not finish after the sign-in")
	}
	alerted(r, hook, "Fixed: TritonDrive is unlocked", unlocked, "the administrator signed in", time.Minute)
	if err := r.B.StartTang(ctx); err != nil {
		r.Fatalf("starting the Tang server again: %v", err)
	}

	// Back to Automatic: the key file again, and a restart unlocks by
	// itself.
	r.Measure("lower the level to Automatic", 0, 0, func() (runner.Ops, error) {
		_, err := r.B.SetSecurity(ctx, "automatic")
		return nil, err
	})
	slots("at Automatic", "node", "recovery")
	r.Measure("kill TritonDrive and start it again at Automatic", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	if st, err := r.B.State(ctx); err != nil || st.Locked || st.Level != "automatic" {
		r.Errorf("at Automatic after a restart: %+v, %v", st, err)
	}
	reads("NFS 4.2 reads every file, back at Automatic", r.B.NFSKernel(t, "4.2"))
}

// TestRecoveryS3Lifecycle: a bucket's lifecycle rules (ADR-0075) are applied
// when TritonDrive starts, then daily. A versioned bucket has rules for
// files from a date gone by, by prefix and by tag, for delete markers with
// nothing left behind them, and ones that aren't due: a date to come, a
// disabled rule, earlier versions and unfinished uploads after a day. A
// bucket without versioning has one for everything. Setting them deletes
// nothing yet; TritonDrive killed and started again, what is due goes --
// a file written over WebDAV too -- and the rest stays, byte for byte. The
// versioned bucket keeps what expired as earlier versions. The activity log
// says what each run deleted. It runs before TestRecoveryFromTheClouds,
// which loses the machine.
func TestRecoveryS3Lifecycle(t *testing.T) {
	r := bench.Start(t, "recovery", "lifecycle rules", "a restart")
	ctx := r.Ctx
	since := "&since=" + url.QueryEscape(time.Now().UTC().Add(-time.Second).Format(time.RFC3339))
	b := newBucket(r, "expiring", "expiry-maker")
	plain := newBucket(r, "expiring-plain", "plain-maker")
	t.Cleanup(func() {
		for _, name := range []string{b.name, plain.name} {
			r.B.VolumeFiles().Remove(context.Background(), path.Join(bucketFolder, name))
		}
	})
	if err := b.run("put-bucket-versioning", "--versioning-configuration", "Status=Enabled"); err != nil {
		r.Fatalf("turning versioning on: %v", err)
	}

	// What goes, and what stays.
	const byWebDAV, marker, upload = "logs/webdav.log", "gone/marker.txt", "data/unfinished.bin"
	old := random(100 << 10)
	expires := map[string]string{"logs/2019/old.log": b.put("logs/2019/old.log", old), "data/scratch.bin": b.put("data/scratch.bin", old, "--tagging", "kind=scratch")}
	stays := map[string][]byte{"data/kept.bin": random(100 << 10), "later/report.txt": random(10 << 10), "logs.txt": random(10 << 10)}
	first := b.put("data/kept.bin", old)
	for key, data := range stays {
		b.put(key, data)
	}
	if err := b.u.WebDAVHand().Write(ctx, byWebDAV, old); err != nil {
		r.Fatalf("writing over WebDAV: %v", err)
	}
	lone := b.put(marker, old)
	for _, args := range [][]string{{}, {"--version-id", lone}} { // a delete marker, and then nothing behind it
		if err := b.run("delete-object", append([]string{"--key", marker}, args...)...); err != nil {
			r.Fatalf("leaving a delete marker alone: %v", err)
		}
	}
	if v, m := b.versions(marker); len(v) != 0 || len(m) != 1 {
		r.Fatalf("%s has the versions %q and markers %q, want one marker alone", marker, v, m)
	}
	if err := b.run("create-multipart-upload", "--key", upload); err != nil {
		r.Fatalf("beginning an upload: %v", err)
	}
	plain.put("tmp/file.txt", old)

	// The rules.
	const past, future = `"Expiration": {"Date": "2020-01-01T00:00:00Z"}`, `"Expiration": {"Date": "2099-01-01T00:00:00Z"}`
	set := func(b s3Bucket, rules ...string) error {
		return b.run("put-bucket-lifecycle-configuration", "--lifecycle-configuration", "file://"+r.LocalFile("rules.json", []byte(`{"Rules": [`+strings.Join(rules, ",")+`]}`)))
	}
	rules := []string{
		`{"ID": "old-logs", "Status": "Enabled", "Filter": {"Prefix": "logs/"}, ` + past + `}`,
		`{"ID": "scratch", "Status": "Enabled", "Filter": {"Tag": {"Key": "kind", "Value": "scratch"}}, ` + past + `}`,
		`{"ID": "markers", "Status": "Enabled", "Filter": {"Prefix": "gone/"}, "Expiration": {"ExpiredObjectDeleteMarker": true}}`,
		`{"ID": "not-yet", "Status": "Enabled", "Filter": {"Prefix": "later/"}, ` + future + `}`,
		`{"ID": "off", "Status": "Disabled", "Filter": {"Prefix": "data/"}, ` + past + `}`,
		`{"ID": "after-a-day", "Status": "Enabled", "Filter": {"Prefix": ""}, "NoncurrentVersionExpiration": {"NoncurrentDays": 1}, "AbortIncompleteMultipartUpload": {"DaysAfterInitiation": 1}}`,
	}
	if err := set(b, rules...); err != nil {
		r.Fatalf("setting the rules: %v", err)
	}
	if err := set(plain, `{"ID": "all", "Status": "Enabled", "Filter": {"Prefix": ""}, `+past+`}`); err != nil {
		r.Fatalf("setting the other bucket's rule: %v", err)
	}
	wantS3(r, "a rule that moves files to other storage", set(b, `{"ID": "cold", "Status": "Enabled", "Filter": {"Prefix": ""}, "Transitions": [{"Days": 30, "StorageClass": "GLACIER"}]}`), "InvalidRequest")
	var got struct{ Rules []struct{ ID string } }
	if err := b.ask(&got, "get-bucket-lifecycle-configuration"); err != nil || len(got.Rules) != len(rules) || got.Rules[0].ID != "old-logs" {
		r.Errorf("the bucket's rules: %+v %v, want the %d set", got.Rules, err, len(rules))
	}
	if sh, ok, err := r.B.BucketShare(ctx, b.name); err != nil || !ok || sh.LifecycleRules != len(rules) {
		r.Errorf("the Shares page counts %d rules (%v), want %d", sh.LifecycleRules, err, len(rules))
	}
	for key := range expires {
		b.wantObject("with the rules just set", key, old)
	}

	ran := func(b s3Bucket) []string {
		t.Helper()
		es, err := r.B.Audit(ctx, "area=shares&q="+url.QueryEscape("rules of bucket "+b.name)+since)
		if err != nil {
			r.Fatalf("reading the activity log: %v", err)
		}
		return slices.DeleteFunc(texts(es), func(text string) bool { // the rules set, and the other bucket's
			return !strings.HasPrefix(text, "The lifecycle rules of bucket "+b.name+" ")
		})
	}
	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	r.Measure("the rules applied after the restart", 0, 0, func() (runner.Ops, error) {
		for deadline := time.Now().Add(2 * time.Minute); len(ran(b)) == 0 || len(ran(plain)) == 0; time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("two minutes after the restart the activity log has %q and %q, want a run of each bucket's rules", ran(b), ran(plain))
			}
		}
		return nil, nil
	})
	for _, want := range []struct {
		b    s3Bucket
		text string
	}{
		{b, "The lifecycle rules of bucket expiring deleted 3 files and removed 1 delete marker."},
		{plain, "The lifecycle rules of bucket expiring-plain deleted 1 file."},
	} {
		if got := ran(want.b); !slices.Equal(got, []string{want.text}) {
			r.Errorf("the activity log: %q, want %q", got, want.text)
		}
	}

	// Gone, and in the versioned bucket kept behind a delete marker.
	missing := func(b s3Bucket, key string) {
		t.Helper()
		wantS3(r, "reading "+key+" once it expired", b.run("get-object", "--key", key, filepath.Join(r.Dir("expired"), "object")), "NoSuchKey")
		if _, err := b.u.WebDAVHand().Read(ctx, key); !answered(err, http.StatusNotFound, "") {
			r.Errorf("%s over WebDAV once it expired: %v, want 404", key, err)
		}
	}
	for key, version := range expires {
		missing(b, key)
		if v, m := b.versions(key); !slices.Equal(v, []string{version}) || len(m) != 1 {
			r.Errorf("%s once it expired has the versions %q and markers %q, want %s behind one marker", key, v, m, version)
		}
		b.wantObject("once it expired, by its version", key, old, "--version-id", version)
	}
	missing(b, byWebDAV)
	missing(plain, "tmp/file.txt")
	if v, m := plain.versions("tmp/file.txt"); len(v) != 0 || len(m) != 0 {
		r.Errorf("the file expired without versioning has the versions %q and markers %q, want none", v, m)
	}
	if v, m := b.versions(marker); len(v) != 0 || len(m) != 0 {
		r.Errorf("%s has the versions %q and markers %q after the run, want none", marker, v, m)
	}

	// Kept.
	for key, data := range stays {
		b.wantObject("after the run", key, data)
	}
	b.wantObject("after the run, its earlier version", "data/kept.bin", old, "--version-id", first)
	var uploads struct{ Uploads []struct{ Key string } }
	if err := b.ask(&uploads, "list-multipart-uploads"); err != nil || len(uploads.Uploads) != 1 || uploads.Uploads[0].Key != upload {
		r.Errorf("the unfinished uploads after the run: %+v %v, want %s", uploads.Uploads, err, upload)
	}

	// Without rules.
	if err := b.run("delete-bucket-lifecycle"); err != nil {
		r.Errorf("removing the rules: %v", err)
	}
	wantS3(r, "reading the rules once removed", b.run("get-bucket-lifecycle-configuration"), "NoSuchLifecycleConfiguration")
}

// TestRecoveryFromTheClouds: files are written and a metadata snapshot
// taken. A recovery key is added (ADR-0044), then the master key rotated:
// every file key re-wrapped, fresh snapshots, the old key retired. The
// level is raised to Administrator (ADR-0049). A few more files are
// written, and their changes reach the clouds within seconds (ADR-0066).
// TritonDrive is killed -- no last snapshot -- and its data volume -- its
// databases, cache, key slots and key file -- destroyed; it starts again
// with nothing. An administrator registers the accounts under their old
// names, looks for pools and imports this one with the recovery key made
// before the rotation. Every file reads back right, those written after
// the last snapshot too: the import applies the batches of changes that
// follow it. The shares and their user came across; with a
// new SMB password and S3 key the clients work. The new machine, set up
// through the API, stays at Automatic and shows the old machine's level
// until its administrator keeps its own.
func TestRecoveryFromTheClouds(t *testing.T) {
	r := bench.Start(t, "recovery", "clouds", "a new machine")
	ctx := r.Ctx
	sizes := numbered("small", bench.Count(300), 20<<10)
	for name, size := range numbered("middle", bench.Count(20), bench.Size(3<<20)) {
		sizes[name] = size
	}
	sizes["large-1.bin"], sizes["large-2.bin"] = bench.Size(64<<20), bench.Size(64<<20)
	set, err := writeSet(r, "recovery/data", sizes)
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	if err := r.B.API(ctx, "POST", "/api/pool/snapshot", nil, nil); err != nil {
		r.Fatalf("a metadata snapshot: %v", err)
	}
	key, err := r.B.AddRecoveryKey(ctx)
	if err != nil {
		r.Fatalf("a recovery key: %v", err)
	}
	var rot runner.Rotation
	r.Measure("rotate the master key", 0, 0, func() (runner.Ops, error) {
		var err error
		rot, err = r.B.RotateKeys(ctx)
		return nil, err
	})
	r.Record(runner.Measure{What: fmt.Sprintf("rotated: %d file versions re-wrapped, %d secrets sealed again, %d master key retired", rot.Rewrapped, rot.Resealed, rot.Retired)})
	if rot.Rewrapped < len(set.Files) || rot.Retired != 1 {
		r.Errorf("the rotation re-wrapped %d file versions and retired %d master keys; want every one of the %d files', and one", rot.Rewrapped, rot.Retired, len(set.Files))
	}
	// Raised before the files written later: the master key's replacement
	// takes fresh snapshots.
	r.Measure("raise the level to Administrator, the master key replaced", 0, 0, func() (runner.Ops, error) {
		_, err := r.B.SetSecurity(ctx, "admin")
		return nil, err
	})
	later, err := writeSet(r, "recovery/later", numbered("later", 5, 2<<20))
	if err != nil {
		r.Fatalf("the files after the snapshot: %v", err)
	}
	h := health(r)

	r.Measure("a new machine, with nothing of the old one", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.NewMachine(ctx)
	})
	var rep runner.ImportReport
	r.Measure("set up, look for pools and import with the recovery key from before the rotation", 0, 0, func() (runner.Ops, error) {
		var err error
		rep, err = r.B.BootstrapImport(ctx, h.ID, key)
		return nil, err
	})
	r.Record(runner.Measure{What: "imported: " + describe(rep)})
	if rep.Volumes < 1 || rep.Shares < 2 || rep.Users < 1 || rep.Snapshot == nil {
		r.Errorf("the import brought %s; want the volume, both shares and the share user, from a snapshot", describe(rep))
	}
	if c := rep.Changes; c == nil || c.Batches < 1 || c.Stopped != "" || len(c.Failed) > 0 {
		r.Errorf("the import brought %s; want the changes after the snapshot, all of them", describe(rep))
	}
	sec, err := r.B.SecurityLevel(ctx)
	if err != nil || sec.Level != "automatic" || sec.Imported == nil || sec.Imported.Level != "admin" {
		r.Errorf("the level after the import: %+v, %v; want Automatic, with the old machine's Administrator shown", sec, err)
	} else {
		r.Record(runner.Measure{What: "after the import: this machine at Automatic, the old machine's Administrator shown to choose"})
	}

	o := readCold(r, set, "recovery/data", "read every file the snapshot saw", true)
	if len(o.Right) != len(set.Files) {
		r.Errorf("of %d files the snapshot saw, %s", len(set.Files), o)
	}
	// Cold already: the cache was emptied for the files above.
	if o, _ := r.B.ReadEach(ctx, later, "recovery/later"); len(o.Right) != len(later.Files) {
		r.Errorf("of %d files written after the last snapshot, %s", len(later.Files), o)
	}
	// The clients, with the new SMB password and S3 key.
	part := runner.Set{Files: set.Files[:10]}
	for _, c := range []runner.Client{bench.SMBKernel(t), bench.NFSKernel(t, "4.2"), bench.S3Curl(t), bench.WebDAVCurl(t)} {
		o, err := r.B.ReadEachWith(ctx, c, part, "recovery/data")
		if err != nil || len(o.Right) != len(part.Files) {
			r.Errorf("%s after the import: %s, %v", c.Label(), o, err)
		}
	}
	if _, _, err := r.B.WaitHealthy(ctx, 20*time.Minute); err != nil {
		r.Errorf("after the import: %v", err)
	}
	// The administrator keeps this machine's level.
	if err := r.B.API(ctx, "DELETE", "/api/security/imported", nil, nil); err != nil {
		r.Errorf("keeping this machine's level: %v", err)
	}
	if sec, err := r.B.SecurityLevel(ctx); err != nil || sec.Level != "automatic" || sec.Imported != nil {
		r.Errorf("after keeping this machine's level: %+v, %v", sec, err)
	}
}

// TestRecoveryLostMidCopy (ADR-0066, ADR-0067): the machine is lost in
// the middle of a copy -- killed and its disk wiped, as a dead disk would
// leave it -- long after its last snapshot. A new machine imports the
// pool. Every file saved before the copy reads back right, and so does
// every file the copy had finished: an upload is acknowledged only once it
// is in the clouds. The import says how far it got: to within half a
// minute of the loss. It runs after TestRecoveryFromTheClouds, on the
// machine that scenario set up.
func TestRecoveryLostMidCopy(t *testing.T) {
	r := bench.Start(t, "recovery", "lost mid-copy", "a new machine")
	ctx := r.Ctx
	before, err := writeSet(r, "midcopy/before", numbered("before", bench.Count(40), 256<<10))
	if err != nil {
		r.Fatalf("the files before the copy: %v", err)
	}
	if err := r.B.API(ctx, "POST", "/api/pool/snapshot", nil, nil); err != nil {
		r.Fatalf("a metadata snapshot: %v", err)
	}
	key, err := r.B.AddRecoveryKey(ctx)
	if err != nil {
		r.Fatalf("a recovery key: %v", err)
	}
	h := health(r)

	// The copy: small files, which go up in packs, and middling ones, one
	// after another, each acknowledged before the next starts.
	sizes := numbered("small", bench.Count(600), 20<<10)
	for name, size := range numbered("middle", bench.Count(40), bench.Size(3<<20)) {
		sizes[name] = size
	}
	set, err := runner.MakeSet(r.Dir("midcopy"), sizes)
	if err != nil {
		r.Fatalf("the files to copy: %v", err)
	}
	type acked struct {
		file runner.File
		at   time.Time
	}
	var mu sync.Mutex
	var done []acked
	copyCtx, stopCopy := context.WithCancel(ctx)
	defer stopCopy()
	copied := make(chan struct{})
	app := r.B.WebApp()
	go func() {
		defer close(copied)
		for _, f := range set.Files {
			if _, err := app.Put(copyCtx, runner.Job{Local: set.Dir, Remote: "midcopy/copy", Names: []string{f.Name}}); err != nil {
				return
			}
			mu.Lock()
			done = append(done, acked{f, time.Now()})
			mu.Unlock()
		}
	}()
	finished := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(done)
	}
	waitFor(r, "a third of the copy acknowledged", 20*time.Minute, func() bool { return finished() >= len(set.Files)/3 })
	lost := time.Now()
	r.Measure("lose the machine in the middle of the copy", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.NewMachine(ctx)
	})
	stopCopy()
	<-copied
	mu.Lock()
	acks := slices.Clone(done)
	mu.Unlock()
	r.Record(runner.Measure{What: fmt.Sprintf("the copy had finished %d of %d files", len(acks), len(set.Files))})

	var rep runner.ImportReport
	r.Measure("set up, look for pools and import with the recovery key", 0, 0, func() (runner.Ops, error) {
		var err error
		rep, err = r.B.BootstrapImport(ctx, h.ID, key)
		return nil, err
	})
	r.Record(runner.Measure{What: "imported: " + describe(rep)})
	if c := rep.Changes; c == nil || c.Batches < 1 || len(c.Failed) > 0 {
		r.Errorf("the import brought %s; want batches of changes after the snapshot, all applied", describe(rep))
	} else {
		r.Record(runner.Measure{What: fmt.Sprintf("the import got to %s before the loss", lost.Sub(c.Through).Round(time.Second))})
		if c.Through.Before(lost.Add(-30 * time.Second)) {
			r.Errorf("the import got to %v, %s before the loss; want within half a minute", c.Through, lost.Sub(c.Through).Round(time.Second))
		}
	}

	if o := readCold(r, before, "midcopy/before", "read every file saved before the copy", true); len(o.Right) != len(before.Files) {
		r.Errorf("of %d files saved before the copy, %s", len(before.Files), o)
	}
	finishedSet := runner.Set{Dir: set.Dir}
	for _, a := range acks {
		finishedSet.Files = append(finishedSet.Files, a.file)
	}
	o, _ := r.B.ReadEach(ctx, finishedSet, "midcopy/copy")
	r.Record(runner.Measure{What: fmt.Sprintf("of the %d files the copy had finished: %s", len(acks), o)})
	if len(o.Wrong) > 0 {
		r.Errorf("files the copy had finished came back WRONG: %s", o)
	}
	for _, a := range acks {
		if err, failed := o.Failed[a.file.Name]; failed {
			r.Errorf("%s, finished %s before the loss, is not back: %s", a.file.Name, lost.Sub(a.at).Round(time.Millisecond), err)
		}
	}
	if _, _, err := r.B.WaitHealthy(ctx, 20*time.Minute); err != nil {
		r.Errorf("after the import: %v", err)
	}
}

// describe says what an import brought.
func describe(rep runner.ImportReport) string {
	s := fmt.Sprintf("%d volumes, %d shares, %d users, %d blocks deleted, snapshot %v", rep.Volumes, rep.Shares, rep.Users, rep.Orphans, rep.Snapshot)
	if c := rep.Changes; c != nil {
		s += fmt.Sprintf(", %d batches of changes after it, through %v", c.Batches, c.Through)
		if c.Stopped != "" {
			s += ", stopped: " + c.Stopped
		}
		if len(c.Failed) > 0 {
			s += fmt.Sprintf(", not applied to %v", c.Failed)
		}
	}
	return s
}
