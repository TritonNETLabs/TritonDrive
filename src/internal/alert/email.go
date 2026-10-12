package alert

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (s Sender) tlsConfig(host string) *tls.Config {
	if s.TLS != nil {
		c := s.TLS.Clone()
		if c.ServerName == "" {
			c.ServerName = host
		}
		return c
	}
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// email sends m through c's mail server.
func (s Sender) email(ctx context.Context, c Channel, m Message) error {
	addr := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	conf := s.tlsConfig(c.Host)
	d := &net.Dialer{}
	var conn net.Conn
	var err error
	if c.Security == TLS {
		conn, err = (&tls.Dialer{NetDialer: d, Config: conf}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		if p := plainReach(addr, err); p != nil {
			return p
		}
		return fmt.Errorf("reaching %s: %w", addr, err)
	}
	// net/smtp takes no context: a deadline in the past ends a call.
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	cl, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("%s: %w", addr, err)
	}
	defer cl.Close()
	if c.Security == StartTLS {
		if ok, _ := cl.Extension("STARTTLS"); !ok {
			return fmt.Errorf("%s doesn't offer STARTTLS: choose TLS, or another port", addr)
		}
		if err := cl.StartTLS(conf); err != nil {
			if p := plainReach(addr, err); p != nil {
				return p
			}
			return fmt.Errorf("%s: starting TLS: %w", addr, err)
		}
	}
	if c.Username != "" {
		if err := cl.Auth(authFor(cl, c)); err != nil {
			return fmt.Errorf("%s refused the sign-in: %w", c.Host, err)
		}
	}
	from, err := mail.ParseAddress(c.From)
	if err != nil {
		return fmt.Errorf("the sender %q: %w", c.From, err)
	}
	if err := cl.Mail(from.Address); err != nil {
		return fmt.Errorf("%s refused the sender %s: %w", c.Host, from.Address, err)
	}
	for _, to := range c.To {
		if err := cl.Rcpt(to); err != nil {
			return fmt.Errorf("%s refused %s: %w", c.Host, to, err)
		}
	}
	w, err := cl.Data()
	if err != nil {
		return fmt.Errorf("%s: %w", c.Host, err)
	}
	if _, err := w.Write(compose(c, m)); err != nil {
		return fmt.Errorf("%s: %w", c.Host, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("%s did not take the message: %w", c.Host, err)
	}
	cl.Quit()
	return nil
}

// authFor signs in with PLAIN, or LOGIN when the server offers only that,
// as Office 365's does.
func authFor(cl *smtp.Client, c Channel) smtp.Auth {
	if ok, mechs := cl.Extension("AUTH"); ok {
		m := strings.Fields(strings.ToUpper(mechs))
		if !slices.Contains(m, "PLAIN") && slices.Contains(m, "LOGIN") {
			return loginAuth{c.Username, c.Password}
		}
	}
	return smtp.PlainAuth("", c.Username, c.Password, c.Host)
}

type loginAuth struct{ user, pass string }

func (a loginAuth) Start(info *smtp.ServerInfo) (string, []byte, error) {
	if !info.TLS {
		return "", nil, errors.New("unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a loginAuth) Next(from []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(from))) {
	case "username:":
		return []byte(a.user), nil
	case "password:":
		return []byte(a.pass), nil
	}
	return nil, fmt.Errorf("unexpected question %q", from)
}

// subject is an email's subject.
func subject(m Message) string { return "TritonDrive: " + m.Title }

// plain is a message's text with the link to open and the pool's name.
func plain(m Message, link bool) string {
	var foot []string
	if link && m.Link != "" {
		foot = append(foot, "Open TritonDrive: "+m.Link)
	}
	if m.Pool != "" {
		foot = append(foot, "Pool: "+m.Pool)
	}
	if len(foot) == 0 {
		return m.Text
	}
	return m.Text + "\n\n" + strings.Join(foot, "\n")
}

// compose writes an email: plain text, quoted-printable, CRLF.
func compose(c Channel, m Message) []byte {
	from, _ := mail.ParseAddress(c.From)
	if from == nil {
		from = &mail.Address{Address: c.From}
	}
	if from.Name == "" {
		from.Name = "TritonDrive"
	}
	var to []string
	for _, t := range c.To {
		to = append(to, (&mail.Address{Address: t}).String())
	}
	domain := "tritondrive"
	if i := strings.LastIndexByte(from.Address, '@'); i >= 0 {
		domain = from.Address[i+1:]
	}
	id := make([]byte, 12)
	rand.Read(id)
	var b bytes.Buffer
	hdr := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	hdr("From", from.String())
	hdr("To", strings.Join(to, ", "))
	hdr("Subject", mime.QEncoding.Encode("utf-8", subject(m)))
	hdr("Date", m.Time.Format(time.RFC1123Z))
	hdr("Message-ID", "<"+hex.EncodeToString(id)+"@"+domain+">")
	if m.Urgent && !m.Fixed {
		hdr("Importance", "high")
		hdr("X-Priority", "1")
	}
	hdr("MIME-Version", "1.0")
	hdr("Content-Type", "text/plain; charset=utf-8")
	hdr("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	qp.Write([]byte(strings.ReplaceAll(plain(m, true), "\n", "\r\n")))
	qp.Close()
	b.WriteString("\r\n")
	return b.Bytes()
}
