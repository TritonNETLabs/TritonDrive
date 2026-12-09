package httpapi

import (
	"net/http"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

func TestSpeedTestAndPerformance(t *testing.T) {
	e := newEnv(t)
	e.signIn()
	e.folder("disk1")

	var res observability.SpeedTest
	e.call("POST", "/api/accounts/disk1/speedtest", nil, http.StatusOK, &res)
	if res.Error != "" || res.DownloadBps <= 0 || res.UploadBps <= 0 || res.Latency <= 0 || res.At.IsZero() {
		t.Fatalf("speed test = %+v", res)
	}
	e.call("POST", "/api/accounts/ghost/speedtest", nil, http.StatusNotFound, nil)

	var p server.Performance
	e.call("GET", "/api/performance", nil, http.StatusOK, &p)
	if len(p.Accounts) != 1 || p.Accounts[0].Name != "disk1" || p.Accounts[0].SpeedTest == nil ||
		p.Accounts[0].SpeedTest.UploadBps != res.UploadBps || len(p.Accounts[0].History) != 60 || len(p.Pool.History) != 60 {
		t.Fatalf("performance = %+v", p)
	}

	// Speeds are for administrators.
	e.browser().call("GET", "/api/performance", nil, http.StatusUnauthorized, nil)
	sso, provider, _ := newSSOEnv(t)
	bob := sso.browser()
	bob.sso(provider, "/api/auth/oidc/start", ssoBob)
	bob.call("GET", "/api/performance", nil, http.StatusForbidden, nil)
	bob.call("POST", "/api/accounts/disk1/speedtest", nil, http.StatusForbidden, nil)
}
