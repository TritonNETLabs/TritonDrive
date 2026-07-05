//go:build linux

// Package smb serves shares over SMB with Samba (ADR-0020): the shares are
// mounted with package fuse, and smbd -- run and watched by this package --
// serves the mount.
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
// changes or goes loses their open sessions. The password file lives in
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
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
	"github.com/TritonNET/TritonDrive/src/internal/adapter/fuse"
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
	// Smbd and Smbstatus are Samba's programs; default found on PATH.
	Smbd, Smbstatus string
	// Passwd and Group are the account files; default /etc/passwd and
	// /etc/group. Tests may not point them elsewhere: Samba reads the
	// system's.
	Passwd, Group string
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

	mu     sync.Mutex
	smbd   *exec.Cmd
	conf   string
	hashes map[string]samba // what Samba has, by user
}

// Start mounts the shares, writes Samba's configuration and starts smbd. It
// returns once smbd is running.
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
	var err error
	for _, prog := range []*string{&cfg.Smbd, &cfg.Smbstatus} {
		if *prog, err = exec.LookPath(*prog); err != nil {
			return nil, fmt.Errorf("smb: Samba is not installed: %w", err)
		}
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("smb: needs to run as root, to mount the shares and run Samba")
	}
	s := &Server{cfg: cfg, paths: paths{dir: filepath.Join(cfg.RunDir, "smb")}, start: time.Now(), hashes: map[string]samba{}, done: make(chan struct{})}
	mountDir := filepath.Join(cfg.RunDir, "shares")
	for _, d := range []string{mountDir, s.paths.dir, s.paths.sub("private"), s.paths.sub("lock"), s.paths.sub("state"), s.paths.sub("cache"), s.paths.sub("pid"), s.paths.sub("ncalrpc")} {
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
	unmountStale(mountDir)
	if s.mount, err = fuse.New(mountDir, fuse.Config{Users: cfg.Directory, Observe: cfg.Observe, Logger: cfg.Logger}); err != nil {
		return nil, err
	}
	if _, err := s.sync(ctx); err != nil {
		s.mount.Close()
		return nil, err
	}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	if err := s.run(); err != nil {
		s.cancel()
		s.mount.Close()
		return nil, err
	}
	go s.watch()
	cfg.Logger.Info("SMB: Samba serving the shares", "port", cfg.Port, "mount", mountDir)
	return s, nil
}

// Close stops Samba and unmounts the shares.
func (s *Server) Close() error {
	s.cancel()
	<-s.done
	s.stopSmbd()
	return s.mount.Close()
}

// unmountStale lazily unmounts what a previous run may have left at dir.
func unmountStale(dir string) {
	syscall.Unmount(dir, syscall.MNT_DETACH)
}

// ---- Keeping Samba in step ----------------------------------------------------------

// watch rewrites Samba's files at every change, and every minute anyway.
func (s *Server) watch() {
	defer close(s.done)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		changed := s.cfg.Directory.Changed()
		select {
		case <-s.ctx.Done():
			return
		case <-changed:
		case <-t.C:
		}
		reload, err := s.sync(s.ctx)
		if err != nil {
			s.cfg.Logger.Warn("SMB: updating Samba's configuration failed", "err", err)
			continue
		}
		if reload {
			s.signal(syscall.SIGHUP)
		}
	}
}

// sync writes Samba's files. It reports whether smb.conf changed, and ends
// the sessions of users whose SMB password changed or went.
func (s *Server) sync(ctx context.Context) (bool, error) {
	users, err := s.cfg.Directory.SMBUsers(ctx)
	if err != nil {
		return false, err
	}
	shares, err := s.cfg.Directory.ShareUsers(ctx)
	if err != nil {
		return false, err
	}
	conf, skipped := renderConf(s.paths, s.mount.Dir(), s.cfg.Port, users, shares)
	for _, why := range skipped {
		s.cfg.Logger.Warn("SMB: share not offered", "why", why)
	}
	groups, err := s.cfg.Directory.SMBGroups(ctx)
	if err != nil {
		return false, err
	}
	if err := s.accounts(users, groups); err != nil {
		return false, err
	}
	if err := writeFile(s.paths.usermap(), []byte(renderUserMap(users))); err != nil {
		return false, err
	}
	if err := writeFile(s.paths.passdb(), []byte(renderPassdb(users, s.start))); err != nil {
		return false, err
	}
	s.mu.Lock()
	reload := conf != s.conf
	if reload {
		if err := writeFile(s.paths.conf(), []byte(conf)); err != nil {
			s.mu.Unlock()
			return false, err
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
	s.mu.Unlock()
	if len(ended) > 0 {
		s.endSessions(ctx, ended)
	}
	return reload, nil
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

// endSessions ends the SMB sessions of the given Unix user ids: their
// passwords changed or went.
func (s *Server) endSessions(ctx context.Context, uids []int64) {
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
				s.cfg.Logger.Info("SMB: ended a session after a password change", "uid", uid)
			}
		}
	}
}

// ---- Running smbd -------------------------------------------------------------------------

// run starts smbd and keeps it running: it is restarted, with growing
// pauses, if it stops.
func (s *Server) run() error {
	if err := s.startSmbd(); err != nil {
		return err
	}
	go func() {
		pause := time.Second
		for {
			s.mu.Lock()
			cmd := s.smbd
			s.mu.Unlock()
			err := cmd.Wait()
			for {
				if s.ctx.Err() != nil {
					return
				}
				s.cfg.Logger.Error("SMB: smbd stopped; restarting it", "err", err, "in", pause)
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(pause):
				}
				pause = min(2*pause, 30*time.Second)
				if err = s.startSmbd(); err == nil {
					break
				}
			}
		}
	}()
	return nil
}

func (s *Server) startSmbd() error {
	cmd := exec.Command(s.cfg.Smbd, "--foreground", "--no-process-group", "--debug-stdout", "--configfile="+s.paths.conf())
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so stopping it stops its children
	cmd.Stdout = &logWriter{log: s.cfg.Logger}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("smb: starting smbd: %w", err)
	}
	s.mu.Lock()
	s.smbd = cmd
	s.mu.Unlock()
	return nil
}

func (s *Server) signal(sig syscall.Signal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.smbd != nil && s.smbd.Process != nil {
		s.smbd.Process.Signal(sig)
	}
}

// stopSmbd stops smbd and its children.
func (s *Server) stopSmbd() {
	s.mu.Lock()
	cmd := s.smbd
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	pgid := cmd.Process.Pid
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

// logWriter sends Samba's output, a line at a time, to the logger.
type logWriter struct {
	log *slog.Logger
	mu  sync.Mutex
	buf []byte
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
			w.log.Debug("smbd: " + string(line))
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 64<<10 {
		w.buf = w.buf[:0]
	}
	return len(p), nil
}

var _ io.Writer = (*logWriter)(nil)
