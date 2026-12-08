package webui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func get(t *testing.T, h http.Handler, path string) *http.Response {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w.Result()
}

func TestBuiltApplication(t *testing.T) {
	h := handler(fstest.MapFS{
		"dist/index.html":      {Data: []byte("<!doctype html><title>TritonDrive</title>")},
		"dist/assets/app-1.js": {Data: []byte("console.log(1)")},
		"dist/.keep":           {},
	})
	resp := get(t, h, "/")
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<title>TritonDrive") {
		t.Fatalf("GET / = %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Frame-Options") != "DENY" || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("headers = %v", resp.Header)
	}
	resp = get(t, h, "/assets/app-1.js")
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("asset = %d %v", resp.StatusCode, resp.Header)
	}
	if resp := get(t, h, "/.keep"); resp.StatusCode != 404 {
		t.Fatalf("dotfile served: %d", resp.StatusCode)
	}
	if resp := get(t, h, "/assets/missing.js"); resp.StatusCode != 404 {
		t.Fatalf("missing asset: %d", resp.StatusCode)
	}
	// A public link's address is the application (ADR-0061).
	resp = get(t, h, "/l/AbCdEfGhIjKlMnOpQrStUv")
	body, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(body), "<title>TritonDrive") || resp.Header.Get("X-Robots-Tag") == "" {
		t.Fatalf("a link's page = %d %v %s", resp.StatusCode, resp.Header, body)
	}
	for _, p := range []string{"/l/", "/l/a/b"} {
		if resp := get(t, h, p); resp.StatusCode != 404 {
			t.Errorf("GET %s = %d", p, resp.StatusCode)
		}
	}
}

func TestPlaceholderWithoutBuild(t *testing.T) {
	for name, root := range map[string]fstest.MapFS{
		"keep only": {"dist/.keep": {}},
		"no dist":   {},
	} {
		h := handler(root)
		resp := get(t, h, "/")
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || !strings.Contains(string(body), "npm run build") {
			t.Errorf("%s: GET / = %d %s", name, resp.StatusCode, body)
		}
		if resp := get(t, h, "/other"); resp.StatusCode != 404 {
			t.Errorf("%s: GET /other = %d", name, resp.StatusCode)
		}
	}
	// The real embedded files serve one or the other.
	if resp := get(t, Handler(), "/"); resp.StatusCode != 200 {
		t.Fatalf("embedded GET / = %d", resp.StatusCode)
	}
}
