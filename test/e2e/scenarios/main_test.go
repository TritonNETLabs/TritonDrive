// Package scenarios holds the end-to-end bench's scenarios (PLAN.md): Go
// tests with literal names, run from the client container against a
// running bench. TestMain sets TritonDrive up once, through its API, and
// writes the run's report after the scenarios.
package scenarios

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// bench is the running bench every scenario uses.
var bench *runner.Bench

// profile is the volume's redundancy profile.
const profile = "parity"

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()
	b, err := runner.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	if err := b.Bootstrap(ctx, profile); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: setting TritonDrive up:", b.Redact(err.Error()))
		return 1
	}
	b.Results.Profile = profile
	bench, crossed = b, b.Crossed()
	code := m.Run()
	if clouds, err := b.CloudAccounts(ctx); err == nil {
		b.Results.Clouds = clouds
	}
	if err := b.SaveMetrics(ctx, filepath.Join(b.Report, "tritond-metrics.txt")); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: TritonDrive's metrics:", b.Redact(err.Error()))
	}
	if err := b.Results.Write(b.Report); err != nil {
		fmt.Fprintln(os.Stderr, "e2e: writing the report:", err)
		return 1
	}
	fmt.Printf("e2e: report in %s\n", b.Report)
	return code
}
