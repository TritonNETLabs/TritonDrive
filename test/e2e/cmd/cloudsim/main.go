// Command cloudsim runs the end-to-end bench's simulated cloud accounts
// (package cloudsim) and changes them while tests run. A target is an
// account (s3-2), a kind (s3, drive, onedrive, disk) or all.
//
//	cloudsim serve [flags]                       serve the accounts of a topology
//	cloudsim accounts                            list them: state, conditions, traffic, data
//	cloudsim set <target> latency=50ms errors=2% ...
//	                                             change conditions (others stay)
//	cloudsim clear <target>                      back to the topology's conditions
//	cloudsim outage <target> 30s [refuse|hang|error]
//	cloudsim outage <target> off
//	cloudsim revoke|unrevoke <target>            refuse or accept the credentials again
//	cloudsim lapse <target>                      OneDrive refresh tokens issued so far lapse
//	cloudsim delete|corrupt|truncate|stale <target> <all|N|N%> [prefix=p] [since=10m|RFC3339] [until=...] [seed=n]
//	cloudsim wipe <target>                       empty the accounts
//	cloudsim reset-counters
//	cloudsim google                              the OAuth client for Drive sign-in
//	cloudsim microsoft                           the Microsoft app for OneDrive sign-in
//	cloudsim new-secret                          the Microsoft app's secret expires; it gets a new one
//	cloudsim healthcheck                         exit 0 if the control API answers
//
// Conditions for set: latency, jitter, retry_after (durations); up, down
// (bandwidths: 20Mbit, 5MB); quota (a size); errors, throttle, resets,
// hangs (shares: 0.02 or 2%); rpm (requests a minute); recycle_only (true or
// false: a OneDrive account deletes only to its recycle bin).
//
// The commands other than serve talk to the control API at $CLOUDSIM
// (default http://localhost:9101).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/cloudsim"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	args := os.Args[2:]
	var err error
	switch cmd := os.Args[1]; cmd {
	case "serve":
		err = serve(args)
	case "accounts":
		err = accounts()
	case "set":
		err = set(args)
	case "clear":
		err = onTarget(args, "DELETE", "/conditions", nil)
	case "outage":
		err = outage(args)
	case "revoke":
		err = onTarget(args, "PUT", "/revoked", nil)
	case "unrevoke":
		err = onTarget(args, "DELETE", "/revoked", nil)
	case "lapse":
		err = onTarget(args, "POST", "/lapse", map[string]any{})
	case cloudsim.FaultDelete, cloudsim.FaultCorrupt, cloudsim.FaultTruncate, cloudsim.FaultStale, cloudsim.FaultWipe:
		err = damage(cmd, args)
	case "reset-counters":
		_, err = call("DELETE", "/counters", nil)
	case "google":
		var b []byte
		if b, err = call("GET", "/google", nil); err == nil {
			os.Stdout.Write(b)
		}
	case "microsoft":
		var b []byte
		if b, err = call("GET", "/microsoft", nil); err == nil {
			os.Stdout.Write(b)
		}
	case "new-secret":
		var b []byte
		if b, err = call("POST", "/microsoft/secret", nil); err == nil {
			os.Stdout.Write(b)
		}
	case "healthcheck":
		_, err = call("GET", "/healthz", nil)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cloudsim:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: cloudsim serve|accounts|set|clear|outage|revoke|unrevoke|lapse|delete|corrupt|truncate|stale|wipe|reset-counters|google|microsoft|new-secret|healthcheck")
	os.Exit(2)
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	topology := fs.String("topology", "/topologies/smoke.yaml", "topology file")
	data := fs.String("data", "/data", "where the accounts' data and the test CA are kept")
	disks := fs.String("disks", "/disks", "where disk accounts' folders are, as TritonDrive sees them too")
	s3Listen := fs.String("s3-listen", ":9100", "S3 address")
	s3Endpoint := fs.String("s3-endpoint", "http://cloudsim:9100", "the S3 endpoint as TritonDrive reaches it")
	control := fs.String("control", ":9101", "control API address")
	googleListen := fs.String("google-listen", ":443", `Google's and Microsoft's address, over TLS; "off" for none`)
	certs := fs.String("certs", "/certs", "where to publish the test CA's certificate (ca.pem) for clients to trust")
	names := fs.String("tls-names", "cloudsim,localhost,127.0.0.1", "names besides Google's and Microsoft's the certificate covers")
	fs.Parse(args)

	t, err := cloudsim.LoadTopology(*topology)
	if err != nil {
		return err
	}
	list, err := t.Expand(*s3Endpoint, *disks)
	if err != nil {
		return err
	}
	sim, err := cloudsim.New(list, *data)
	if err != nil {
		return err
	}
	if err := sim.PrepareDisks(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errs := make(chan error, 2)
	running := 1
	go func() {
		errs <- sim.ServeS3(ctx, *s3Listen, *data, func(a net.Addr) { log.Printf("cloudsim: S3 on %s", a) })
	}()
	if *googleListen != "" && *googleListen != "off" {
		all := append(append([]string{}, cloudsim.GoogleNames...), cloudsim.MicrosoftNames...)
		for _, n := range strings.Split(*names, ",") {
			if n = strings.TrimSpace(n); n != "" {
				all = append(all, n)
			}
		}
		cfg, err := cloudsim.Certificates(filepath.Join(*data, "ca"), *certs, all)
		if err != nil {
			return fmt.Errorf("certificates: %w", err)
		}
		running++
		go func() {
			errs <- sim.ServeClouds(ctx, *googleListen, cfg, func(a net.Addr) { log.Printf("cloudsim: Google and Microsoft on %s", a) })
		}()
	}
	// The control API last: its health check means everything is up.
	ln, err := net.Listen("tcp", *control)
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: sim.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go hs.Serve(ln)
	defer hs.Close()
	log.Printf("cloudsim: %d accounts; control API on %s", len(list), ln.Addr())

	var first error
	for range running {
		if err := <-errs; err != nil && first == nil {
			first = err
		}
		stop() // whichever face ends first ends them all
	}
	return first
}

func base() string {
	if v := os.Getenv("CLOUDSIM"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://localhost:9101"
}

func call(method, path string, body any) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base()+path, rd)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Timeout: 60 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(out, &e) == nil && e.Error != "" {
			return nil, errors.New(e.Error)
		}
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func accounts() error {
	b, err := call("GET", "/accounts", nil)
	if err != nil {
		return err
	}
	return table(b)
}

func table(b []byte) error {
	var list []cloudsim.Account
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ACCOUNT\tKIND\tSTATE\tCONDITIONS\tREQUESTS\tIN\tOUT\tSTORED\tOBJECTS\tFAULTS")
	for _, a := range list {
		state := "up"
		switch {
		case a.Revoked:
			state = "revoked"
		case a.Outage != nil:
			state = fmt.Sprintf("%s until %s", a.Outage.Mode, a.Outage.Until.Local().Format("15:04:05"))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%d\t%s\n", a.Name, a.Kind, state, conditions(a.Conditions),
			a.Counters.Requests, size(a.Counters.BytesIn), size(a.Counters.BytesOut), size(a.Stored), a.Objects, faults(a.Counters.Faults))
	}
	return w.Flush()
}

func conditions(c cloudsim.Conditions) string {
	var p []string
	add := func(name string, set bool, v any) {
		if set {
			p = append(p, fmt.Sprintf("%s=%v", name, v))
		}
	}
	add("latency", c.Latency > 0, time.Duration(c.Latency))
	add("jitter", c.Jitter > 0, time.Duration(c.Jitter))
	add("up", c.Up > 0, size(int64(c.Up))+"/s")
	add("down", c.Down > 0, size(int64(c.Down))+"/s")
	add("errors", c.Errors > 0, c.Errors)
	add("throttle", c.Throttle > 0, c.Throttle)
	add("retry_after", c.RetryAfter > 0, time.Duration(c.RetryAfter))
	add("resets", c.Resets > 0, c.Resets)
	add("hangs", c.Hangs > 0, c.Hangs)
	add("rpm", c.RPM > 0, c.RPM)
	add("quota", c.Quota > 0, size(int64(c.Quota)))
	add("daily_upload", c.DailyUpload > 0, size(int64(c.DailyUpload)))
	if len(p) == 0 {
		return "-"
	}
	return strings.Join(p, " ")
}

func faults(f map[string]int64) string {
	if len(f) == 0 {
		return "-"
	}
	var p []string
	for _, k := range []string{"error", "throttle", "hang", "reset", "quota", "daily_upload", "outage", "revoked"} {
		if f[k] > 0 {
			p = append(p, fmt.Sprintf("%s=%d", k, f[k]))
		}
	}
	return strings.Join(p, " ")
}

func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func target(args []string, usage string) (string, error) {
	if len(args) < 1 {
		return "", errors.New("usage: cloudsim " + usage)
	}
	return "/accounts/" + args[0], nil
}

func onTarget(args []string, method, suffix string, body any) error {
	t, err := target(args, "<command> <account|kind|all>")
	if err != nil {
		return err
	}
	b, err := call(method, t+suffix, body)
	if err != nil {
		return err
	}
	return table(b)
}

// set changes conditions: cloudsim set s3-2 latency=500ms errors=5%.
func set(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: cloudsim set <target> name=value ...")
	}
	c := map[string]any{}
	for _, kv := range args[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("%q: want name=value", kv)
		}
		switch k {
		case "latency", "jitter", "retry_after":
			if _, err := time.ParseDuration(v); err != nil {
				return fmt.Errorf("%s: %v", k, err)
			}
			c[k] = v
		case "up", "down", "quota", "daily_upload":
			if _, err := cloudsim.ParseSize(v); err != nil {
				return fmt.Errorf("%s: %v", k, err)
			}
			c[k] = v
		case "errors", "throttle", "resets", "hangs":
			f, err := share(v)
			if err != nil {
				return fmt.Errorf("%s: %v", k, err)
			}
			c[k] = f
		case "rpm":
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("rpm: %v", err)
			}
			c[k] = n
		case "recycle_only":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("recycle_only: %v", err)
			}
			c[k] = b
		default:
			return fmt.Errorf("unknown condition %q", k)
		}
	}
	return onTarget(args, "PATCH", "/conditions", c)
}

// share reads 0.05 or 5%.
func share(v string) (float64, error) {
	if p, ok := strings.CutSuffix(v, "%"); ok {
		f, err := strconv.ParseFloat(p, 64)
		return f / 100, err
	}
	return strconv.ParseFloat(v, 64)
}

// outage: cloudsim outage drive-1 30s hang; cloudsim outage drive-1 off.
func outage(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: cloudsim outage <target> <duration|off> [refuse|hang|error]")
	}
	if args[1] == "off" {
		return onTarget(args, "DELETE", "/outage", nil)
	}
	d, err := time.ParseDuration(args[1])
	if err != nil {
		return err
	}
	body := map[string]string{"for": d.String()}
	if len(args) > 2 {
		body["mode"] = args[2]
	}
	return onTarget(args, "PUT", "/outage", body)
}

// damage: cloudsim corrupt s3-1 10% prefix=blocks/ seed=7.
func damage(fault string, args []string) error {
	t, err := target(args, fault+" <target> <all|N|N%> [prefix=p] [since=...] [until=...] [seed=n]")
	if err != nil {
		return err
	}
	var sel cloudsim.Selection
	if fault == cloudsim.FaultWipe {
		sel.All = true
	} else {
		if len(args) < 2 {
			return fmt.Errorf("usage: cloudsim %s <target> <all|N|N%%> [prefix=p] [since=...] [until=...] [seed=n]", fault)
		}
		switch how := args[1]; {
		case how == "all":
			sel.All = true
		case strings.HasSuffix(how, "%"):
			if sel.Percent, err = strconv.ParseFloat(strings.TrimSuffix(how, "%"), 64); err != nil {
				return err
			}
		default:
			if sel.Count, err = strconv.Atoi(how); err != nil {
				return fmt.Errorf("%q: all, a count or a percentage", how)
			}
		}
		for _, kv := range args[2:] {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "prefix":
				sel.Prefix = v
			case "since", "until":
				at, err := when(v)
				if err != nil {
					return fmt.Errorf("%s: %v", k, err)
				}
				if k == "since" {
					sel.Since = at
				} else {
					sel.Until = at
				}
			case "seed":
				if sel.Seed, err = strconv.ParseUint(v, 10, 64); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unknown option %q (prefix, since, until, seed)", k)
			}
		}
	}
	b, err := call("POST", t+"/damage/"+fault, sel)
	if err != nil {
		return err
	}
	var out []cloudsim.Damage
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	for _, d := range out {
		fmt.Printf("%s: %s %d objects\n", d.Account, d.Fault, d.Affected)
		for _, k := range d.Keys {
			fmt.Printf("  %s\n", k)
		}
	}
	return nil
}

// when reads a time: RFC 3339, or a duration ago.
func when(v string) (time.Time, error) {
	if d, err := time.ParseDuration(v); err == nil {
		return time.Now().Add(-d), nil
	}
	return time.Parse(time.RFC3339, v)
}
