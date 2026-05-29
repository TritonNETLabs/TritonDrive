package observability

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// Protect serves h only to requests bearing token ("Authorization: Bearer
// <token>", which Prometheus sends with authorization.credentials). With
// no token the endpoint is off. Metrics name accounts, volumes and shares,
// so they are not served to everyone.
func Protect(token string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if token == "" {
			http.Error(w, "metrics are off; set TD_METRICS_TOKEN to serve them", http.StatusNotFound)
			return
		}
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(token)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="TritonDrive metrics"`)
			http.Error(w, "a bearer token is required", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
