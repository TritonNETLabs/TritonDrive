package driver

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// goodToken is the token the fake TritonDrive knows.
const goodToken = "TDSA1-GOOD"

// fakeTritonDrive answers POST /api/service/open as TritonDrive does
// (ADR-0046), for one service account whose only share is photos.
type fakeTritonDrive struct {
	mu     sync.Mutex
	opened []string // the shares asked to open, in order
	locked bool     // the account holds no key to the volume yet
}

func (f *fakeTritonDrive) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fail := func(st int, code, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
	}
	if r.Method != http.MethodPost || r.URL.Path != "/api/service/open" {
		fail(http.StatusNotFound, "not_found", "no such route")
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+goodToken {
		fail(http.StatusUnauthorized, "bad_token", "not a service account's token, or one since replaced")
		return
	}
	var body struct {
		Share string `json:"share"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(http.StatusBadRequest, "invalid", err.Error())
		return
	}
	f.mu.Lock()
	f.opened = append(f.opened, body.Share)
	locked := f.locked
	f.mu.Unlock()
	switch {
	case body.Share != "photos":
		fail(http.StatusNotFound, "not_found", "k8s is not a member of a share "+body.Share)
	case locked:
		fail(http.StatusForbidden, "volume_locked", "volume is locked: k8s holds no key to photos yet; it gets one the next time a member or an administrator opens it")
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{{"share": "photos", "volume": "photos", "private": true, "locked": false}})
	}
}

func (f *fakeTritonDrive) opens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opened)
}

func (f *fakeTritonDrive) lock(locked bool) {
	f.mu.Lock()
	f.locked = locked
	f.mu.Unlock()
}

// fakeMounter keeps a mount table in memory.
type fakeMounter struct {
	mu     sync.Mutex
	mounts map[string]fakeMount
	made   int // mounts made
}

type fakeMount struct {
	source  string
	options []string
}

func (m *fakeMounter) Mounted(target string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.mounts[filepath.Clean(target)]
	return ok, nil
}

func (m *fakeMounter) Mount(_ context.Context, source, target string, options []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts == nil {
		m.mounts = map[string]fakeMount{}
	}
	m.mounts[filepath.Clean(target)] = fakeMount{source, options}
	m.made++
	return nil
}

func (m *fakeMounter) Unmount(_ context.Context, target string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.mounts[filepath.Clean(target)]; !ok {
		return errors.New("not mounted")
	}
	delete(m.mounts, filepath.Clean(target))
	return nil
}

func (m *fakeMounter) at(target string) (fakeMount, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fm, ok := m.mounts[filepath.Clean(target)]
	return fm, ok
}

func newNode(m Mounter) node {
	return node{d: &Driver{NodeID: "node-1", Version: "test", Mounter: m, Log: slog.New(slog.DiscardHandler)}}
}

// publishing is a NodePublishVolume request as kubelet makes it for a
// PersistentVolume of the driver's.
func publishing(target, url, share, token string) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:   "nas/" + share,
		TargetPath: target,
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
		VolumeContext: map[string]string{"url": url, "share": share},
		Secrets:       map[string]string{"token": token},
	}
}

func unpublishing(target string) *csi.NodeUnpublishVolumeRequest {
	return &csi.NodeUnpublishVolumeRequest{VolumeId: "nas/photos", TargetPath: target}
}

// wantCode checks a call failed with code, its message saying want.
func wantCode(t *testing.T, what string, err error, code codes.Code, want string) {
	t.Helper()
	st := status.Convert(err)
	if err == nil || st.Code() != code || !strings.Contains(st.Message(), want) {
		t.Errorf("%s: %v; want %s saying %q", what, err, code, want)
	}
}

// TestPublish: a pod's first call opens the volume and mounts the share
// over NFS 4.2; kubelet's calls a minute later open it again and leave the
// mount as it is; unpublishing unmounts it and removes the folder, and
// again is no error.
func TestPublish(t *testing.T) {
	td := &fakeTritonDrive{}
	srv := httptest.NewServer(td)
	defer srv.Close()
	m := &fakeMounter{}
	n := newNode(m)
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "pods", "p1", "volumes", "kubernetes.io~csi", "photos", "mount")

	if _, err := n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken)); err != nil {
		t.Fatalf("publishing: %v", err)
	}
	if got := td.opens(); !slices.Equal(got, []string{"photos"}) {
		t.Errorf("opened %v; want photos once", got)
	}
	fm, ok := m.at(target)
	if !ok || fm.source != "127.0.0.1:/photos" || !slices.Equal(fm.options, []string{"nfsvers=4.2"}) {
		t.Errorf("mounted %+v, %v; want 127.0.0.1:/photos with nfsvers=4.2", fm, ok)
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		t.Errorf("the target: %v; want a folder made", err)
	}

	if _, err := n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken)); err != nil {
		t.Fatalf("publishing again: %v", err)
	}
	if got := td.opens(); len(got) != 2 {
		t.Errorf("opened %v; want photos opened again", got)
	}
	if m.made != 1 {
		t.Errorf("%d mounts made; want the first one kept", m.made)
	}

	if _, err := n.NodeUnpublishVolume(ctx, unpublishing(target)); err != nil {
		t.Fatalf("unpublishing: %v", err)
	}
	if _, ok := m.at(target); ok {
		t.Error("still mounted after unpublishing")
	}
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the target after unpublishing: %v; want it removed", err)
	}
	if _, err := n.NodeUnpublishVolume(ctx, unpublishing(target)); err != nil {
		t.Errorf("unpublishing again: %v", err)
	}
}

// TestPublishRefused: a wrong token, a volume the account holds no key to,
// a share it is not a member of, and TritonDrive out of reach each fail
// the call with what kubelet shows the pod, and mount nothing. A refusal
// when kubelet calls again leaves the pod's mount in place.
func TestPublishRefused(t *testing.T) {
	td := &fakeTritonDrive{}
	srv := httptest.NewServer(td)
	defer srv.Close()
	m := &fakeMounter{}
	n := newNode(m)
	ctx := context.Background()
	target := filepath.Join(t.TempDir(), "mount")

	_, err := n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", "TDSA1-WRONG"))
	wantCode(t, "a wrong token", err, codes.Unauthenticated, "TritonDrive refused the token in the volume's Secret: not a service account's token")

	td.lock(true)
	_, err = n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken))
	wantCode(t, "a volume the account holds no key to", err, codes.FailedPrecondition, "holds no key to photos yet")
	td.lock(false)

	_, err = n.NodePublishVolume(ctx, publishing(target, srv.URL, "music", goodToken))
	wantCode(t, "a share the account is not a member of", err, codes.NotFound, "k8s is not a member of a share music")

	if m.made != 0 {
		t.Fatalf("%d mounts made after refusals; want none", m.made)
	}

	if _, err := n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken)); err != nil {
		t.Fatalf("publishing: %v", err)
	}
	td.lock(true)
	_, err = n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken))
	wantCode(t, "kubelet's call again, the volume locked", err, codes.FailedPrecondition, "holds no key to photos yet")
	if _, ok := m.at(target); !ok {
		t.Error("the pod's mount went when kubelet's call again was refused; want it kept")
	}

	srv.Close()
	_, err = n.NodePublishVolume(ctx, publishing(target, srv.URL, "photos", goodToken))
	wantCode(t, "TritonDrive out of reach", err, codes.Unavailable, "reaching TritonDrive at "+srv.URL)
}

// TestPublishArguments: what a PersistentVolume may get wrong is refused
// before TritonDrive is asked, and its mount options, a read-only mount
// and its NFS server's name make the mount.
func TestPublishArguments(t *testing.T) {
	td := &fakeTritonDrive{}
	srv := httptest.NewServer(td)
	defer srv.Close()
	ctx := context.Background()
	dir := t.TempDir()
	n := newNode(&fakeMounter{})

	req := publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken)
	req.VolumeId = ""
	_, err := n.NodePublishVolume(ctx, req)
	wantCode(t, "no volume id", err, codes.InvalidArgument, "no volume_id")

	req = publishing("", srv.URL, "photos", goodToken)
	_, err = n.NodePublishVolume(ctx, req)
	wantCode(t, "no target path", err, codes.InvalidArgument, "no target_path")

	req = publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken)
	req.VolumeCapability = nil
	_, err = n.NodePublishVolume(ctx, req)
	wantCode(t, "no capability", err, codes.InvalidArgument, "no volume_capability")

	req = publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken)
	req.VolumeCapability.AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}
	_, err = n.NodePublishVolume(ctx, req)
	wantCode(t, "a block volume", err, codes.InvalidArgument, "use volumeMode Filesystem")

	_, err = n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), "", "photos", goodToken))
	wantCode(t, "no url", err, codes.InvalidArgument, "have no url")

	_, err = n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), "nas.example.com", "photos", goodToken))
	wantCode(t, "a url with no scheme", err, codes.InvalidArgument, `url "nas.example.com" is not TritonDrive's address`)

	_, err = n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), srv.URL, "", goodToken))
	wantCode(t, "no share", err, codes.InvalidArgument, "need share")

	_, err = n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), srv.URL, "photos/2026", goodToken))
	wantCode(t, "a share's folder", err, codes.InvalidArgument, "need share")

	_, err = n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), srv.URL, "photos", ""))
	wantCode(t, "no token", err, codes.InvalidArgument, "has no token")

	if got := td.opens(); len(got) != 0 {
		t.Errorf("TritonDrive asked to open %v; want nothing asked", got)
	}

	m := &fakeMounter{}
	n = newNode(m)
	req = publishing(filepath.Join(dir, "options"), srv.URL, "photos", goodToken)
	req.VolumeCapability.GetMount().MountFlags = []string{"nfsvers=4.1", "noatime,actimeo=5"}
	req.Readonly = true
	if _, err := n.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publishing with mount options: %v", err)
	}
	if fm, _ := m.at(req.TargetPath); !slices.Equal(fm.options, []string{"nfsvers=4.1", "noatime", "actimeo=5", "ro"}) {
		t.Errorf("mount options %v; want the volume's own, nfsvers=4.1 kept, and ro", fm.options)
	}

	req = publishing(filepath.Join(dir, "reader"), srv.URL, "photos", goodToken)
	req.VolumeCapability.AccessMode.Mode = csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY
	if _, err := n.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publishing ReadOnlyMany: %v", err)
	}
	if fm, _ := m.at(req.TargetPath); !slices.Equal(fm.options, []string{"nfsvers=4.2", "ro"}) {
		t.Errorf("ReadOnlyMany's mount options %v; want nfsvers=4.2,ro", fm.options)
	}

	req = publishing(filepath.Join(dir, "server"), srv.URL, "photos", goodToken)
	req.VolumeContext["server"] = "10.0.0.5"
	if _, err := n.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publishing with a server: %v", err)
	}
	if fm, _ := m.at(req.TargetPath); fm.source != "10.0.0.5:/photos" {
		t.Errorf("mounted %s; want the server named, 10.0.0.5:/photos", fm.source)
	}

	req = publishing(filepath.Join(dir, "ipv6"), srv.URL, "photos", goodToken)
	req.VolumeContext["server"] = "fd00::5"
	if _, err := n.NodePublishVolume(ctx, req); err != nil {
		t.Fatalf("publishing with an IPv6 server: %v", err)
	}
	if fm, _ := m.at(req.TargetPath); fm.source != "[fd00::5]:/photos" {
		t.Errorf("mounted %s; want [fd00::5]:/photos", fm.source)
	}
}

// TestPrivateCA: TritonDrive with a certificate from a private authority
// is reached with the authority from the Secret's ca.crt, and refused
// without it.
func TestPrivateCA(t *testing.T) {
	td := &fakeTritonDrive{}
	srv := httptest.NewTLSServer(td)
	defer srv.Close()
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	ctx := context.Background()
	dir := t.TempDir()
	n := newNode(&fakeMounter{})

	_, err := n.NodePublishVolume(ctx, publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken))
	wantCode(t, "no ca.crt", err, codes.Unavailable, "certificate")

	req := publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken)
	req.Secrets["ca.crt"] = "not a certificate"
	_, err = n.NodePublishVolume(ctx, req)
	wantCode(t, "a ca.crt that is not one", err, codes.InvalidArgument, "ca.crt: no PEM certificate")

	req = publishing(filepath.Join(dir, "a"), srv.URL, "photos", goodToken)
	req.Secrets["ca.crt"] = ca
	if _, err := n.NodePublishVolume(ctx, req); err != nil {
		t.Errorf("publishing with ca.crt: %v", err)
	}
}

// TestRedirect: a redirect is not followed, so the token goes only to the
// address the volume names.
func TestRedirect(t *testing.T) {
	var asked int
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked++ }))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	defer srv.Close()
	n := newNode(&fakeMounter{})
	_, err := n.NodePublishVolume(context.Background(), publishing(filepath.Join(t.TempDir(), "a"), srv.URL, "photos", goodToken))
	wantCode(t, "a redirect", err, codes.FailedPrecondition, "give the volume's url as TritonDrive's own address")
	if asked != 0 {
		t.Errorf("the address redirected to was asked %d times; want never", asked)
	}
}

// TestMountTable: the mount table is read as proc(5) has it, escapes and
// all.
func TestMountTable(t *testing.T) {
	table := []byte(`22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
36 22 98:0 /mnt1 /mnt/parent rw,noatime master:1 - ext3 /dev/root rw,errors=continue
40 22 0:50 / /var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pv\040one/mount rw,relatime shared:5 - nfs4 tritond:/photos rw,vers=4.2
`)
	if !mountedIn(table, "/var/lib/kubelet/pods/abc/volumes/kubernetes.io~csi/pv one/mount") {
		t.Error("a mount point with a space (\\040) not found")
	}
	if !mountedIn(table, "/mnt/parent") {
		t.Error("/mnt/parent not found")
	}
	if mountedIn(table, "/mnt") || mountedIn(table, "/var/lib/kubelet/pods/abc") {
		t.Error("a folder above a mount point taken for one")
	}
	if got := unescape(`a\134b\011c\0`); got != "a\\b\tc\\0" {
		t.Errorf("unescape: %q", got)
	}
}
