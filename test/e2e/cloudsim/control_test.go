package cloudsim

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestControl(t *testing.T) {
	b := start(t, Group{Kind: KindDrive, Count: 2, Conditions: Conditions{Latency: Duration(5 * time.Millisecond)}}, Group{Kind: KindDisk, Count: 1})
	list := func(body []byte) []Account {
		t.Helper()
		var out []Account
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		return out
	}
	if got := list(b.ctl("GET", "/accounts", "", 200)); len(got) != 3 {
		t.Fatalf("accounts = %+v", got)
	}
	if got := list(b.ctl("GET", "/accounts/drive", "", 200)); len(got) != 2 || got[0].Kind != KindDrive {
		t.Errorf("a kind = %+v", got)
	}
	if got := b.report("disk-1"); got.Kind != KindDisk || got.Path == "" {
		t.Errorf("one account = %+v", got)
	}
	b.ctl("GET", "/accounts/nope", "", 404)
	b.ctl("PATCH", "/accounts/nope/conditions", `{}`, 404)

	// PATCH changes what it gives, PUT replaces, DELETE goes back to the
	// topology's.
	b.ctl("PATCH", "/accounts/drive/conditions", `{"errors":0.25}`, 200)
	b.ctl("PATCH", "/accounts/drive-1/conditions", `{"up":"20Mbit","jitter":"1ms"}`, 200)
	c := b.report("drive-1").Conditions
	if c.Errors != 0.25 || c.Up != 2_500_000 || time.Duration(c.Latency) != 5*time.Millisecond || time.Duration(c.Jitter) != time.Millisecond {
		t.Errorf("merged = %+v", c)
	}
	if c := b.report("drive-2").Conditions; c.Errors != 0.25 || c.Up != 0 {
		t.Errorf("drive-2 = %+v", c)
	}
	b.ctl("PUT", "/accounts/drive-1/conditions", `{"rpm":60}`, 200)
	if c := b.report("drive-1").Conditions; c.RPM != 60 || c.Errors != 0 || c.Latency != 0 {
		t.Errorf("replaced = %+v", c)
	}
	b.ctl("DELETE", "/accounts/all/conditions", "", 200)
	if c := b.report("drive-1").Conditions; c != (Conditions{Latency: Duration(5 * time.Millisecond)}) {
		t.Errorf("back to the topology's = %+v", c)
	}
	b.ctl("PATCH", "/accounts/drive-1/conditions", `{"errors":2}`, 400)
	b.ctl("PUT", "/accounts/drive-1/conditions", `{"errors":0.7,"hangs":0.7}`, 400)
	b.ctl("PATCH", "/accounts/drive-1/conditions", `{"colour":"blue"}`, 400)
	b.ctl("PATCH", "/accounts/drive-1/conditions", `{"latency":"soon"}`, 400)

	// Outages and revocation, and what the metrics make of them.
	b.ctl("PUT", "/accounts/drive-1/outage", `{"for":"1m","mode":"sideways"}`, 400)
	b.ctl("PUT", "/accounts/drive-1/outage", `{"mode":"error"}`, 400)
	b.ctl("PUT", "/accounts/drive-1/outage", `{"for":"1m","mode":"hang"}`, 200)
	b.ctl("PUT", "/accounts/all/revoked", "", 200)
	if r := b.report("disk-1"); r.Revoked {
		t.Error("a disk account revoked")
	}
	// A Drive account's grant comes back only by signing in again.
	b.ctl("DELETE", "/accounts/drive-2/revoked", "", 200)
	if r := b.report("drive-2"); !r.Revoked {
		t.Error("a Drive account's revocation lifted")
	}
	status, res := b.exchange(b.signIn("drive-2@cloudsim.test"))
	tok, _ := res["access_token"].(string)
	if status != 200 || tok == "" {
		t.Fatalf("drive-2 signed in again: %d %v", status, res)
	}
	b.gcall("GET", "/drive/v3/about", tok, nil)
	metrics := string(b.ctl("GET", "/metrics", "", 200))
	for _, want := range []string{
		`cloudsim_up{account="drive-1",kind="drive"} 0`,
		`cloudsim_up{account="drive-2",kind="drive"} 1`,
		`cloudsim_up{account="disk-1",kind="disk"} 1`,
		`cloudsim_requests_total{account="drive-2",kind="drive"} 2`,
		`cloudsim_delete_requests_total{account="drive-2",kind="drive"} 0`,
		`cloudsim_latency_seconds{account="drive-1",kind="drive"} 0.005`,
		`cloudsim_objects{account="disk-1",kind="disk"} 0`,
		"# TYPE cloudsim_faults_total counter",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in the metrics:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, `cloudsim_requests_total{account="disk-1"`) {
		t.Error("a disk account's requests")
	}
	b.ctl("DELETE", "/accounts/drive-1/outage", "", 200)
	if r := b.report("drive-1"); r.Outage != nil || !r.Revoked {
		t.Errorf("drive-1 = outage %+v, revoked %v", r.Outage, r.Revoked)
	}
	b.ctl("PUT", "/accounts/drive-1/outage", `{"for":"1m"}`, 200)
	if r := b.report("drive-1"); r.Outage == nil || r.Outage.Mode != OutageRefuse {
		t.Errorf("the default outage = %+v", r.Outage)
	}
	b.ctl("PUT", "/accounts/drive-2/conditions", `{"errors":1}`, 200)
	b.gcall("GET", "/drive/v3/about", tok, nil)
	if !strings.Contains(string(b.ctl("GET", "/metrics", "", 200)), `cloudsim_faults_total{account="drive-2",kind="drive",fault="error"} 1`) {
		t.Error("no fault in the metrics")
	}
	if got := list(b.ctl("DELETE", "/counters", "", 200)); got[1].Counters.Requests != 0 || len(got[1].Counters.Faults) != 0 {
		t.Errorf("after zeroing the counters = %+v", got[1].Counters)
	}
}

// TestDataFaults on a disk account: selections by count, share, prefix and
// time, the same with the same seed; each fault's effect on the files.
func TestDataFaults(t *testing.T) {
	b := start(t, Group{Kind: KindDisk, Count: 1})
	root := b.account("disk-1").Path
	write := func(key, content string, mod time.Time) {
		p := filepath.Join(root, filepath.FromSlash(key))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, mod, mod)
	}
	old, recent := time.Now().Add(-time.Hour), time.Now()
	for i := range 10 {
		write(fmt.Sprintf("blocks/%02d", i), strings.Repeat("b", 32), old)
		write(fmt.Sprintf("meta/%02d", i), strings.Repeat("m", 32), recent)
	}
	damage := func(fault, sel string, want int) Damage {
		t.Helper()
		var out []Damage
		json.Unmarshal(b.ctl("POST", "/accounts/disk-1/damage/"+fault, sel, want), &out)
		if want != 200 {
			return Damage{}
		}
		if len(out) != 1 || out[0].Account != "disk-1" || out[0].Fault != fault {
			t.Fatalf("%s %s = %+v", fault, sel, out)
		}
		return out[0]
	}
	read := func(key string) string {
		b, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(key)))
		return string(b)
	}

	// The same seed picks the same objects.
	st := b.sim.byName["disk-1"].store
	all, _ := st.objects()
	p1, _ := Selection{Count: 3, Seed: 7}.pick(all)
	p2, _ := Selection{Count: 3, Seed: 7}.pick(all)
	if fmt.Sprint(objectKeys(p1)) != fmt.Sprint(objectKeys(p2)) {
		t.Errorf("seed 7 picked %v, then %v", objectKeys(p1), objectKeys(p2))
	}

	d := damage("corrupt", `{"count":2,"prefix":"blocks/","seed":3}`, 200)
	if d.Affected != 2 {
		t.Errorf("corrupt = %+v", d)
	}
	for _, k := range d.Keys {
		if got := read(k); len(got) != 32 || got == strings.Repeat("b", 32) || !strings.HasPrefix(k, "blocks/") {
			t.Errorf("corrupted %s: %q", k, got)
		}
	}
	if d := damage("truncate", `{"percent":50,"prefix":"meta/"}`, 200); d.Affected != 5 {
		t.Errorf("truncate 50%% of 10 = %+v", d)
	} else if got := read(d.Keys[0]); got != strings.Repeat("m", 16) {
		t.Errorf("truncated %s: %q", d.Keys[0], got)
	}
	if d := damage("delete", fmt.Sprintf(`{"until":%q}`, time.Now().Add(-30*time.Minute).Format(time.RFC3339)), 200); d.Affected != 10 {
		t.Errorf("delete what is older than half an hour = %+v", d)
	}
	if objs, _ := st.objects(); len(objs) != 10 || !strings.HasPrefix(objs[0].Key, "meta/") {
		t.Errorf("left = %v", objectKeys(objs))
	}
	if d := damage("stale", `{"all":true}`, 200); d.Affected != 0 {
		t.Errorf("stale on a disk, which keeps no versions = %+v", d)
	}
	damage("delete", `{}`, 400)
	damage("melt", `{"all":true}`, 400)
	b.ctl("POST", "/accounts/disk-1/damage/delete", `{"all":true,"colour":"blue"}`, 400)
	if d := damage("wipe", `{}`, 200); d.Affected != 10 {
		t.Errorf("wipe = %+v", d)
	}
	if r := b.report("disk-1"); r.Objects != 0 || r.Stored != 0 {
		t.Errorf("after the wipe: %d objects, %d bytes", r.Objects, r.Stored)
	}
}

func objectKeys(objs []object) []string {
	var out []string
	for _, o := range objs {
		out = append(out, o.Key)
	}
	return out
}
