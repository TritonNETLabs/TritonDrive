package runner

import (
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// TangURL is the bench's Tang server (ADR-0048): the tang service, which
// the recovery suite starts.
const TangURL = "http://tang"

// TangServer is a Tang server, as Settings shows it.
type TangServer struct {
	ID          string   `json:"id"`
	URL         string   `json:"url"`
	Thumbprints []string `json:"thumbprints"`
	Volumes     []struct {
		Volume string `json:"volume"`
		Bound  bool   `json:"bound"`
		Locked bool   `json:"locked"`
	} `json:"volumes"`
	Answered *time.Time `json:"answered"`
	Error    string     `json:"error"`
	// Untrusted: its keys changed, and none it had signed the new ones.
	Untrusted bool `json:"untrusted"`
}

// tangExec runs a command in the Tang server's container, as its
// administrator would on it.
func (b *Bench) tangExec(ctx context.Context, args ...string) (string, error) {
	d, err := b.engine()
	if err != nil {
		return "", err
	}
	id, err := d.container(ctx, "tang")
	if err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "docker", append([]string{"exec", id}, args...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("on the Tang server, %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// TangThumbprint is the Tang server's signing key's thumbprint, as
// tang-show-keys prints it on the server.
func (b *Bench) TangThumbprint(ctx context.Context) (string, error) {
	out, err := b.tangExec(ctx, "tang-show-keys", "80")
	return strings.TrimSpace(out), err
}

// RotateTang rotates the Tang server's keys with tangd-rotate-keys: new
// keys advertised, the old ones hidden and still answering.
func (b *Bench) RotateTang(ctx context.Context) error {
	_, err := b.tangExec(ctx, "/usr/libexec/tangd-rotate-keys", "-d", "/var/lib/tang")
	return err
}

// ForgetTang deletes the Tang server's hidden keys, as its administrator
// does once clients have moved to the new ones.
func (b *Bench) ForgetTang(ctx context.Context) error {
	_, err := b.tangExec(ctx, "sh", "-c", "rm -f /var/lib/tang/.*.jwk")
	return err
}

// StopTang stops the Tang server's container.
func (b *Bench) StopTang(ctx context.Context) error {
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tang")
	if err != nil {
		return err
	}
	return d.stop(ctx, id, 5*time.Second)
}

// StartTang starts the Tang server's container again, and waits until it
// answers.
func (b *Bench) StartTang(ctx context.Context) error {
	d, err := b.engine()
	if err != nil {
		return err
	}
	id, err := d.container(ctx, "tang")
	if err != nil {
		return err
	}
	return d.start(ctx, id, time.Minute)
}

// AddTang adds the bench's Tang server as Settings does: the thumbprint
// TritonDrive fetched compared with tang-show-keys on the server, then the
// administrator's password.
func (b *Bench) AddTang(ctx context.Context) (TangServer, error) {
	thp, err := b.TangThumbprint(ctx)
	if err != nil {
		return TangServer{}, err
	}
	var check struct {
		Thumbprints []string `json:"thumbprints"`
	}
	if err := b.API(ctx, "POST", "/api/tang/check", map[string]string{"url": TangURL}, &check); err != nil {
		return TangServer{}, fmt.Errorf("checking the Tang server: %w", err)
	}
	if !slices.Contains(check.Thumbprints, thp) {
		return TangServer{}, fmt.Errorf("TritonDrive found signing keys %v; tang-show-keys prints %s", check.Thumbprints, thp)
	}
	var ts TangServer
	err = b.API(ctx, "POST", "/api/tang", map[string]string{"url": TangURL, "thumbprint": thp, "password": b.Creds.AdminPassword}, &ts)
	return ts, err
}

// OpenThroughTang chooses the Tang servers that open a private volume, as
// its card's Tang servers does.
func (b *Bench) OpenThroughTang(ctx context.Context, volume string, servers ...string) error {
	return b.API(ctx, "PUT", "/api/volumes/"+url.PathEscape(volume)+"/tang", map[string]any{"servers": servers, "password": b.Creds.AdminPassword}, nil)
}

// TangServers lists the Tang servers, as Settings does.
func (b *Bench) TangServers(ctx context.Context) ([]TangServer, error) {
	var out []TangServer
	err := b.API(ctx, "GET", "/api/tang", nil, &out)
	return out, err
}
