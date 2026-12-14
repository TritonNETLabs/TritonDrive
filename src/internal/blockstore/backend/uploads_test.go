package backend_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend/memory"
)

// Uploads at once (ADR-0069).

// held is a backend whose uploads run until the test answers them.
type held struct {
	backend.Backend
	mu      sync.Mutex
	in      []*heldPut // running, in the order they started
	started int
}

type heldPut struct {
	id     backend.ObjectID
	answer chan error
}

func newHeld() *held { return &held{Backend: memory.New("held", "d")} }

func (h *held) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	p := &heldPut{id: id, answer: make(chan error, 1)}
	h.mu.Lock()
	h.in = append(h.in, p)
	h.started++
	h.mu.Unlock()
	select {
	case err := <-p.answer:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// running waits until n uploads run, and returns them; more failing the
// test.
func (h *held) running(t *testing.T, n int) []*heldPut {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		got := slices.Clone(h.in)
		h.mu.Unlock()
		switch {
		case len(got) > n:
			t.Fatalf("%d uploads run at once, want %d", len(got), n)
		case len(got) == n:
			time.Sleep(30 * time.Millisecond) // and no more start
			h.mu.Lock()
			now := len(h.in)
			h.mu.Unlock()
			if now != n {
				t.Fatalf("%d uploads run at once, want %d", now, n)
			}
			return got
		case time.Now().After(deadline):
			t.Fatalf("%d uploads run at once, want %d", len(got), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *held) answer(p *heldPut, err error) {
	h.mu.Lock()
	h.in = slices.DeleteFunc(h.in, func(q *heldPut) bool { return q == p })
	h.mu.Unlock()
	p.answer <- err
}

// put uploads id in the background; the result comes on the channel.
func put(ctx context.Context, b backend.Backend, id backend.ObjectID) <-chan error {
	done := make(chan error, 1)
	go func() { done <- b.Put(ctx, id, []byte("x")) }()
	return done
}

func atOnce(t *testing.T, b backend.Backend, want int) {
	t.Helper()
	if got, ok := backend.UploadsAtOnce(backend.WithRetry(b, backend.RetryPolicy{})); !ok || got != want {
		t.Fatalf("limit %d (%v), want %d", got, ok, want)
	}
}

var refused = fmt.Errorf("slow down: %w", backend.ErrThrottled)

// TestLimitUploadsAdjusts: four at once at first; one more after as many
// taken in a row; half when one is refused for rate, once for uploads
// refused together; never above the most.
func TestLimitUploadsAdjusts(t *testing.T) {
	h := newHeld()
	l := backend.LimitUploads(h, backend.UploadLimits{})
	for i := range 10 {
		put(ctx, l, backend.ObjectID(fmt.Sprint("o", i)))
	}
	first := h.running(t, 4)
	atOnce(t, l, 4)
	for _, p := range first {
		h.answer(p, nil)
	}
	got := h.running(t, 5) // four taken in a row: five at once
	atOnce(t, l, 5)
	h.answer(got[0], refused)
	h.answer(got[1], refused) // begun with it: no second halving
	h.running(t, 3)
	atOnce(t, l, 2)

	// Growth stops at the most.
	h2 := newHeld()
	l2 := backend.LimitUploads(h2, backend.UploadLimits{Start: 2, Max: 3})
	for i := range 30 {
		put(ctx, l2, backend.ObjectID(fmt.Sprint("p", i)))
	}
	for range 8 {
		h2.mu.Lock()
		running := slices.Clone(h2.in)
		h2.mu.Unlock()
		for _, p := range running {
			h2.answer(p, nil)
		}
		time.Sleep(5 * time.Millisecond)
	}
	h2.running(t, 3)
	atOnce(t, l2, 3)
}

// TestLimitUploadsRetryFirst: a refused upload's retry takes the next
// place, before uploads not yet tried; the limit never goes below one; an
// upload waiting for a place ends with its context.
func TestLimitUploadsRetryFirst(t *testing.T) {
	h := newHeld()
	l := backend.LimitUploads(h, backend.UploadLimits{Start: 1, Max: 1})
	a := put(ctx, l, "a")
	p := h.running(t, 1)[0]
	put(ctx, l, "b")
	put(ctx, l, "c")
	h.answer(p, refused)
	if err := <-a; !errors.Is(err, backend.ErrThrottled) {
		t.Fatalf("a refused upload: %v", err)
	}
	atOnce(t, l, 1)
	next := h.running(t, 1)[0] // b or c
	put(ctx, l, "a")           // a's retry
	time.Sleep(20 * time.Millisecond)
	h.answer(next, nil)
	if got := h.running(t, 1)[0].id; got != "a" {
		t.Fatalf("%s went before the retry", got)
	}

	cctx, cancel := context.WithCancel(ctx)
	waiting := put(cctx, l, "d")
	time.Sleep(20 * time.Millisecond)
	h.mu.Lock()
	started := h.started
	h.mu.Unlock()
	cancel()
	if err := <-waiting; !errors.Is(err, context.Canceled) {
		t.Fatalf("an upload waiting for a place, cancelled: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.started != started {
		t.Error("a cancelled upload started")
	}
}

// TestConnections: each account has connections of its own; with http1,
// HTTP/1.1 even to a server that offers HTTP/2.
func TestConnections(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	for _, c := range []struct {
		http1 bool
		want  string
	}{{true, "HTTP/1.1"}, {false, "HTTP/2.0"}} {
		tr := backend.Connections(c.http1)
		tr.TLSClientConfig = &tls.Config{RootCAs: roots}
		resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		tr.CloseIdleConnections()
		if string(body) != c.want {
			t.Errorf("http1 %v: the server saw %s, want %s", c.http1, body, c.want)
		}
	}
	if backend.Connections(true) == backend.Connections(true) {
		t.Error("two accounts share connections")
	}
}
