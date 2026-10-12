package alert

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"os"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var ctx = context.Background()

func TestCheck(t *testing.T) {
	ok := []struct {
		in, want Channel
	}{
		{Channel{Kind: Email, Host: " smtp.example.com ", From: "nas@example.com", To: []string{"a@example.com, b@example.com"}},
			Channel{Kind: Email, Host: "smtp.example.com", Port: 587, Security: StartTLS, From: "nas@example.com", To: []string{"a@example.com", "b@example.com"}}},
		{Channel{Kind: Email, Host: "mail.example.com", Security: TLS, Username: "nas", Password: "pw", From: "NAS <nas@example.com>", To: []string{"Kim <kim@example.com>"}},
			Channel{Kind: Email, Host: "mail.example.com", Port: 465, Security: TLS, Username: "nas", Password: "pw", From: `"NAS" <nas@example.com>`, To: []string{"kim@example.com"}}},
		{Channel{Kind: Email, Host: "relay.lan", Security: NoTLS, From: "nas@lan", To: []string{"me@lan"}, Topic: "dropped"},
			Channel{Kind: Email, Host: "relay.lan", Port: 25, Security: NoTLS, From: "nas@lan", To: []string{"me@lan"}}},
		{Channel{Kind: Ntfy, Topic: "td-alerts", Host: "dropped"}, Channel{Kind: Ntfy, Server: DefaultNtfy, Topic: "td-alerts"}},
		{Channel{Kind: Ntfy, Server: "http://ntfy.lan:8080/", Topic: "nas", Token: " tk_1 "}, Channel{Kind: Ntfy, Server: "http://ntfy.lan:8080", Topic: "nas", Token: "tk_1"}},
		{Channel{Kind: Webhook, URL: " https://discord.com/api/webhooks/1/secret ", Format: FormatDiscord},
			Channel{Kind: Webhook, URL: "https://discord.com/api/webhooks/1/secret", Format: FormatDiscord}},
		{Channel{Kind: Webhook, URL: "http://ha.lan:8123/api/webhook/nas?x=1"}, Channel{Kind: Webhook, URL: "http://ha.lan:8123/api/webhook/nas?x=1", Format: FormatJSON}},
	}
	for _, c := range ok {
		got := c.in
		if err := got.Check(); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("Check(%+v) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
	bad := []Channel{
		{Kind: "sms"},
		{Kind: Email, Host: "", From: "a@b", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com:587", From: "a@b", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com", From: "nobody", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com", From: "a@b"},
		{Kind: Email, Host: "smtp.example.com", From: "a@b", To: []string{"c@d, not an address"}},
		{Kind: Email, Host: "smtp.example.com", Security: NoTLS, Username: "u", Password: "p", From: "a@b", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com", Password: "p", From: "a@b", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com", Port: 70000, From: "a@b", To: []string{"c@d"}},
		{Kind: Email, Host: "smtp.example.com", Security: "ssl", From: "a@b", To: []string{"c@d"}},
		{Kind: Ntfy, Topic: "with space"},
		{Kind: Ntfy, Topic: ""},
		{Kind: Ntfy, Server: "ntfy.sh", Topic: "t"},
		{Kind: Ntfy, Server: "https://ntfy.sh/topic", Topic: "t"},
		{Kind: Webhook, URL: "ftp://example.com/hook"},
		{Kind: Webhook, URL: "https://user:pw@example.com/hook"},
		{Kind: Webhook, URL: "https://example.com/hook", Format: "teams"},
	}
	for _, c := range bad {
		var ce CheckError
		if err := c.Check(); !errors.As(err, &ce) {
			t.Errorf("Check(%+v) = %v; want it refused", c, err)
		}
	}
}

func TestLabels(t *testing.T) {
	e := Channel{Kind: Email, Host: "smtp.example.com", To: []string{"a@example.com", "b@example.com"}}
	n := Channel{Kind: Ntfy, Server: "https://ntfy.sh", Topic: "nas"}
	w := Channel{Kind: Webhook, URL: "https://discord.com/api/webhooks/1/secret"}
	for _, c := range []struct{ got, want string }{
		{e.Label(), "a@example.com, b@example.com"},
		{n.Label(), "ntfy.sh/nas"},
		{w.Label(), "discord.com"},
		{w.MaskedURL(), "https://discord.com/…"},
		{(Channel{Kind: Webhook, URL: "http://ha.lan"}).MaskedURL(), "http://ha.lan"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
	if !e.SameDestination(Channel{Kind: Email, Host: "SMTP.example.com", To: []string{"a@example.com", "b@example.com"}, Password: "new"}) ||
		e.SameDestination(Channel{Kind: Email, Host: "smtp.example.com", To: []string{"a@example.com"}}) ||
		!n.SameDestination(Channel{Kind: Ntfy, Server: "https://ntfy.sh", Topic: "nas", Token: "t"}) ||
		n.SameDestination(Channel{Kind: Ntfy, Server: "https://ntfy.sh", Topic: "other"}) ||
		w.SameDestination(Channel{Kind: Webhook, URL: "https://discord.com/api/webhooks/1/other"}) {
		t.Error("SameDestination is wrong")
	}
	urgent, warning := Message{Urgent: true}, Message{}
	if c := (Channel{UrgentOnly: true}); !c.Wants(urgent) || c.Wants(warning) || !(Channel{}).Wants(warning) {
		t.Error("Wants is wrong")
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.50 KB", 10 << 30: "10.0 GB", 1023 << 20: "1023 MB", 99960: "97.6 KB"} {
		if got := FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q; want %q", n, got, want)
		}
	}
}

// ---- Email ----------------------------------------------------------------------

// fakeSMTP is a mail server for tests: STARTTLS or TLS from the start, and
// AUTH PLAIN or LOGIN once encrypted.
type fakeSMTP struct {
	ln       net.Listener
	cert     tls.Certificate
	startTLS bool
	implicit bool
	auth     string // the mechanisms offered, such as "PLAIN LOGIN"
	mu       sync.Mutex
	got      []received
}

type received struct {
	user, pass, mech, from string
	to                     []string
	data                   string
	tls                    bool
}

// testCert makes a certificate for 127.0.0.1 and a client configuration
// that trusts it.
func testCert(t *testing.T) (tls.Certificate, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake mail"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, &tls.Config{RootCAs: pool}
}

func newFakeSMTP(t *testing.T, f *fakeSMTP) (*fakeSMTP, Sender, int) {
	t.Helper()
	cert, client := testCert(t)
	f.cert = cert
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if f.implicit {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	}
	f.ln = ln
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	return f, Sender{TLS: client, Timeout: 5 * time.Second}, ln.Addr().(*net.TCPAddr).Port
}

func (f *fakeSMTP) handle(c net.Conn) {
	defer func() { c.Close() }()
	encrypted := f.implicit
	r := textproto.NewConn(c)
	r.PrintfLine("220 fake ESMTP")
	var m received
	b64 := base64.StdEncoding
	for {
		line, err := r.ReadLine()
		if err != nil {
			return
		}
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		switch strings.ToUpper(words[0]) {
		case "EHLO", "HELO":
			lines := []string{"fake"}
			if f.startTLS && !encrypted {
				lines = append(lines, "STARTTLS")
			}
			if f.auth != "" && encrypted {
				lines = append(lines, "AUTH "+f.auth)
			}
			lines = append(lines, "8BITMIME")
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				r.PrintfLine("250%s%s", sep, l)
			}
		case "STARTTLS":
			r.PrintfLine("220 go ahead")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{f.cert}})
			if tc.Handshake() != nil {
				return
			}
			c, r, encrypted = tc, textproto.NewConn(tc), true
		case "AUTH":
			m.mech = strings.ToUpper(words[1])
			if m.mech == "PLAIN" {
				raw, _ := b64.DecodeString(words[2])
				parts := bytes.Split(raw, []byte{0})
				m.user, m.pass = string(parts[1]), string(parts[2])
			} else {
				r.PrintfLine("334 %s", b64.EncodeToString([]byte("Username:")))
				u, _ := r.ReadLine()
				r.PrintfLine("334 %s", b64.EncodeToString([]byte("Password:")))
				p, _ := r.ReadLine()
				ub, _ := b64.DecodeString(u)
				pb, _ := b64.DecodeString(p)
				m.user, m.pass = string(ub), string(pb)
			}
			r.PrintfLine("235 signed in")
		case "MAIL":
			m.from = between(line)
			r.PrintfLine("250 ok")
		case "RCPT":
			m.to = append(m.to, between(line))
			r.PrintfLine("250 ok")
		case "DATA":
			r.PrintfLine("354 go on")
			data, err := r.ReadDotBytes()
			if err != nil {
				return
			}
			m.data, m.tls = string(data), encrypted
			f.mu.Lock()
			f.got = append(f.got, m)
			f.mu.Unlock()
			r.PrintfLine("250 queued")
		case "QUIT":
			r.PrintfLine("221 bye")
			return
		default:
			r.PrintfLine("250 ok")
		}
	}
}

func between(line string) string {
	i, j := strings.IndexByte(line, '<'), strings.IndexByte(line, '>')
	if i < 0 || j < i {
		return ""
	}
	return line[i+1 : j]
}

func (f *fakeSMTP) received(t *testing.T) received {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) != 1 {
		t.Fatalf("the mail server got %d messages; want 1", len(f.got))
	}
	return f.got[0]
}

// readMail decodes a message's subject, headers and text.
func readMail(t *testing.T, data string) (string, mail.Header, string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	subj, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	return subj, msg.Header, strings.ReplaceAll(string(body), "\r\n", "\n")
}

var urgentMsg = Message{Kind: "locked", Title: "TritonDrive is locked", Text: "It unlocks when an administrator signs in. Ça marche.",
	Urgent: true, Pool: "home", Link: "https://nas.example.com/#/", Time: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)}

func TestEmailStartTLS(t *testing.T) {
	f, s, port := newFakeSMTP(t, &fakeSMTP{startTLS: true, auth: "PLAIN LOGIN"})
	c := Channel{Kind: Email, Host: "127.0.0.1", Port: port, Username: "nas", Password: "app-password", From: "nas@example.com", To: []string{"kim@example.com, lee@example.com"}}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, c, urgentMsg); err != nil {
		t.Fatal(err)
	}
	got := f.received(t)
	if !got.tls || got.mech != "PLAIN" || got.user != "nas" || got.pass != "app-password" || got.from != "nas@example.com" ||
		!reflect.DeepEqual(got.to, []string{"kim@example.com", "lee@example.com"}) {
		t.Fatalf("the mail server got %+v", got)
	}
	subj, h, text := readMail(t, got.data)
	if subj != "TritonDrive: TritonDrive is locked" || h.Get("Importance") != "high" || !strings.HasPrefix(h.Get("From"), `"TritonDrive" <nas@example.com>`) {
		t.Errorf("subject %q, headers %v", subj, h)
	}
	if want := "It unlocks when an administrator signs in. Ça marche.\n\nOpen TritonDrive: https://nas.example.com/#/\nPool: home"; strings.TrimSpace(text) != want {
		t.Errorf("text %q; want %q", text, want)
	}
}

func TestEmailLoginAndTLS(t *testing.T) {
	f, s, port := newFakeSMTP(t, &fakeSMTP{implicit: true, auth: "LOGIN"})
	c := Channel{Kind: Email, Host: "127.0.0.1", Port: port, Security: TLS, Username: "nas", Password: "pw", From: "nas@example.com", To: []string{"kim@example.com"}}
	fixed := urgentMsg
	fixed.Fixed, fixed.Title = true, "Fixed: TritonDrive is unlocked"
	if err := s.Send(ctx, c, fixed); err != nil {
		t.Fatal(err)
	}
	got := f.received(t)
	if !got.tls || got.mech != "LOGIN" || got.user != "nas" || got.pass != "pw" {
		t.Fatalf("the mail server got %+v", got)
	}
	if subj, h, _ := readMail(t, got.data); subj != "TritonDrive: Fixed: TritonDrive is unlocked" || h.Get("Importance") != "" {
		t.Errorf("subject %q, importance %q", subj, h.Get("Importance"))
	}
}

func TestEmailRefusals(t *testing.T) {
	// No STARTTLS offered: nothing is sent in the clear.
	f, s, port := newFakeSMTP(t, &fakeSMTP{auth: "PLAIN"})
	c := Channel{Kind: Email, Host: "127.0.0.1", Port: port, Security: StartTLS, Username: "nas", Password: "pw", From: "a@example.com", To: []string{"b@example.com"}}
	if err := s.Send(ctx, c, urgentMsg); err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("without STARTTLS: %v", err)
	}
	if len(f.got) != 0 {
		t.Fatal("a message was sent")
	}
	// A certificate not trusted.
	_, _, port = newFakeSMTP(t, &fakeSMTP{startTLS: true})
	c.Port = port
	if err := (Sender{Timeout: 5 * time.Second}).Send(ctx, c, urgentMsg); err == nil || err.Error() != "127.0.0.1's certificate isn't trusted" {
		t.Fatalf("an untrusted certificate: %v", err)
	}
	// Nothing listens.
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	where := closed.Addr().String()
	closed.Close()
	c.Port = closed.Addr().(*net.TCPAddr).Port
	if err := s.Send(ctx, c, urgentMsg); err == nil || err.Error() != where+" refused the connection: nothing is listening there" {
		t.Fatalf("nothing listening: %v", err)
	}
	// Nobody answers.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c.Port = ln.Addr().(*net.TCPAddr).Port
	start := time.Now()
	if err := (Sender{Timeout: 300 * time.Millisecond}).Send(ctx, c, urgentMsg); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("a server that never answers: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("it gave up after %s", d)
	}
}

// ---- ntfy and webhooks -------------------------------------------------------------

type hook struct {
	srv    *httptest.Server
	status int
	mu     sync.Mutex
	paths  []string
	auths  []string
	bodies []map[string]any
}

func newHook(t *testing.T) *hook {
	h := &hook{status: http.StatusOK}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		h.paths, h.auths, h.bodies = append(h.paths, r.URL.Path), append(h.auths, r.Header.Get("Authorization")), append(h.bodies, body)
		st := h.status
		h.mu.Unlock()
		w.WriteHeader(st)
		if st != http.StatusOK {
			io.WriteString(w, `{"error":"no such hook"}`)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func TestNtfy(t *testing.T) {
	h := newHook(t)
	c := Channel{Kind: Ntfy, Server: h.srv.URL, Topic: "nas-alerts", Token: "tk_secret"}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	fixed := urgentMsg
	fixed.Fixed = true
	for _, m := range []Message{urgentMsg, fixed, {Kind: "account-unreachable", Title: "Account s3-1 isn't answering", Text: "It has failed for 15 minutes."}} {
		if err := (Sender{}).Send(ctx, c, m); err != nil {
			t.Fatal(err)
		}
	}
	if h.paths[0] != "/" || h.auths[0] != "Bearer tk_secret" {
		t.Errorf("path %q, authorization %q", h.paths[0], h.auths[0])
	}
	b := h.bodies[0]
	if b["topic"] != "nas-alerts" || b["title"] != "TritonDrive is locked" || b["click"] != "https://nas.example.com/#/" || b["priority"] != 5.0 ||
		b["message"] != "It unlocks when an administrator signs in. Ça marche.\n\nPool: home" {
		t.Errorf("the urgent alert: %v", b)
	}
	if h.bodies[1]["priority"] != 2.0 || h.bodies[2]["priority"] != 3.0 || h.bodies[2]["click"] != nil {
		t.Errorf("fixed %v, warning %v", h.bodies[1], h.bodies[2])
	}
}

func TestWebhooks(t *testing.T) {
	h := newHook(t)
	send := func(format string) map[string]any {
		t.Helper()
		c := Channel{Kind: Webhook, URL: h.srv.URL + "/hook/secret-part", Format: format}
		if err := c.Check(); err != nil {
			t.Fatal(err)
		}
		if err := (Sender{}).Send(ctx, c, urgentMsg); err != nil {
			t.Fatal(err)
		}
		return h.bodies[len(h.bodies)-1]
	}
	j := send(FormatJSON)
	if j["kind"] != "locked" || j["title"] != urgentMsg.Title || j["urgent"] != true || j["fixed"] != false || j["pool"] != "home" || j["time"] != "2026-12-05T09:00:00Z" {
		t.Errorf("JSON: %v", j)
	}
	if d := send(FormatDiscord); d["username"] != "TritonDrive" ||
		d["content"] != "**TritonDrive is locked**\nIt unlocks when an administrator signs in. Ça marche.\n\nOpen TritonDrive: https://nas.example.com/#/\nPool: home" {
		t.Errorf("Discord: %v", d)
	}
	m := urgentMsg
	m.Title = "Account <a&b> refuses its sign-in"
	c := Channel{Kind: Webhook, URL: h.srv.URL + "/hook", Format: FormatSlack}
	if err := (Sender{}).Send(ctx, c, m); err != nil {
		t.Fatal(err)
	}
	if s := h.bodies[len(h.bodies)-1]["text"]; s != "*Account &lt;a&amp;b&gt; refuses its sign-in*\nIt unlocks when an administrator signs in. Ça marche.\n\nPool: home\n<https://nas.example.com/#/|Open TritonDrive>" {
		t.Errorf("Slack: %q", s)
	}
	if h.paths[0] != "/hook/secret-part" {
		t.Errorf("path %q", h.paths[0])
	}
}

// TestErrorsKeepSecrets: an error names a webhook's host, never the rest of
// its address, which carries its secret.
func TestErrorsKeepSecrets(t *testing.T) {
	h := newHook(t)
	h.status = http.StatusNotFound
	c := Channel{Kind: Webhook, URL: h.srv.URL + "/api/webhooks/1/s3cr3t", Format: FormatJSON}
	err := (Sender{}).Send(ctx, c, urgentMsg)
	if err == nil || !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("a 404: %v", err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close() // nothing listens there now
	c.URL = "http://" + addr + "/api/webhooks/1/s3cr3t"
	err = (Sender{}).Send(ctx, c, urgentMsg)
	if err == nil || err.Error() != addr+" refused the connection: nothing is listening there" {
		t.Fatalf("nothing listening: %v", err)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("%v doesn't keep Go's error underneath", err)
	}
}

// TestPlainReach: the usual reasons a server can't be reached, in plain
// words, not Go's.
func TestPlainReach(t *testing.T) {
	dial := func(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }
	for _, tc := range []struct {
		where string
		err   error
		want  string
	}{
		{"nowhere.invalid", dial(&net.DNSError{Err: "no such host", Name: "nowhere.invalid", Server: "127.0.0.11:53", IsNotFound: true}),
			"nowhere.invalid isn't a known address: check the spelling"},
		{"mail.example.com:587", dial(&net.DNSError{Err: "no such host", Name: "mail.example.com", IsNotFound: true}),
			"mail.example.com isn't a known address: check the spelling"},
		{"hook:9000", dial(os.NewSyscallError("connect", syscall.ECONNREFUSED)),
			"hook:9000 refused the connection: nothing is listening there"},
		{"10.9.9.9:25", dial(os.NewSyscallError("connect", syscall.EHOSTUNREACH)),
			"10.9.9.9 can't be reached from this node"},
		{"10.9.9.9:25", dial(os.NewSyscallError("connect", syscall.ENETUNREACH)),
			"10.9.9.9 can't be reached from this node"},
		{"mail.example.com:465", &tls.CertificateVerificationError{Err: x509.HostnameError{Host: "mail.example.com"}},
			"mail.example.com's certificate is for another name"},
		{"mail.example.com:465", &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.Expired}},
			"mail.example.com's certificate has expired, or isn't valid yet"},
		{"mail.example.com:465", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
			"mail.example.com's certificate isn't trusted"},
		{"mail.example.com:465", &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Reason: x509.NotAuthorizedToSign}},
			"mail.example.com's certificate isn't trusted"},
	} {
		got := plainReach(tc.where, tc.err)
		if got == nil || got.Error() != tc.want {
			t.Errorf("plainReach(%q, %v) = %v; want %q", tc.where, tc.err, got, tc.want)
		}
		if !errors.Is(got, tc.err) {
			t.Errorf("plainReach(%q, %v) doesn't keep the error underneath", tc.where, tc.err)
		}
	}
	// Anything else is left to the caller's words.
	if got := plainReach("hook:9000", io.ErrUnexpectedEOF); got != nil {
		t.Errorf("an unexpected EOF: %v; want nil", got)
	}
}
