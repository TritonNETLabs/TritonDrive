// Command tritondrive-csi is TritonDrive's CSI driver for Kubernetes
// (ADR-0047): a node plugin that mounts TritonDrive shares as volumes over
// NFS 4.2, opening their private volumes with a service account's token
// (ADR-0046). deployments/kubernetes has its manifests.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/TritonNETLabs/TritonDrive/src/cmd/tritondrive-csi/driver"
)

// version is set at build time: -ldflags "-X main.version=...".
var version = "dev"

func main() {
	endpoint := flag.String("endpoint", "unix:///csi/csi.sock", "the socket kubelet reaches the driver on")
	nodeID := flag.String("node-id", os.Getenv("NODE_ID"), "this node's name (the pod's spec.nodeName); NODE_ID if not given")
	verbose := flag.Bool("v", false, "log every call, the health checks' too")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(driver.Name, version)
		return
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if *nodeID == "" {
		log.Error("no node name: give --node-id, or NODE_ID from the pod's spec.nodeName")
		os.Exit(2)
	}
	l, err := driver.Listen(*endpoint)
	if err != nil {
		log.Error("listening", "endpoint", *endpoint, "err", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	d := &driver.Driver{NodeID: *nodeID, Version: version, Mounter: driver.System{}, Log: log}
	log.Info("TritonDrive's CSI driver", "name", driver.Name, "version", version, "node", *nodeID, "endpoint", *endpoint)
	if err := d.Serve(ctx, l); err != nil {
		log.Error("serving", "err", err)
		os.Exit(1)
	}
}
