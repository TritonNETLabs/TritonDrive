package backend_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

const idle = 300 * time.Millisecond

// served starts a server, and a client that watches its requests. A
// handler's hang waits until the client goes or the test ends.
func served(t *testing.T, h func(w http.ResponseWriter, r *http.Request, hang func())) (*httptest.Server, *http.Client) {
	t.Helper()
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(w, r, func() {
			select {
			case <-r.Context().Done():
			case <-gone:
			}
		})
	}))
	t.Cleanup(func() { close(gone); srv.Close() })
	return srv, &http.Client{Transport: backend.Watch(nil, idle)}
}

// noAnswer checks err is ErrNoAnswer, a kind of unavailable, and came
// about when idle had passed, not much later.
func noAnswer(t *testing.T, what string, err error, took time.Duration) {
	t.Helper()
	if !errors.Is(err, backend.ErrNoAnswer) || !errors.Is(err, backend.ErrUnavailable) {
		t.Fatalf("%s: %v; want no answer", what, err)
	}
	if took < idle || took > idle+2*time.Second {
		t.Fatalf("%s failed after %s; want about %s", what, took, idle)
	}
}

// TestWatchNoAnswer (ADR-0041): a provider that takes a request and sends
// nothing back fails it once idle has passed.
func TestWatchNoAnswer(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, hang func()) {
		io.Copy(io.Discard, r.Body)
		hang()
	})
	start := time.Now()
	_, err := c.Post(srv.URL, "application/octet-stream", strings.NewReader("shard"))
	noAnswer(t, "a request with no answer", err, time.Since(start))
}

// roundTrip is a transport made of a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestWatchNoAnswerWhileConnecting: a transport that fails a cancelled
// request with the bare context error -- as dialling a host that drops
// every packet does -- still fails as no answer.
func TestWatchNoAnswerWhileConnecting(t *testing.T) {
	c := &http.Client{Transport: backend.Watch(roundTrip(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}), idle)}
	start := time.Now()
	_, err := c.Get("http://provider.invalid/")
	noAnswer(t, "a connection that never opens", err, time.Since(start))
}

// TestWatchBodyStops: an answer whose body stops coming fails the read.
func TestWatchBodyStops(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, hang func()) {
		w.Header().Set("Content-Length", "1000")
		w.Write(make([]byte, 100))
		w.(http.Flusher).Flush()
		hang()
	})
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	start := time.Now()
	_, err = io.ReadAll(resp.Body)
	noAnswer(t, "reading a body that stopped", err, time.Since(start))
}

// TestWatchUploadNotTaken: a provider that stops reading an upload fills
// the connection's buffers; once the body is no longer taken, idle runs.
func TestWatchUploadNotTaken(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, hang func()) { hang() })
	start := time.Now()
	_, err := c.Post(srv.URL, "application/octet-stream", bytes.NewReader(make([]byte, 64<<20)))
	if !errors.Is(err, backend.ErrNoAnswer) {
		t.Fatalf("an upload not taken: %v; want no answer", err)
	}
	if took := time.Since(start); took > idle+5*time.Second {
		t.Fatalf("an upload not taken failed after %s", took)
	}
}

// slowly yields n bytes, a few at a time, every step.
type slowly struct {
	n    int
	step time.Duration
}

func (s *slowly) Read(p []byte) (int, error) {
	if s.n == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.step)
	k := min(len(p), 10, s.n)
	s.n -= k
	return k, nil
}

// TestWatchSlowButMoving: an upload and a download that take several times
// idle, moving a little all along, succeed: only a stall fails a request.
func TestWatchSlowButMoving(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, _ func()) {
		got, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Length", "100")
		for i := range 10 {
			w.Write(got[i*10 : i*10+10])
			w.(http.Flusher).Flush()
			time.Sleep(idle / 3)
		}
	})
	start := time.Now()
	resp, err := c.Post(srv.URL, "application/octet-stream", io.NopCloser(&slowly{n: 100, step: idle / 3}))
	if err != nil {
		t.Fatalf("a slow upload: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || len(body) != 100 {
		t.Fatalf("a slow download: %d bytes, %v", len(body), err)
	}
	if took := time.Since(start); took < 4*idle {
		t.Fatalf("took %s: the test meant to outlast idle several times", took)
	}
}

// TestWatchCallerCancels: the caller's own cancellation is not a provider
// that stopped answering.
func TestWatchCallerCancels(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, hang func()) { hang() })
	ctx, cancel := context.WithTimeout(context.Background(), idle/3)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
	_, err := c.Do(req)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, backend.ErrNoAnswer) {
		t.Fatalf("cancelled by the caller: %v; want its deadline, not no answer", err)
	}
}

// TestWatchQuickAnswerLeavesNothing: an answer read to its end stops the
// watch; reading after idle has passed is no failure.
func TestWatchQuickAnswerLeavesNothing(t *testing.T) {
	srv, c := served(t, func(w http.ResponseWriter, r *http.Request, _ func()) { w.Write([]byte("ok")) })
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "ok" {
		t.Fatalf("%q, %v", body, err)
	}
	time.Sleep(2 * idle)
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("closing after idle: %v", err)
	}
}
