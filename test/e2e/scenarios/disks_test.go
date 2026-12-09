package scenarios

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// Disks over NVMe/TCP (ADR-0056), through Linux's own client: a disk is a
// block device a machine formats and mounts as its own. The scenarios need
// nvme-tcp in the Docker host's kernel, and skip without it. The recovery
// suite's are in recovery_test.go, in their place in its order.

// disk makes a disk of size in the bench's volume, for the client
// container.
func disk(t *testing.T, b *runner.Bench, name string, size int64) *runner.Disk {
	t.Helper()
	runner.NeedNVMe(t)
	d, err := b.MakeDisk(context.Background(), t, name, size)
	if err != nil {
		t.Fatalf("making disk %s: %s", name, b.Redact(err.Error()))
	}
	return d
}

// TestSmokeNVMeKernel: the smoke files written to an ext4 file system on a
// disk and read back. The disk is unmounted between, so they are read
// from TritonDrive.
func TestSmokeNVMeKernel(t *testing.T) { bench.Smoke(t, disk(t, bench, "smoke", 1<<30).Client(t)) }

// TestSmokeDiskOneMachineAtATime: a disk is one machine's at a time.
// While the client container uses it, TritonDrive says which machine,
// another machine the disk lists is refused, and the disk is not deleted.
// Once the first disconnects, the other connects. Taken off the disk's
// list, that machine is let go of within seconds.
func TestSmokeDiskOneMachineAtATime(t *testing.T) {
	r := bench.Start(t, "disks", "nvme", "kernel")
	ctx := r.Ctx
	d := disk(t, r.B, "one-at-a-time", 1<<30)
	other := runner.NewHostNQN()
	if err := d.Machines(ctx, [2]string{d.Host, r.B.Subnet}, [2]string{other, r.B.Subnet}); err != nil {
		r.Fatalf("listing a second machine: %v", err)
	}
	// uses checks TritonDrive says host uses the disk.
	uses := func(host, when string) {
		r.T.Helper()
		u, err := d.WaitUser(ctx, true, 10*time.Second)
		if err != nil || u.Host != host {
			r.Fatalf("%s: the disk's user is %+v, %v; want %s", when, u, err, host)
		}
		r.Record(runner.Measure{What: fmt.Sprintf("%s: in use by %s, %d queues", when, u.Address, u.Queues)})
	}
	if _, err := d.Connect(ctx); err != nil {
		r.Fatalf("connecting: %v", err)
	}
	uses(d.Host, "connected")

	_, err := d.ConnectAs(ctx, other)
	if err == nil {
		r.Fatalf("another machine connected to the disk in use")
	}
	lines := strings.Split(strings.TrimSpace(err.Error()), "\n")
	r.Record(runner.Measure{What: "another machine, while in use, is refused: " + lines[len(lines)-1]})
	var refused *runner.APIError
	if err := r.B.API(ctx, "DELETE", "/api/disks/"+d.Name, nil, nil); !errors.As(err, &refused) || refused.Status != http.StatusConflict {
		r.Errorf("deleting the disk in use: %v; want 409", err)
	}

	if err := d.Disconnect(ctx); err != nil {
		r.Fatalf("disconnecting: %v", err)
	}
	if _, err := d.WaitUser(ctx, false, 10*time.Second); err != nil {
		r.Fatalf("disconnected: %v", err)
	}
	if _, err := d.ConnectAs(ctx, other); err != nil {
		r.Fatalf("the other machine, once the first disconnected: %v", err)
	}
	uses(other, "the other machine connected")

	if err := d.Machines(ctx, [2]string{d.Host, r.B.Subnet}); err != nil {
		r.Fatalf("taking the other machine off the list: %v", err)
	}
	r.Measure("the machine taken off the list is let go of", 0, 0, func() (runner.Ops, error) {
		_, err := d.WaitUser(ctx, false, 30*time.Second)
		return nil, err
	})
}

// TestSpeedFioNVMeKernel: fio's jobs on an ext4 file system on a disk,
// beside the shares' figures.
func TestSpeedFioNVMeKernel(t *testing.T) { fio(t, disk(t, bench, "fio", 4<<30).Client(t)) }
