package driver

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// node is the CSI node service: it mounts shares where kubelet asks.
type node struct {
	csi.UnimplementedNodeServer
	d *Driver
}

// NodePublishVolume opens the share's private volume with the token in
// the volume's Secret, then mounts the share at the target path over NFS,
// unless it is mounted there already: kubelet calls again about every
// minute (requiresRepublish), and those calls only open the volume. A
// refusal is an error kubelet shows as the pod's event, FailedMount;
// a pod running already keeps its mount, its I/O waiting while the volume
// is locked.
func (n node) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	target, vc := req.GetTargetPath(), req.GetVolumeCapability()
	switch {
	case req.GetVolumeId() == "":
		return nil, status.Error(codes.InvalidArgument, "no volume_id")
	case target == "":
		return nil, status.Error(codes.InvalidArgument, "no target_path")
	case vc == nil:
		return nil, status.Error(codes.InvalidArgument, "no volume_capability")
	case vc.GetMount() == nil:
		return nil, status.Error(codes.InvalidArgument, "a TritonDrive volume is a file system: use volumeMode Filesystem, not Block")
	}
	v, err := volumeOf(req.GetVolumeContext(), req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	release, ok := n.d.claim(target)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "a call for %s is under way", target)
	}
	defer release()

	if err := open(ctx, v); err != nil {
		return nil, err
	}
	mounted, err := n.d.Mounter.Mounted(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "reading the mount table: %v", err)
	}
	if mounted {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if v.api.Scheme == "http" {
		n.d.Log.Warn("TritonDrive's url is http: the service account's token crosses the network unencrypted every minute; use https",
			"volume", req.GetVolumeId(), "url", v.api.Redacted())
	}
	if err := os.MkdirAll(target, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "making %s: %v", target, err)
	}
	readOnly := req.GetReadonly() || vc.GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY ||
		vc.GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	opts := mountOptions(vc.GetMount().GetMountFlags(), readOnly)
	if err := n.d.Mounter.Mount(ctx, v.source(), target, opts); err != nil {
		return nil, status.Errorf(codes.Internal, "mounting %s: %v", v.source(), err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmounts the share from the target path, if it is
// mounted there, and removes the folder.
func (n node) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	target := req.GetTargetPath()
	switch {
	case req.GetVolumeId() == "":
		return nil, status.Error(codes.InvalidArgument, "no volume_id")
	case target == "":
		return nil, status.Error(codes.InvalidArgument, "no target_path")
	}
	release, ok := n.d.claim(target)
	if !ok {
		return nil, status.Errorf(codes.Aborted, "a call for %s is under way", target)
	}
	defer release()

	mounted, err := n.d.Mounter.Mounted(target)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "reading the mount table: %v", err)
	}
	if mounted {
		if err := n.d.Mounter.Unmount(ctx, target); err != nil {
			return nil, status.Errorf(codes.Internal, "unmounting %s: %v", target, err)
		}
	}
	// Remove, not RemoveAll: a folder with something in it is not one this
	// driver made, and a mount still there is refused.
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, status.Errorf(codes.Internal, "removing %s: %v", target, err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n node) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.d.NodeID}, nil
}

// NodeGetCapabilities answers none: no staging -- each pod's mount is made
// at its own target path -- and no volume statistics, which would ask a
// share that may be waiting for its volume.
func (node) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{}, nil
}

// volume is a share as a PersistentVolume names it: its volumeAttributes,
// and the keys of its nodePublishSecretRef Secret.
type volume struct {
	api    *url.URL // url: TritonDrive's address
	server string   // server: the NFS server, url's host unless given
	share  string   // share: the share's name
	token  string   // the Secret's token: the service account's
	ca     []byte   // the Secret's ca.crt, if TritonDrive's certificate is from a private CA
}

func volumeOf(attrs, secrets map[string]string) (volume, error) {
	var v volume
	raw := attrs["url"]
	if raw == "" {
		return v, errors.New("the volume's attributes have no url: TritonDrive's address, as https://nas.example.com")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return v, fmt.Errorf("the volume's url %q is not TritonDrive's address, such as https://nas.example.com", raw)
	}
	v.api = u
	v.share = attrs["share"]
	if v.share == "" || strings.Contains(v.share, "/") {
		return v, errors.New("the volume's attributes need share: the name of a share in TritonDrive")
	}
	v.server = attrs["server"]
	if v.server == "" {
		v.server = u.Hostname()
	}
	v.token = strings.TrimSpace(secrets["token"])
	if v.token == "" {
		return v, errors.New("the volume's Secret (nodePublishSecretRef) has no token: the service account's, TDSA1-...")
	}
	if ca := secrets["ca.crt"]; ca != "" {
		v.ca = []byte(ca)
	}
	return v, nil
}

// source is the share as mount.nfs names it: server:/share.
func (v volume) source() string {
	host := v.server
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]" // an IPv6 address
	}
	return host + ":/" + v.share
}

// mountOptions are a mount's NFS options: the PersistentVolume's
// mountOptions, with NFS 4.2 unless they name a version, and ro for a
// read-only mount.
func mountOptions(flags []string, readOnly bool) []string {
	var out []string
	vers := false
	for _, f := range flags {
		for o := range strings.SplitSeq(f, ",") {
			if o = strings.TrimSpace(o); o == "" {
				continue
			}
			if k, _, _ := strings.Cut(o, "="); k == "vers" || k == "nfsvers" {
				vers = true
			}
			out = append(out, o)
		}
	}
	if !vers {
		out = append([]string{"nfsvers=4.2"}, out...)
	}
	if readOnly && !slices.Contains(out, "ro") {
		out = append(out, "ro")
	}
	return out
}
