// Package webui serves the web application (Layer 4) built from web/ and
// embedded into the daemon at build time, so the runtime image stays a
// single static binary.
//
// `npm run build` in web/ writes the bundle into dist/ here. A checkout that
// has not built it serves a page explaining how, so Go builds and tests never
// depend on Node.
package webui

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed all:dist
var files embed.FS

const placeholder = `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>TritonDrive</title></head>
<body style="font-family:system-ui;max-width:40em;margin:4em auto;line-height:1.5">
<h1>TritonDrive</h1><p>The daemon is running, but this build does not include the web application.</p>
<p>Build it with <code>cd web &amp;&amp; npm ci &amp;&amp; npm run build</code> and rebuild the daemon, or use the container image,
which always includes it. The API is at <code>/api/</code>.</p></body></html>`

// Handler serves the web application.
func Handler() http.Handler { return handler(files) }

func handler(root fs.FS) http.Handler {
	dist, err := fs.Sub(root, "dist")
	built := err == nil
	if built {
		_, err = fs.Stat(dist, "index.html")
		built = err == nil
	}
	var serve http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(placeholder))
	})
	if built {
		serve = http.FileServer(http.FS(dist))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			h.Set("Cache-Control", "public, max-age=31536000, immutable") // names carry content hashes
		} else {
			h.Set("Cache-Control", "no-cache")
		}
		if strings.HasPrefix(r.URL.Path, "/.") {
			http.NotFound(w, r)
			return
		}
		// A public link's address, /l/{code}, is the application's page
		// (ADR-0061), kept out of search engines.
		if code, ok := strings.CutPrefix(r.URL.Path, "/l/"); ok && code != "" && !strings.Contains(code, "/") {
			h.Set("X-Robots-Tag", "noindex, nofollow")
			r = r.Clone(r.Context())
			r.URL.Path = "/"
		}
		serve.ServeHTTP(w, r)
	})
}
