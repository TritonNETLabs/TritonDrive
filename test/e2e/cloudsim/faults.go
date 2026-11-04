package cloudsim

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// face is a provider's own answers to the faults: S3's XML errors, Drive's
// and Graph's JSON ones.
type face interface {
	serverError(w http.ResponseWriter)
	throttled(w http.ResponseWriter, retryAfter time.Duration)
	unavailable(w http.ResponseWriter)
	revoked(w http.ResponseWriter)
	full(w http.ResponseWriter)
	// capped answers an upload past the day's upload cap.
	capped(w http.ResponseWriter)
}

// hangMax bounds a hang: a client that never gives up has its connection
// broken.
const hangMax = 10 * time.Minute

// abort breaks the connection without an answer.
func abort() { panic(http.ErrAbortHandler) }

func wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// gate counts a request and applies the account's state -- revoked
// credentials (when checked), an outage -- and its latency. It reports the
// account's conditions, and false when the request was answered or broken
// here.
func gate(f face, a *account, w http.ResponseWriter, r *http.Request, checkRevoked bool) (Conditions, bool) {
	a.requests.Add(1)
	if deletes(r) {
		a.deletes.Add(1)
	}
	now := time.Now()
	c, outage, revoked := a.state()
	if revoked && checkRevoked {
		a.fault("revoked")
		f.revoked(w)
		return c, false
	}
	if outage.active(now) {
		a.fault("outage")
		switch outage.Mode {
		case OutageError:
			f.unavailable(w)
			return c, false
		case OutageHang:
			wait(r.Context(), outage.Until.Sub(now))
		}
		abort()
	}
	return c, wait(r.Context(), c.delay())
}

// faults is the fault layer every account's requests pass: the account's
// state first -- revoked credentials, an outage -- then its conditions --
// latency, the request quota, hangs, errors and throttling drawn by their
// rates, the storage quota -- and then next, with the request's bodies
// metered, slowed to the account's bandwidth, and broken halfway if a reset
// is drawn. who finds the request's account (nil passes it untouched);
// write reports whether it stores data, and how much: -1 when the provider
// checks the quota itself.
func (s *Sim) faults(f face, who func(*http.Request) *account, write func(*http.Request) (bool, int64), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := who(r)
		if a == nil {
			next.ServeHTTP(w, r)
			return
		}
		c, ok := gate(f, a, w, r, true)
		if !ok {
			return
		}
		now := time.Now()
		if !a.admit(now, c.RPM) {
			a.fault("throttle")
			f.throttled(w, time.Duration(c.RetryAfter))
			return
		}
		switch roll := rand.Float64(); {
		case roll < c.Hangs:
			a.fault("hang")
			wait(r.Context(), hangMax)
			abort()
		case roll < c.Hangs+c.Errors:
			a.fault("error")
			f.serverError(w)
			return
		case roll < c.Hangs+c.Errors+c.Throttle:
			a.fault("throttle")
			f.throttled(w, time.Duration(c.RetryAfter))
			return
		}
		isWrite, size := write(r)
		if isWrite && c.Quota > 0 && size >= 0 {
			if used, _ := a.store.usage(); used+size > int64(c.Quota) {
				a.fault("quota")
				f.full(w)
				return
			}
		}
		if isWrite && c.DailyUpload > 0 && a.uploaded(now, 0) >= int64(c.DailyUpload) {
			a.fault("daily_upload")
			f.capped(w)
			return
		}
		up, down := a.limiters()
		if rand.Float64() < c.Resets {
			a.fault("reset")
			if r.ContentLength != 0 && r.Body != nil {
				// Half an upload goes through, then the line drops.
				half := r.ContentLength / 2
				if half <= 0 {
					half = 64 << 10
				}
				io.CopyN(io.Discard, &meter{ctx: r.Context(), r: r.Body, a: a, lim: up, write: isWrite}, half)
				abort()
			}
			w = &metered{ResponseWriter: w, ctx: r.Context(), a: a, lim: down, resetAt: 1}
		} else {
			w = &metered{ResponseWriter: w, ctx: r.Context(), a: a, lim: down}
		}
		if r.Body != nil {
			r.Body = &meter{ctx: r.Context(), r: r.Body, a: a, lim: up, write: isWrite}
		}
		next.ServeHTTP(w, r)
	})
}

// chunk is the most a metered body moves between waits for bandwidth.
const chunk = 32 << 10

// meter counts an upload's bytes -- a write's toward the day's uploads --
// and holds it to the account's bandwidth.
type meter struct {
	ctx   context.Context
	r     io.ReadCloser
	a     *account
	lim   *rate.Limiter
	write bool
}

func (m *meter) Read(p []byte) (int, error) {
	if m.lim != nil && len(p) > chunk {
		p = p[:chunk]
	}
	n, err := m.r.Read(p)
	m.a.bytesIn.Add(int64(n))
	if m.write && n > 0 {
		m.a.uploaded(time.Now(), int64(n))
	}
	if m.lim != nil && n > 0 {
		if werr := m.lim.WaitN(m.ctx, n); werr != nil && err == nil {
			err = werr
		}
	}
	return n, err
}

func (m *meter) Close() error { return m.r.Close() }

// metered counts a response's bytes, holds it to the account's bandwidth,
// and, with resetAt set, breaks the connection once half of it is sent.
type metered struct {
	http.ResponseWriter
	ctx     context.Context
	a       *account
	lim     *rate.Limiter
	resetAt int64 // 1: reset halfway, the length known once headers are written
	sent    int64
}

func (m *metered) Write(p []byte) (int, error) {
	if m.resetAt == 1 {
		m.resetAt = 64 << 10
		if total, err := strconv.ParseInt(m.Header().Get("Content-Length"), 10, 64); err == nil {
			m.resetAt = max(total/2, 2)
		}
	}
	written := 0
	for len(p) > 0 {
		part := p
		if len(part) > chunk {
			part = part[:chunk]
		}
		if m.resetAt > 1 && m.sent+int64(len(part)) >= m.resetAt {
			part = part[:max(m.resetAt-m.sent, 0)]
			if len(part) > 0 {
				m.ResponseWriter.Write(part)
			}
			if f, ok := m.ResponseWriter.(http.Flusher); ok {
				f.Flush()
			}
			abort()
		}
		if m.lim != nil {
			if err := m.lim.WaitN(m.ctx, len(part)); err != nil {
				return written, err
			}
		}
		n, err := m.ResponseWriter.Write(part)
		written += n
		m.sent += int64(n)
		m.a.bytesOut.Add(int64(n))
		if err != nil {
			return written, err
		}
		p = p[len(part):]
	}
	return written, nil
}

func (m *metered) Flush() {
	if f, ok := m.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (m *metered) Unwrap() http.ResponseWriter { return m.ResponseWriter }

// deletes reports whether a request deletes: an HTTP DELETE, but for a
// OneDrive upload session's end; S3's DeleteObjects, a POST to ?delete; or
// Graph's permanentDelete.
func deletes(r *http.Request) bool {
	switch r.Method {
	case http.MethodDelete:
		return !strings.HasPrefix(r.URL.Path, "/rup/")
	case http.MethodPost:
		return r.URL.Query().Has("delete") || strings.HasSuffix(r.URL.Path, "/permanentDelete")
	}
	return false
}
