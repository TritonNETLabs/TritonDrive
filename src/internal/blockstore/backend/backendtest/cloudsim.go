package backendtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Cloudsim is the end-to-end bench's simulated clouds (test/e2e/cloudsim),
// reached through its control API at $TD_CLOUDSIM. Drivers run the contract
// suite against its accounts, and check how they report its faults, in the
// bench's conformance run (test/e2e/run.sh conformance); elsewhere
// NewCloudsim skips the test.
type Cloudsim struct {
	t    *testing.T
	base string
}

// CloudsimAccount is a simulated account: what a driver needs to reach it.
type CloudsimAccount struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Endpoint     string `json:"endpoint"`
	Region       string `json:"region"`
	Bucket       string `json:"bucket"`
	AccessKey    string `json:"access_key"`
	SecretKey    string `json:"secret_key"`
	Email        string `json:"email"`
	RefreshToken string `json:"refresh_token"`
	// Bin is what a OneDrive account's recycle bin holds.
	Bin int64 `json:"bin"`
}

// CloudsimGoogle is the OAuth client Drive accounts sign in with, and where
// cloudsim answers as Google.
type CloudsimGoogle struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	AuthURL      string `json:"auth_url"`
	TokenURL     string `json:"token_url"`
	APIBase      string `json:"api_base"`
}

// CloudsimMicrosoft is the app OneDrive accounts sign in with, and where
// cloudsim answers as Microsoft.
type CloudsimMicrosoft struct {
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret"`
	SecretExpires time.Time `json:"secret_expires"`
	AuthURL       string    `json:"auth_url"`
	TokenURL      string    `json:"token_url"`
	APIBase       string    `json:"api_base"`
}

// NewCloudsim connects to cloudsim, or skips the test without
// $TD_CLOUDSIM.
func NewCloudsim(t *testing.T) *Cloudsim {
	t.Helper()
	base := os.Getenv("TD_CLOUDSIM")
	if base == "" {
		t.Skip("TD_CLOUDSIM is not set; the e2e bench's conformance suite runs this against cloudsim")
	}
	return &Cloudsim{t: t, base: strings.TrimRight(base, "/")}
}

func (c *Cloudsim) call(method, path, body string, out any) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		c.t.Fatalf("cloudsim: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		c.t.Fatalf("cloudsim: %s %s: %s: %s", method, path, resp.Status, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			c.t.Fatalf("cloudsim: %s %s: %v", method, path, err)
		}
	}
}

// Account is the first account of a kind: s3, drive or onedrive.
func (c *Cloudsim) Account(kind string) CloudsimAccount {
	c.t.Helper()
	var list []CloudsimAccount
	c.call("GET", "/accounts/"+kind, "", &list)
	if len(list) == 0 {
		c.t.Skipf("cloudsim has no %s account", kind)
	}
	return list[0]
}

// Google is the OAuth client for Drive accounts.
func (c *Cloudsim) Google() CloudsimGoogle {
	c.t.Helper()
	var g CloudsimGoogle
	c.call("GET", "/google", "", &g)
	return g
}

// Microsoft is the app for OneDrive accounts.
func (c *Cloudsim) Microsoft() CloudsimMicrosoft {
	c.t.Helper()
	var m CloudsimMicrosoft
	c.call("GET", "/microsoft", "", &m)
	return m
}

// NewMicrosoftSecret ends the Microsoft app's client secret, as when it
// expires, and returns the app with the new one its administrator adds.
func (c *Cloudsim) NewMicrosoftSecret() CloudsimMicrosoft {
	c.t.Helper()
	var m CloudsimMicrosoft
	c.call("POST", "/microsoft/secret", "", &m)
	return m
}

// Report is an account as cloudsim reports it now.
func (c *Cloudsim) Report(account string) CloudsimAccount {
	c.t.Helper()
	var a CloudsimAccount
	c.call("GET", "/accounts/"+account, "", &a)
	return a
}

// Set changes an account's conditions, as JSON such as {"errors": 1},
// until the test ends.
func (c *Cloudsim) Set(t *testing.T, account, conditions string) {
	t.Helper()
	c.call("PATCH", "/accounts/"+account+"/conditions", conditions, nil)
	t.Cleanup(func() { c.call("DELETE", "/accounts/"+account+"/conditions", "", nil) })
}

// Outage takes an account down until the test ends: mode refuse, hang or
// error.
func (c *Cloudsim) Outage(t *testing.T, account, mode string) {
	t.Helper()
	c.call("PUT", "/accounts/"+account+"/outage", fmt.Sprintf(`{"for":"10m","mode":%q}`, mode), nil)
	t.Cleanup(func() { c.call("DELETE", "/accounts/"+account+"/outage", "", nil) })
}

// Revoke refuses an account's credentials until the test ends: an S3
// account's key is accepted again then. A Drive or OneDrive account's
// access is removed for good, as Google's and Microsoft's are: only signing
// in again gives it new tokens.
func (c *Cloudsim) Revoke(t *testing.T, account string) {
	t.Helper()
	c.call("PUT", "/accounts/"+account+"/revoked", "", nil)
	t.Cleanup(func() { c.Unrevoke(account) })
}

// Unrevoke lifts a revocation: an S3 account's key is accepted again; a
// Drive account's revoked grant stays revoked.
func (c *Cloudsim) Unrevoke(account string) {
	c.t.Helper()
	c.call("DELETE", "/accounts/"+account+"/revoked", "", nil)
}

// Wipe empties an account.
func (c *Cloudsim) Wipe(account string) {
	c.t.Helper()
	c.Damage(account, "wipe", "{}")
}

// Damage applies a data fault -- delete, corrupt, truncate, stale -- to the
// objects a selection picks, such as {"all": true, "prefix": "p/"}, and
// reports how many it affected.
func (c *Cloudsim) Damage(account, fault, selection string) int {
	c.t.Helper()
	var out []struct {
		Affected int `json:"affected"`
	}
	c.call("POST", "/accounts/"+account+"/damage/"+fault, selection, &out)
	n := 0
	for _, d := range out {
		n += d.Affected
	}
	return n
}
