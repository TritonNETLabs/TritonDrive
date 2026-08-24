package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNET/TritonDrive/src/internal/blockstore/backend/backendtest"
)

// TestCloudsim runs the contract suite against the e2e bench's simulated S3
// (versitygw behind cloudsim's fault layer) and checks how the driver
// reports each of its faults. It runs in the bench's conformance suite,
// with TD_CLOUDSIM set; elsewhere it skips.
func TestCloudsim(t *testing.T) {
	sim := backendtest.NewCloudsim(t)
	a := sim.Account("s3")
	run := fmt.Sprintf("conformance-%d/", time.Now().UnixNano())
	open := func(t *testing.T, prefix string) *Backend {
		t.Helper()
		b, err := New("cloudsim-"+a.Name, "s3/cloudsim/"+a.Bucket, map[string]string{
			"endpoint": a.Endpoint, "bucket": a.Bucket, "region": a.Region,
			"access_key": a.AccessKey, "secret_key": a.SecretKey, "path_style": "true", "prefix": prefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	n := 0
	t.Run("Contract", func(t *testing.T) {
		backendtest.Run(t, func(t *testing.T) backend.Backend {
			n++
			return open(t, fmt.Sprintf("%scontract-%d/", run, n))
		})
	})

	t.Run("Faults", func(t *testing.T) {
		prefix := run + "faults/"
		b := open(t, prefix)
		data := bytes.Repeat([]byte("TritonDrive"), 30_000) // 330 kB
		if err := b.Put(ctx, "obj", data); err != nil {
			t.Fatal(err)
		}
		get := func(ctx context.Context) error {
			_, err := b.Get(ctx, "obj", 0, -1)
			return err
		}
		for _, c := range []struct {
			name, conditions string
			want             error
		}{
			{"errors", `{"errors":1}`, backend.ErrUnavailable},
			{"throttle", `{"throttle":1,"retry_after":"1s"}`, backend.ErrThrottled},
			{"resets", `{"resets":1}`, backend.ErrUnavailable},
		} {
			t.Run(c.name, func(t *testing.T) {
				sim.Set(t, a.Name, c.conditions)
				if err := get(ctx); !errors.Is(err, c.want) {
					t.Errorf("Get = %v, want %v", err, c.want)
				}
			})
		}
		t.Run("quota", func(t *testing.T) {
			sim.Set(t, a.Name, `{"quota":1}`)
			if err := b.Put(ctx, "more", data); !errors.Is(err, backend.ErrCapacity) {
				t.Errorf("Put past the quota = %v", err)
			}
			if err := get(ctx); err != nil {
				t.Errorf("Get within it = %v", err)
			}
		})
		for _, mode := range []string{"error", "refuse"} {
			t.Run("outage "+mode, func(t *testing.T) {
				sim.Outage(t, a.Name, mode)
				if err := get(ctx); !errors.Is(err, backend.ErrUnavailable) {
					t.Errorf("Get = %v", err)
				}
			})
		}
		t.Run("outage hang", func(t *testing.T) {
			sim.Outage(t, a.Name, "hang")
			tctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			if err := get(tctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Get = %v", err)
			}
		})
		t.Run("revoked", func(t *testing.T) {
			sim.Revoke(t, a.Name)
			err := get(ctx)
			if err == nil || errors.Is(err, backend.ErrNotFound) || errors.Is(err, backend.ErrUnavailable) {
				t.Errorf("Get with revoked credentials = %v", err)
			}
		})
		t.Run("deleted", func(t *testing.T) {
			if n := sim.Damage(a.Name, "delete", fmt.Sprintf(`{"all":true,"prefix":%q}`, prefix)); n != 1 {
				t.Fatalf("deleted %d", n)
			}
			if err := get(ctx); !errors.Is(err, backend.ErrNotFound) {
				t.Errorf("Get of a lost object = %v", err)
			}
		})
	})
}
