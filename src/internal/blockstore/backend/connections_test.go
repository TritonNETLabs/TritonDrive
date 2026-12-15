package backend

import (
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestConnections: an account's connections reach a server that speaks
// HTTP/2, as Google's and Microsoft's do -- over HTTP/1.1 when kept to it,
// as Google Drive's are, else over HTTP/2. Kept to HTTP/1.1, they once
// still offered HTTP/2, the server took it, and every request failed.
func TestConnections(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Proto)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	cas := x509.NewCertPool()
	cas.AddCert(srv.Certificate())

	for _, c := range []struct {
		http1 bool
		want  string
	}{{true, "HTTP/1.1"}, {false, "HTTP/2.0"}} {
		tr := Connections(c.http1)
		defer tr.CloseIdleConnections()
		tr.TLSClientConfig.RootCAs = cas
		resp, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Get(srv.URL)
		if err != nil {
			t.Errorf("http1 %v: %v", c.http1, err)
			continue
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || string(got) != c.want {
			t.Errorf("http1 %v: the server saw %q (%v), want %s", c.http1, got, err, c.want)
		}
	}
}
