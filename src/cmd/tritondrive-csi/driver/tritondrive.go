package driver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// open opens a share's private volume with the service account's token:
// POST /api/service/open with {"share"} (ADR-0046). A volume that is not
// private, or open already, is no error. Its errors are gRPC statuses,
// whose messages kubelet shows in the pod's events.
func open(ctx context.Context, v volume) error {
	c, err := client(v.ca)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "the volume's Secret's ca.crt: %v", err)
	}
	body, _ := json.Marshal(map[string]string{"share": v.share})
	at := v.api.JoinPath("api/service/open").String()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at, bytes.NewReader(body))
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "the volume's url: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+v.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return status.Errorf(codes.Unavailable, "reaching TritonDrive at %s: %v", v.api.Redacted(), err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusOK {
		var shares []struct {
			Share  string `json:"share"`
			Locked bool   `json:"locked"`
		}
		if err := json.Unmarshal(raw, &shares); err != nil {
			return status.Errorf(codes.Unavailable, "TritonDrive's answer from %s: %v", v.api.Redacted(), err)
		}
		for _, s := range shares {
			if s.Share == v.share && s.Locked {
				return status.Errorf(codes.FailedPrecondition, "share %s's volume is still locked", v.share)
			}
			if s.Share == v.share {
				return nil
			}
		}
		return status.Errorf(codes.NotFound, "the service account is not a member of share %s", v.share)
	}
	var p struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Error == "" {
		p.Error = strings.TrimSpace(string(raw))
		if len(p.Error) > 200 {
			p.Error = p.Error[:200]
		}
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return status.Errorf(codes.Unauthenticated, "TritonDrive refused the token in the volume's Secret: %s", p.Error)
	case p.Code == "volume_locked":
		return status.Errorf(codes.FailedPrecondition, "share %s's volume is locked: %s", v.share, p.Error)
	case resp.StatusCode == http.StatusNotFound:
		return status.Errorf(codes.NotFound, "share %s: %s", v.share, p.Error)
	case resp.StatusCode/100 == 3:
		return status.Errorf(codes.FailedPrecondition, "TritonDrive at %s answered %s, to %s: give the volume's url as TritonDrive's own address",
			v.api.Redacted(), resp.Status, resp.Header.Get("Location"))
	case resp.StatusCode == http.StatusBadRequest:
		return status.Errorf(codes.InvalidArgument, "TritonDrive: %s", p.Error)
	}
	return status.Errorf(codes.Unavailable, "TritonDrive at %s answered %s: %s", v.api.Redacted(), resp.Status, p.Error)
}

// client is an HTTP client for one call to TritonDrive. It trusts ca as
// well as the system's authorities, if given, and follows no redirect: a
// token goes only to the address the volume names.
func client(ca []byte) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true // a call a minute: no idle connections kept
	if len(ca) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("no PEM certificate in it")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}
