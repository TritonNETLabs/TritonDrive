package runner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Kubernetes on the bench (run.sh k8s; ADR-0047): a kind cluster of one
// node, made in Docker through the engine's socket and joined to the bench
// network, so that its pods reach TritonDrive as the bench's other clients
// do, from the bench's subnet. It runs TritonDrive's CSI driver from this
// checkout's image, with deployments/kubernetes's manifests, and kubelet
// as it comes: kubelet's own pace is what the scenarios measure.

const (
	// kindCluster is the cluster's name; its node's container is kindNode.
	kindCluster = "tritondrive-e2e-k8s"
	kindNode    = kindCluster + "-control-plane"
	// kindImage is kind v0.33.0's node image for Kubernetes 1.37.0.
	kindImage = "kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5"
	// csiImage is the driver's, from this checkout: compose's service csi.
	csiImage = "tritondrive-e2e-csi:latest"
	// manifests is where the compose file mounts deployments/kubernetes.
	manifests = "/deployments/kubernetes"
)

// Cluster is the bench's Kubernetes cluster, as a scenario uses it.
type Cluster struct {
	b       *Bench
	secrets []string // tokens given to it: kept out of messages
	logs    string   // its logs' prefix, in the report's logs
}

// Kubernetes makes a cluster for the scenario, TritonDrive's CSI driver
// running on its node, and deletes it when the scenario ends, its logs
// kept in the report. With E2E_KEEP set it stays, with the bench.
func (b *Bench) Kubernetes(ctx context.Context, t *testing.T) (*Cluster, error) {
	c := &Cluster{b: b, logs: filepath.Join(b.Report, "logs", "k8s-"+t.Name())}
	c.cmd(ctx, "", nil, "kind", "delete", "cluster", "--name", kindCluster) // one left by an earlier run
	config := filepath.Join(t.TempDir(), "kind.yaml")
	err := os.WriteFile(config, []byte("kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnetworking:\n  ipFamily: ipv4\n"), 0o644)
	if err != nil {
		return nil, err
	}
	env := []string{"KIND_EXPERIMENTAL_DOCKER_NETWORK=" + b.Project + "_bench"}
	if _, err := c.cmd(ctx, "", env, "kind", "create", "cluster", "--name", kindCluster, "--image", kindImage,
		"--config", config, "--wait", "5m"); err != nil {
		return nil, fmt.Errorf("making the cluster: %w", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		c.saveLogs(ctx)
		if os.Getenv("E2E_KEEP") == "" {
			c.cmd(ctx, "", nil, "kind", "delete", "cluster", "--name", kindCluster)
		}
	})
	if _, err := c.cmd(ctx, "", nil, "kind", "load", "docker-image", csiImage, "--name", kindCluster); err != nil {
		return nil, fmt.Errorf("loading the driver's image: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(manifests, "tritondrive-csi.yaml"))
	if err != nil {
		return nil, err
	}
	m := string(raw)
	if strings.Count(m, "image: tritondrive-csi:local") != 1 {
		return nil, errors.New("tritondrive-csi.yaml has no one image: tritondrive-csi:local, for the bench's image")
	}
	if err := c.Apply(ctx, strings.Replace(m, "image: tritondrive-csi:local", "image: "+csiImage, 1)); err != nil {
		return nil, fmt.Errorf("the driver's manifests: %w", err)
	}
	if _, err := c.Kubectl(ctx, "-n", "tritondrive-csi", "rollout", "status", "daemonset/tritondrive-csi-node", "--timeout=5m"); err != nil {
		return nil, fmt.Errorf("the driver's pods: %w", err)
	}
	return c, nil
}

// cmd runs a program in the client container, with stdin if not "".
func (c *Cluster) cmd(ctx context.Context, stdin string, env []string, name string, args ...string) (string, error) {
	cmd := c.b.command(ctx, env, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, c.Redact(strings.Join(args, " ")), err, c.Redact(string(out)))
	}
	return string(out), nil
}

// Redact takes the bench's secrets and the cluster's tokens out of s.
func (c *Cluster) Redact(s string) string {
	s = c.b.Redact(s)
	for _, secret := range c.secrets {
		s = strings.ReplaceAll(s, secret, "***")
	}
	return s
}

// Kubectl runs kubectl, as the cluster's administrator, on its node.
func (c *Cluster) Kubectl(ctx context.Context, args ...string) (string, error) {
	return c.cmd(ctx, "", nil, "docker", append([]string{"exec", kindNode, "kubectl", "--kubeconfig=/etc/kubernetes/admin.conf"}, args...)...)
}

// Apply applies manifests, given on kubectl's stdin.
func (c *Cluster) Apply(ctx context.Context, manifests string) error {
	_, err := c.cmd(ctx, manifests, nil, "docker", "exec", "-i", kindNode, "kubectl", "--kubeconfig=/etc/kubernetes/admin.conf", "apply", "-f", "-")
	return err
}

// Volume makes a PersistentVolume of the driver's for a share, as
// deployments/kubernetes/example.yaml does, with TritonDrive's address as
// the bench has it: a Secret holding token, and a claim, all of the same
// name, in the default namespace. Its volumeHandle is bench/name.
func (c *Cluster) Volume(ctx context.Context, name, share, token string) error {
	c.secrets = append(c.secrets, token)
	return c.Apply(ctx, fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata: {name: %[1]s, namespace: default}
type: Opaque
stringData:
  token: %[2]q
---
apiVersion: v1
kind: PersistentVolume
metadata: {name: %[1]s}
spec:
  capacity: {storage: 1Ti}
  accessModes: [ReadWriteMany]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  mountOptions: [nfsvers=4.2]
  csi:
    driver: csi.tritondrive
    volumeHandle: bench/%[1]s
    volumeAttributes: {url: %[3]q, share: %[4]q}
    nodePublishSecretRef: {name: %[1]s, namespace: default}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: %[1]s, namespace: default}
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: %[1]s
  resources: {requests: {storage: 1Ti}}
`, name, token, c.b.URL, share))
}

// SetToken puts another token in a volume's Secret.
func (c *Cluster) SetToken(ctx context.Context, name, token string) error {
	c.secrets = append(c.secrets, token)
	return c.Apply(ctx, fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata: {name: %[1]s, namespace: default}
type: Opaque
stringData:
  token: %[2]q
`, name, token))
}

// StartPod starts a pod that uses a claim's volume at /share, and does
// nothing else. It runs the driver's image, a Debian with coreutils,
// which the node has already.
func (c *Cluster) StartPod(ctx context.Context, name, claim string) error {
	return c.Apply(ctx, fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata: {name: %[1]s, namespace: default}
spec:
  terminationGracePeriodSeconds: 1
  containers:
    - name: app
      image: %[3]s
      imagePullPolicy: Never
      command: [sleep, infinity]
      volumeMounts: [{name: share, mountPath: /share}]
  volumes:
    - name: share
      persistentVolumeClaim: {claimName: %[2]s}
`, name, claim, csiImage))
}

// WaitReady waits until a pod is ready, within.
func (c *Cluster) WaitReady(ctx context.Context, pod string, within time.Duration) error {
	_, err := c.Kubectl(ctx, "wait", "--for=condition=Ready", "pod/"+pod, "--timeout="+within.String())
	return err
}

// Exec runs a command in a pod.
func (c *Cluster) Exec(ctx context.Context, pod string, args ...string) (string, error) {
	return c.Kubectl(ctx, append([]string{"exec", pod, "--"}, args...)...)
}

// PodStatus is a pod's phase, and how often its container restarted.
func (c *Cluster) PodStatus(ctx context.Context, pod string) (phase string, restarts string, err error) {
	out, err := c.Kubectl(ctx, "get", "pod", pod, "-o", "jsonpath={.status.phase} {.status.containerStatuses[0].restartCount}")
	phase, restarts, _ = strings.Cut(strings.TrimSpace(out), " ")
	return phase, restarts, err
}

// Events are a pod's events, a line each: reason, then message.
func (c *Cluster) Events(ctx context.Context, pod string) (string, error) {
	out, err := c.Kubectl(ctx, "get", "events", "--field-selector", "involvedObject.name="+pod,
		"-o", "custom-columns=REASON:.reason,MESSAGE:.message", "--no-headers")
	return c.Redact(out), err
}

// Call is one of kubelet's calls to the driver, from the driver's log.
type Call struct {
	At  time.Time
	OK  bool
	Err string // the driver's message, if it failed
}

// PublishCalls are kubelet's NodePublishVolume calls for a volume of
// Volume's (bench/name), as the driver logged them.
func (c *Cluster) PublishCalls(ctx context.Context, name string) ([]Call, error) {
	out, err := c.Kubectl(ctx, "-n", "tritondrive-csi", "logs", "daemonset/tritondrive-csi-node", "-c", "driver")
	if err != nil {
		return nil, err
	}
	var calls []Call
	for line := range strings.Lines(out) {
		f := logFields(line)
		if f["call"] != "NodePublishVolume" || f["volume"] != "bench/"+name {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, f["time"])
		if err != nil {
			return nil, fmt.Errorf("the driver's log: %q: %w", line, err)
		}
		calls = append(calls, Call{At: at, OK: f["msg"] == "call done", Err: f["err"]})
	}
	return calls, nil
}

// logFields splits a log/slog text line into its keys and values,
// unquoting quoted values.
func logFields(line string) map[string]string {
	f := map[string]string{}
	s := strings.TrimSpace(line)
	for s != "" {
		k, rest, ok := strings.Cut(s, "=")
		if !ok {
			break
		}
		var v string
		if strings.HasPrefix(rest, `"`) {
			end := 1
			for end < len(rest) && (rest[end] != '"' || rest[end-1] == '\\') {
				end++
			}
			v = strings.ReplaceAll(rest[1:min(end, len(rest))], `\"`, `"`)
			rest = rest[min(end+1, len(rest)):]
		} else {
			v, rest, _ = strings.Cut(rest, " ")
		}
		f[k] = v
		s = strings.TrimSpace(rest)
	}
	return f
}

// saveLogs keeps the driver's log, the cluster's events and kubelet's
// lines about volumes in the report.
func (c *Cluster) saveLogs(ctx context.Context) {
	save := func(what, out string) {
		os.WriteFile(c.logs+"-"+what, []byte(c.Redact(out)), 0o644)
	}
	if out, err := c.Kubectl(ctx, "-n", "tritondrive-csi", "logs", "daemonset/tritondrive-csi-node", "-c", "driver"); err == nil {
		save("driver.log", out)
	}
	if out, err := c.Kubectl(ctx, "get", "events", "-A", "--sort-by=.lastTimestamp"); err == nil {
		save("events.txt", out)
	}
	if out, err := c.cmd(ctx, "", nil, "docker", "exec", kindNode, "journalctl", "-u", "kubelet", "--no-pager"); err == nil {
		var keep strings.Builder
		for line := range strings.Lines(out) {
			if strings.Contains(line, "csi") || strings.Contains(line, "tritondrive") || strings.Contains(line, "olume") {
				keep.WriteString(line)
			}
		}
		save("kubelet.log", keep.String())
	}
}

// NewServiceToken gives a service account a new token, as its menu's Make
// a new token does: the old one stops working.
func (b *Bench) NewServiceToken(ctx context.Context, account string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := b.API(ctx, "POST", "/api/service-accounts/"+url.PathEscape(account)+"/token", nil, &out)
	return out.Token, err
}
