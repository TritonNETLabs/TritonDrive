package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ntfy publishes m to c's topic, as JSON to the server's root.
func (s Sender) ntfy(ctx context.Context, c Channel, m Message) error {
	priority, tags := 3, []string{"warning"}
	switch {
	case m.Kind == "test":
		tags = []string{"bell"}
	case m.Fixed:
		priority, tags = 2, []string{"white_check_mark"}
	case m.Urgent:
		priority, tags = 5, []string{"rotating_light"}
	}
	body := map[string]any{"topic": c.Topic, "title": m.Title, "message": plain(m, false), "priority": priority, "tags": tags}
	if m.Link != "" {
		body["click"] = m.Link
	}
	h := http.Header{}
	if c.Token != "" {
		h.Set("Authorization", "Bearer "+c.Token)
	}
	return s.post(ctx, c.Server+"/", body, h, c.Label())
}

// webhook posts m to c's address, in c's format.
func (s Sender) webhook(ctx context.Context, c Channel, m Message) error {
	var body any = m
	switch c.Format {
	case FormatDiscord:
		// Discord takes 2,000 characters.
		text := []rune("**" + m.Title + "**\n" + plain(m, true))
		if len(text) > 2000 {
			text = append(text[:1999], '…')
		}
		body = map[string]string{"username": "TritonDrive", "content": string(text)}
	case FormatSlack:
		esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
		text := "*" + esc.Replace(m.Title) + "*\n" + esc.Replace(plain(m, false))
		if m.Link != "" {
			text += "\n<" + m.Link + "|Open TritonDrive>"
		}
		body = map[string]string{"text": text}
	}
	return s.post(ctx, c.URL, body, nil, c.Label())
}

// post sends body as JSON. Its errors name the host only: a webhook's
// address carries its secret.
func (s Sender) post(ctx context.Context, u string, body any, h http.Header, label string) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("%s: %v", label, errors.Unwrap(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "TritonDrive")
	for k, v := range h {
		req.Header[k] = v
	}
	resp, err := s.client().Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		if p := plainReach(hostOf(u), err); p != nil {
			return p
		}
		return fmt.Errorf("sending to %s: %w", label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		said, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		if t := strings.TrimSpace(string(said)); t != "" {
			return fmt.Errorf("%s answered %s: %s", label, resp.Status, t)
		}
		return fmt.Errorf("%s answered %s", label, resp.Status)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}
