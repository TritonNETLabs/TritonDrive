package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// The Docker engine the bench runs on, reached through its socket, which
// the compose file mounts into the client container. The runner uses it
// only for what an administrator does to TritonDrive's container --
// stopping it, emptying its cache, starting it -- and only on the bench's
// own containers, found by their compose labels.

// dockerSocket is where the compose file mounts the engine's socket.
const dockerSocket = "/var/run/docker.sock"

type docker struct {
	c       *http.Client
	project string
}

// newDocker reaches the engine, or says why it can't.
func newDocker(project string) (*docker, error) {
	if _, err := os.Stat(dockerSocket); err != nil {
		return nil, fmt.Errorf("no Docker socket at %s (the compose file mounts it into the client): %w", dockerSocket, err)
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", dockerSocket)
	}}
	return &docker{c: &http.Client{Transport: tr, Timeout: 5 * time.Minute}, project: project}, nil
}

// do calls the engine's API.
func (d *docker) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// 304: already stopped, or already started.
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotModified {
		return fmt.Errorf("docker %s %s: %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// container finds a compose service's container in the bench's project.
func (d *docker) container(ctx context.Context, service string) (string, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {
		"com.docker.compose.project=" + d.project, "com.docker.compose.service=" + service}})
	var list []struct {
		ID string `json:"Id"`
	}
	if err := d.do(ctx, "GET", "/containers/json?all=1&filters="+url.QueryEscape(string(filters)), nil, &list); err != nil {
		return "", err
	}
	if len(list) != 1 {
		return "", fmt.Errorf("docker: %d containers for service %s of project %s", len(list), service, d.project)
	}
	return list[0].ID, nil
}

type containerState struct {
	Image string `json:"Image"`
	State struct {
		Running bool `json:"Running"`
		Health  *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

func (d *docker) inspect(ctx context.Context, id string) (containerState, error) {
	var s containerState
	err := d.do(ctx, "GET", "/containers/"+id+"/json", nil, &s)
	return s, err
}

// stop stops a container, giving it grace to shut down.
func (d *docker) stop(ctx context.Context, id string, grace time.Duration) error {
	return d.do(ctx, "POST", fmt.Sprintf("/containers/%s/stop?t=%d", id, int(grace.Seconds())), nil, nil)
}

// start starts a container and waits until its health check passes.
func (d *docker) start(ctx context.Context, id string, within time.Duration) error {
	if err := d.do(ctx, "POST", "/containers/"+id+"/start", nil, nil); err != nil {
		return err
	}
	deadline := time.Now().Add(within)
	for {
		s, err := d.inspect(ctx, id)
		if err != nil {
			return err
		}
		if s.State.Running && (s.State.Health == nil || s.State.Health.Status == "healthy") {
			return nil
		}
		if time.Now().After(deadline) {
			status := "not running"
			if s.State.Health != nil {
				status = s.State.Health.Status
			}
			return fmt.Errorf("docker: container not healthy %s after starting: %s", within, status)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// waitStopped waits until a container is no longer running.
func (d *docker) waitStopped(ctx context.Context, id string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		s, err := d.inspect(ctx, id)
		if err != nil {
			return err
		}
		if !s.State.Running {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("docker: container still running %s after it was killed", within)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// runWith runs cmd in a throwaway container of image, with the volumes of
// container from, and waits for it to succeed.
func (d *docker) runWith(ctx context.Context, image, from string, cmd []string) error {
	return d.runWithEnv(ctx, image, from, cmd, nil)
}

// runWithEnv is runWith with environment variables, such as a secret the
// command needs, which stays off its command line.
func (d *docker) runWithEnv(ctx context.Context, image, from string, cmd, env []string) error {
	var made struct {
		ID string `json:"Id"`
	}
	spec := map[string]any{"Image": image, "Entrypoint": cmd, "User": "0", "Env": env,
		"Labels":     map[string]string{"com.docker.compose.project": d.project, "tritondrive.e2e": "helper"},
		"HostConfig": map[string]any{"VolumesFrom": []string{from}}}
	if err := d.do(ctx, "POST", "/containers/create", spec, &made); err != nil {
		return err
	}
	defer d.do(context.Background(), "DELETE", "/containers/"+made.ID+"?force=1", nil, nil)
	if err := d.do(ctx, "POST", "/containers/"+made.ID+"/start", nil, nil); err != nil {
		return err
	}
	var done struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := d.do(ctx, "POST", "/containers/"+made.ID+"/wait", nil, &done); err != nil {
		return err
	}
	if done.StatusCode != 0 {
		return fmt.Errorf("docker: %s exited %d", strings.Join(cmd, " "), done.StatusCode)
	}
	return nil
}
