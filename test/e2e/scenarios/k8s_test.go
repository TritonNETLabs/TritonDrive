package scenarios

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// The k8s suite (run.sh k8s; ADR-0047): TritonDrive's CSI driver in a kind
// cluster on the bench network, mounting the share of a private volume for
// pods with a service account's token (ADR-0046).

// TestK8sPodThroughARestart: a private volume whose share's NFS clients act
// as a service account and wait while the volume is locked, as a
// PersistentVolume of the CSI driver's with the account's token in its
// Secret. Ten files are written through the web app; a pod using the
// volume reads every one, and writes a file the web app reads back.
// Kubelet calls the driver again while the pod runs, with the Secret each
// time. Then TritonDrive is killed and started again: the volume is
// locked, and the pod's next write waits. Kubelet's next call opens the
// volume with the token, with nobody signing in; the write goes on, the
// pod reads every file right, and it never restarted.
func TestK8sPodThroughARestart(t *testing.T) {
	r := bench.Start(t, "k8s", "nfs", "csi driver")
	ctx := r.Ctx
	p, err := r.B.ServiceVolume(ctx, "k8s", profile, "bench-cluster")
	if err != nil {
		r.Fatalf("the service account's volume: %v", err)
	}
	set, err := runner.MakeSet(r.Dir("k8s"), numbered("k8s", 10, bench.Size(1<<20)))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the private volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	if _, err := r.B.Settle(ctx, 10*time.Minute); err != nil {
		r.Fatalf("settling: %v", err)
	}

	var k8s *runner.Cluster
	r.Measure("make a kind cluster, the CSI driver running", 0, 0, func() (_ runner.Ops, err error) {
		k8s, err = p.Kubernetes(ctx, t)
		return nil, err
	})
	if k8s == nil {
		r.Fatalf("no cluster")
	}
	if err := k8s.Volume(ctx, "k8s", "k8s", p.ServiceToken); err != nil {
		r.Fatalf("the PersistentVolume: %v", err)
	}
	if err := k8s.StartPod(ctx, "app", "k8s"); err != nil {
		r.Fatalf("the pod: %v", err)
	}
	started := time.Now()
	r.Measure("the pod starts, its volume mounted", 0, 0, func() (runner.Ops, error) {
		return nil, k8s.WaitReady(ctx, "app", 5*time.Minute)
	})
	reads := func(when string) {
		r.T.Helper()
		right, err := podReads(ctx, k8s, "app", set)
		r.Record(runner.Measure{What: fmt.Sprintf("the pod reads the files %s: %d of %d right", when, right, len(set.Files))})
		if err != nil || right != len(set.Files) {
			r.Errorf("the pod reading the files %s: %d of %d right, %v", when, right, len(set.Files), err)
		}
	}
	reads("written through the web app")
	podWrites(r, p, k8s, "app", "from-pod.bin")

	// Kubelet calls the driver again while the pod runs (requiresRepublish),
	// each call with the volume's Secret: at each of its syncs of the pod,
	// every 60 to 90 seconds.
	time.Sleep(time.Until(started.Add(3 * time.Minute)))
	calls, err := k8s.PublishCalls(ctx, "k8s")
	if err != nil {
		r.Fatalf("the driver's log: %v", err)
	}
	var gaps []string
	ok := 0
	for i, c := range calls {
		if c.OK {
			ok++
		}
		if i > 0 {
			gaps = append(gaps, c.At.Sub(calls[i-1].At).Round(time.Second).String())
		}
	}
	r.Record(runner.Measure{What: fmt.Sprintf("kubelet's NodePublishVolume calls in the pod's first 3 minutes: %d, %d opening the volume with the Secret's token; between them %s",
		len(calls), ok, strings.Join(gaps, ", "))})
	if ok < 2 || ok != len(calls) {
		r.Errorf("kubelet called NodePublishVolume %d times in 3 minutes, %d done; want it called again, every call done", len(calls), ok)
	}

	r.Measure("kill TritonDrive and start it again", 0, 0, func() (runner.Ops, error) {
		return nil, r.B.KillAndRestart(ctx)
	})
	restarted := time.Now()
	locked, err := r.B.VolumeLocked(ctx, "k8s")
	if err != nil || !locked {
		r.Errorf("after the restart the volume is locked: %v, %v; want locked", locked, err)
	}
	type result struct {
		out string
		err error
		at  time.Time
	}
	done := make(chan result, 1)
	go func() {
		out, err := k8s.Exec(ctx, "app", "sh", "-c", "head -c 1048576 /dev/urandom > /share/data/after.bin && sha256sum /share/data/after.bin")
		done <- result{out, err, time.Now()}
	}()

	var opened time.Time
	var early *result
	for opened.IsZero() && time.Since(restarted) < 5*time.Minute {
		if early == nil {
			select {
			case res := <-done:
				early = &res
				r.Errorf("the pod's write finished while the volume was locked: %v; want it to wait", res.err)
			case <-time.After(2 * time.Second):
			}
		} else {
			time.Sleep(2 * time.Second)
		}
		if l, err := r.B.VolumeLocked(ctx, "k8s"); err == nil && !l {
			opened = time.Now()
		}
	}
	if early != nil {
		done <- *early
	}
	if opened.IsZero() {
		r.Fatalf("the volume still locked 5 minutes after the restart; want kubelet's call to the driver to open it")
	}
	r.Record(runner.Measure{What: fmt.Sprintf("the volume opened by kubelet's call to the driver %s after the restart", opened.Sub(restarted).Round(time.Second))})

	select {
	case res := <-done:
		if res.err != nil {
			r.Errorf("the pod's write after the restart: %v", res.err)
		}
		r.Record(runner.Measure{What: fmt.Sprintf("the pod's write, waiting since the restart, done %s after the volume opened", res.at.Sub(opened).Round(100*time.Millisecond))})
		sum, _, _ := strings.Cut(strings.TrimSpace(res.out), " ")
		webAppReads(r, p, "after.bin", sum)
	case <-time.After(3 * time.Minute):
		r.Errorf("the pod's write had not finished 3 minutes after the volume opened")
	}
	reads("after the restart")
	if phase, restarts, err := k8s.PodStatus(ctx, "app"); err != nil || phase != "Running" || restarts != "0" {
		r.Errorf("the pod: %s, %s restarts, %v; want it running, never restarted", phase, restarts, err)
	}
}

// TestK8sTokenRefused: pods whose volume's Secret holds a token TritonDrive
// never made, or one since replaced, do not start: kubelet shows why as
// the pod's FailedMount event, and nothing is mounted. Given the new
// token, the pod whose token was replaced starts at kubelet's next try and
// reads every file.
func TestK8sTokenRefused(t *testing.T) {
	r := bench.Start(t, "k8s", "nfs", "csi driver, tokens refused")
	ctx := r.Ctx
	p, err := r.B.ServiceVolume(ctx, "refused", profile, "bench-replaced")
	if err != nil {
		r.Fatalf("the service account's volume: %v", err)
	}
	set, err := runner.MakeSet(r.Dir("refused"), numbered("refused", 3, 64<<10))
	if err != nil {
		r.Fatalf("the data set: %v", err)
	}
	r.Measure("write the private volume through the web app", len(set.Files), set.Bytes(), func() (runner.Ops, error) {
		return p.WebApp().Put(ctx, runner.Job{Local: set.Dir, Remote: "data", Names: set.Names(), Streams: 4})
	})
	replaced := p.ServiceToken
	token, err := p.NewServiceToken(ctx, "bench-replaced")
	if err != nil {
		r.Fatalf("a new token: %v", err)
	}

	var k8s *runner.Cluster
	r.Measure("make a kind cluster, the CSI driver running", 0, 0, func() (_ runner.Ops, err error) {
		k8s, err = p.Kubernetes(ctx, t)
		return nil, err
	})
	if k8s == nil {
		r.Fatalf("no cluster")
	}
	if err := k8s.Volume(ctx, "unknown", "refused", "TDSA1-NEVER-MADE-BY-TRITONDRIVE"); err != nil {
		r.Fatalf("the PersistentVolume with a token never made: %v", err)
	}
	if err := k8s.Volume(ctx, "replaced", "refused", replaced); err != nil {
		r.Fatalf("the PersistentVolume with a replaced token: %v", err)
	}
	if err := k8s.StartPod(ctx, "unknown", "unknown"); err != nil {
		r.Fatalf("the pod with a token never made: %v", err)
	}
	if err := k8s.StartPod(ctx, "replaced", "replaced"); err != nil {
		r.Fatalf("the pod with a replaced token: %v", err)
	}
	time.Sleep(time.Minute)
	refused := func(pod, what string) {
		r.T.Helper()
		phase, _, err := k8s.PodStatus(ctx, pod)
		events, eerr := k8s.Events(ctx, pod)
		said := ""
		for line := range strings.Lines(events) {
			if strings.HasPrefix(line, "FailedMount") && strings.Contains(line, "TritonDrive refused the token in the volume's Secret") {
				said = strings.TrimSpace(line)
			}
		}
		r.Record(runner.Measure{What: fmt.Sprintf("a pod with %s, a minute on: %s; %s", what, phase, said)})
		if err != nil || eerr != nil || phase != "Pending" || said == "" {
			r.Errorf("a pod with %s: %s, %v, %v, events %q; want it pending, FailedMount saying the token was refused", what, phase, err, eerr, events)
		}
	}
	refused("unknown", "a token TritonDrive never made")
	refused("replaced", "a replaced token")

	if err := k8s.SetToken(ctx, "replaced", token); err != nil {
		r.Fatalf("the new token in the Secret: %v", err)
	}
	r.Measure("the pod starts once its Secret holds the new token", 0, 0, func() (runner.Ops, error) {
		return nil, k8s.WaitReady(ctx, "replaced", 5*time.Minute)
	})
	right, err := podReads(ctx, k8s, "replaced", set)
	r.Record(runner.Measure{What: fmt.Sprintf("the pod reads the files: %d of %d right", right, len(set.Files))})
	if err != nil || right != len(set.Files) {
		r.Errorf("the pod reading the files: %d of %d right, %v", right, len(set.Files), err)
	}
	if phase, _, err := k8s.PodStatus(ctx, "unknown"); err != nil || phase != "Pending" {
		r.Errorf("the pod with a token never made: %s, %v; want it still pending", phase, err)
	}
}

// podReads reads every file of set in a pod, from its volume's folder
// data, and counts those right.
func podReads(ctx context.Context, k *runner.Cluster, pod string, set runner.Set) (int, error) {
	args := []string{"sha256sum"}
	for _, f := range set.Files {
		args = append(args, "/share/data/"+f.Name)
	}
	out, err := k.Exec(ctx, pod, args...)
	if err != nil {
		return 0, err
	}
	got := map[string]string{}
	for line := range strings.Lines(out) {
		if sum, name, ok := strings.Cut(strings.TrimSpace(line), "  "); ok {
			got[path.Base(name)] = sum
		}
	}
	right := 0
	var wrong []string
	for _, f := range set.Files {
		if got[f.Name] == f.Sum {
			right++
		} else {
			wrong = append(wrong, f.Name)
		}
	}
	if len(wrong) > 0 {
		return right, fmt.Errorf("wrong or missing: %s", strings.Join(wrong, ", "))
	}
	return right, nil
}

// podWrites has a pod write a file of a mebibyte to its volume's folder
// data, which the web app then reads back.
func podWrites(r *runner.Run, p *runner.Bench, k *runner.Cluster, pod, name string) {
	r.T.Helper()
	out, err := k.Exec(r.Ctx, pod, "sh", "-c", "head -c 1048576 /dev/urandom > /share/data/"+name+" && sha256sum /share/data/"+name)
	if err != nil {
		r.Errorf("the pod writing %s: %v", name, err)
		return
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	webAppReads(r, p, name, sum)
}

// webAppReads reads a file of the folder data through the web app, and
// checks it is what the pod wrote.
func webAppReads(r *runner.Run, p *runner.Bench, name, sum string) {
	r.T.Helper()
	dir := r.Dir("from-pod")
	if _, err := p.WebApp().Get(r.Ctx, runner.Job{Local: dir, Remote: "data", Names: []string{name}}); err != nil {
		r.Errorf("the web app reading %s, which the pod wrote: %v", name, err)
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	got := sha256.Sum256(data)
	r.Record(runner.Measure{What: fmt.Sprintf("the web app reads %s, which the pod wrote: right %v", name, err == nil && hex.EncodeToString(got[:]) == sum)})
	if err != nil || hex.EncodeToString(got[:]) != sum {
		r.Errorf("the web app reading %s, which the pod wrote: %v; want it as the pod wrote it", name, err)
	}
}
