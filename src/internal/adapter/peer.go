package adapter

import (
	"context"
	"fmt"
	"net/netip"
	"time"
)

// Peer is who asks to sign in: what TritonDrive counts wrong passwords by
// (ADR-0057). The web app's and WebDAV's peer comes from the HTTP request,
// through the proxies TritonDrive trusts; SFTP's from its connection.
type Peer struct {
	// Addr is the client's address; the zero value when unknown.
	Addr netip.Addr
	// Protocol is "web", "webdav", "sftp", or "s3" for changes made over S3
	// (ADR-0072).
	Protocol string
	// Browser is the web app's browser cookie, which marks a browser that
	// signed in before; "" for other clients.
	Browser string
	// Agent is the browser's User-Agent, shown with its sessions.
	Agent string
}

type peerKey struct{}

// WithPeer returns ctx carrying p.
func WithPeer(ctx context.Context, p Peer) context.Context {
	return context.WithValue(ctx, peerKey{}, p)
}

// PeerOf returns the peer ctx carries, if any.
func PeerOf(ctx context.Context) (Peer, bool) {
	p, ok := ctx.Value(peerKey{}).(Peer)
	return p, ok
}

// TooManyError refuses a sign-in after many wrong passwords (ADR-0057),
// before the password is checked: from the peer's address, or for the
// account from a place it hasn't signed in from.
type TooManyError struct {
	// Wait is how long until the refusal lifts, if the guessing stops.
	Wait time.Duration
	// Account says the account refuses new places, rather than the
	// address being blocked.
	Account bool
}

func (e *TooManyError) Error() string {
	if e.Account {
		return fmt.Sprintf("Too many wrong passwords for this account from new places. Try again %s, or sign in where you have before.", In(e.Wait))
	}
	return fmt.Sprintf("Too many wrong passwords from here. Try again %s.", In(e.Wait))
}

// In says when a wait ends, in words: "in 52 minutes".
func In(d time.Duration) string {
	switch m := int((d + time.Minute - 1) / time.Minute); {
	case m <= 1:
		return "in a minute"
	case m < 90:
		return fmt.Sprintf("in %d minutes", m)
	default:
		return fmt.Sprintf("in %d hours", (m+59)/60)
	}
}
