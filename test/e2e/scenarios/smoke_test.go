package scenarios

import (
	"context"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The smoke scenarios: every protocol TritonDrive serves, with the clients
// a person's machine uses, writes the smoke files, reads them back and
// checks every byte -- and the web app's API reads them too. They run in
// the order written here; the last checks the data reached the clouds.

func TestSmokeWebApp(t *testing.T) { bench.Smoke(t, bench.WebApp()) }

// TestSmokeWebAppUser: the share user, signed in to the web app with their
// own password, through its file browser (ADR-0051).
func TestSmokeWebAppUser(t *testing.T) { bench.Smoke(t, bench.WebAppUser(t)) }

func TestSmokeWebDAVCurl(t *testing.T) { bench.Smoke(t, bench.WebDAVCurl(t)) }

func TestSmokeSFTPOpenSSH(t *testing.T) { bench.Smoke(t, bench.SFTP(t)) }

func TestSmokeSMBKernel(t *testing.T) { bench.Smoke(t, bench.SMBKernel(t)) }

func TestSmokeSMBClient(t *testing.T) { bench.Smoke(t, bench.SMBClient(t)) }

func TestSmokeNFS42Kernel(t *testing.T) { bench.Smoke(t, bench.NFSKernel(t, "4.2")) }

func TestSmokeNFS41Kernel(t *testing.T) { bench.Smoke(t, bench.NFSKernel(t, "4.1")) }

func TestSmokeNFS3Kernel(t *testing.T) { bench.Smoke(t, bench.NFSKernel(t, "3")) }

func TestSmokeS3AWSCLI(t *testing.T) { bench.Smoke(t, bench.S3AWSCLI(t)) }

func TestSmokeS3Rclone(t *testing.T) { bench.Smoke(t, bench.S3Rclone(t)) }

// TestSmokeDataReachesTheClouds: once nothing waits to go up, every cloud
// account holds some of the data, by TritonDrive's count and by cloudsim's,
// and cloudsim answered TritonDrive's requests to every S3, Drive and
// OneDrive account.
func TestSmokeDataReachesTheClouds(t *testing.T) {
	ctx := context.Background()
	res := runner.Result{Scenario: t.Name(), Group: "smoke", Protocol: "clouds", Client: "tritond"}
	defer func() {
		res.Passed = !t.Failed()
		bench.Results.Add(res)
	}()
	var pool struct {
		Accounts []struct {
			Name   string `json:"name"`
			Shards int64  `json:"shards"`
		} `json:"accounts"`
		Packs *struct {
			WaitingBlocks int `json:"waiting_blocks"`
		} `json:"packs"`
	}
	start := time.Now()
	deadline := start.Add(3 * time.Minute)
	for {
		if err := bench.API(ctx, "GET", "/api/pool", nil, &pool); err != nil {
			res.Error = err.Error()
			t.Fatal(err)
		}
		waiting := pool.Packs != nil && pool.Packs.WaitingBlocks > 0
		empty := ""
		for _, a := range pool.Accounts {
			if a.Shards == 0 {
				empty = a.Name
			}
		}
		if !waiting && empty == "" && len(pool.Accounts) > 0 {
			break
		}
		if time.Now().After(deadline) {
			res.Error = "after 3 minutes, blocks still waited to go up, or account " + empty + " held nothing"
			t.Fatal(res.Error)
		}
		time.Sleep(2 * time.Second)
	}
	res.Write = time.Since(start).Seconds()
	clouds, err := bench.CloudAccounts(ctx)
	if err != nil {
		res.Error = err.Error()
		t.Fatal(err)
	}
	// cloudsim's own view: every account stores objects, and every one
	// TritonDrive reaches through cloudsim answered it.
	for _, c := range clouds {
		switch {
		case c.Objects == 0:
			res.Error = "cloudsim's " + c.Name + " stores nothing"
		case c.Kind != "disk" && c.Counters.Requests == 0:
			res.Error = "cloudsim's " + c.Name + " answered no requests"
		default:
			continue
		}
		t.Error(res.Error)
	}
}
