package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/onedrive"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Alerts (ADR-0050) tell administrators when something needs them: by
// email, through ntfy, or to a webhook. Every minute checkAlerts works out
// what is wrong (alertConditions). A problem that has lasted its wait is
// sent, an urgent one again every day while it lasts, and a "Fixed:"
// message when it goes. A message no channel took is tried again each
// minute for half an hour. The channels travel with the pool; what was
// sent stays with the node (ownSettings). The channels' secrets are kept as
// they are, not sealed: a locked node must still say so.

const (
	// alertChannelsKey is the setting holding the channels, as JSON.
	alertChannelsKey = "alert_channels"
	// alertStateKey holds the problems known and the messages still to
	// send; alertLogKey the latest messages, for Settings.
	alertStateKey = "alert_state"
	alertLogKey   = "alert_log"
	alertLogSize  = 50
	// alertRemind is how often an urgent problem is sent again.
	alertRemind = 24 * time.Hour
	// alertTries is how many checks try a message before it is given up.
	alertTries = 30
	// alertSettle is how long after the pool opens a problem known from
	// before, and not found since, is kept: what the node knows of its
	// accounts and Tang servers starts again with it.
	alertSettle = 10 * time.Minute
)

// changesLate is how long changes may wait on this machine for the
// accounts before it is urgent (ADR-0066); a variable for the tests.
var changesLate = 10 * time.Minute

// alertEvery is how often the alerts are checked.
var alertEvery = time.Minute

// alertProblem is a problem known, as kept.
type alertProblem struct {
	Kind    string    `json:"kind"`
	Subject string    `json:"subject,omitempty"`
	Title   string    `json:"title"`
	Fixed   string    `json:"fixed"`
	Page    string    `json:"page,omitempty"`
	Urgent  bool      `json:"urgent"`
	Since   time.Time `json:"since"`
	// Sent is when its alert, or its latest reminder, went; nil while it
	// waits.
	Sent *time.Time `json:"sent,omitempty"`
}

// alertOut is a message still to send to some channels.
type alertOut struct {
	ID       string        `json:"id"`
	Message  alert.Message `json:"message"`
	Channels []string      `json:"channels"`
	Tries    int           `json:"tries"`
}

type alertState struct {
	Problems map[string]*alertProblem `json:"problems"`
	Outbox   []alertOut               `json:"outbox,omitempty"`
}

// AlertResult is how a message went to one channel.
type AlertResult struct {
	Channel string     `json:"channel"`
	Kind    string     `json:"kind"`
	Label   string     `json:"label"`
	Sent    *time.Time `json:"sent,omitempty"`
	Error   string     `json:"error,omitempty"`
	// Trying is set while it is tried again each minute.
	Trying bool `json:"trying,omitempty"`
}

// AlertRecord is a message sent, for Settings.
type AlertRecord struct {
	ID string `json:"id"`
	alert.Message
	Test    bool          `json:"test,omitempty"`
	Results []AlertResult `json:"results"`
}

// AlertChannel is a channel as Settings shows it: without its secrets.
type AlertChannel struct {
	alert.Channel
	Label       string `json:"label"`
	PasswordSet bool   `json:"password_set,omitempty"`
	TokenSet    bool   `json:"token_set,omitempty"`
}

// AlertProblem is a problem known, for Settings.
type AlertProblem struct {
	Kind    string     `json:"kind"`
	Subject string     `json:"subject,omitempty"`
	Title   string     `json:"title"`
	Urgent  bool       `json:"urgent"`
	Since   time.Time  `json:"since"`
	Sent    *time.Time `json:"sent,omitempty"`
}

// Alerts is Settings' view of alerts.
type Alerts struct {
	Channels []AlertChannel `json:"channels"`
	Problems []AlertProblem `json:"problems"`
	Log      []AlertRecord  `json:"log"`
}

// alertsRun is the alerts' loop and what it knows in memory.
type alertsRun struct {
	mu       sync.Mutex // one check at a time
	stop     context.CancelFunc
	done     chan struct{}
	sender   alert.Sender
	openedAt atomic.Int64  // when the pool last opened, Unix nanoseconds
	kick     chan struct{} // a check now, not at the next tick
	// seenAt is when each problem was last found since the start, under mu.
	seenAt map[string]time.Time

	tasksMu sync.Mutex
	failing map[string]taskFailure // maintenance tasks whose last run failed

	sent, failed atomic.Uint64
}

type taskFailure struct {
	since time.Time
	err   error
}

// ---- Stored ----------------------------------------------------------------------

func alertChannels(tx systemstore.Tx) ([]alert.Channel, error) {
	raw, ok, err := tx.Setting(alertChannelsKey)
	if err != nil || !ok {
		return nil, err
	}
	var out []alert.Channel
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("the alert channels: %w", err)
	}
	return out, nil
}

func setAlertChannels(tx systemstore.Tx, cs []alert.Channel) error {
	if len(cs) == 0 {
		return tx.DeleteSetting(alertChannelsKey)
	}
	raw, err := json.Marshal(cs)
	if err != nil {
		return err
	}
	return tx.SetSetting(alertChannelsKey, raw)
}

func loadAlertState(tx systemstore.Tx) (alertState, error) {
	st := alertState{Problems: map[string]*alertProblem{}}
	raw, ok, err := tx.Setting(alertStateKey)
	if err != nil || !ok {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return alertState{Problems: map[string]*alertProblem{}}, fmt.Errorf("the alerts' state: %w", err)
	}
	if st.Problems == nil {
		st.Problems = map[string]*alertProblem{}
	}
	return st, nil
}

func saveAlertState(tx systemstore.Tx, st alertState) error {
	if len(st.Problems) == 0 && len(st.Outbox) == 0 {
		return tx.DeleteSetting(alertStateKey)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return tx.SetSetting(alertStateKey, raw)
}

func alertLog(tx systemstore.Tx) ([]AlertRecord, error) {
	raw, ok, err := tx.Setting(alertLogKey)
	if err != nil || !ok {
		return nil, err
	}
	var out []AlertRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("the alert log: %w", err)
	}
	return out, nil
}

// changeLog changes the log in one unit of work: the loop and Settings
// both write it.
func (s *Server) changeLog(ctx context.Context, fn func([]AlertRecord) []AlertRecord) error {
	return s.update(ctx, func(tx systemstore.Tx) error {
		log, err := alertLog(tx)
		if err != nil {
			log = nil // a log that cannot be read starts again
		}
		log = fn(log)
		if len(log) > alertLogSize {
			log = log[len(log)-alertLogSize:]
		}
		raw, err := json.Marshal(log)
		if err != nil {
			return err
		}
		return tx.SetSetting(alertLogKey, raw)
	})
}

func newAlertID() string {
	id := make([]byte, 8)
	rand.Read(id)
	return hex.EncodeToString(id)
}

// ---- The loop -------------------------------------------------------------------------

// startAlerts starts the loop, at the end of Open, locked or not.
func (s *Server) startAlerts() {
	s.alerts.failing = map[string]taskFailure{}
	s.alerts.seenAt = map[string]time.Time{}
	// A task that failed before a restart fails until it next succeeds.
	var st alertState
	if err := s.view(s.bg, func(tx systemstore.Tx) (err error) { st, err = loadAlertState(tx); return err }); err == nil {
		for _, p := range st.Problems {
			if p.Kind == "task" {
				s.alerts.failing[p.Subject] = taskFailure{since: p.Since, err: errors.New("it failed before TritonDrive restarted")}
			}
		}
	}
	ctx, cancel := context.WithCancel(s.bg)
	s.alerts.stop, s.alerts.done = cancel, make(chan struct{})
	go func() {
		defer close(s.alerts.done)
		t := time.NewTicker(alertEvery)
		defer t.Stop()
		for {
			s.checkAlerts(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-s.alerts.kick:
			}
		}
	}()
}

// stopAlerts stops the loop, for Close.
func (s *Server) stopAlerts() {
	if s.alerts.stop != nil {
		s.alerts.stop()
		<-s.alerts.done
	}
}

// alertsNow has the loop check at once, as when the node unlocks.
func (s *Server) alertsNow() {
	select {
	case s.alerts.kick <- struct{}{}:
	default: // one is due already
	}
}

// poolOpened marks when the pool opened, for alertSettle.
func (s *Server) poolOpened() { s.alerts.openedAt.Store(s.now().UnixNano()) }

// taskRan is told of every maintenance task's run.
func (s *Server) taskRan(task string, err error) {
	s.alerts.tasksMu.Lock()
	defer s.alerts.tasksMu.Unlock()
	if err == nil {
		delete(s.alerts.failing, task)
		return
	}
	f, ok := s.alerts.failing[task]
	if !ok {
		f.since = s.now()
	}
	f.err = err
	s.alerts.failing[task] = f
}

// checkAlerts sends what is due: new problems that lasted their wait,
// reminders, "Fixed:" messages, and messages to try again.
func (s *Server) checkAlerts(ctx context.Context) {
	s.alerts.mu.Lock()
	defer s.alerts.mu.Unlock()
	var chans []alert.Channel
	var st alertState
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		if chans, err = alertChannels(tx); err != nil {
			return err
		}
		st, err = loadAlertState(tx)
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("reading the alerts failed", "err", err)
		}
		return
	}
	if len(chans) == 0 {
		// Nobody to tell: problems are seen afresh once someone is.
		if len(st.Problems) > 0 || len(st.Outbox) > 0 {
			s.saveAlerts(ctx, alertState{})
		}
		return
	}
	before, _ := json.Marshal(st)
	conds, unsure, err := s.alertConditions(ctx, st.Problems)
	if err == nil {
		s.problemsNow(ctx, &st, chans, conds, unsure)
	} else if ctx.Err() == nil {
		s.log.Warn("checking for problems to alert about failed", "err", err)
	}
	s.deliver(ctx, chans, &st)
	if after, _ := json.Marshal(st); string(after) != string(before) {
		s.saveAlerts(ctx, st)
	}
}

func (s *Server) saveAlerts(ctx context.Context, st alertState) {
	if err := s.update(ctx, func(tx systemstore.Tx) error { return saveAlertState(tx, st) }); err != nil && ctx.Err() == nil {
		s.log.Warn("saving the alerts' state failed", "err", err)
	}
}

// problemsNow compares the problems found with those known, and queues
// what is due.
func (s *Server) problemsNow(ctx context.Context, st *alertState, chans []alert.Channel, conds []alertCond, unsure map[string]bool) {
	now := s.now()
	var msgs []alert.Message
	seen := map[string]bool{}
	for _, c := range conds {
		seen[c.key] = true
		s.alerts.seenAt[c.key] = now
		p := st.Problems[c.key]
		if p == nil {
			p = &alertProblem{Kind: c.kind, Subject: c.subject, Since: now}
			if !c.since.IsZero() && c.since.Before(now) {
				p.Since = c.since
			}
			st.Problems[c.key] = p
		}
		p.Title, p.Fixed, p.Page, p.Urgent = c.title, c.fixed, c.page, c.urgent
		switch {
		case p.Sent == nil && now.Sub(p.Since) >= c.wait:
			msgs = append(msgs, s.alertMessage(ctx, c, ""))
			p.Sent = &now
		case p.Sent != nil && c.urgent && now.Sub(*p.Sent) >= alertRemind:
			msgs = append(msgs, s.alertMessage(ctx, c, "Still: "))
			p.Sent = &now
		}
	}
	for _, key := range slices.Sorted(maps.Keys(st.Problems)) {
		p := st.Problems[key]
		if seen[key] || unsure[key] {
			continue
		}
		delete(st.Problems, key)
		delete(s.alerts.seenAt, key)
		if p.Sent != nil {
			msgs = append(msgs, s.alertMessage(ctx, alertCond{kind: p.Kind, subject: p.Subject, urgent: p.Urgent, page: p.Page,
				title: "Fixed: " + p.Fixed, text: fmt.Sprintf("“%s” lasted %s.", p.Title, lasted(now.Sub(p.Since)))}, "", true))
		}
	}
	for _, m := range msgs {
		s.queueAlert(ctx, st, chans, m, false)
	}
}

// alertMessage makes a condition's message.
func (s *Server) alertMessage(ctx context.Context, c alertCond, prefix string, fixed ...bool) alert.Message {
	m := alert.Message{Kind: c.kind, Subject: c.subject, Title: prefix + c.title, Text: c.text, Urgent: c.urgent,
		Fixed: len(fixed) > 0 && fixed[0], Time: s.now()}
	if rec, ok, err := s.poolRecord(ctx); err == nil && ok {
		m.Pool = rec.Name
	}
	if u := strings.TrimSuffix(s.cfg.PublicURL, "/"); u != "" {
		m.Link = u + "/#/" + c.page
	}
	return m
}

// queueAlert logs a message and queues it for the channels that want it.
func (s *Server) queueAlert(ctx context.Context, st *alertState, chans []alert.Channel, m alert.Message, test bool) {
	rec := AlertRecord{ID: newAlertID(), Message: m, Test: test}
	var ids []string
	for _, c := range chans {
		if c.Wants(m) {
			ids = append(ids, c.ID)
			rec.Results = append(rec.Results, AlertResult{Channel: c.ID, Kind: c.Kind, Label: c.Label(), Trying: true})
		}
	}
	if len(ids) == 0 {
		return
	}
	s.log.Info("alert", "title", m.Title, "kind", m.Kind, "subject", m.Subject)
	if err := s.changeLog(ctx, func(log []AlertRecord) []AlertRecord { return append(log, rec) }); err != nil && ctx.Err() == nil {
		s.log.Warn("logging an alert failed", "err", err)
	}
	st.Outbox = append(st.Outbox, alertOut{ID: rec.ID, Message: m, Channels: ids})
}

// deliver tries the messages waiting.
func (s *Server) deliver(ctx context.Context, chans []alert.Channel, st *alertState) {
	if len(st.Outbox) == 0 {
		return
	}
	var left []alertOut
	for _, o := range st.Outbox {
		o.Tries++
		var still []string
		results := map[string]AlertResult{}
		for _, id := range o.Channels {
			i := slices.IndexFunc(chans, func(c alert.Channel) bool { return c.ID == id })
			if i < 0 {
				continue // removed meanwhile
			}
			c := chans[i]
			err := s.alerts.sender.Send(ctx, c, o.Message)
			if ctx.Err() != nil {
				still = append(still, id) // stopping: tried again at the next start
				continue
			}
			r := AlertResult{Channel: id, Kind: c.Kind, Label: c.Label()}
			switch {
			case err == nil:
				now := s.now()
				r.Sent = &now
				s.alerts.sent.Add(1)
			case o.Tries < alertTries:
				r.Error, r.Trying = err.Error(), true
				still = append(still, id)
				if o.Tries == 1 {
					s.log.Warn("sending an alert failed; it is tried again each minute", "to", c.Label(), "title", o.Message.Title, "err", err)
				}
			default:
				r.Error = err.Error()
				s.alerts.failed.Add(1)
				s.log.Error("sending an alert failed; given up", "to", c.Label(), "title", o.Message.Title, "err", err)
			}
			results[id] = r
		}
		if len(results) > 0 {
			err := s.changeLog(ctx, func(log []AlertRecord) []AlertRecord {
				for i := range log {
					if log[i].ID != o.ID {
						continue
					}
					for j, r := range log[i].Results {
						if nr, ok := results[r.Channel]; ok {
							log[i].Results[j] = nr
						}
					}
				}
				return log
			})
			if err != nil && ctx.Err() == nil {
				s.log.Warn("logging an alert failed", "err", err)
			}
		}
		if o.Channels = still; len(still) > 0 {
			left = append(left, o)
		}
	}
	st.Outbox = left
}

// lasted says how long something lasted, roughly.
func lasted(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return "a minute"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	case d < 2*time.Hour:
		return "an hour"
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}

// every says how often, after "every": "15 minutes", "hour".
func every(d time.Duration) string {
	switch {
	case d == time.Hour:
		return "hour"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return fmt.Sprintf("%d hours", int(d/time.Hour))
}

// ---- What is wrong -------------------------------------------------------------------

// alertCond is a problem found.
type alertCond struct {
	key, kind, subject string
	urgent             bool
	// wait is how long it must last before it is sent, from since when
	// that is known, else from when it is first found.
	wait               time.Duration
	since              time.Time
	title, text, fixed string
	// page is the web app's page to look at.
	page string
}

// taskNames says what each maintenance task does, for people. The
// snapshot task is the pool's records, a problem of its own.
var taskNames = map[string]string{
	"usage-refresh": "Checking how full the accounts are",
	"drain":         "Draining an account",
	"rebalance":     "Rebalancing",
	"wake-rested":   "Repairing what was written while an account rested",
	"light-scrub":   "The daily check of the pool",
	"deep-scrub":    "The monthly full check of the pool",
	"sweep":         "Clearing deleted data",
	"compact":       "Tidying packs of small files",
}

// alertConditions finds what is wrong. unsure names the problems known
// whose state cannot be told now: they are kept as they are.
func (s *Server) alertConditions(ctx context.Context, known map[string]*alertProblem) (conds []alertCond, unsure map[string]bool, err error) {
	unsure = map[string]bool{}
	if s.Locked() {
		// Nothing else can be told while locked.
		for k := range known {
			unsure[k] = k != "locked"
		}
		if s.cfg.Keeper != nil && !s.sec.asked.Load() {
			// Its Tang servers may unlock it in a moment: no alert for that.
			unsure["locked"] = true
			return nil, unsure, nil
		}
		text := "Its files can't be reached until it's unlocked. "
		if why := s.UnlockError(); why != "" {
			text = "It was unlocked, but its pool didn't open. It tries again every few seconds. The last error: " + why
		} else if k := s.cfg.Keeper; k == nil {
			text += "It unlocks once it has started."
		} else if lvl, also := k.Level(); lockedHow(lvl, also) != "" {
			text += sentence(lockedHow(lvl, also))
		} else {
			text += "Its key file is missing: a recovery key or passphrase unlocks it."
		}
		return []alertCond{{key: "locked", kind: "locked", urgent: true, title: "TritonDrive is locked", text: text,
			fixed: "TritonDrive is unlocked"}}, unsure, nil
	}
	rec, ok, err := s.poolRecord(ctx)
	if err != nil || !ok {
		return nil, unsure, err
	}
	ps, err := s.PoolStatus(ctx)
	if err != nil {
		return nil, nil, err
	}
	now := s.now()
	if opened := time.Unix(0, s.alerts.openedAt.Load()); now.Sub(opened) < alertSettle {
		// A problem known from before the pool opened, and not found since,
		// may only not show yet: an account shows it refuses once used.
		for k := range known {
			if k != "locked" && s.alerts.seenAt[k].Before(opened) {
				unsure[k] = true
			}
		}
	}
	add := func(c alertCond) { conds = append(conds, c) }

	if ps.LostBlocks > 0 {
		add(alertCond{key: "files-lost", kind: "files-lost", urgent: true, page: "pool",
			title: "Some files can't be read",
			text:  "Some of their data can't be rebuilt: too few copies of it are left. The Pool page lists the files.",
			fixed: "No file is missing data any more"})
	}
	last := rec.Created
	if ps.LastSnapshot != nil {
		last = *ps.LastSnapshot
	}
	if late := max(2*time.Hour, 4*s.cfg.SnapshotEvery); now.Sub(last) >= late {
		add(alertCond{key: "records", kind: "records", urgent: true, page: "pool",
			title: "The pool's records aren't being saved",
			text: fmt.Sprintf("TritonDrive saves the pool's records to your accounts every %s, and last did %s ago. "+
				"They're what brings the pool back on a new machine. Check the accounts on the Pool page.",
				every(s.cfg.SnapshotEvery), lasted(now.Sub(last))),
			fixed: "The pool's records are saved again"})
	}
	// Measured on the journal's own clock: how long changes have really
	// waited (ADR-0066).
	if c := ps.Changes; c != nil && c.Since != nil {
		if waited := time.Since(*c.Since); waited >= changesLate {
			add(alertCond{key: "changes", kind: "changes", urgent: true, page: "pool",
				title: "Recent changes are only on this machine",
				text: fmt.Sprintf("Changes to files, shares and users from the last %s haven't reached your accounts. "+
					"If this machine were lost, they would be lost too. TritonDrive keeps trying. Check the accounts on the Pool page.",
					lasted(waited)),
				fixed: "Recent changes reach your accounts again"})
		}
	}

	accountTrouble := false
	for _, a := range ps.Accounts {
		switch {
		case a.Problem != nil && a.Problem.Kind == "refused":
			accountTrouble = true
			how := "Its storage refuses TritonDrive's key. Enter a new one on the Accounts page."
			switch {
			case a.Provider == "gdrive":
				how = "Google refuses TritonDrive's access to it. Sign in to it again on the Accounts page."
			case a.Provider == onedrive.Provider && strings.Contains(a.Problem.Message, onedrive.SecretRefused):
				how = "Microsoft refuses the app's client secret: it has expired, or was replaced. Enter a new one in Settings, under OneDrive sign-in. The account needs no new sign-in."
			case a.Provider == onedrive.Provider:
				how = "Microsoft refuses TritonDrive's access to it. Sign in to it again on the Accounts page."
			}
			add(alertCond{key: "account-refused:" + a.Name, kind: "account-refused", subject: a.Name, urgent: true, page: "accounts",
				title: fmt.Sprintf("Account %s refuses its sign-in", a.Name),
				text:  how + " Until then, the pool works without it, if enough other accounts take uploads.",
				fixed: fmt.Sprintf("Account %s works again", a.Name)})
		case a.Problem != nil:
			accountTrouble = true
			add(alertCond{key: "account-unreachable:" + a.Name, kind: "account-unreachable", subject: a.Name, wait: 15 * time.Minute, page: "accounts",
				title: fmt.Sprintf("Account %s isn't answering", a.Name),
				text:  "It has failed or not answered for 15 minutes. The pool works without it meanwhile, if enough other accounts take uploads. The last error: " + clip(a.Problem.Message, 300),
				fixed: fmt.Sprintf("Account %s answers again", a.Name)})
		}
		if a.Full {
			accountTrouble = true
			add(alertCond{key: "account-full:" + a.Name, kind: "account-full", subject: a.Name, page: "accounts",
				title: fmt.Sprintf("Account %s is full", a.Name),
				text:  "New data goes to the other accounts, if there are enough of them. To give the pool more room, add an account, or give this one more on the Accounts page.",
				fixed: fmt.Sprintf("Account %s has room again", a.Name)})
		}
	}
	// Volumes whose new files can't be saved (ADR-0065): told even when an
	// account's trouble is why, as copies to them fail meanwhile. Tasks
	// that fail meanwhile are its doing.
	for _, b := range ps.Blocked {
		accountTrouble = true
		what := "volume " + b.Volumes[0]
		if len(b.Volumes) > 1 {
			what = "volumes " + list(b.Volumes)
		}
		add(alertCond{key: "saving-blocked:" + b.Profile, kind: "saving-blocked", subject: b.Profile, wait: 10 * time.Minute, page: "pool",
			title: "New files can't be saved to " + what,
			text: fmt.Sprintf("Their protection, %s, needs %s that take uploads, and %d do now. "+
				"Copies to them fail until another account takes uploads again. The Pool page says which accounts don't, and why. "+
				"Adding an account to the pool lets them carry on.", b.Label, count(b.Needs, "account", "accounts"), b.Taking),
			fixed: "New files can be saved to " + what + " again"})
	}
	oneDrive := slices.ContainsFunc(ps.Accounts, func(a Account) bool { return a.Provider == onedrive.Provider })
	if c, ok := s.microsoftSecretAlert(ctx, now, oneDrive); ok {
		add(c)
	}
	if c, ok := s.signInAlert(); ok {
		add(c)
	}
	// With an account in trouble, missing copies and failing tasks are
	// its doing: told about the account alone.
	troubled := func(key string) bool {
		if accountTrouble && known[key] != nil {
			unsure[key] = true
		}
		return accountTrouble
	}

	if ps.DegradedBlocks > 0 && !troubled("unprotected") {
		add(alertCond{key: "unprotected", kind: "unprotected", wait: time.Hour, page: "pool",
			title: "Some data has fewer copies than it should",
			text:  "Repair normally fixes this within minutes, but it hasn't for an hour. Check the accounts on the Pool page.",
			fixed: "Every piece of data has all its copies again"})
	}

	var vols []volumeUse
	if f, err := s.FS(); err == nil {
		vs, err := f.Volumes(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, v := range vs {
			vols = append(vols, volumeUse{v.Name, v.Profile, v.Used, v.Quota})
		}
	}
	// Full from 90%; no longer from below 85%, so it doesn't come and go.
	full := func(key string, used, size int64) bool {
		if size <= 0 {
			return false
		}
		limit := 0.90
		if known[key] != nil {
			limit = 0.85
		}
		return float64(used) >= limit*float64(size)
	}
	if sp := ps.Space; sp != nil && sp.Room >= 0 {
		var used int64
		for _, v := range vols {
			if v.profile == sp.Profile {
				used += v.used
			}
		}
		if full("pool-full", used, used+sp.Room) {
			text := fmt.Sprintf("It has room for %s more. Add an account, or delete files you don't need.", alert.FormatBytes(sp.Room))
			if sp.After > sp.Room {
				text = fmt.Sprintf("It has room for %s more. Rebalancing on the Pool page would make room for %s; adding an account, for more.",
					alert.FormatBytes(sp.Room), alert.FormatBytes(sp.After))
			}
			add(alertCond{key: "pool-full", kind: "pool-full", page: "pool", title: "The pool is nearly full", text: text,
				fixed: "The pool has room again"})
		}
	}
	for _, v := range vols {
		key := "volume-full:" + v.name
		if full(key, v.used, v.quota) {
			add(alertCond{key: key, kind: "volume-full", subject: v.name, page: "volumes",
				title: fmt.Sprintf("Volume %s is nearly full", v.name),
				text:  fmt.Sprintf("It holds %s of its %s limit. Raise the limit on the Volumes page, or delete files.", alert.FormatBytes(v.used), alert.FormatBytes(v.quota)),
				fixed: fmt.Sprintf("Volume %s has room again", v.name)})
		}
	}

	conds = append(conds, s.tangConditions(ctx, known, unsure)...)
	conds = append(conds, s.moveConditions(troubled)...)

	s.alerts.tasksMu.Lock()
	failing := maps.Clone(s.alerts.failing)
	s.alerts.tasksMu.Unlock()
	for _, task := range slices.Sorted(maps.Keys(failing)) {
		name, ok := taskNames[task]
		if !ok || troubled("task:"+task) {
			continue
		}
		f := failing[task]
		add(alertCond{key: "task:" + task, kind: "task", subject: task, wait: time.Hour, since: f.since, page: "pool",
			title: name + " keeps failing",
			text:  fmt.Sprintf("It has failed for %s. The last error: %s", lasted(now.Sub(f.since)), clip(f.err.Error(), 300)),
			fixed: name + " works again"})
	}
	return conds, unsure, nil
}

type volumeUse struct {
	name, profile string
	used, quota   int64
}

// tangConditions finds Tang servers that don't answer, or whose keys
// changed unsigned.
func (s *Server) tangConditions(ctx context.Context, known map[string]*alertProblem, unsure map[string]bool) []alertCond {
	var ts []tangServer
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { ts, err = tangServers(tx); return err }); err != nil {
		for k := range known {
			if strings.HasPrefix(k, "tang:") {
				unsure[k] = true
			}
		}
		return nil
	}
	var out []alertCond
	for _, t := range ts {
		key := "tang:" + t.ID
		s.tang.mu.Lock()
		st := s.tang.status[t.ID]
		var err error
		asked := st != nil
		if asked {
			err = st.err
		}
		s.tang.mu.Unlock()
		host := t.URL
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		switch {
		case !asked:
			unsure[key] = true // not asked since the start
		case errors.Is(err, errTangUntrusted):
			out = append(out, alertCond{key: key, kind: "tang", subject: host, page: "settings",
				title: fmt.Sprintf("Tang server %s's keys changed", host),
				text:  "None of the keys TritonDrive trusted signed the new ones, so it opens nothing until you check them in Settings.",
				fixed: fmt.Sprintf("Tang server %s is trusted again", host)})
		case err != nil:
			after := "If TritonDrive restarts now, the private volumes it opens stay locked until someone opens them."
			if s.Level() == keys.LevelNetwork {
				after = "If TritonDrive restarts now, it stays locked until someone signs in."
			}
			out = append(out, alertCond{key: key, kind: "tang", subject: host, wait: 15 * time.Minute, page: "settings",
				title: fmt.Sprintf("Tang server %s isn't answering", host),
				text:  after + " The last error: " + clip(err.Error(), 300),
				fixed: fmt.Sprintf("Tang server %s answers again", host)})
		}
	}
	return out
}

// sentence makes a clause a sentence.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// ---- Settings ---------------------------------------------------------------------

// Alerts lists the channels, the problems known and the latest messages.
func (s *Server) Alerts(ctx context.Context) (Alerts, error) {
	out := Alerts{Channels: []AlertChannel{}, Problems: []AlertProblem{}, Log: []AlertRecord{}}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		cs, err := alertChannels(tx)
		if err != nil {
			return err
		}
		for _, c := range cs {
			out.Channels = append(out.Channels, channelInfo(c))
		}
		st, err := loadAlertState(tx)
		if err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(st.Problems)) {
			p := st.Problems[k]
			out.Problems = append(out.Problems, AlertProblem{Kind: p.Kind, Subject: p.Subject, Title: p.Title, Urgent: p.Urgent, Since: p.Since, Sent: p.Sent})
		}
		log, err := alertLog(tx)
		if err != nil {
			return err
		}
		slices.Reverse(log) // newest first
		out.Log = append(out.Log, log...)
		return nil
	})
	return out, err
}

func channelInfo(c alert.Channel) AlertChannel {
	info := AlertChannel{Channel: c, Label: c.Label(), PasswordSet: c.Password != "", TokenSet: c.Token != ""}
	info.Password, info.Token = "", ""
	if c.Kind == alert.Webhook {
		info.URL = c.MaskedURL()
	}
	return info
}

// checked checks a channel, as an administrator's error.
func checked(c *alert.Channel) error {
	if err := c.Check(); err != nil {
		var ce alert.CheckError
		if errors.As(err, &ce) {
			return plainError{string(ce), ErrInvalid}
		}
		return err
	}
	return nil
}

// AddAlertChannel adds a channel.
func (s *Server) AddAlertChannel(ctx context.Context, c alert.Channel) (AlertChannel, error) {
	c.ID, c.Added = newAlertID(), s.now()
	if err := checked(&c); err != nil {
		return AlertChannel{}, err
	}
	err := s.update(ctx, func(tx systemstore.Tx) error {
		cs, err := alertChannels(tx)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(cs, func(o alert.Channel) bool { return o.SameDestination(c) }) {
			return refused("Alerts go there already.")
		}
		if len(cs) >= 10 {
			return refused("Ten places to send alerts is the most.")
		}
		return setAlertChannels(tx, append(cs, c))
	})
	if err != nil {
		return AlertChannel{}, err
	}
	s.log.Info("alert channel added", "kind", c.Kind, "to", c.Label())
	s.Record(ctx, Entry{Area: AreaAlerts, Action: "alerts.add", Text: "Sent alerts by " + c.Kind + " to " + c.Label() + ".",
		Changes: []Change{{What: "Urgent alerts only", To: yesNo(c.UrgentOnly)}}})
	return channelInfo(c), nil
}

// withSecrets fills in what Settings leaves empty to keep: the password,
// the token, a webhook's address.
func withSecrets(c, old alert.Channel) alert.Channel {
	if c.Password == "" && c.Kind == alert.Email && c.Username == old.Username {
		c.Password = old.Password
	}
	if c.Token == "" && c.Kind == alert.Ntfy && c.Server == old.Server {
		c.Token = old.Token
	}
	if c.Kind == alert.Webhook && (c.URL == "" || c.URL == old.MaskedURL()) {
		c.URL = old.URL
	}
	return c
}

// ChangeAlertChannel changes a channel. Its kind stays; secrets left empty
// are kept. A new destination is told at the old one first, so alerts
// can't be sent elsewhere unnoticed.
func (s *Server) ChangeAlertChannel(ctx context.Context, token, id string, c alert.Channel) (AlertChannel, error) {
	var old alert.Channel
	err := s.view(ctx, func(tx systemstore.Tx) error {
		cs, err := alertChannels(tx)
		i := slices.IndexFunc(cs, func(o alert.Channel) bool { return o.ID == id })
		if err == nil && i < 0 {
			err = fmt.Errorf("%w: no alert channel %s", ErrNotFound, id)
		}
		if err == nil {
			old = cs[i]
		}
		return err
	})
	if err != nil {
		return AlertChannel{}, err
	}
	if c.Kind != old.Kind {
		return AlertChannel{}, invalid("an alert channel's kind can't change: add another")
	}
	c.ID, c.Added = old.ID, old.Added
	c = withSecrets(c, old)
	if err := checked(&c); err != nil {
		return AlertChannel{}, err
	}
	if !c.SameDestination(old) {
		s.tellLeaving(ctx, token, old, "changed this alert destination in TritonDrive's Settings. Alerts go to the new one from now on.")
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		cs, err := alertChannels(tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(cs, func(o alert.Channel) bool { return o.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: no alert channel %s", ErrNotFound, id)
		}
		cs[i] = c
		return setAlertChannels(tx, cs)
	})
	if err != nil {
		return AlertChannel{}, err
	}
	s.log.Info("alert channel changed", "kind", c.Kind, "to", c.Label())
	var ch changes
	ch.add("Sends to", old.Label(), c.Label())
	ch.add("Urgent alerts only", yesNo(old.UrgentOnly), yesNo(c.UrgentOnly))
	s.Record(ctx, Entry{Area: AreaAlerts, Action: "alerts.change", Text: "Changed the " + c.Kind + " alerts to " + c.Label() + ".", Changes: ch})
	return channelInfo(c), nil
}

// RemoveAlertChannel removes a channel, telling it first.
func (s *Server) RemoveAlertChannel(ctx context.Context, token, id string) error {
	var gone alert.Channel
	err := s.update(ctx, func(tx systemstore.Tx) error {
		cs, err := alertChannels(tx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(cs, func(o alert.Channel) bool { return o.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: no alert channel %s", ErrNotFound, id)
		}
		gone = cs[i]
		return setAlertChannels(tx, slices.Delete(cs, i, i+1))
	})
	if err != nil {
		return err
	}
	s.log.Info("alert channel removed", "kind", gone.Kind, "to", gone.Label())
	s.Record(ctx, Entry{Area: AreaAlerts, Action: "alerts.remove", Text: "Stopped sending alerts by " + gone.Kind + " to " + gone.Label() + "."})
	s.tellLeaving(ctx, token, gone, "removed this alert destination in TritonDrive's Settings. Alerts don't come here any more.")
	return nil
}

// tellLeaving tells a channel that alerts no longer go to it, and who
// did it. It is logged; a failure stops nothing.
func (s *Server) tellLeaving(ctx context.Context, token string, c alert.Channel, what string) {
	who := "An administrator"
	if u, err := s.Session(ctx, token); err == nil {
		who = u.Name
	}
	m := alert.Message{Kind: "channel-removed", Title: "Alerts stopped here", Text: who + " " + what, Urgent: true, Time: s.now()}
	if rec, ok, err := s.poolRecord(ctx); err == nil && ok {
		m.Pool = rec.Name
	}
	s.sendNow(ctx, c, m, false)
}

// TestAlertChannel sends a test message to a channel, saved or not: one
// with an id takes its saved secrets for those left empty.
func (s *Server) TestAlertChannel(ctx context.Context, c alert.Channel) error {
	if c.ID != "" {
		var cs []alert.Channel
		if err := s.view(ctx, func(tx systemstore.Tx) (err error) { cs, err = alertChannels(tx); return err }); err != nil {
			return err
		}
		if i := slices.IndexFunc(cs, func(o alert.Channel) bool { return o.ID == c.ID }); i >= 0 && cs[i].Kind == c.Kind {
			c = withSecrets(c, cs[i])
		}
	}
	if err := checked(&c); err != nil {
		return err
	}
	m := alert.Message{Kind: "test", Title: "Test alert", Text: "Alerts from TritonDrive reach you here.", Time: s.now()}
	if rec, ok, err := s.poolRecord(ctx); err == nil && ok {
		m.Pool = rec.Name
	}
	if u := strings.TrimSuffix(s.cfg.PublicURL, "/"); u != "" {
		m.Link = u + "/#/settings"
	}
	if err := s.sendNow(ctx, c, m, true); err != nil {
		return plainError{err.Error(), ErrUnavailable}
	}
	return nil
}

// sendNow sends a message at once, and logs it.
func (s *Server) sendNow(ctx context.Context, c alert.Channel, m alert.Message, test bool) error {
	err := s.alerts.sender.Send(ctx, c, m)
	r := AlertResult{Channel: c.ID, Kind: c.Kind, Label: c.Label()}
	if err == nil {
		now := s.now()
		r.Sent = &now
		s.alerts.sent.Add(1)
	} else {
		r.Error = err.Error()
		s.alerts.failed.Add(1)
		s.log.Warn("sending an alert failed", "to", c.Label(), "title", m.Title, "err", err)
	}
	rec := AlertRecord{ID: newAlertID(), Message: m, Test: test, Results: []AlertResult{r}}
	if lerr := s.changeLog(ctx, func(log []AlertRecord) []AlertRecord { return append(log, rec) }); lerr != nil {
		s.log.Warn("logging an alert failed", "err", lerr)
	}
	return err
}
