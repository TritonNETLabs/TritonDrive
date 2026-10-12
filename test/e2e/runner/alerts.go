package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Alert is an alert TritonDrive sent the bench's webhook (ADR-0050), in
// the webhook's JSON format.
type Alert struct {
	Kind    string    `json:"kind"`
	Subject string    `json:"subject"`
	Title   string    `json:"title"`
	Text    string    `json:"text"`
	Urgent  bool      `json:"urgent"`
	Fixed   bool      `json:"fixed"`
	Pool    string    `json:"pool"`
	Link    string    `json:"link"`
	Time    time.Time `json:"time"`
	// Got is when the webhook got it.
	Got time.Time `json:"-"`
}

// AlertHook is a webhook in the client container that TritonDrive sends
// its alerts to, added as an alert destination through the API.
type AlertHook struct {
	// ID is the destination's; URL the webhook's address.
	ID, URL string

	b    *Bench
	srv  *http.Server
	mu   sync.Mutex
	got  []Alert
	more chan struct{} // closed, and made anew, at each alert
}

// AlertHook starts a webhook on the bench network and adds it as an alert
// destination, for every alert. Close removes it.
func (b *Bench) AlertHook(ctx context.Context) (*AlertHook, error) {
	ip, err := b.ownAddr()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return nil, fmt.Errorf("the alert webhook: %w", err)
	}
	h := &AlertHook{b: b, URL: "http://" + ln.Addr().String() + "/alerts", more: make(chan struct{})}
	h.srv = &http.Server{Handler: http.HandlerFunc(h.serve), ReadHeaderTimeout: 10 * time.Second}
	go h.srv.Serve(ln)
	var c struct {
		ID string `json:"id"`
	}
	if err := b.API(ctx, "POST", "/api/alerts", map[string]any{"kind": "webhook", "url": h.URL, "format": "json"}, &c); err != nil {
		h.srv.Close()
		return nil, fmt.Errorf("adding the webhook as an alert destination: %w", err)
	}
	h.ID = c.ID
	return h, nil
}

// ownAddr is the client container's address on the bench network: the one
// it reaches TritonDrive from.
func (b *Bench) ownAddr() (string, error) {
	u, err := url.Parse(b.URL)
	if err != nil {
		return "", err
	}
	c, err := net.Dial("udp", u.Host)
	if err != nil {
		return "", fmt.Errorf("the client's address on the bench network: %w", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

func (h *AlertHook) serve(w http.ResponseWriter, r *http.Request) {
	var a Alert
	if r.Method != http.MethodPost || json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&a) != nil {
		http.Error(w, "an alert, as JSON", http.StatusBadRequest)
		return
	}
	a.Got = time.Now()
	h.mu.Lock()
	h.got = append(h.got, a)
	close(h.more)
	h.more = make(chan struct{})
	h.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// Test sends the destination a test alert through the API, and says how
// long it took to arrive.
func (h *AlertHook) Test(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	if err := h.b.API(ctx, "POST", "/api/alerts/test", map[string]any{"id": h.ID, "kind": "webhook"}, nil); err != nil {
		return 0, fmt.Errorf("a test alert: %w", err)
	}
	a, err := h.Wait(ctx, "Test alert", start, 30*time.Second)
	return a.Got.Sub(start), err
}

// Wait waits up to within for an alert titled title, got at or after
// since.
func (h *AlertHook) Wait(ctx context.Context, title string, since time.Time, within time.Duration) (Alert, error) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		h.mu.Lock()
		for _, a := range h.got {
			if a.Title == title && !a.Got.Before(since) {
				h.mu.Unlock()
				return a, nil
			}
		}
		more := h.more
		h.mu.Unlock()
		select {
		case <-more:
		case <-ctx.Done():
			got := strings.Join(h.Titles(since), "; ")
			if got == "" {
				got = "none"
			}
			return Alert{}, fmt.Errorf("no alert %q within %s; alerts got: %s", title, within, got)
		}
	}
}

// Titles lists the titles of the alerts got at or after since, in the
// order they came.
func (h *AlertHook) Titles(since time.Time) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, a := range h.got {
		if !a.Got.Before(since) {
			out = append(out, a.Title)
		}
	}
	return out
}

// Close removes the destination -- TritonDrive sends it a last message
// first -- and stops the webhook. While TritonDrive is locked it can't be
// removed: the error says so.
func (h *AlertHook) Close(ctx context.Context) error {
	err := h.b.API(ctx, "DELETE", "/api/alerts/"+h.ID, nil, nil)
	if err == nil {
		_, err = h.Wait(ctx, "Alerts stopped here", time.Time{}, 30*time.Second)
	}
	return errors.Join(err, h.srv.Close())
}
