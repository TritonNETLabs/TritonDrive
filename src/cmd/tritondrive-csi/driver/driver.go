// Package driver is TritonDrive's CSI driver (ADR-0047). It mounts a
// TritonDrive share as a Kubernetes volume, over NFS 4.2, after opening
// the share's private volume with a service account's token (ADR-0046).
//
// It is a node plugin only, with no controller: volumes are made by hand.
// An administrator makes the volume, the share and the service account in
// TritonDrive, and a PersistentVolume names the share, TritonDrive's
// address and the Secret that holds the token. Kubelet calls
// NodePublishVolume when a pod using the volume starts, and again about
// every minute while it runs (the CSIDriver's requiresRepublish). Each
// call opens the volume, so after TritonDrive restarts the volume opens
// again within about a minute, and the pod's NFS reads and writes, which
// waited meanwhile, go on. The driver keeps no token: kubelet reads the
// Secret again for every call.
package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Name is the driver's name: the CSIDriver object's, and a
// PersistentVolume's spec.csi.driver.
const Name = "csi.tritondrive"

// Driver is the CSI driver's identity and node services.
type Driver struct {
	// NodeID is the node's name, as kubelet knows it.
	NodeID string
	// Version is the driver's, as GetPluginInfo answers it.
	Version string
	// Mounter mounts the shares: System on a node, a fake in tests.
	Mounter Mounter
	Log     *slog.Logger

	busy sync.Map // target paths with a call under way
}

// Listen makes the socket kubelet reaches the driver on: unix:///path, as
// the CSI sidecars write it. A socket left by an earlier run is removed.
func Listen(endpoint string) (net.Listener, error) {
	p, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok {
		p, ok = strings.CutPrefix(endpoint, "unix:")
	}
	if !ok || !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("endpoint %q: a unix socket, such as unix:///csi/csi.sock", endpoint)
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	return net.Listen("unix", p)
}

// Serve answers kubelet's calls on l until ctx ends.
func (d *Driver) Serve(ctx context.Context, l net.Listener) error {
	s := grpc.NewServer(grpc.UnaryInterceptor(d.logCalls))
	csi.RegisterIdentityServer(s, identity{d: d})
	csi.RegisterNodeServer(s, node{d: d})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		s.GracefulStop()
	}()
	err := s.Serve(l)
	if ctx.Err() != nil {
		<-stopped
		return nil
	}
	return err
}

// logCalls logs each call: which, for which volume, how long it took and
// how it failed. Requests carry the token, so they are never logged whole.
func (d *Driver) logCalls(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := h(ctx, req)
	call := path.Base(info.FullMethod)
	attrs := []any{"call", call, "took", time.Since(start).Round(time.Millisecond)}
	if v, ok := req.(interface{ GetVolumeId() string }); ok && v.GetVolumeId() != "" {
		attrs = append(attrs, "volume", v.GetVolumeId())
	}
	if t, ok := req.(interface{ GetTargetPath() string }); ok && t.GetTargetPath() != "" {
		attrs = append(attrs, "target", t.GetTargetPath())
	}
	switch {
	case err != nil:
		d.Log.Warn("call failed", append(attrs, "code", status.Code(err).String(), "err", status.Convert(err).Message())...)
	case call == "NodePublishVolume" || call == "NodeUnpublishVolume":
		d.Log.Info("call done", attrs...)
	default:
		d.Log.Debug("call done", attrs...)
	}
	return resp, err
}

// claim marks target as having a call under way; false if one already
// is. Kubelet does not overlap calls for one volume, but the CSI spec
// asks a driver to refuse them (ABORTED) if it does.
func (d *Driver) claim(target string) (release func(), ok bool) {
	if _, busy := d.busy.LoadOrStore(target, struct{}{}); busy {
		return nil, false
	}
	return func() { d.busy.Delete(target) }, true
}

// identity is the CSI identity service.
type identity struct {
	csi.UnimplementedIdentityServer
	d *Driver
}

func (i identity) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{Name: Name, VendorVersion: i.d.Version}, nil
}

// GetPluginCapabilities answers none: there is no controller service, and
// volumes are reachable from every node.
func (identity) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

func (identity) Probe(context.Context, *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
