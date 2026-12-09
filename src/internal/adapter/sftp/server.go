package sftp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Server serves SFTP. Set the fields, then call Serve.
type Server struct {
	Dir     adapter.Directory
	HostKey ssh.Signer
	// Logf, if set, receives connection-level events.
	Logf func(format string, args ...any)
	// Observe, if set, is told about each operation on a share and the
	// bytes read and written.
	Observe adapter.Observer
	// HandshakeTimeout bounds the SSH handshake and sign-in. Default 30s.
	HandshakeTimeout time.Duration

	mu     sync.Mutex
	ln     net.Listener
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// ErrClosed is returned by Serve after Shutdown.
var ErrClosed = errors.New("sftp: server closed")

func (s *Server) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Serve accepts connections on ln until Shutdown or ctx ends.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	if s.Dir == nil || s.HostKey == nil {
		return errors.New("sftp: Dir and HostKey are required")
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	s.ln = ln
	if s.conns == nil {
		s.conns = map[net.Conn]struct{}{}
	}
	s.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { s.Shutdown(context.Background()) })
	defer stop()

	cfg := &ssh.ServerConfig{
		MaxAuthTries:  6,
		ServerVersion: "SSH-2.0-TritonDrive",
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			// Wrong passwords count by the client's address (ADR-0057).
			peer := adapter.Peer{Protocol: "sftp"}
			if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
				peer.Addr = ap.Addr().Unmap()
			}
			err := s.Dir.Authenticate(adapter.WithPeer(ctx, peer), c.User(), string(pw))
			var tooMany *adapter.TooManyError
			switch {
			case errors.As(err, &tooMany):
				s.logf("sftp: %s from %s: refused after many wrong passwords", c.User(), c.RemoteAddr())
				return nil, tooMany
			case err != nil:
				s.logf("sftp: %s from %s: sign-in refused", c.User(), c.RemoteAddr())
				return nil, adapter.ErrDenied
			}
			return &ssh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(s.HostKey)
	for {
		nc, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return ErrClosed
			}
			return err
		}
		if !s.track(nc) {
			nc.Close()
			return ErrClosed
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.untrack(nc)
			s.serveConn(ctx, nc, cfg)
		}()
	}
}

func (s *Server) track(nc net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[nc] = struct{}{}
	return true
}

func (s *Server) untrack(nc net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, nc)
	nc.Close()
}

// Shutdown stops accepting connections and waits for open ones to finish
// until ctx ends, then closes them.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	if s.ln != nil {
		s.ln.Close()
	}
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	for nc := range s.conns {
		nc.Close()
	}
	s.mu.Unlock()
	<-done
	return ctx.Err()
}

func (s *Server) serveConn(ctx context.Context, nc net.Conn, cfg *ssh.ServerConfig) {
	timeout := s.HandshakeTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	nc.SetDeadline(time.Now().Add(timeout))
	sc, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	nc.SetDeadline(time.Time{})
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	s.logf("sftp: %s signed in from %s", sc.User(), sc.RemoteAddr())
	var wg sync.WaitGroup
	for nch := range chans {
		if nch.ChannelType() != "session" {
			nch.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := nch.Accept()
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer ch.Close()
			started := false
			for req := range chReqs {
				ok := !started && req.Type == "subsystem" && subsystem(req.Payload) == "sftp"
				req.Reply(ok, nil)
				if ok {
					started = true
					h := &handler{ctx: ctx, dir: s.Dir, user: sc.User(), obs: s.Observe}
					rs := sftp.NewRequestServer(ch, h.handlers())
					rs.Serve()
					rs.Close()
					return
				}
			}
		}()
	}
	wg.Wait()
}

// subsystem decodes the name in a "subsystem" request: an SSH string.
func subsystem(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(payload)
	if uint64(n) > uint64(len(payload)-4) {
		return ""
	}
	return string(payload[4 : 4+n])
}

// LoadOrCreateHostKey reads an SSH host key from path, creating an Ed25519
// key there on first use.
func LoadOrCreateHostKey(path string) (ssh.Signer, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		block, err := ssh.MarshalPrivateKey(priv, "TritonDrive SFTP host key")
		if err != nil {
			return nil, err
		}
		raw = pem.EncodeToMemory(block)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			return nil, fmt.Errorf("sftp: write host key: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("sftp: read host key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("sftp: host key %s: %w", path, err)
	}
	return signer, nil
}
