package backend

import (
	"crypto/tls"
	"net/http"
)

// Connections returns an HTTP transport for one account (ADR-0069). An
// account's uploads go up together; sharing Go's default transport, every
// account of a provider shared it, and over HTTP/2 one connection: one
// network connection's pace for them all, and a stalled one held up every
// account. Each account now has connections of its own, enough kept open
// for its uploads at once and its reads.
//
// http1 keeps it to HTTP/1.1: each request at once then has a connection
// of its own. Google Drive's are, as rclone's are by default: it lists an
// unsolved problem between Drive and HTTP/2.
func Connections(http1 bool) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 2 * defaultUploadsMax
	if http1 {
		var p http.Protocols
		p.SetHTTP1(true)
		tr.Protocols, tr.ForceAttemptHTTP2 = &p, false
		// The clone offers HTTP/2 in the TLS handshake, as the default
		// transport does. Servers that speak it, Google's among them, take
		// the offer, and would then be sent HTTP/1.1.
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = new(tls.Config)
		}
		tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	return tr
}
