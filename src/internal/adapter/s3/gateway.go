package s3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/versity/versitygw/embedgw"
	"github.com/versity/versitygw/s3api"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Config configures the S3 gateway.
type Config struct {
	Dir adapter.S3Directory
	// Listen is the address to serve on, such as ":9000".
	Listen string
	// CertFile and KeyFile, if set, serve HTTPS.
	CertFile, KeyFile string
	// Region is the region clients sign for; default "us-east-1".
	Region string
	// Domain, if set, adds virtual-hosted-style addressing:
	// <bucket>.<Domain>.
	Domain string
	// Observe, if set, is told about requests and bytes per share.
	Observe adapter.Observer
	// Log, if set, is told about clearing unfinished uploads.
	Log *slog.Logger
	// Volumes lists every volume, for clearing uploads left unfinished:
	// multipart uploads after UploadExpiry (default 7 days), and single
	// uploads an interruption left behind after a day.
	Volumes      func(ctx context.Context) ([]*vfs.Volume, error)
	UploadExpiry time.Duration
	// Listening, if set, is told the address once the gateway listens.
	Listening func(addr net.Addr)
}

// Serve runs the gateway until ctx ends. Only one runs in a process.
func Serve(ctx context.Context, cfg Config) error {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	if cfg.UploadExpiry <= 0 {
		cfg.UploadExpiry = 7 * 24 * time.Hour
	}
	be := &Backend{dir: cfg.Dir, observe: cfg.Observe, base: context.WithoutCancel(ctx)}
	// The gateway leaves the lifecycle calls unimplemented (ADR-0075).
	opts := []s3api.Option{s3api.WithMiddleware("/", be.lifecycleCalls)}
	if cfg.Listening != nil {
		opts = append(opts, s3api.WithOnListenAddrs(func(addrs []net.Addr) {
			if len(addrs) > 0 {
				cfg.Listening(addrs[0])
			}
		}))
	}
	// The gateway requires a root account, which skips every check: made
	// up here, never stored or shown.
	ecfg := &embedgw.Config{
		RootUserAccess: "TDROOT" + strings.ToUpper(random(7)), RootUserSecret: random(24),
		Region: cfg.Region, Ports: []string{cfg.Listen},
		// The admin API would share the S3 port: it gets a socket only
		// this process knows of (its calls need the root account anyway).
		AdminPorts:     []string{"@tritondrive-s3-admin-" + random(8)},
		MaxConnections: 65536, MaxRequests: 4096, MultipartMaxParts: maxParts,
		AdminMaxConnections: 4, AdminMaxRequests: 4,
		CertFile: cfg.CertFile, KeyFile: cfg.KeyFile,
		Quiet: true, KeepAlive: true,
		IAMService:               keys{dir: cfg.Dir},
		DisableStrictBucketNames: true, // share names may have capitals and underscores
		VirtualDomain:            cfg.Domain,
		S3Options:                opts,
	}
	go sweep(ctx, cfg, be)
	return embedgw.RunVersityGW(ctx, be, ecfg)
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// sweep clears unfinished uploads now and then: multipart uploads nobody
// completed or aborted, and single uploads an interruption left behind.
// It applies the buckets' lifecycle rules when it starts, and once a day
// (ADR-0075).
func sweep(ctx context.Context, cfg Config, be *Backend) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	var applied time.Time
	for {
		if cfg.Volumes != nil {
			if err := Sweep(ctx, cfg.Volumes, cfg.UploadExpiry, time.Now()); err != nil && cfg.Log != nil && ctx.Err() == nil {
				cfg.Log.Warn("S3: clearing unfinished uploads", "err", err)
			}
		}
		if time.Since(applied) >= lifecycleEvery {
			applied = time.Now()
			if err := be.Expire(ctx, applied); err != nil && cfg.Log != nil && ctx.Err() == nil {
				cfg.Log.Warn("S3: applying lifecycle rules", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Sweep removes, from every volume's upload area, multipart uploads begun
// more than expiry before now, and single uploads begun more than a day
// before.
func Sweep(ctx context.Context, volumes func(context.Context) ([]*vfs.Volume, error), expiry time.Duration, now time.Time) error {
	vols, err := volumes(ctx)
	if err != nil {
		return err
	}
	sctx := vfs.WithActor(ctx, vfs.System)
	var errs []error
	for _, v := range vols {
		area, err := v.Uploads(sctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		es, err := area.List(sctx, "/")
		if errors.Is(err, vfs.ErrVolumeLocked) {
			continue // a locked private volume waits for a sweep while it is open (ADR-0045)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range es {
			switch {
			case strings.HasPrefix(e.Name, "mp-") && e.IsDir:
				began := e.ModTime
				if data, err := area.ReadFile(sctx, e.Name+"/upload.json"); err == nil {
					var rec uploadRecord
					if json.Unmarshal(data, &rec) == nil && !rec.Created.IsZero() {
						began = rec.Created
					}
				}
				if now.Sub(began) > expiry {
					errs = append(errs, area.RemoveAll(sctx, e.Name))
				}
			case now.Sub(e.ModTime) > 24*time.Hour:
				errs = append(errs, area.RemoveAll(sctx, e.Name))
			}
		}
	}
	return errors.Join(errs...)
}
