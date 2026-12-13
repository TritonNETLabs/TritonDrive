package scenarios

import (
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeWebDAVTopLevel: the WebDAV top level, /dav/, lists the share
// user's shares as folders, so one network drive reaches them all
// (ADR-0064). curl's PROPFIND, at /dav/ and at /dav with no redirect, and
// rclone, given the top level as its address, all list the bench's two
// shares; rclone lists a share through it as through the share's own
// address; nothing can be made there, and a PROPFIND to every depth is
// refused.
func TestSmokeWebDAVTopLevel(t *testing.T) {
	ctx := context.Background()
	res := runner.Result{Scenario: t.Name(), Group: "smoke", Protocol: "webdav", Client: "curl, rclone"}
	defer func() {
		res.Passed = !t.Failed()
		bench.Results.Add(res)
	}()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf(format, args...)
		if res.Error == "" {
			res.Error = t.Name() + ": a check failed"
		}
	}
	top, err := bench.WebDAVTopLevel(ctx, t)
	if err != nil {
		res.Error = err.Error()
		t.Fatal(err)
	}
	shares := []string{bench.Creds.Share, bench.Creds.Crossed}
	for _, c := range []struct {
		client string
		names  []string
	}{{"curl", top.Curl}, {"curl at /dav", top.NoSlash}, {"rclone", top.Rclone}} {
		for _, s := range shares {
			if !slices.Contains(c.names, s) {
				fail("%s lists %q at the top level, without the share %q", c.client, c.names, s)
			}
		}
	}
	slices.Sort(top.InShare)
	slices.Sort(top.Direct)
	if !reflect.DeepEqual(top.InShare, top.Direct) {
		fail("the share through the top level lists %q; with its own address, %q", top.InShare, top.Direct)
	}
	if top.MkdirErr == nil {
		fail("rclone made a folder at the top level")
	}
	if top.InfinityErr == nil {
		fail("a PROPFIND with Depth infinity at the top level was answered")
	}
}
