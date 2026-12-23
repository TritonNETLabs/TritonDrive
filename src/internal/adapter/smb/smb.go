//go:build linux

// Package smb serves shares over SMB with Samba (ADR-0020): the shares are
// mounted with package fuse, and smbd -- run and watched by this package --
// serves the mount. So do Samba's RPC servers, which list the shares and
// turn names into SIDs and back (ADR-0027): this package runs each in a
// samba-dcerpcd of its own.
//
// SMB users sign in with an SMB password of their own: Samba must hold an
// NT hash, which bcrypt hashes cannot give it, so the control plane makes a
// random one per user and seals its hash (adapter.SMBDirectory). Each user
// with one gets a Unix account td-<name> with a user id of its own, and
// Samba acts as that account. The FUSE mount maps the account's id back to
// the user and checks their grants on every request; Samba's own share list
// only turns people away earlier.
//
// Everything Samba is given -- smb.conf, the password file, the user map,
// the accounts in /etc/passwd -- is rewritten when users, shares or SMB
// passwords change, and smbd is told to reload. A user whose SMB password
// changes or goes loses their open sessions; so does one given write
// access to a share they could only read, as Samba keeps a connection it
// opened read-only that way through a reload. The password file lives in
// the run directory, which should be a tmpfs: the hashes are sealed at rest
// in the system database and exist unsealed only in memory.
//
// It needs Linux, root, /dev/fuse and CAP_SYS_ADMIN: a separate container
// image (build/docker/Dockerfile, target runtime-smb).
package smb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/fuse"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Config configures the SMB server.
type Config struct {
	// Directory is asked about users, shares and SMB passwords. Required.
	Directory adapter.SMBDirectory
	// Observe, if set, is told about share traffic.
	Observe adapter.Observer
	// Logger receives operational messages, Samba's among them. Default
	// slog.Default().
	Logger *slog.Logger
	// RunDir holds the mount, Samba's configuration and its state; a tmpfs.
	// Default /run/tritondrive.
	RunDir string
	// Port is where Samba listens; default 445, the only port Windows
	// clients use.
	Port int
	// Smbd, Smbstatus and Smbcontrol are Samba's programs; default found
	// on PATH.
	Smbd, Smbstatus, Smbcontrol string
	// Dcerpcd is Samba's samba-dcerpcd, which runs its RPC servers; they
	// are found beside it. Default /usr/libexec/samba/samba-dcerpcd,
	// where Debian keeps it.
	Dcerpcd string
	// Passwd and Group are the account files; default /etc/passwd and
	// /etc/group. Tests may not point them elsewhere: Samba reads the
	// system's.
	Passwd, Group string
	// Changes, if set, subscribes to the volumes' changes (vfs.FS.Watch),
	// so other protocols' changes show over SMB at once (ADR-0028).
	Changes func(func(vfs.Change)) (stop func())
}

// Server runs Samba over the mounted shares.
type Server struct {
	cfg   Config
	paths paths
	mount *fuse.Mount
	start time.Time

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	smbd *daemon
	rpc  []*daemon // Samba's RPC servers, one samba-dcerpcd each

	mu     sync.Mutex
	conf   string
	hashes map[string]samba           // what Samba has, by user
	access map[string]map[string]bool // what Samba has: each share's users, true for write
}

// Start mounts the shares, writes Samba's configuration and starts Samba's
// RPC servers and smbd. It returns once smbd is running and the RPC
// servers serve, or have been logged as not starting; those are tried
// again in the background.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Directory == nil {
		return nil, errors.New("smb: no Directory")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.RunDir == "" {
		cfg.RunDir = "/run/tritondrive"
	}
	if cfg.Port == 0 {
		cfg.Port = 445
	}
	if cfg.Passwd == "" {
		cfg.Passwd = "/etc/passwd"
	}
	if cfg.Group == "" {
		cfg.Group = "/etc/group"
	}
	if cfg.Smbd == "" {
		cfg.Smbd = "smbd"
	}
	if cfg.Smbstatus == "" {
		cfg.Smbstatus = "smbstatus"
	}
	if cfg.Smbcontrol == "" {
		cfg.Smbcontrol = "smbcontrol"
	}
	if cfg.Dcerpcd == "" {
		cfg.Dcerpcd = "/usr/libexec/samba/samba-dcerpcd"
	}
	var err error
	for _, prog := range []*string{&cfg.Smbd, &cfg.Smbstatus, &cfg.Smbcontrol, &cfg.Dcerpcd} {
		if *prog, err = exec.LookPath(*prog); err != nil {
			return nil, fmt.Errorf("smb: Samba is not installed: %w", err)
		}
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("smb: needs to run as root, to mount the shares and run Samba")
	}
	s := &Server{cfg: cfg, paths: paths{dir: filepath.Join(cfg.RunDir, "smb")}, start: time.Now(), hashes: map[string]samba{}, done: make(chan struct{})}
	mountDir := filepath.Join(cfg.RunDir, "shares")
	dirs := []string{mountDir, s.paths.dir, s.paths.sub("private"), s.paths.sub("lock"), s.paths.sub("state"), s.paths.sub("cache"), s.paths.sub("pid"), s.paths.sub("ncalrpc")}
	s.smbd = &daemon{name: "smbd", start: s.startSmbd, log: cfg.Logger}
	for _, r := range rpcServers {
		exe, err := exec.LookPath(filepath.Join(filepath.Dir(cfg.Dcerpcd), r.exe))
		if err != nil {
			return nil, fmt.Errorf("smb: Samba is not installed: %w", err)
		}
		pipes := r.pipes
		s.rpc = append(s.rpc, &daemon{name: r.exe, start: func() (*process, error) { return s.startRPC(exe, pipes) }, log: cfg.Logger})
		dirs = append(dirs, s.paths.pidDir(r.exe))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("smb: %w", err)
		}
	}
	// Samba acts as each user's own account: they must reach the mount.
	// Samba's files, the password file among them, stay root's.
	for _, d := range []string{cfg.RunDir, mountDir} {
		if err := os.Chmod(d, 0o755); err != nil {
			return nil, fmt.Errorf("smb: %w", err)
		}
	}
	// Samba's own directories must be open to every smbd, whichever user
	// it acts as: samba-dcerpcd refuses an ncalrpc directory other than
	// 0755, and with it every RPC server (ADR-0027); and smbd processes
	// acting as different users must see each other in the lock
	// directory, or each takes the others' opens and byte-range locks for
	// stale and drops them (ADR-0028). The files in them stay root's, and
	// the private directory root's alone.
	for _, d := range []string{s.paths.dir, s.paths.sub("lock"), s.paths.sub("ncalrpc")} {
		if err := os.Chmod(d, 0o755); err != nil {
			return nil, fmt.Errorf("smb: %w", err)
		}
	}
	unmountStale(mountDir)
	if s.mount, err = fuse.New(mountDir, fuse.Config{Users: cfg.Directory, Observe: cfg.Observe, Logger: cfg.Logger, Changes: cfg.Changes}); err != nil {
		return nil, err
	}
	changed := cfg.Directory.Changed() // before sync reads the directory: see watch
	if _, _, err := s.sync(ctx); err != nil {
		s.mount.Close()
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	if err := s.run(); err != nil {
		s.cancel()
		s.mount.Close()
		return nil, err
	}
	go s.watch(changed)
	cfg.Logger.Info("SMB: Samba serving the shares", "port", cfg.Port, "mount", mountDir)
	return s, nil
}

// Close stops Samba and unmounts the shares.
func (s *Server) Close() error {
	s.cancel()
	<-s.done
	s.smbd.stop()
	for _, d := range s.rpc {
		d.stop()
	}
	return s.mount.Close()
}

// unmountStale lazily unmounts what a previous run may have left at dir.
func unmountStale(dir string) {
	syscall.Unmount(dir, syscall.MNT_DETACH)
}

// ---- Keeping Samba in step ----------------------------------------------------------

// watch rewrites Samba's files at every change, and every minute anyway.
// changed was taken before the files were last written, and is taken again
// before each time: a change made while they are written, or while sessions
// are ended, then has them written once more, not missed until the next.
func (s *Server) watch(changed <-chan struct{}) {
	defer close(s.done)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-changed:
		case <-t.C:
		}
		changed = s.cfg.Directory.Changed()
		reload, writers, err := s.sync(s.ctx)
		if err != nil {
			s.cfg.Logger.Warn("SMB: updating Samba's configuration failed", "err", err)
			continue
		}
		// smbd only: samba-dcerpcd stops on SIGHUP, and the share list it
		// gives keeps up without one (TestSMBShareListAndNames).
		if reload {
			s.reload(s.ctx)
		}
		// After the reload, so their clients come back to it.
		if len(writers) > 0 {
			s.endSessions(s.ctx, writers, "given write access")
		}
	}
}

// reload has smbd read its configuration again. SIGHUP reaches only the
// smbd that listens, which new connections start from: the one that serves
// each client already connected is told with smbcontrol, or a share made
// since they connected wouldn't open for them (TestSMBShareMadeWhileConnected).
func (s *Server) reload(ctx context.Context) {
	s.smbd.signal(syscall.SIGHUP)
	limited, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(limited, s.cfg.Smbcontrol, "-s", s.paths.conf(), "smbd", "reload-config").CombinedOutput()
	if err != nil && ctx.Err() == nil {
		s.cfg.Logger.Warn("SMB: telling connected clients' Samba of the change failed", "err", err, "output", string(bytes.TrimSpace(out)))
	}
}

// sync writes Samba's files. It reports whether smb.conf changed, and the
// user ids of those given write access to a share they could only read:
// Samba decides whether a connection to a share is read-only when it is
// opened, and keeps that through a reload, so their sessions must end once
// smbd has reloaded (TestSMBWriteGivenWhileConnected). It ends the sessions
// of users whose SMB password changed or went.
func (s *Server) sync(ctx context.Context) (bool, []int64, error) {
	users, err := s.cfg.Directory.SMBUsers(ctx)
	if err != nil {
		return false, nil, err
	}
	shares, err := s.cfg.Directory.ShareUsers(ctx)
	if err != nil {
		return false, nil, err
	}
	uncached, err := s.cfg.Directory.UncachedShares(ctx)
	if err != nil {
		return false, nil, err
	}
	conf, skipped := renderConf(s.paths, s.mount.Dir(), s.cfg.Port, users, shares, uncached)
	for _, why := range skipped {
		s.cfg.Logger.Warn("SMB: share not offered", "why", why)
	}
	groups, err := s.cfg.Directory.SMBGroups(ctx)
	if err != nil {
		return false, nil, err
	}
	if err := s.accounts(users, groups); err != nil {
		return false, nil, err
	}
	if err := writeFile(s.paths.usermap(), []byte(renderUserMap(users))); err != nil {
		return false, nil, err
	}
	if err := writeFile(s.paths.passdb(), []byte(renderPassdb(users, s.start))); err != nil {
		return false, nil, err
	}
	s.mu.Lock()
	reload := conf != s.conf
	if reload {
		if err := writeFile(s.paths.conf(), []byte(conf)); err != nil {
			s.mu.Unlock()
			return false, nil, err
		}
		s.conf = conf
	}
	now := map[string]samba{}
	var ended []int64
	for _, u := range users {
		now[u.Name] = samba{hash: fmt.Sprintf("%x", u.NT), uid: u.UID}
	}
	// A changed password, or none: the user's id is the one Samba knew.
	for name, was := range s.hashes {
		if now[name].hash != was.hash {
			ended = append(ended, was.uid)
		}
	}
	s.hashes = now
	// Read-only before, read-write now. Whoever is new to a share has no
	// connection to it yet, so theirs stay.
	var writers []int64
	for share, us := range shares {
		for name, w := range us {
			was, ok := s.access[share][name]
			if uid := now[name].uid; w && ok && !was && uid != 0 && !slices.Contains(ended, uid) && !slices.Contains(writers, uid) {
				writers = append(writers, uid)
			}
		}
	}
	s.access = map[string]map[string]bool{}
	for share, us := range shares {
		s.access[share] = maps.Clone(us)
	}
	s.mu.Unlock()
	if len(ended) > 0 {
		s.endSessions(ctx, ended, "SMB password changed")
	}
	return reload, writers, nil
}

// samba is a user as Samba knows them.
type samba struct {
	hash string
	uid  int64
}

// accounts puts a Unix account in place for every SMB user, and a Unix
// group for every group.
func (s *Server) accounts(users []adapter.SMBUser, groups []adapter.SMBGroup) error {
	group, err := os.ReadFile(s.cfg.Group)
	if err != nil {
		return fmt.Errorf("smb: %w", err)
	}
	if g := mergeGroup(group, groups); !bytes.Equal(g, group) {
		if err := writeFile(s.cfg.Group, g); err != nil {
			return err
		}
	}
	passwd, err := os.ReadFile(s.cfg.Passwd)
	if err != nil {
		return fmt.Errorf("smb: %w", err)
	}
	if p := mergePasswd(passwd, users); !bytes.Equal(p, passwd) {
		return writeFile(s.cfg.Passwd, p)
	}
	return nil
}

// writeFile replaces a file atomically, keeping its mode (0644 for /etc
// files, 0600 otherwise).
func writeFile(path string, data []byte) error {
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return fmt.Errorf("smb: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		// /etc/passwd may be a bind mount that cannot be replaced.
		os.Remove(tmp)
		if err := os.WriteFile(path, data, mode); err != nil {
			return fmt.Errorf("smb: %w", err)
		}
	}
	return nil
}

// endSessions ends the SMB sessions of the given Unix user ids, for the
// reason given: their clients sign in again, or reconnect by themselves.
func (s *Server) endSessions(ctx context.Context, uids []int64, why string) {
	out, err := exec.CommandContext(ctx, s.cfg.Smbstatus, "-j", "-p", "-s", s.paths.conf()).Output()
	if err != nil {
		s.cfg.Logger.Warn("SMB: listing sessions failed", "err", err)
		return
	}
	var st struct {
		Sessions map[string]struct {
			UID      json.Number `json:"uid"`
			ServerID struct {
				PID json.Number `json:"pid"`
			} `json:"server_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		s.cfg.Logger.Warn("SMB: reading sessions failed", "err", err)
		return
	}
	for _, sess := range st.Sessions {
		uid, _ := sess.UID.Int64()
		pid, _ := sess.ServerID.PID.Int64()
		for _, u := range uids {
			if u != 0 && uid == u && pid > 1 {
				syscall.Kill(int(pid), syscall.SIGTERM)
				s.cfg.Logger.Info("SMB: ended a session", "uid", uid, "why", why)
			}
		}
	}
}

// ---- Running Samba ------------------------------------------------------------------------

// rpcServers are the RPC servers Samba runs for SMB clients, with the named
// pipes that show they serve (ADR-0027): srvsvc lists the shares (Explorer,
// smbclient -L), lsarpc and samr turn names into SIDs and back (Windows'
// Security tab), and rpcd_classic's workers stop unless winreg answers.
//
// Each runs in a samba-dcerpcd of its own. One samba-dcerpcd with several
// starts them all at once and opens each one's sockets as soon as it has
// listed them; the others ending interrupts that (SIGCHLD, without
// SA_RESTART) wherever bind() can wait -- in Docker Desktop, which holds
// every bind() for about 10 ms, nearly always -- and a server whose bind()
// is interrupted is dropped.
var rpcServers = []struct {
	exe   string
	pipes []string
}{
	{"rpcd_winreg", []string{"winreg"}},
	{"rpcd_classic", []string{"srvsvc", "wkssvc"}},
	{"rpcd_lsad", []string{"lsarpc", "samr"}},
}

// rpcReady is how long an RPC server may take to start.
const rpcReady = 30 * time.Second

// run starts Samba's RPC servers, then smbd, and keeps them running. smbd
// must start; an RPC server that does not is logged and tried again.
func (s *Server) run() error {
	errs := make([]error, len(s.rpc))
	var wg sync.WaitGroup
	for i, d := range s.rpc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = d.launch()
		}()
	}
	wg.Wait()
	if err := s.smbd.launch(); err != nil {
		for _, d := range s.rpc {
			d.stop()
		}
		return err
	}
	go s.smbd.keep(s.ctx, nil)
	for i, d := range s.rpc {
		go d.keep(s.ctx, errs[i])
	}
	return nil
}

func (s *Server) startSmbd() (*process, error) {
	cmd := exec.Command(s.cfg.Smbd, "--foreground", "--no-process-group", "--debug-stdout", "--configfile="+s.paths.conf())
	cmd.Stdout = &logWriter{log: s.cfg.Logger, name: "smbd"}
	cmd.Stderr = cmd.Stdout
	p, err := startProcess(cmd)
	if err != nil {
		return nil, fmt.Errorf("smb: starting smbd: %w", err)
	}
	return p, nil
}

// startRPC starts samba-dcerpcd with one RPC server, and returns once the
// server's named pipes take connections.
func (s *Server) startRPC(exe string, pipes []string) (*process, error) {
	name := filepath.Base(exe)
	ready, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("smb: %w", err)
	}
	defer ready.Close()
	// A pid directory of its own: samba-dcerpcd runs once per directory.
	cmd := exec.Command(s.cfg.Dcerpcd, "--foreground", "--no-process-group", "--debug-stdout", "--configfile="+s.paths.conf(),
		"--option=pid directory="+s.paths.pidDir(name), "--ready-signal-fd=3", exe)
	cmd.ExtraFiles = []*os.File{w} // descriptor 3
	cmd.Stdout = &logWriter{log: s.cfg.Logger, name: name}
	cmd.Stderr = cmd.Stdout
	p, err := startProcess(cmd)
	w.Close()
	if err != nil {
		return nil, fmt.Errorf("smb: starting samba-dcerpcd for %s: %w", name, err)
	}
	// It writes a byte once it serves; the pipe ends if it stops first.
	ready.SetReadDeadline(time.Now().Add(rpcReady))
	if _, err = ready.Read(make([]byte, 1)); err == nil {
		err = s.serving(pipes)
	}
	if err != nil {
		p.stop()
		return nil, fmt.Errorf("smb: samba-dcerpcd for %s did not start: %w", name, err)
	}
	return p, nil
}

// serving checks that each named pipe takes connections.
func (s *Server) serving(pipes []string) error {
	for _, name := range pipes {
		c, err := net.DialTimeout("unix", s.paths.pipe(name), 5*time.Second)
		if err != nil {
			return err
		}
		c.Close()
	}
	return nil
}

// A daemon is one of Samba's programs, kept running until the server
// closes: started again, after growing pauses, whenever it stops or fails
// to start.
type daemon struct {
	name  string
	start func() (*process, error) // returns once the program serves
	log   *slog.Logger

	mu      sync.Mutex
	proc    *process
	stopped bool
}

// launch starts the daemon.
func (d *daemon) launch() error {
	p, err := d.start()
	if err != nil {
		return err
	}
	d.mu.Lock()
	stopped := d.stopped
	if !stopped {
		d.proc = p
	}
	d.mu.Unlock()
	if stopped { // Close came while it started
		p.stop()
		return errors.New("smb: " + d.name + " stopped")
	}
	return nil
}

// keep starts the daemon again whenever it stops, until ctx ends. err is
// why it is not running now, or nil if it is.
func (d *daemon) keep(ctx context.Context, err error) {
	pause := time.Second
	for {
		if err == nil {
			d.mu.Lock()
			p := d.proc
			d.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-p.done:
				err = p.err
			}
		}
		if ctx.Err() != nil {
			return
		}
		d.log.Error("SMB: "+d.name+" is not running; starting it again", "err", err, "in", pause)
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(2*pause, 30*time.Second)
		err = d.launch()
	}
}

func (d *daemon) signal(sig syscall.Signal) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.proc != nil {
		d.proc.cmd.Process.Signal(sig)
	}
}

// stop stops the daemon and its children, for good.
func (d *daemon) stop() {
	d.mu.Lock()
	d.stopped = true
	p := d.proc
	d.mu.Unlock()
	if p != nil {
		p.stop()
	}
}

// A process is a program running in a process group of its own, so that
// stopping it stops its children.
type process struct {
	cmd  *exec.Cmd
	done chan struct{} // closed once it has exited
	err  error         // how, once done is closed
}

func startProcess(cmd *exec.Cmd) (*process, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &process{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// stop stops the process and its children: asked to, then made to.
func (p *process) stop() {
	pgid := p.cmd.Process.Pid
	syscall.Kill(-pgid, syscall.SIGTERM)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pgid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	syscall.Kill(-pgid, syscall.SIGKILL)
}

// logWriter sends a Samba program's output, a line at a time, to the
// logger.
type logWriter struct {
	log  *slog.Logger
	name string // the program's
	mu   sync.Mutex
	buf  []byte
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		if line := bytes.TrimSpace(w.buf[:i]); len(line) > 0 {
			w.log.Debug(w.name + ": " + string(line))
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

var _ io.Writer = (*logWriter)(nil)
