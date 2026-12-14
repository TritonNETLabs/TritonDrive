package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys/tangtest"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// alertHook is a webhook that keeps what it is sent, by path. fail answers
// 500 to that many requests to a path first.
type alertHook struct {
	srv  *httptest.Server
	mu   sync.Mutex
	got  map[string][]alert.Message // since the last take
	all  map[string][]alert.Message
	fail map[string]int
}

func newAlertHook(t *testing.T) *alertHook {
	h := &alertHook{got: map[string][]alert.Message{}, all: map[string][]alert.Message{}, fail: map[string]int{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.fail[r.URL.Path] > 0 {
			h.fail[r.URL.Path]--
			http.Error(w, "try later", http.StatusInternalServerError)
			return
		}
		var m alert.Message
		json.NewDecoder(r.Body).Decode(&m)
		h.got[r.URL.Path] = append(h.got[r.URL.Path], m)
		h.all[r.URL.Path] = append(h.all[r.URL.Path], m)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// take returns the titles a path was sent since the last take, sorted.
func (h *alertHook) take(path string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, m := range h.got[path] {
		out = append(out, m.Title)
	}
	delete(h.got, path)
	sort.Strings(out)
	return out
}

// failNext makes the next n requests to a path fail.
func (h *alertHook) failNext(path string, n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fail[path] = n
}

// last returns the last message a path was sent.
// await waits for path to be sent a message titled title, by the server's
// own loop.
func (h *alertHook) await(t *testing.T, path, title string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		h.mu.Lock()
		i := slices.IndexFunc(h.all[path], func(m alert.Message) bool { return m.Title == title })
		h.mu.Unlock()
		if i >= 0 {
			return
		}
	}
	t.Fatalf("%s was not sent %q", path, title)
}

func (h *alertHook) last(path string) alert.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	ms := h.all[path]
	if len(ms) == 0 {
		return alert.Message{}
	}
	return ms[len(ms)-1]
}

func (x *fixture) hookTo(h *alertHook, path string, urgentOnly bool) AlertChannel {
	x.t.Helper()
	c, err := x.s.AddAlertChannel(ctx, alert.Channel{Kind: alert.Webhook, URL: h.srv.URL + path, UrgentOnly: urgentOnly})
	if err != nil {
		x.t.Fatal(err)
	}
	return c
}

// alertsGot checks what each path was sent by the next check.
func (x *fixture) alertsGot(h *alertHook, want map[string][]string) {
	x.t.Helper()
	x.s.checkAlerts(ctx)
	for path, titles := range want {
		if got := h.take(path); !slices.Equal(got, titles) {
			x.t.Errorf("%s was sent %q; want %q", path, got, titles)
		}
	}
}

// waitAsked waits for a locked node to have asked its Tang servers.
func (x *fixture) waitAsked() {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !x.s.sec.asked.Load() {
		if time.Now().After(deadline) {
			x.t.Fatal("the Tang servers were not asked")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func closedPort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestAlertChannels (ADR-0050): administrators add channels, checked and
// refused in plain words; Settings shows them without their secrets; a
// test reaches one, saved or not; a change keeps the secrets left empty;
// a channel removed, or sent elsewhere, is told so first.
func TestAlertChannels(t *testing.T) {
	x := newFixture(t)
	tok := x.admin()
	h := newAlertHook(t)
	if _, err := x.s.AddAlertChannel(ctx, alert.Channel{Kind: alert.Ntfy, Topic: "bad topic"}); !errors.Is(err, ErrInvalid) ||
		err.Error() != "A topic is up to 64 letters, digits, - and _." {
		t.Fatalf("a bad topic: %v", err)
	}
	mail := alert.Channel{Kind: alert.Email, Host: "127.0.0.1", Port: closedPort(t), Security: alert.StartTLS, Username: "nas", Password: "app-password",
		From: "nas@example.com", To: []string{"kim@example.com"}}
	e, err := x.s.AddAlertChannel(ctx, mail)
	if err != nil {
		t.Fatal(err)
	}
	w := x.hookTo(h, "/hook/s3cret", false)
	if _, err := x.s.AddAlertChannel(ctx, alert.Channel{Kind: alert.Webhook, URL: h.srv.URL + "/hook/s3cret"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("the same webhook again: %v", err)
	}
	al, err := x.s.Alerts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(al)
	if len(al.Channels) != 2 || !al.Channels[0].PasswordSet || al.Channels[0].Password != "" || al.Channels[0].Label != "kim@example.com" ||
		al.Channels[1].URL != "http://"+strings.TrimPrefix(h.srv.URL, "http://")+"/…" || strings.Contains(string(raw), "app-password") || strings.Contains(string(raw), "s3cret") {
		t.Fatalf("Settings shows %s", raw)
	}

	// A test: the saved webhook, by its masked address; a mail server
	// that doesn't answer, in plain words.
	if err := x.s.TestAlertChannel(ctx, alert.Channel{ID: w.ID, Kind: alert.Webhook, URL: w.URL}); err != nil {
		t.Fatal(err)
	}
	if got := h.take("/hook/s3cret"); !slices.Equal(got, []string{"Test alert"}) {
		t.Fatalf("the test sent %q", got)
	}
	if err := x.s.TestAlertChannel(ctx, alert.Channel{ID: e.ID, Kind: alert.Email, Host: mail.Host, Port: mail.Port, Username: "nas", From: mail.From, To: mail.To}); !errors.Is(err, ErrUnavailable) ||
		err.Error() != net.JoinHostPort(mail.Host, strconv.Itoa(mail.Port))+" refused the connection: nothing is listening there" {
		t.Fatalf("a mail server that doesn't answer: %v", err)
	}

	// A change keeps the password left empty, and the same destination
	// is not told.
	ch, err := x.s.ChangeAlertChannel(ctx, tok, e.ID, alert.Channel{Kind: alert.Email, Host: mail.Host, Port: mail.Port, Username: "nas",
		From: "TritonDrive <nas@example.com>", To: mail.To, UrgentOnly: true})
	if err != nil || !ch.PasswordSet || !ch.UrgentOnly || ch.From != `"TritonDrive" <nas@example.com>` {
		t.Fatalf("changed: %+v, %v", ch, err)
	}
	if _, err := x.s.ChangeAlertChannel(ctx, tok, e.ID, alert.Channel{Kind: alert.Ntfy, Topic: "nas"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("another kind: %v", err)
	}
	var stored []alert.Channel
	raw, _, _ = x.s.setting(ctx, alertChannelsKey)
	json.Unmarshal(raw, &stored)
	if stored[0].Password != "app-password" || stored[1].URL != h.srv.URL+"/hook/s3cret" {
		t.Fatalf("stored: %+v", stored)
	}
	// A webhook sent elsewhere: the old address is told, by whom.
	if _, err := x.s.ChangeAlertChannel(ctx, tok, w.ID, alert.Channel{Kind: alert.Webhook, URL: h.srv.URL + "/hook/new"}); err != nil {
		t.Fatal(err)
	}
	if m := h.last("/hook/s3cret"); m.Title != "Alerts stopped here" || !strings.HasPrefix(m.Text, "admin changed this alert destination") {
		t.Fatalf("the old address was sent %+v", m)
	}
	if err := x.s.RemoveAlertChannel(ctx, tok, w.ID); err != nil {
		t.Fatal(err)
	}
	if m := h.last("/hook/new"); m.Title != "Alerts stopped here" || !strings.HasPrefix(m.Text, "admin removed this alert destination") {
		t.Fatalf("the removed address was sent %+v", m)
	}
	if err := x.s.RemoveAlertChannel(ctx, tok, w.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed twice: %v", err)
	}
	// The log, newest first: what went, and what failed.
	al, _ = x.s.Alerts(ctx)
	var log []string
	for _, r := range al.Log {
		res := "sent"
		if r.Results[0].Error != "" {
			res = "failed"
		}
		log = append(log, r.Title+": "+res)
	}
	if want := []string{"Alerts stopped here: sent", "Alerts stopped here: sent", "Test alert: failed", "Test alert: sent"}; !slices.Equal(log, want) {
		t.Fatalf("the log: %q; want %q", log, want)
	}
}

// TestAlertsForProblems (ADR-0050): problems are sent once they last their
// wait -- urgent ones to every channel, the others not to those that take
// urgent ones only -- then "Fixed:" when they go. A message no channel took
// is tried again. After a restart, a problem known from before and not
// found since is kept for a while, not called fixed; one found since is
// fixed at once.
func TestAlertsForProblems(t *testing.T) {
	x := newFixture(t)
	x.admin()
	var names, dirs []string
	for _, n := range accounts3 {
		names, dirs = append(names, n), append(dirs, x.folder(n))
	}
	if err := x.s.CreatePool(ctx, "home", names); err != nil {
		t.Fatal(err)
	}
	h := newAlertHook(t)
	x.hookTo(h, "/all", false)
	x.hookTo(h, "/urgent", true)
	x.clock.advance(alertSettle + time.Minute)
	x.alertsGot(h, map[string][]string{"/all": nil, "/urgent": nil})

	// A volume nearly full: a warning.
	if _, err := x.s.CreateVolume(ctx, "v", "parity", 1000); err != nil {
		t.Fatal(err)
	}
	x.write("v", "a.bin", make([]byte, 950))
	x.alertsGot(h, map[string][]string{"/all": {"Volume v is nearly full"}, "/urgent": nil})
	if m := h.last("/all"); m.Text != "It holds 950 B of its 1000 B limit. Raise the limit on the Volumes page, or delete files." ||
		m.Link != "https://nas.example.com/#/volumes" || m.Pool != "home" || m.Urgent {
		t.Errorf("the warning: %+v", m)
	}

	// Lost files: urgent. The urgent-only channel fails once, and gets it
	// at the next check.
	if _, err := x.s.CreateVolume(ctx, "w", "parity", 0); err != nil {
		t.Fatal(err)
	}
	before := map[string]bool{}
	for _, d := range dirs {
		for _, p := range shardFiles(t, d) {
			before[p] = true
		}
	}
	lost := make([]byte, 100)
	rand.Read(lost)
	x.write("w", "lost.bin", lost)
	var mine []string
	for _, d := range dirs {
		for _, p := range shardFiles(t, d) {
			if !before[p] {
				mine = append(mine, p)
			}
		}
	}
	sort.Strings(mine)
	if len(mine) != 3 {
		t.Fatalf("lost.bin's shards: %v; want three, one an account", mine)
	}
	for _, p := range mine[:2] {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := x.s.Scrub(ctx, false); err != nil {
		t.Fatal(err)
	}
	x.waitJobs()
	h.failNext("/urgent", 1)
	x.alertsGot(h, map[string][]string{"/all": {"Some files can't be read"}, "/urgent": nil})
	al, _ := x.s.Alerts(ctx)
	if r := al.Log[0]; r.Title != "Some files can't be read" || r.Results[1].Error == "" || !r.Results[1].Trying || r.Results[0].Sent == nil {
		t.Fatalf("after the first try: %+v", r)
	}
	x.alertsGot(h, map[string][]string{"/all": nil, "/urgent": {"Some files can't be read"}})
	al, _ = x.s.Alerts(ctx)
	if r := al.Log[0]; r.Results[1].Error != "" || r.Results[1].Trying || r.Results[1].Sent == nil {
		t.Fatalf("after the second: %+v", r)
	}

	// A task failing: after an hour.
	x.s.taskRan("light-scrub", errors.New("d3: no answer"))
	x.alertsGot(h, map[string][]string{"/all": nil})
	x.clock.advance(61 * time.Minute)
	x.alertsGot(h, map[string][]string{"/all": {"The daily check of the pool keeps failing"}, "/urgent": nil})
	if m := h.last("/all"); m.Text != "It has failed for an hour. The last error: d3: no answer" {
		t.Errorf("the task: %q", m.Text)
	}
	m := scrape(t, x.s)
	wantMetrics(t, m, "tritondrive_node_locked 0", `tritondrive_alerts_total{result="sent"} 4`, "tritondrive_pool_lost_blocks 1",
		`tritondrive_account_problem{account="d1",kind="refused"} 0`)

	// The lost file deleted: fixed, for both. (Before the restart, whose
	// first snapshot schedule would keep it in a snapshot.)
	v, err := x.s.Volume(ctx, "w")
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Remove(ctx, "lost.bin"); err != nil {
		t.Fatal(err)
	}
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: No file is missing data any more"}, "/urgent": {"Fixed: No file is missing data any more"}})
	if m := h.last("/urgent"); !m.Fixed || !m.Urgent || !strings.HasPrefix(m.Text, "“Some files can't be read” lasted ") {
		t.Errorf("fixed: %+v", m)
	}

	// A restart, after an account refused: it shows so again only once
	// used, so it isn't called fixed for a while. The task and the volume,
	// found since, are fixed at once.
	x.s.alerts.mu.Lock()
	err = x.s.update(ctx, func(tx systemstore.Tx) error {
		st, err := loadAlertState(tx)
		if err != nil {
			return err
		}
		sent := x.s.now()
		st.Problems["account-refused:d1"] = &alertProblem{Kind: "account-refused", Subject: "d1", Title: "Account d1 refuses its sign-in",
			Fixed: "Account d1 works again", Page: "accounts", Urgent: true, Since: sent, Sent: &sent}
		return saveAlertState(tx, st)
	})
	x.s.alerts.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	x.reopen()
	x.alertsGot(h, map[string][]string{"/all": nil, "/urgent": nil})
	x.s.taskRan("light-scrub", nil)
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: The daily check of the pool works again"}, "/urgent": nil})
	if err := x.s.SetVolumeQuota(ctx, "v", 10000); err != nil {
		t.Fatal(err)
	}
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: Volume v has room again"}})
	x.clock.advance(alertSettle + time.Minute)
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: Account d1 works again"}, "/urgent": {"Fixed: Account d1 works again"}})
	if al, _ := x.s.Alerts(ctx); len(al.Problems) != 0 {
		t.Errorf("problems left: %+v", al.Problems)
	}

	// Without channels, nothing is kept.
	x.s.taskRan("sweep", errors.New("no"))
	al, _ = x.s.Alerts(ctx)
	for _, c := range al.Channels {
		if err := x.s.RemoveAlertChannel(ctx, "", c.ID); err != nil {
			t.Fatal(err)
		}
	}
	x.s.checkAlerts(ctx)
	if _, ok, _ := x.s.setting(ctx, alertStateKey); ok {
		t.Error("state kept without channels")
	}
}

// TestAlertRecords: the pool's records not saved for hours is urgent.
func TestAlertRecords(t *testing.T) {
	x := newFixture(t)
	x.admin()
	x.pool(2)
	h := newAlertHook(t)
	x.hookTo(h, "/all", false)
	x.clock.advance(3 * time.Hour)
	x.alertsGot(h, map[string][]string{"/all": nil})
	x.clock.advance(2 * time.Hour)
	x.alertsGot(h, map[string][]string{"/all": {"The pool's records aren't being saved"}})
	if m := h.last("/all"); !m.Urgent || !strings.Contains(m.Text, "every hour, and last did 5 hours ago") {
		t.Errorf("the alert: %+v", m)
	}
}

// TestLockedAlert (ADR-0050): a node that starts locked says so at once,
// and every day while it lasts; once unlocked, that it is.
func TestLockedAlert(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "safe"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelAdmin}); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, x.s)
	h := newAlertHook(t)
	x.hookTo(h, "/phone", true)

	x.restart()
	x.mustBeLocked()
	x.waitAsked()
	x.alertsGot(h, map[string][]string{"/phone": {"TritonDrive is locked"}})
	if m := h.last("/phone"); m.Text != "Its files can't be reached until it's unlocked. It unlocks when an administrator signs in." || !m.Urgent || m.Link != "https://nas.example.com/#/" {
		t.Errorf("locked: %+v", m)
	}
	wantMetrics(t, scrape(t, x.s), "tritondrive_node_locked 1", "tritondrive_pool_up 0")
	x.alertsGot(h, map[string][]string{"/phone": nil})
	x.clock.advance(25 * time.Hour)
	x.alertsGot(h, map[string][]string{"/phone": {"Still: TritonDrive is locked"}})

	if _, _, err := x.s.UnlockWithPassword(ctx, "admin", "correct horse"); err != nil {
		t.Fatal(err)
	}
	// The pool's records were last saved a day ago, by this test's clock.
	x.alertsGot(h, map[string][]string{"/phone": {"Fixed: TritonDrive is unlocked", "The pool's records aren't being saved"}})
}

// TestLockedAlertWaitsForTang (ADR-0050): at Your network, a restart the
// Tang server unlocks sends nothing. One it can't is told once it has been
// asked, and "Fixed:" as soon as it answers again.
func TestLockedAlertWaitsForTang(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	srv := tangtest.New(t)
	if _, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL, srv.Signing().Thumbprint()); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.SetSecurity(ctx, tok, "correct horse", SecurityChoice{Level: keys.LevelNetwork}); err != nil {
		t.Fatal(err)
	}
	waitRotation(t, x.s)
	h := newAlertHook(t)
	x.hookTo(h, "/phone", true)

	x.restart()
	x.waitUnlocked()
	x.alertsGot(h, map[string][]string{"/phone": nil})

	srv.SetDown(true)
	x.restart()
	x.waitAsked()
	x.mustBeLocked()
	x.alertsGot(h, map[string][]string{"/phone": {"TritonDrive is locked"}})
	if m := h.last("/phone"); !strings.Contains(m.Text, "when a Tang server answers") {
		t.Errorf("locked: %+v", m)
	}
	srv.SetDown(false)
	x.waitUnlocked()
	x.alertsGot(h, map[string][]string{"/phone": {"Fixed: TritonDrive is unlocked"}})
}

// TestAlertRefusedAccount (ADR-0050): an account that refuses its key is
// urgent. Given a new key, it is told fixed at once, not at the next
// minute's check: a restart soon after would hold the fix back. With too
// few other accounts for a volume's protection, the pool says new files
// can't be saved to it, and after 10 minutes a warning does (ADR-0065).
func TestAlertRefusedAccount(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.ExtraProviders = []Provider{keyedAccounts} })
	x.admin()
	dir := t.TempDir()
	setKey(dir, "k1")
	if _, err := x.s.AddAccount(ctx, AccountRequest{Name: "keyed", Provider: keyedProvider, Quota: 1 << 30,
		Settings: map[string]string{"path": dir, "key": "k1"}}); err != nil {
		t.Fatal(err)
	}
	x.folder("disk1")
	x.folder("disk2")
	if err := x.s.CreatePool(ctx, "home", []string{"keyed", "disk1", "disk2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "v", "parity", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "m", "mirror", 0); err != nil {
		t.Fatal(err)
	}
	h := newAlertHook(t)
	x.hookTo(h, "/phone", true)
	x.hookTo(h, "/all", false)

	setKey(dir, "k2")
	// A write the account refuses; with no other account to go to, the
	// write fails too.
	v, err := x.s.Volume(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 1<<20) // not packed with small files: sent at once
	rand.Read(data)
	if err := v.WriteFile(ctx, "a.bin", data, 0o644); err == nil {
		t.Fatal("written with keyed refusing")
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ps, err := x.s.PoolStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(ps.Accounts, func(a Account) bool { return a.Name == "keyed" })
		if i >= 0 && ps.Accounts[i].Problem != nil && ps.Accounts[i].Problem.Kind == "refused" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("keyed is not refused: %+v", ps.Accounts)
		}
	}
	x.alertsGot(h, map[string][]string{"/phone": {"Account keyed refuses its sign-in"}, "/all": {"Account keyed refuses its sign-in"}})
	if m := h.last("/phone"); m.Subject != "keyed" || !m.Urgent || m.Link != "https://nas.example.com/#/accounts" ||
		m.Text != "Its storage refuses TritonDrive's key. Enter a new one on the Accounts page. Until then, the pool works without it, if enough other accounts take uploads." {
		t.Errorf("refused: %+v", m)
	}

	// Parity needs all three accounts; the mirror's two are there.
	ps, err := x.s.PoolStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []BlockedProfile{{Profile: "parity", Label: "Parity", Needs: 3, Taking: 2, Volumes: []string{"v"}}}
	if !reflect.DeepEqual(ps.Blocked, want) || ps.Health != "attention" {
		t.Fatalf("blocked = %+v, health %q; want %+v, attention", ps.Blocked, ps.Health, want)
	}
	x.clock.advance(9 * time.Minute)
	x.alertsGot(h, map[string][]string{"/phone": nil, "/all": nil})
	x.clock.advance(2 * time.Minute)
	x.alertsGot(h, map[string][]string{"/phone": nil, "/all": {"New files can't be saved to volume v"}})
	if m := h.last("/all"); m.Kind != "saving-blocked" || m.Subject != "parity" || m.Urgent || m.Link != "https://nas.example.com/#/pool" ||
		m.Text != "Their protection, Parity, needs 3 accounts that take uploads, and 2 do now. Copies to them fail until another account takes uploads again. "+
			"The Pool page says which accounts don't, and why. Adding an account to the pool lets them carry on." {
		t.Errorf("saving blocked: %+v", m)
	}

	if _, err := x.s.ChangeCredentials(ctx, "keyed", map[string]string{"key": "k2"}); err != nil {
		t.Fatal(err)
	}
	h.await(t, "/phone", "Fixed: Account keyed works again")
	x.alertsGot(h, map[string][]string{"/all": {"Fixed: Account keyed works again", "Fixed: New files can be saved to volume v again"}})
	if ps, err := x.s.PoolStatus(ctx); err != nil || len(ps.Blocked) != 0 {
		t.Fatalf("blocked = %+v, %v; want none", ps.Blocked, err)
	}
	if err := v.WriteFile(ctx, "b.bin", data[:200], 0o644); err != nil {
		t.Fatalf("written once keyed takes uploads again: %v", err)
	}
}

// TestImportKeepsAlertChannels (ADR-0050): the channels come with the
// pool to a new machine; what the old one sent, and knew, doesn't.
func TestImportKeepsAlertChannels(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	for _, n := range accounts3 {
		x.folder(n)
	}
	// The folders, as the new machine finds them.
	var dirs []string
	for _, n := range accounts3 {
		dirs = append(dirs, settingOf(t, x.s, n, "path"))
	}
	if err := x.s.CreatePool(ctx, "family", accounts3); err != nil {
		t.Fatal(err)
	}
	rk, err := x.s.AddRecoveryKey(ctx, tok, "correct horse", "")
	if err != nil {
		t.Fatal(err)
	}
	h := newAlertHook(t)
	c := x.hookTo(h, "/hook", false)
	if err := x.s.TestAlertChannel(ctx, alert.Channel{ID: c.ID, Kind: alert.Webhook}); err != nil {
		t.Fatal(err)
	}
	x.clock.advance(alertSettle + time.Minute)
	x.s.taskRan("sweep", errors.New("no"))
	x.clock.advance(61 * time.Minute)
	x.alertsGot(h, map[string][]string{"/hook": {"Clearing deleted data keeps failing", "Test alert"}})
	if err := x.s.Close(); err != nil {
		t.Fatal(err)
	}

	b, _ := importAs(t, dirs, rk.Key)
	al, err := b.s.Alerts(ctx)
	if err != nil || len(al.Channels) != 1 || al.Channels[0].ID != c.ID || len(al.Problems) != 0 || len(al.Log) != 0 {
		t.Fatalf("after the import: %+v, %v", al, err)
	}
	if err := b.s.TestAlertChannel(ctx, alert.Channel{ID: c.ID, Kind: alert.Webhook}); err != nil {
		t.Fatal(err)
	}
	if got := h.take("/hook"); !slices.Equal(got, []string{"Test alert"}) {
		t.Fatalf("the new machine's test: %q", got)
	}
}
