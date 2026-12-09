package httpapi

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// BrowserCookie marks a browser that signed in before: an account under
// attack still takes sign-ins from it (ADR-0057). It holds a random token,
// and the system database only its hash.
const BrowserCookie = "td_browser"

// browserMaxAge is how long a browser keeps its cookie: the most browsers
// allow, 400 days.
const browserMaxAge = 400 * 24 * 60 * 60

// Proxies works out who each web request is from (ADR-0057): the
// connection's address, or behind a proxy TritonDrive trusts, the address
// the proxy says in X-Forwarded-For.
type Proxies struct {
	// Trusted are the proxies trusted to say who a request is from
	// (TD_TRUSTED_PROXIES).
	Trusted []netip.Prefix
	Log     *slog.Logger

	mu     sync.Mutex
	seen   netip.Addr // a proxy not trusted, that sent X-Forwarded-For
	seenAt time.Time
}

// ParseProxies reads TD_TRUSTED_PROXIES: addresses and networks,
// separated by commas or spaces.
func ParseProxies(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if a, err := netip.ParseAddr(f); err == nil {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			return nil, fmt.Errorf("%q: want an address such as 172.18.0.5, or a network such as 172.18.0.0/16", f)
		}
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func (p *Proxies) trusted(a netip.Addr) bool {
	for _, t := range p.Trusted {
		if t.Contains(a) {
			return true
		}
	}
	return false
}

// Addr returns the address a request is from.
func (p *Proxies) Addr(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	addr := ap.Addr().Unmap()
	fwd := r.Header.Values("X-Forwarded-For")
	if len(fwd) == 0 {
		return addr
	}
	if !p.trusted(addr) {
		p.untrusted(addr)
		return addr
	}
	// The last address a trusted proxy added that isn't another trusted
	// proxy is the client's; what comes before it, anyone could have sent.
	hops := strings.Split(strings.Join(fwd, ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		addr = hop.Unmap()
		if !p.trusted(addr) {
			break
		}
	}
	return addr
}

// untrusted notes a proxy TritonDrive doesn't trust: once in the log, and
// for Settings.
func (p *Proxies) untrusted(a netip.Addr) {
	p.mu.Lock()
	first := !p.seen.IsValid()
	p.seen, p.seenAt = a, time.Now()
	p.mu.Unlock()
	if first && p.Log != nil {
		p.Log.Warn("requests come through a proxy TritonDrive doesn't trust, so it sees the proxy's address, not people's: set TD_TRUSTED_PROXIES to it (ADR-0057)",
			"proxy", a.String())
	}
}

// Untrusted returns the latest proxy seen that isn't trusted, and when.
func (p *Proxies) Untrusted() (netip.Addr, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen, p.seenAt
}

// Wrap gives each request its peer (adapter.PeerOf): its address, its
// protocol, and for the web app its browser.
func (p *Proxies) Wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := adapter.Peer{Addr: p.Addr(r), Protocol: "web"}
		if r.URL.Path == "/dav" || strings.HasPrefix(r.URL.Path, "/dav/") {
			peer.Protocol = "webdav"
		} else {
			peer.Agent = r.UserAgent()
			if c, err := r.Cookie(BrowserCookie); err == nil && browserToken(c.Value) {
				peer.Browser = c.Value
			}
		}
		h.ServeHTTP(w, r.WithContext(adapter.WithPeer(r.Context(), peer)))
	})
}

// browserToken says whether s is a token the browser cookie holds.
func browserToken(s string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(raw) == 32
}

// withBrowser makes sure a sign-in's peer has a browser, and returns the
// cookie that keeps it: set it once the sign-in works (ADR-0057).
func (a *API) withBrowser(r *http.Request) (*http.Request, *http.Cookie) {
	peer, _ := adapter.PeerOf(r.Context())
	if peer.Browser == "" {
		raw := make([]byte, 32)
		rand.Read(raw)
		peer.Browser = base64.RawURLEncoding.EncodeToString(raw)
		if peer.Agent == "" {
			peer.Agent = r.UserAgent()
		}
		if peer.Protocol == "" {
			peer.Protocol = "web"
		}
		r = r.WithContext(adapter.WithPeer(r.Context(), peer))
	}
	return r, &http.Cookie{Name: BrowserCookie, Value: peer.Browser, Path: "/", HttpOnly: true, Secure: a.SecureCookies,
		SameSite: http.SameSiteLaxMode, MaxAge: browserMaxAge}
}
