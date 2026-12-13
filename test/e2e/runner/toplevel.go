package runner

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// TopLevel is what the WebDAV top level, /dav/, shows the share user
// (ADR-0064).
type TopLevel struct {
	// Curl and Rclone are the names a PROPFIND with Depth 1 and rclone, given
	// the top level as its address, list there; NoSlash, what the PROPFIND
	// lists at /dav, with no redirect followed.
	Curl, NoSlash, Rclone []string
	// InfinityErr is curl's error for a PROPFIND with Depth infinity: nil if
	// it answered.
	InfinityErr error
	// InShare is what rclone lists inside the share, through the top level;
	// Direct, what it lists with the share's own address.
	InShare, Direct []string
	// MkdirErr is rclone's error making a folder at the top level: nil if
	// it made one.
	MkdirErr error
}

// WebDAVTopLevel looks at the WebDAV top level as the share user does: with
// curl, and with rclone mapped to the top level alone, as one network drive
// for every share would be.
func (b *Bench) WebDAVTopLevel(ctx context.Context, t *testing.T) (TopLevel, error) {
	var top TopLevel
	u, _ := url.Parse(b.URL)
	netrc := private(t, "netrc-top", fmt.Sprintf("machine %s login %s password %s\n", u.Hostname(), b.Creds.User, b.Creds.Password))
	propfind := func(depth, address string) (string, error) {
		return b.Run(ctx, nil, "curl", "-sS", "--fail-with-body", "--netrc-file", netrc, "-X", "PROPFIND", "-H", "Depth: "+depth, address)
	}
	out, err := propfind("1", b.URL+"/dav/")
	if err != nil {
		return top, err
	}
	if top.Curl, err = propfindNames(out, "dav"); err != nil {
		return top, err
	}
	if out, err = propfind("1", b.URL+"/dav"); err != nil {
		return top, err
	}
	if top.NoSlash, err = propfindNames(out, "dav"); err != nil {
		return top, err
	}
	_, top.InfinityErr = propfind("infinity", b.URL+"/dav/")
	pass := b.obscured(t, b.Creds.Password)
	rclone := func(address string, args ...string) (string, error) {
		env := []string{"RCLONE_CONFIG=/dev/null", "RCLONE_CONFIG_TD_TYPE=webdav", "RCLONE_CONFIG_TD_VENDOR=other",
			"RCLONE_CONFIG_TD_URL=" + address, "RCLONE_CONFIG_TD_USER=" + b.Creds.User, "RCLONE_CONFIG_TD_PASS=" + pass}
		return b.Run(ctx, env, "rclone", append(args, "-q", "--retries", "1")...)
	}
	lsf := func(address, remote string) ([]string, error) {
		out, err := rclone(address, "lsf", "td:"+remote)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, line := range strings.Split(out, "\n") {
			if line = strings.TrimSuffix(strings.TrimSpace(line), "/"); line != "" {
				names = append(names, line)
			}
		}
		return names, nil
	}
	if top.Rclone, err = lsf(b.URL+"/dav", ""); err != nil {
		return top, err
	}
	if top.InShare, err = lsf(b.URL+"/dav", b.Creds.Share); err != nil {
		return top, err
	}
	if top.Direct, err = lsf(b.URL+"/dav/"+url.PathEscape(b.Creds.Share), ""); err != nil {
		return top, err
	}
	_, top.MkdirErr = rclone(b.URL+"/dav", "mkdir", "td:made-at-the-top-level")
	return top, nil
}
