// Package alert sends TritonDrive's alerts (ADR-0050): by email, to an
// ntfy server for phones, or to a webhook. It knows nothing of what went
// wrong: the server says so in a Message, and keeps the channels.
//
// A channel's secrets -- a mail password, an ntfy token, a webhook's
// address, which for most services carries one -- are kept as they are,
// not sealed under the master key: a node that waits to be unlocked must
// still say so (ADR-0050).
package alert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Message is one alert, its "Fixed:" message, a reminder, or a test.
type Message struct {
	// Kind names what it is about, such as "account-refused"; Subject
	// the account, volume, Tang server or task, if any.
	Kind    string `json:"kind"`
	Subject string `json:"subject,omitempty"`
	Title   string `json:"title"`
	Text    string `json:"text"`
	// Urgent alerts need someone soon; Fixed says a problem went.
	Urgent bool `json:"urgent"`
	Fixed  bool `json:"fixed"`
	// Pool is the pool's name, Link the web app's page to look at.
	Pool string    `json:"pool,omitempty"`
	Link string    `json:"link,omitempty"`
	Time time.Time `json:"time"`
}

// Channel kinds.
const (
	Email   = "email"
	Ntfy    = "ntfy"
	Webhook = "webhook"
)

// Email security.
const (
	StartTLS = "starttls" // port 587: plain, then TLS before signing in
	TLS      = "tls"      // port 465: TLS from the start
	NoTLS    = "none"     // port 25 on a trusted network: no sign-in
)

// Webhook formats.
const (
	FormatJSON    = "json"    // the Message as JSON
	FormatDiscord = "discord" // {"content": ...}
	FormatSlack   = "slack"   // {"text": ...}, which Mattermost takes too
)

// DefaultNtfy is the public ntfy server.
const DefaultNtfy = "https://ntfy.sh"

// Channel is where alerts go.
type Channel struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// UrgentOnly sends only urgent alerts, and their "Fixed:" messages.
	UrgentOnly bool      `json:"urgent_only,omitempty"`
	Added      time.Time `json:"added"`

	// Email: the mail server, how to reach it, the sign-in, and the
	// addresses.
	Host     string   `json:"host,omitempty"`
	Port     int      `json:"port,omitempty"`
	Security string   `json:"security,omitempty"`
	Username string   `json:"username,omitempty"`
	Password string   `json:"password,omitempty"`
	From     string   `json:"from,omitempty"`
	To       []string `json:"to,omitempty"`

	// ntfy: the server, the topic, and an access token if the server asks
	// for one.
	Server string `json:"server,omitempty"`
	Topic  string `json:"topic,omitempty"`
	Token  string `json:"token,omitempty"`

	// Webhook: its address, and the body's format.
	URL    string `json:"url,omitempty"`
	Format string `json:"format,omitempty"`
}

// CheckError is a channel refused, and why, in plain words.
type CheckError string

func (e CheckError) Error() string { return string(e) }

func refuse(format string, args ...any) error { return CheckError(fmt.Sprintf(format, args...)) }

var topicRE = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)

// Check checks a channel and fills in its defaults.
func (c *Channel) Check() error {
	switch c.Kind {
	case Email:
		c.Host = strings.TrimSpace(c.Host)
		if c.Host == "" || strings.ContainsAny(c.Host, " /:@") {
			return refuse("Enter the mail server's name, such as smtp.example.com.")
		}
		switch c.Security {
		case "":
			c.Security = StartTLS
		case StartTLS, TLS, NoTLS:
		default:
			return refuse("Choose STARTTLS, TLS or none.")
		}
		if c.Port == 0 {
			c.Port = map[string]int{StartTLS: 587, TLS: 465, NoTLS: 25}[c.Security]
		}
		if c.Port < 1 || c.Port > 65535 {
			return refuse("The port is a number from 1 to 65535.")
		}
		c.Username = strings.TrimSpace(c.Username)
		if c.Security == NoTLS && (c.Username != "" || c.Password != "") {
			return refuse("Signing in to the mail server needs STARTTLS or TLS.")
		}
		if c.Username == "" && c.Password != "" {
			return refuse("Enter the user name that goes with the password.")
		}
		from, err := mail.ParseAddress(strings.TrimSpace(c.From))
		if err != nil {
			return refuse("%q isn't an email address.", c.From)
		}
		if c.From = from.Address; from.Name != "" {
			c.From = from.String()
		}
		var to []string
		for _, t := range c.To {
			for part := range strings.SplitSeq(t, ",") {
				if part = strings.TrimSpace(part); part == "" {
					continue
				}
				a, err := mail.ParseAddress(part)
				if err != nil {
					return refuse("%q isn't an email address.", part)
				}
				to = append(to, a.Address)
			}
		}
		if len(to) == 0 || len(to) > 10 {
			return refuse("Enter one to ten addresses to send to.")
		}
		c.To = to
		c.Server, c.Topic, c.Token, c.URL, c.Format = "", "", "", "", ""
	case Ntfy:
		c.Server = strings.TrimSuffix(strings.TrimSpace(c.Server), "/")
		if c.Server == "" {
			c.Server = DefaultNtfy
		}
		if !webURL(c.Server, false) {
			return refuse("The ntfy server's address is https://host, or http:// on your own network.")
		}
		c.Topic = strings.TrimSpace(c.Topic)
		if !topicRE.MatchString(c.Topic) {
			return refuse("A topic is up to 64 letters, digits, - and _.")
		}
		c.Token = strings.TrimSpace(c.Token)
		c.clearEmail()
		c.URL, c.Format = "", ""
	case Webhook:
		c.URL = strings.TrimSpace(c.URL)
		if !webURL(c.URL, true) {
			return refuse("A webhook's address starts with https://, or http:// on your own network.")
		}
		switch c.Format {
		case "":
			c.Format = FormatJSON
		case FormatJSON, FormatDiscord, FormatSlack:
		default:
			return refuse("Choose JSON, Discord or Slack.")
		}
		c.clearEmail()
		c.Server, c.Topic, c.Token = "", "", ""
	default:
		return refuse("Choose email, ntfy or a webhook.")
	}
	return nil
}

func (c *Channel) clearEmail() {
	c.Host, c.Port, c.Security, c.Username, c.Password, c.From, c.To = "", 0, "", "", "", "", nil
}

// webURL says whether raw is an http(s) address with a host, and with a
// path and query only if path.
func webURL(raw string, path bool) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	return path || (u.RawQuery == "" && (u.Path == "" || u.Path == "/"))
}

// Label names a channel for people: its addresses, its ntfy topic, or its
// webhook's host.
func (c Channel) Label() string {
	switch c.Kind {
	case Email:
		return strings.Join(c.To, ", ")
	case Ntfy:
		return hostOf(c.Server) + "/" + c.Topic
	case Webhook:
		return hostOf(c.URL)
	}
	return c.Kind
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// MaskedURL is a webhook's address without what follows its host, which
// for most services is a secret.
func (c Channel) MaskedURL() string {
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Path == "" || u.Path == "/" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// SameDestination says whether two channels send to the same place: a
// changed destination is told at the old one first.
func (c Channel) SameDestination(o Channel) bool {
	switch c.Kind {
	case Email:
		return o.Kind == Email && strings.EqualFold(c.Host, o.Host) && strings.Join(c.To, ",") == strings.Join(o.To, ",")
	case Ntfy:
		return o.Kind == Ntfy && c.Server == o.Server && c.Topic == o.Topic
	case Webhook:
		return o.Kind == Webhook && c.URL == o.URL
	}
	return false
}

// Wants says whether the channel takes the message.
func (c Channel) Wants(m Message) bool { return !c.UrgentOnly || m.Urgent }

// Sender sends messages. The zero value is ready to use.
type Sender struct {
	// HTTP sends ntfy's and webhooks' requests; nil uses a client with
	// Timeout.
	HTTP *http.Client
	// TLS, if set, is the TLS configuration for mail servers; tests trust
	// their own certificate with it.
	TLS *tls.Config
	// Timeout bounds one sending; default 15 seconds.
	Timeout time.Duration
}

func (s Sender) timeout() time.Duration {
	if s.Timeout > 0 {
		return s.Timeout
	}
	return 15 * time.Second
}

func (s Sender) client() *http.Client {
	if s.HTTP != nil {
		return s.HTTP
	}
	return &http.Client{Timeout: s.timeout()}
}

// Send sends m to c.
func (s Sender) Send(ctx context.Context, c Channel, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	var err error
	switch c.Kind {
	case Email:
		err = s.email(ctx, c, m)
	case Ntfy:
		err = s.ntfy(ctx, c, m)
	case Webhook:
		err = s.webhook(ctx, c, m)
	default:
		return fmt.Errorf("alert: unknown channel kind %q", c.Kind)
	}
	if err != nil {
		var ne net.Error
		if ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
			return fmt.Errorf("%s did not answer in %s", c.Label(), s.timeout())
		}
	}
	return err
}

// plainReach says in plain words why where (a host, or host:port) could
// not be reached, or returns nil when it's none of the usual reasons. Go's
// own words ("dial tcp 172.23.0.2:2525: connect: connection refused") mean
// little to most people. The error stays underneath, for errors.Is and
// Send's timeout check.
func plainReach(where string, err error) error {
	host := where
	if h, _, e := net.SplitHostPort(where); e == nil {
		host = h
	}
	var (
		dns     *net.DNSError
		name    x509.HostnameError
		invalid x509.CertificateInvalidError
		unknown x509.UnknownAuthorityError
		said    string
	)
	switch {
	case errors.As(err, &dns) && dns.IsNotFound:
		said = host + " isn't a known address: check the spelling"
	case errors.Is(err, syscall.ECONNREFUSED):
		said = where + " refused the connection: nothing is listening there"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		said = host + " can't be reached from this node"
	case errors.As(err, &name):
		said = host + "'s certificate is for another name"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		said = host + "'s certificate has expired, or isn't valid yet"
	case errors.As(err, &unknown), errors.As(err, &invalid):
		said = host + "'s certificate isn't trusted"
	default:
		return nil
	}
	return &plainError{said, err}
}

type plainError struct {
	said string
	err  error
}

func (e *plainError) Error() string { return e.said }
func (e *plainError) Unwrap() error { return e.err }

// FormatBytes says a size in binary units, as the web app does: 1536 is
// "1.5 KB".
func FormatBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	if n < 0 {
		return "—"
	}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	digits := 2
	if i == 0 {
		digits = 0
	}
	for digits > 0 {
		r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', digits, 64), 64)
		if r < pow10(3-digits) {
			break
		}
		digits--
	}
	return strconv.FormatFloat(v, 'f', digits, 64) + " " + units[i]
}

func pow10(n int) float64 {
	p := 1.0
	for range n {
		p *= 10
	}
	return p
}
