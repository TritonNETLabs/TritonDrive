package server

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// The audit log (ADR-0059): who changed what, and when.

// Areas of the audit log, for administrators to pick from.
const (
	AreaSignIns  = "sign-ins"
	AreaUsers    = "users"
	AreaShares   = "shares"
	AreaVolumes  = "volumes"
	AreaDisks    = "disks"
	AreaStorage  = "storage"
	AreaSecurity = "security"
	AreaAlerts   = "alerts"
)

// Areas lists the audit log's areas.
var Areas = []string{AreaSignIns, AreaUsers, AreaShares, AreaVolumes, AreaDisks, AreaStorage, AreaSecurity, AreaAlerts}

const (
	// auditKeep is how long entries are kept.
	auditKeep = 365 * 24 * time.Hour
	// auditTrimEvery is how often older ones are removed.
	auditTrimEvery = 24 * time.Hour
	// myActivityDays is how far back people see their own account's.
	myActivityDays = 30
	// myActivityMax caps how many they see.
	myActivityMax = 200
	// agentMax caps the browser's User-Agent kept.
	agentMax = 300
)

// Change is one thing a change altered: its name, with its old and new
// values. A secret's values are left out.
type Change struct {
	What string `json:"what"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// Entry is what a change records.
type Entry struct {
	Area   string
	Action string // a code for scripts, such as share.add
	Text   string // a plain sentence, such as "Added share photos."
	// About is the user the change is about, if any: they see it in their
	// own account's activity.
	About   string
	Changes []Change
	// By is who made the change, when it isn't who acts: a sign-in, which
	// says who only once it works.
	By string
}

// AuditEntry is an entry of the audit log.
type AuditEntry struct {
	ID       int64     `json:"id"`
	Time     time.Time `json:"time"`
	By       string    `json:"by"`
	Address  string    `json:"address"`
	Protocol string    `json:"protocol"`
	Agent    string    `json:"agent"`
	Area     string    `json:"area"`
	Action   string    `json:"action"`
	Text     string    `json:"text"`
	About    string    `json:"about"`
	Changes  []Change  `json:"changes"`
}

// AuditQuery picks entries of the audit log. Zero fields pick every one.
type AuditQuery struct {
	By     string
	Area   string
	Search string
	// Since (inclusive) and Until (exclusive) bound the time.
	Since, Until time.Time
	// Before picks entries older than this id: the next page.
	Before int64
	// Limit caps how many are returned; 0 returns all.
	Limit int
}

type actingKey struct{}

// acting is who makes a request's changes, and how many entries they
// wrote.
type acting struct {
	name      string
	protocol  string
	recorded  atomic.Int64
	unchanged atomic.Bool
}

// Acting returns ctx saying name makes its changes: the user signed in,
// or "" when no one has yet. Recorded counts the entries written under
// it.
func Acting(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, actingKey{}, &acting{name: name})
}

// FromCommandLine returns ctx saying its changes come from the command
// line, on the node.
func FromCommandLine(ctx context.Context) context.Context {
	return context.WithValue(ctx, actingKey{}, &acting{protocol: "cli"})
}

// Recorded says how many entries were written under ctx's Acting, and
// whether a request that asked for a change found nothing to change.
func Recorded(ctx context.Context) (n int64, unchanged bool) {
	if a, ok := ctx.Value(actingKey{}).(*acting); ok {
		return a.recorded.Load(), a.unchanged.Load()
	}
	return 0, false
}

// unchanged notes that a request changed nothing worth recording: what it
// asked for was so already, or waits for a next step.
func (s *Server) unchanged(ctx context.Context) { Unchanged(ctx) }

// Unchanged notes that a request changed nothing worth recording, for
// adapters that make changes themselves.
func Unchanged(ctx context.Context) {
	if a := actingOf(ctx); a != nil {
		a.unchanged.Store(true)
	}
}

// actingOf returns ctx's acting, if any.
func actingOf(ctx context.Context) *acting {
	a, _ := ctx.Value(actingKey{}).(*acting)
	return a
}

// auditEntry turns an entry into the store's, with who and where from
// ctx.
func auditEntry(ctx context.Context, now time.Time, e Entry) systemstore.AuditEntry {
	out := systemstore.AuditEntry{Time: now, By: e.By, Area: e.Area, Action: e.Action, Text: e.Text, About: e.About}
	a := actingOf(ctx)
	if out.By == "" && a != nil {
		out.By = a.name
	}
	if p, ok := adapter.PeerOf(ctx); ok {
		if p.Addr.IsValid() {
			out.Address = p.Addr.Unmap().String()
		}
		out.Protocol = p.Protocol
		out.Agent = p.Agent
		if len(out.Agent) > agentMax {
			out.Agent = out.Agent[:agentMax]
		}
	}
	if a != nil && a.protocol != "" {
		out.Protocol = a.protocol
	}
	if len(e.Changes) > 0 {
		b, _ := json.Marshal(e.Changes)
		out.Changes = string(b)
	}
	return out
}

// Record writes an entry to the audit log, and to the node's log. A
// change records once it is made; an entry that can't be written is
// logged, and the change stands.
func (s *Server) Record(ctx context.Context, e Entry) {
	en := auditEntry(ctx, s.now(), e)
	err := s.sys.Update(context.WithoutCancel(ctx), func(tx systemstore.Tx) error {
		_, err := tx.AddAudit(en)
		return err
	})
	if a := actingOf(ctx); a != nil {
		a.recorded.Add(1)
	}
	attrs := []any{"by", en.By, "area", en.Area, "action", en.Action, "text", en.Text}
	if en.About != "" {
		attrs = append(attrs, "about", en.About)
	}
	if en.Address != "" {
		attrs = append(attrs, "address", en.Address)
	}
	if en.Protocol != "" {
		attrs = append(attrs, "protocol", en.Protocol)
	}
	if en.Changes != "" {
		attrs = append(attrs, "changes", en.Changes)
	}
	if err != nil {
		s.log.Error("audit: an entry wasn't saved", append(attrs, "err", err)...)
		return
	}
	s.log.Info("audit", attrs...)
}

// forUser says " for name" when someone else acts for name, else "".
func forUser(ctx context.Context, name string) string {
	if a := actingOf(ctx); a != nil && a.name == name {
		return ""
	}
	return " for " + name
}

// volumeFor names a private volume for a key's holder: by its name for
// administrators, service accounts and the node's own keys; else by the
// holder's shares on it, since My shares doesn't show volumes (ADR-0051).
func (s *Server) volumeFor(ctx context.Context, holder, volume string) string {
	name, ok := strings.CutPrefix(holder, "user:")
	if !ok {
		return "private volume " + volume
	}
	var shares []string
	named := false
	err := s.view(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(name)
		if named = err != nil || u.Admin || u.Service; named {
			return err
		}
		all, err := tx.Shares()
		for _, sh := range all {
			if sh.Volume == volume && slices.Contains(membersOf(sh), name) {
				shares = append(shares, sh.Name)
			}
		}
		return err
	})
	switch {
	case err != nil || named:
		return "private volume " + volume
	case len(shares) == 0:
		return "a private volume"
	case len(shares) == 1:
		return "the private volume of share " + shares[0]
	}
	return "the private volume of shares " + list(shares)
}

// recordByNode records work TritonDrive does by itself: no one acts, from
// nowhere.
func (s *Server) recordByNode(e Entry) {
	s.Record(context.Background(), e)
}

// Audit lists entries of the audit log, the newest first, and says
// whether older ones match too.
func (s *Server) Audit(ctx context.Context, q AuditQuery) ([]AuditEntry, bool, error) {
	if q.Area != "" && !slices.Contains(Areas, q.Area) {
		return nil, false, invalid("%q is not an area: pick %s", q.Area, strings.Join(Areas, ", "))
	}
	f := systemstore.AuditFilter{By: strings.ToLower(strings.TrimSpace(q.By)), Area: q.Area, Search: strings.TrimSpace(q.Search),
		Since: storeTime(q.Since), Until: storeTime(q.Until), Before: q.Before}
	if q.Limit > 0 {
		f.Limit = q.Limit + 1
	}
	var got []systemstore.AuditEntry
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		got, err = tx.Audit(f)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	more := q.Limit > 0 && len(got) > q.Limit
	if more {
		got = got[:q.Limit]
	}
	return toAuditEntries(got), more, nil
}

// storeTime keeps a time within those the store holds: nanoseconds since
// 1970, which end in 2262.
func storeTime(t time.Time) time.Time {
	lo, hi := time.Unix(0, 1), time.Unix(0, math.MaxInt64)
	switch {
	case t.IsZero():
	case t.Before(lo):
		return lo
	case t.After(hi):
		return hi
	}
	return t
}

// MyActivity lists the entries made by or about u in the last 30 days,
// since their account was made, the newest first.
func (s *Server) MyActivity(ctx context.Context, u User) ([]AuditEntry, error) {
	since := s.now().AddDate(0, 0, -myActivityDays)
	if u.Created.After(since) {
		since = u.Created
	}
	var got []systemstore.AuditEntry
	err := s.view(ctx, func(tx systemstore.Tx) (err error) {
		got, err = tx.Audit(systemstore.AuditFilter{Mine: u.Name, Since: since, Limit: myActivityMax})
		return err
	})
	if err != nil {
		return nil, err
	}
	return toAuditEntries(got), nil
}

func toAuditEntries(es []systemstore.AuditEntry) []AuditEntry {
	out := make([]AuditEntry, 0, len(es))
	for _, e := range es {
		a := AuditEntry{ID: e.ID, Time: e.Time, By: e.By, Address: e.Address, Protocol: e.Protocol, Agent: e.Agent,
			Area: e.Area, Action: e.Action, Text: e.Text, About: e.About, Changes: []Change{}}
		if e.Changes != "" {
			json.Unmarshal([]byte(e.Changes), &a.Changes)
		}
		out = append(out, a)
	}
	return out
}

// startAuditTrim removes entries older than a year now and each day,
// until the server closes.
func (s *Server) startAuditTrim() {
	s.auditDone = make(chan struct{})
	go func() {
		defer close(s.auditDone)
		t := time.NewTicker(auditTrimEvery)
		defer t.Stop()
		for {
			s.trimAudit(s.bg)
			select {
			case <-s.bg.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// trimAudit removes entries older than a year.
func (s *Server) trimAudit(ctx context.Context) {
	var n int64
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		n, err = tx.DeleteAuditBefore(s.now().Add(-auditKeep))
		return err
	})
	switch {
	case err != nil && ctx.Err() == nil:
		s.log.Warn("audit: removing entries older than a year failed; it is tried again tomorrow", "err", err)
	case n > 0:
		s.log.Info("audit: removed entries older than a year", "entries", n)
	}
}

// changes collects what a change altered.
type changes []Change

// add notes what changed from from to to, if it did.
func (c *changes) add(what, from, to string) {
	if from != to {
		*c = append(*c, Change{What: what, From: from, To: to})
	}
}

// secret notes that a secret changed, without its values.
func (c *changes) secret(what string) {
	*c = append(*c, Change{What: what})
}

// yesNo says a bool.
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// sizeOr says a size, or none for 0.
func sizeOr(n int64, none string) string {
	if n == 0 {
		return none
	}
	return alert.FormatBytes(n)
}

// list says a list, sorted, or "none".
func list(xs []string) string {
	if len(xs) == 0 {
		return "none"
	}
	xs = slices.Clone(xs)
	slices.Sort(xs)
	return strings.Join(xs, ", ")
}

// count says how many of something: "1 user", "2 users".
func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
