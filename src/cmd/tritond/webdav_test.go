package main

import (
	"net/http"
	"testing"
)

// TestWebDAVTopLevelServed: the daemon answers /dav itself, without the
// slash, as it answers /dav/, rather than redirecting it: Windows asks for
// the top level so, and a WebDAV client may not follow a redirect
// (ADR-0064). Both ask for a sign-in, from the WebDAV handler.
func TestWebDAVTopLevelServed(t *testing.T) {
	d := startDaemon(t, t.TempDir())
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, p := range []string{"/dav", "/dav/"} {
		req, err := http.NewRequest("PROPFIND", d.http+p, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Depth", "1")
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
			t.Fatalf("PROPFIND %s: %d %q, want 401 with a sign-in asked for", p, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
}
