package scenarios

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// TestSmokeAccountsHaveASize: every account in the pool has a size the
// pool can count -- the disks and the OneDrive account report theirs, and
// the S3 and Drive accounts, which report none, were added with the
// topology's -- and TritonDrive
// refuses an S3 account without one, and clearing the size of an account
// that reports none (ADR-0014).
func TestSmokeAccountsHaveASize(t *testing.T) {
	r := bench.Start(t, "smoke", "accounts", "api")
	ctx := r.Ctx
	clouds, err := bench.CloudAccounts(ctx)
	if err != nil {
		r.Fatalf("cloudsim's accounts: %v", err)
	}
	p, err := bench.Pool(ctx)
	if err != nil {
		r.Fatalf("the pool: %v", err)
	}
	var s3 *runner.CloudAccount
	for i, c := range clouds {
		if c.Spare {
			continue
		}
		a, ok := p.Account(c.Name)
		if !ok {
			r.Fatalf("%s is not in the pool", c.Name)
		}
		r.T.Logf("%s: the provider reports %s, the pool may store %s", c.Name, mib(a.Total), mib(a.Quota))
		reports := c.Kind == "disk" || c.Kind == "onedrive"
		switch {
		case a.NeedsSize:
			r.Errorf("%s has no size", c.Name)
		case reports && (a.Total <= 0 || a.Quota != 0):
			r.Errorf("%s %s: reports %d, the pool may store %d; want its size, and all of it", c.Kind, c.Name, a.Total, a.Quota)
		case !reports && (a.Total != 0 || a.Quota != c.Size || c.Size == 0):
			r.Errorf("%s %s: reports %d, the pool may store %d; want no size reported, and the topology's %d", c.Kind, c.Name, a.Total, a.Quota, c.Size)
		}
		if c.Kind == "s3" && s3 == nil {
			s3 = &clouds[i]
		}
	}
	if s3 == nil {
		r.Fatalf("the smoke topology has no S3 account")
	}

	refused := func(what string, err error) {
		t.Helper()
		var e *runner.APIError
		if !errors.As(err, &e) || e.Status != http.StatusBadRequest || !strings.Contains(e.Body, "reports no size") {
			r.Errorf("%s: %v; want 400, reports no size", what, err)
		}
	}
	refused("an S3 account without a size", bench.API(ctx, "POST", "/api/accounts", map[string]any{"name": "sizeless", "provider": "s3",
		"settings": map[string]string{"endpoint": s3.Endpoint, "bucket": s3.Bucket, "region": s3.Region,
			"access_key": s3.AccessKey, "secret_key": s3.SecretKey, "path_style": "true"}}, nil))
	refused("clearing "+s3.Name+"'s size", bench.UpdateAccount(ctx, s3.Name, map[string]any{"quota": 0}))
	if p, err := bench.Pool(ctx); err != nil {
		r.Fatalf("the pool after: %v", err)
	} else if a, _ := p.Account(s3.Name); a.Quota != s3.Size {
		r.Errorf("%s may store %d after the refusal, want %d", s3.Name, a.Quota, s3.Size)
	}
}
