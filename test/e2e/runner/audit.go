package runner

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
)

// The activity log (ADR-0059): who changed what, and when.

// AuditChange is what a change altered; a secret has neither value.
type AuditChange struct {
	What string `json:"what"`
	From string `json:"from"`
	To   string `json:"to"`
}

// AuditEntry is an entry of the activity log.
type AuditEntry struct {
	ID       int64         `json:"id"`
	By       string        `json:"by"`
	Address  string        `json:"address"`
	Protocol string        `json:"protocol"`
	Agent    string        `json:"agent"`
	Area     string        `json:"area"`
	Action   string        `json:"action"`
	Text     string        `json:"text"`
	About    string        `json:"about"`
	Changes  []AuditChange `json:"changes"`
}

// Audit lists the log's entries that query picks (by=, area=, q=, ...),
// the newest first: the first page, as the Activity log page shows it.
func (b *Bench) Audit(ctx context.Context, query string) ([]AuditEntry, error) {
	var page struct {
		Entries []AuditEntry `json:"entries"`
	}
	err := b.API(ctx, "GET", "/api/audit?"+query, nil, &page)
	return page.Entries, err
}

// AuditCSV downloads the log's entries that query picks, as the Activity
// log page's Download CSV does: its rows, the column names first.
func (b *Bench) AuditCSV(ctx context.Context, query string) ([][]string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", b.URL+"/api/audit.csv?"+query, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.api.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return nil, &APIError{Method: "GET", Path: "/api/audit.csv", Status: resp.StatusCode, Body: string(raw)}
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/csv; charset=utf-8" {
		return nil, fmt.Errorf("the download is %q, not a CSV file", ct)
	}
	return csv.NewReader(resp.Body).ReadAll()
}

// MyActivity lists what was done by or to the user's account in the last
// 30 days, as their Settings page shows it.
func (u *User) MyActivity(ctx context.Context) ([]AuditEntry, error) {
	var es []AuditEntry
	err := u.API(ctx, "GET", "/api/me/activity", nil, &es)
	return es, err
}
