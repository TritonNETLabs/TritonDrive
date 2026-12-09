package scenarios

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The activity log (ADR-0059): who changed what, and when. The user
// signs in from a documentation address (RFC 5737), which TritonDrive
// learns from X-Forwarded-For, as in signins_test.go. Passwords are the
// scenario's own, never in what it logs, and must be in no entry.

// TestSmokeAuditLog: an administrator adds a user and a share for them;
// the user signs in from a browser and changes their password. The
// activity log shows each change, the newest first, with who made it,
// from where and how; the share's entry says who may use it. The
// spreadsheet download has the same entries. The user sees their own
// account's activity in Settings -- being added, signing in, the new
// password -- but not the share, and can't read the log. No entry holds
// a password.
func TestSmokeAuditLog(t *testing.T) {
	r := bench.Start(t, "smoke", "audit log", "changes")
	ctx := r.Ctx
	const user, share, at = "audited", "audited-share", "198.51.100.60"
	pw, newPW := runner.NewPassword(), runner.NewPassword()
	// The log keeps a year: earlier runs' entries are left out.
	since := "&since=" + url.QueryEscape(time.Now().UTC().Add(-time.Second).Format(time.RFC3339))
	if err := r.B.API(ctx, "POST", "/api/users", map[string]any{"name": user, "password": pw}, nil); err != nil {
		r.Fatalf("making the user: %v", err)
	}
	t.Cleanup(func() { r.B.API(context.Background(), "DELETE", "/api/users/"+user, nil, nil) })
	if err := r.B.API(ctx, "POST", "/api/shares", map[string]any{"name": share, "volume": r.B.Creds.Volume,
		"path": path.Join(r.B.Creds.Folder, share), "access": []map[string]any{{"user": user, "writable": true}}}, nil); err != nil {
		r.Fatalf("making the share: %v", err)
	}
	t.Cleanup(func() { r.B.API(context.Background(), "DELETE", "/api/shares/"+share, nil, nil) })
	u, err := r.B.Browser(at, runner.Firefox).SignIn(ctx, user, pw)
	if err != nil {
		r.Fatalf("signing in: %v", err)
	}
	if err := u.API(ctx, "POST", "/api/me/password", map[string]string{"current": pw, "password": newPW}, nil); err != nil {
		r.Fatalf("changing the password: %v", err)
	}

	// The administrator's log: the user's changes, then the share.
	theirs, err := r.B.Audit(ctx, "by="+user+since)
	if err != nil {
		r.Fatalf("reading the log: %v", err)
	}
	if got := texts(theirs); !slices.Equal(got, []string{"Changed their password.", "Signed in with a password."}) {
		r.Fatalf("%s's entries: %q, want the new password, then the sign-in", user, got)
	}
	if e := theirs[0]; e.Address != at || e.Protocol != "web" || e.Agent != runner.Firefox || e.Area != "users" ||
		len(e.Changes) != 1 || e.Changes[0] != (runner.AuditChange{What: "Password"}) {
		r.Fatalf("the new password's entry: %+v, want from %s in the web app with Firefox, the password changed", e, at)
	}
	added, err := r.B.Audit(ctx, "area=shares&q="+share+since)
	if err != nil {
		r.Fatalf("reading the shares' entries: %v", err)
	}
	if len(added) == 0 || added[0].Text != "Added share "+share+" on volume "+r.B.Creds.Volume+"." || added[0].By != r.B.Creds.Admin ||
		added[0].Protocol != "web" || !slices.Contains(added[0].Changes, runner.AuditChange{What: "Users", To: user + " (read and write)"}) {
		r.Fatalf("the share's entry: %+v, want added by %s for %s", added, r.B.Creds.Admin, user)
	}

	// The spreadsheet.
	rows, err := r.B.AuditCSV(ctx, "q="+user+since)
	if err != nil {
		r.Fatalf("downloading the log: %v", err)
	}
	var found []string
	for _, row := range rows[1:] {
		if len(row) != len(rows[0]) {
			r.Fatalf("a row of %d cells under %d columns", len(row), len(rows[0]))
		}
		found = append(found, row[6])
		if row[1] == user && row[2] != at {
			r.Errorf("the download's row %q is from %q, want %s", row[6], row[2], at)
		}
		if strings.Contains(strings.Join(row, ","), pw) || strings.Contains(strings.Join(row, ","), newPW) {
			r.Errorf("the download's row %q holds a password", row[6])
		}
	}
	for _, want := range []string{"Changed their password.", "Signed in with a password.", "Added user " + user + ".", "Added share " + share + " on volume " + r.B.Creds.Volume + "."} {
		if !slices.Contains(found, want) {
			r.Errorf("the download lacks %q: it has %q", want, found)
		}
	}

	// Their own account's activity, not the log.
	mine, err := u.MyActivity(ctx)
	if err != nil {
		r.Fatalf("reading their activity: %v", err)
	}
	if got := texts(mine); !slices.Equal(got, []string{"Changed their password.", "Signed in with a password.", "Added user " + user + "."}) {
		r.Fatalf("their activity: %q, want the new password, the sign-in and being added", got)
	}
	if err := u.API(ctx, "GET", "/api/audit", nil, nil); !answered(err, http.StatusForbidden, "admin_only") {
		r.Fatalf("the user reading the log: %v, want 403 admin_only", err)
	}
}

// texts lists entries' sentences, the newest first.
func texts(es []runner.AuditEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Text
	}
	return out
}
