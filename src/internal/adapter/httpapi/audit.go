package httpapi

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// The audit log (ADR-0059): who changed what, and when.

const (
	// auditPage is how many entries a page of the log has by default, and
	// auditPageMax the most it may have.
	auditPage    = 100
	auditPageMax = 500
)

// quiet are the change routes that record nothing when they work: they
// test, check or start something, and what they start records itself if
// it finishes. File changes aren't recorded (ADR-0059).
var quiet = map[string]bool{
	"POST /api/accounts/test":             true,
	"POST /api/accounts/google":           true,
	"POST /api/accounts/microsoft":        true,
	"POST /api/accounts/{name}/refresh":   true,
	"POST /api/accounts/{name}/google":    true,
	"POST /api/accounts/{name}/microsoft": true,
	"POST /api/accounts/{name}/speedtest": true,
	"POST /api/pool/scan":                 true,
	"POST /api/alerts/test":               true,
	"POST /api/tang/check":                true,
	"POST /api/me/second-step/start":      true,
	"POST /api/login/setup":               true,
	"DELETE /api/me/files/{share}":        true,
	"PUT /api/me/files/{share}/content":   true,
	"POST /api/me/files/{share}/mkdir":    true,
	"POST /api/me/files/{share}/move":     true,
	"DELETE /api/files/{volume}":          true,
	"PUT /api/files/{volume}/content":     true,
	"POST /api/files/{volume}/mkdir":      true,
	"POST /api/files/{volume}/move":       true,
	// The trash and uploads in pieces (ADR-0060).
	"DELETE /api/me/files/{share}/trash":             true,
	"POST /api/me/files/{share}/trash/{id}/restore":  true,
	"DELETE /api/me/files/{share}/trash/{id}":        true,
	"POST /api/me/files/{share}/uploads":             true,
	"PUT /api/me/files/{share}/uploads/{id}":         true,
	"POST /api/me/files/{share}/uploads/{id}/finish": true,
	"DELETE /api/me/files/{share}/uploads/{id}":      true,
	"DELETE /api/files/{volume}/trash":               true,
	"POST /api/files/{volume}/trash/{id}/restore":    true,
	"DELETE /api/files/{volume}/trash/{id}":          true,
	"POST /api/files/{volume}/uploads":               true,
	"PUT /api/files/{volume}/uploads/{id}":           true,
	"POST /api/files/{volume}/uploads/{id}/finish":   true,
	"DELETE /api/files/{volume}/uploads/{id}":        true,
	// Copies (ADR-0062); one out of a snapshot records itself as a restore.
	"POST /api/me/files/{share}/copy": true,
	"POST /api/files/{volume}/copy":   true,
	"POST /api/copies/{id}/cancel":    true,
	// A link's password opens it; nothing changes (ADR-0061).
	"POST /api/l/{code}/password": true,
}

// statusWriter notes the status a handler answers with.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// recorded serves a change route, and checks that a change that worked
// wrote to the audit log: one that didn't is a gap in the log, which
// Unrecorded hears about. Routes that only look aren't checked.
func (a *API) recorded(pattern string, h http.HandlerFunc, w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		h(w, r)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	h(sw, r)
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	if sw.status >= 300 || quiet[pattern] {
		return
	}
	if n, unchanged := server.Recorded(r.Context()); n == 0 && !unchanged {
		if a.Unrecorded != nil {
			a.Unrecorded(pattern)
		} else {
			a.Log.Warn("a change was not recorded in the activity log", "route", pattern)
		}
	}
}

type auditReply struct {
	Entries []server.AuditEntry `json:"entries"`
	// More says older entries match too: ask with before set to the last
	// entry's id.
	More bool `json:"more"`
}

// auditQuery reads the log's filters: by (a user name), area, q (words in
// the entry), since and until (a time, or a day: until takes in the whole
// day) and before (an entry's id, for the next page).
func auditQuery(r *http.Request) (server.AuditQuery, error) {
	q := r.URL.Query()
	out := server.AuditQuery{By: q.Get("by"), Area: q.Get("area"), Search: q.Get("q")}
	var err error
	if out.Since, err = auditTime(q.Get("since"), false); err != nil {
		return out, badRequest("since: %v", err)
	}
	if out.Until, err = auditTime(q.Get("until"), true); err != nil {
		return out, badRequest("until: %v", err)
	}
	if s := q.Get("before"); s != "" {
		if out.Before, err = strconv.ParseInt(s, 10, 64); err != nil || out.Before <= 0 {
			return out, badRequest("before is an entry's id")
		}
	}
	return out, nil
}

// auditTime reads a time, or a day in UTC; a day that ends a range is
// taken whole.
func auditTime(s string, end bool) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not a day (2026-12-09) or a time (2026-12-09T15:04:05Z)", s)
	}
	if end {
		t = t.AddDate(0, 0, 1)
	}
	return t, nil
}

// audit lists the log, the newest first, a page at a time.
func (a *API) audit(w http.ResponseWriter, r *http.Request) {
	q, err := auditQuery(r)
	if err == nil {
		q.Limit = auditPage
		if s := r.URL.Query().Get("limit"); s != "" {
			n, perr := strconv.Atoi(s)
			if perr != nil || n < 1 || n > auditPageMax {
				err = badRequest("limit is 1 to %d", auditPageMax)
			}
			q.Limit = n
		}
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	es, more, err := a.S.Audit(r.Context(), q)
	a.respond(w, r, http.StatusOK, auditReply{Entries: es, More: more}, err)
}

// auditCSV downloads every entry the filters pick, as a spreadsheet.
func (a *API) auditCSV(w http.ResponseWriter, r *http.Request) {
	q, err := auditQuery(r)
	var es []server.AuditEntry
	if err == nil {
		es, _, err = a.S.Audit(r.Context(), q)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="tritondrive-activity-`+time.Now().UTC().Format(time.DateOnly)+`.csv"`)
	c := csv.NewWriter(w)
	c.Write([]string{"Time (UTC)", "By", "Address", "Protocol", "Area", "Action", "What happened", "About", "Changes", "Browser or app"})
	for _, e := range es {
		c.Write(cells(e.Time.UTC().Format(time.RFC3339), e.By, e.Address, e.Protocol, e.Area, e.Action, e.Text, e.About,
			changesText(e.Changes), e.Agent))
	}
	c.Flush()
}

// cells keeps a spreadsheet from reading a cell as a formula.
func cells(vs ...string) []string {
	for i, v := range vs {
		if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
			vs[i] = "'" + v
		}
	}
	return vs
}

// changesText puts an entry's changes in one cell.
func changesText(cs []server.Change) string {
	var b strings.Builder
	for i, c := range cs {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(c.What)
		switch {
		case c.From == "" && c.To == "":
			b.WriteString(": changed")
		default:
			b.WriteString(": " + orNone(c.From) + " to " + orNone(c.To))
		}
	}
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// myActivity lists what was done by or to the user's own account lately.
func (a *API) myActivity(w http.ResponseWriter, r *http.Request) {
	es, err := a.S.MyActivity(r.Context(), userOf(r))
	a.respond(w, r, http.StatusOK, es, err)
}

// recordPermissions records a change to an entry's permissions.
func (a *API) recordPermissions(r *http.Request, volume, p string, was vfs.Permissions, owner, group int64, next *acl.ACL,
	setACL, below bool, names server.IDNames) {
	below = below && setACL // passing down applies to the ACL
	var cs []server.Change
	add := func(what, from, to string) {
		if from != to {
			cs = append(cs, server.Change{What: what, From: from, To: to})
		}
	}
	add("Owner", idName(was.Owner, names.Users), idName(owner, names.Users))
	add("Group", idName(was.Group, names.Groups), idName(group, names.Groups))
	if setACL {
		from, to := aclText(was.ACL, names), aclText(next, names)
		if from == to && !acl.Equal(was.ACL, next) {
			to += " (changed)"
		}
		add("ACL", from, to)
	}
	if len(cs) == 0 && !below {
		server.Unchanged(r.Context())
		return
	}
	text := "Changed the permissions of " + p + " in volume " + volume
	if below {
		text += ", and of everything below it"
	}
	a.S.Record(r.Context(), server.Entry{Area: server.AreaVolumes, Action: "volume.permissions", Text: text + ".", Changes: cs})
}

// idName names a user or group by id: "none" for 0, and the id for one
// that's gone.
func idName(id int64, names map[int64]string) string {
	if id == 0 {
		return "none"
	}
	if n, ok := names[id]; ok {
		return n
	}
	return "#" + strconv.FormatInt(id, 10)
}

// aclText says an ACL's own entries, such as "allow alice: modify; deny
// group staff: read".
func aclText(a *acl.ACL, names server.IDNames) string {
	if a == nil {
		return "none"
	}
	var parts []string
	for _, e := range a.Entries {
		if e.Flags&acl.Inherited != 0 {
			continue
		}
		who := e.Kind.String()
		switch e.Kind {
		case acl.User:
			who = idName(e.ID, names.Users)
		case acl.Group:
			who = "group " + idName(e.ID, names.Groups)
		}
		allow := "allow "
		if e.Deny {
			allow = "deny "
		}
		parts = append(parts, allow+who+": "+rightsText(e.Mask))
	}
	s := strings.Join(parts, "; ")
	switch {
	case a.Flags&acl.Protected != 0 && s == "":
		s = "no entries; inherits nothing from above"
	case a.Flags&acl.Protected != 0:
		s += "; inherits nothing from above"
	case s == "":
		s = "only what it inherits"
	}
	return s
}

// rightsText names a set of rights as Windows does, where it can.
func rightsText(m acl.Mask) string {
	switch m {
	case acl.All:
		return "full control"
	case acl.Modify:
		return "modify"
	case acl.ReadExecute:
		return "read and run"
	case acl.Read:
		return "read"
	case acl.Write:
		return "write"
	}
	return "special (0x" + strconv.FormatUint(uint64(m), 16) + ")"
}
