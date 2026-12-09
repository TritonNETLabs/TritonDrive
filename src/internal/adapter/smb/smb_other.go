//go:build !linux

package smb

import (
	"context"
	"errors"
	"log/slog"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Config configures the SMB server.
type Config struct {
	Directory       adapter.SMBDirectory
	Observe         adapter.Observer
	Logger          *slog.Logger
	RunDir          string
	Port            int
	Smbd, Smbstatus string
	Dcerpcd         string
	Passwd, Group   string
}

// Server runs Samba over the mounted shares.
type Server struct{}

// Start fails: SMB shares need Linux.
func Start(context.Context, Config) (*Server, error) {
	return nil, errors.New("smb: SMB shares need Linux (FUSE and Samba)")
}

// Close does nothing.
func (s *Server) Close() error { return nil }
