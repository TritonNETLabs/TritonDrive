package scenarios

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/test/e2e/runner"
)

// The recovery suite (run.sh recovery, topologies/recovery.yaml; PLAN.md,
// phase 4): a machine lost, and a new one set up from the recovery key and
// the clouds, as the operations guide has it.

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

// TestRecoveryFromTheClouds: files are written and a metadata snapshot
// taken. A recovery key is added (ADR-0044), then the master key rotated:
// every file key re-wrapped, fresh snapshots, the old key retired. A few
// more files are written. TritonDrive's data volume -- its databases,
// cache, key slots and key file -- is destroyed, and it starts again with
// nothing. An administrator registers the accounts under their old names,
// looks for pools and imports this one with the recovery key made before
// the rotation. Every file the snapshots saw reads back right;
// those written after it are gone, as the guide says, and their blocks are
// cleaned up in the clouds. The shares and their user came across; with a
// new SMB password and S3 key the clients work.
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
	if rep.Orphans < 1 {
		r.Errorf("the import deleted %d blocks; want those of the files written after the snapshot", rep.Orphans)
	}

	o := readCold(r, set, "recovery/data", "read every file the snapshot saw", true)
	if len(o.Right) != len(set.Files) {
		r.Errorf("of %d files the snapshot saw, %s", len(set.Files), o)
	}
	for _, f := range later.Files {
		_, err := r.B.Download(ctx, r.B.Creds.Folder+"/recovery/later/"+f.Name)
		if err == nil || !strings.HasPrefix(err.Error(), "404") {
			r.Errorf("%s, written after the snapshot, after the import: %v; want not found", f.Name, err)
		}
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
}

// describe says what an import brought.
func describe(rep runner.ImportReport) string {
	return fmt.Sprintf("%d volumes, %d shares, %d users, %d blocks deleted, snapshot %v", rep.Volumes, rep.Shares, rep.Users, rep.Orphans, rep.Snapshot)
}
