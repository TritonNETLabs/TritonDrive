package driver

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"
)

// TestSanity runs csi-sanity's identity and node tests against the driver
// over its socket. The driver has no controller service, which csi-sanity
// tests whatever the driver's capabilities say, and csi-sanity makes a
// volume with the controller to test that unpublishing removes the target
// path: TestPublish tests that.
func TestSanity(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "csi.sock")
	l, err := Listen("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	d := &Driver{NodeID: "node-1", Version: "test", Mounter: &fakeMounter{}, Log: slog.New(slog.DiscardHandler)}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- d.Serve(ctx, l) }()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("serving: %v", err)
		}
	}()

	cfg := sanity.NewTestConfig()
	cfg.Address = "unix:" + sock
	cfg.TargetPath = filepath.Join(dir, "target")
	cfg.StagingPath = filepath.Join(dir, "staging")
	sc := sanity.GinkgoTest(&cfg)
	RegisterFailHandler(Fail)
	suite, reporter := GinkgoConfiguration()
	suite.FocusStrings = []string{"Identity Service", "Node Service"}
	suite.SkipStrings = []string{"should remove target path"}
	passed := 0
	ReportAfterEach(func(r SpecReport) {
		if r.State == types.SpecStatePassed {
			passed++
		}
	})
	RunSpecs(t, "TritonDrive's CSI driver", suite, reporter)
	sc.Finalize()
	// Ten when written: three of the identity service, seven of the node
	// service. Fewer, and the focus no longer finds them.
	if passed < 10 {
		t.Errorf("%d of csi-sanity's tests passed; want its identity and node tests, 10", passed)
	}
}
