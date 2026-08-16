// Command cloudsim runs the end-to-end bench's simulated cloud accounts
// (package cloudsim) and changes their conditions while tests run.
//
//	cloudsim serve [flags]                 serve the accounts of a topology
//	cloudsim accounts                      list them, with conditions and counts
//	cloudsim set <account|all> latency=50ms [jitter=10ms]
//	cloudsim healthcheck                   exit 0 if the control API answers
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
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/TritonNET/TritonDrive/test/e2e/cloudsim"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "accounts":
		err = accounts()
	case "set":
		err = set(os.Args[2:])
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
	fmt.Fprintln(os.Stderr, "usage: cloudsim serve|accounts|set|healthcheck")
	os.Exit(2)
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	topology := fs.String("topology", "/topologies/smoke.yaml", "topology file")
	data := fs.String("data", "/data", "where S3 objects are kept")
	disks := fs.String("disks", "/disks", "where disk accounts' folders are, as TritonDrive sees them too")
	s3Listen := fs.String("s3-listen", ":9100", "S3 address")
	s3Endpoint := fs.String("s3-endpoint", "http://cloudsim:9100", "the S3 endpoint as TritonDrive reaches it")
	control := fs.String("control", ":9101", "control API address")
	fs.Parse(args)

	t, err := cloudsim.LoadTopology(*topology)
	if err != nil {
		return err
	}
	list, err := t.Expand(*s3Endpoint, *disks)
	if err != nil {
		return err
	}
	sim := cloudsim.New(list)
	if err := sim.PrepareDisks(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", *control)
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: sim.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go hs.Serve(ln)
	defer hs.Close()

	errs := make(chan error, 1)
	go func() {
		errs <- sim.ServeS3(ctx, *s3Listen, *data+"/s3", func(a net.Addr) {
			log.Printf("cloudsim: %d accounts; S3 on %s, control API on %s", len(list), a, ln.Addr())
		})
	}()
	select {
	case <-ctx.Done():
		return <-errs
	case err := <-errs:
		return err
	}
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
	c := &http.Client{Timeout: 10 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func accounts() error {
	b, err := call("GET", "/accounts", nil)
	if err != nil {
		return err
	}
	var list []cloudsim.Account
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ACCOUNT\tKIND\tLATENCY\tJITTER\tREQUESTS")
	for _, a := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\n", a.Name, a.Kind, time.Duration(a.Conditions.Latency), time.Duration(a.Conditions.Jitter), a.Requests)
	}
	return w.Flush()
}

// set changes conditions: cloudsim set s3-2 latency=500ms jitter=100ms.
// What isn't given is zero.
func set(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: cloudsim set <account|all> latency=50ms [jitter=10ms]")
	}
	var c cloudsim.Conditions
	for _, kv := range args[1:] {
		k, v, ok := strings.Cut(kv, "=")
		var d cloudsim.Duration
		if !ok || d.UnmarshalText([]byte(v)) != nil {
			return fmt.Errorf("%q: want name=duration", kv)
		}
		switch k {
		case "latency":
			c.Latency = d
		case "jitter":
			c.Jitter = d
		default:
			return fmt.Errorf("unknown condition %q (latency, jitter)", k)
		}
	}
	path := "/accounts/" + args[0] + "/conditions"
	if args[0] == "all" {
		path = "/conditions"
	}
	if _, err := call("PUT", path, c); err != nil {
		return err
	}
	return accounts()
}
