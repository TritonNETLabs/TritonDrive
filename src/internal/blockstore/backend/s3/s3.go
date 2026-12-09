package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// Provider is the name the driver registers under.
const Provider = "s3"

var settingKeys = map[string]bool{
	"endpoint": true, "bucket": true, "region": true, "access_key": true, "secret_key": true,
	"prefix": true, "path_style": true, "insecure": true,
}

func init() {
	backend.Register(Provider, func(_ context.Context, cfg backend.Config) (backend.Backend, error) {
		return New(cfg.Name, cfg.Domain, cfg.Settings)
	})
}

// Backend is one bucket (optionally a key prefix within it).
type Backend struct {
	name, domain string
	bucket       string
	prefix       string
	client       *minio.Client
}

// New builds an S3 backend from its settings.
func New(name, domain string, s map[string]string) (*Backend, error) {
	for k := range s {
		if !settingKeys[k] {
			return nil, fmt.Errorf("unknown setting %q", k)
		}
	}
	for _, k := range []string{"endpoint", "bucket", "access_key", "secret_key"} {
		if s[k] == "" {
			return nil, fmt.Errorf("setting %s is required", k)
		}
	}
	host, secure, err := parseEndpoint(s["endpoint"], s["insecure"] == "true")
	if err != nil {
		return nil, err
	}
	lookup := minio.BucketLookupAuto
	if s["path_style"] == "true" {
		lookup = minio.BucketLookupPath
	}
	tr, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}
	client, err := minio.New(host, &minio.Options{
		Creds:        credentials.NewStaticV4(s["access_key"], s["secret_key"], ""),
		Secure:       secure,
		Region:       s["region"],
		BucketLookup: lookup,
		// A request that moves nothing for a while fails as no answer, at
		// once instead of after minio's minute for each try (ADR-0041).
		Transport: backend.Watch(tr, backend.NoAnswerAfter),
		// Layer 1 retries transient errors itself (backend.WithRetry), and
		// fails over to other shards; retrying here as well only delays that.
		MaxRetries: 1,
	})
	if err != nil {
		return nil, err
	}
	prefix := s["prefix"]
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &Backend{name: name, domain: domain, bucket: s["bucket"], prefix: prefix, client: client}, nil
}

// parseEndpoint accepts "host[:port]" or a URL with an http(s) scheme.
func parseEndpoint(ep string, insecure bool) (host string, secure bool, err error) {
	if !strings.Contains(ep, "://") {
		return ep, !insecure, nil
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false, fmt.Errorf("endpoint %q: want host[:port] or an http(s) URL", ep)
	}
	return u.Host, u.Scheme == "https" && !insecure, nil
}

// Name implements backend.Backend.
func (b *Backend) Name() string { return b.name }

// Domain implements backend.Backend.
func (b *Backend) Domain() string { return b.domain }

func (b *Backend) key(id backend.ObjectID) string { return b.prefix + string(id) }

// mapErr translates an S3 or network error into the backend error contract.
func (b *Backend) mapErr(op string, id backend.ObjectID, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, backend.ErrNoAnswer) {
		return fmt.Errorf("%s %s %s: %w", b.name, op, id, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	resp := minio.ToErrorResponse(err)
	var kind error
	switch {
	case resp.Code == "NoSuchKey":
		kind = backend.ErrNotFound
	case resp.Code == "InvalidRange" || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		kind = backend.ErrInvalidRange
	case resp.Code == "SlowDown" || resp.StatusCode == http.StatusTooManyRequests:
		kind = backend.ErrThrottled
	case resp.Code == "QuotaExceeded" || resp.Code == "XMinioStorageFull" || resp.Code == "EntityTooLarge":
		kind = backend.ErrCapacity
	case resp.Code == "InvalidAccessKeyId" || resp.Code == "SignatureDoesNotMatch" || resp.Code == "AccessDenied" ||
		resp.Code == "ExpiredToken" || resp.Code == "InvalidToken":
		kind = backend.ErrCredentials
	case resp.StatusCode >= 500:
		kind = backend.ErrUnavailable
	default:
		var nerr net.Error
		var uerr *url.Error
		if errors.As(err, &nerr) || errors.As(err, &uerr) || errors.Is(err, io.ErrUnexpectedEOF) {
			kind = backend.ErrUnavailable
		}
	}
	if kind == nil {
		return fmt.Errorf("%s %s %s: %w", b.name, op, id, err)
	}
	return fmt.Errorf("%s %s %s: %w: %v", b.name, op, id, kind, err)
}

// Put implements backend.Backend.
func (b *Backend) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := b.client.PutObject(ctx, b.bucket, b.key(id), bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"})
	return b.mapErr("put", id, err)
}

// Get implements backend.Backend.
func (b *Backend) Get(ctx context.Context, id backend.ObjectID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || length < -1 {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, backend.ErrInvalidRange)
	}
	// Zero-length and to-the-end reads from a non-zero offset need the size
	// to tell "empty" from "out of range".
	if length == 0 || (length == -1 && offset > 0) {
		info, err := b.Stat(ctx, id)
		if err != nil {
			return nil, err
		}
		if offset > info.Size {
			return nil, fmt.Errorf("%s get %s: %w: offset %d of %d", b.name, id, backend.ErrInvalidRange, offset, info.Size)
		}
		if length == 0 || offset == info.Size {
			return []byte{}, nil
		}
	}
	opts := minio.GetObjectOptions{}
	if length > 0 {
		if err := opts.SetRange(offset, offset+length-1); err != nil {
			return nil, err
		}
	} else if offset > 0 {
		if err := opts.SetRange(offset, 0); err != nil {
			return nil, err
		}
	}
	obj, err := b.client.GetObject(ctx, b.bucket, b.key(id), opts)
	if err != nil {
		return nil, b.mapErr("get", id, err)
	}
	defer obj.Close()
	data, err := io.ReadAll(obj)
	if err != nil {
		return nil, b.mapErr("get", id, err)
	}
	// S3 clamps a range that runs past the end; the contract rejects it.
	if length > 0 && int64(len(data)) != length {
		return nil, fmt.Errorf("%s get %s: %w: %d bytes at %d, object shorter", b.name, id, backend.ErrInvalidRange, length, offset)
	}
	return data, nil
}

// Delete implements backend.Backend. S3 deletes are idempotent.
func (b *Backend) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return b.mapErr("delete", id, b.client.RemoveObject(ctx, b.bucket, b.key(id), minio.RemoveObjectOptions{}))
}

// Stat implements backend.Backend.
func (b *Backend) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return backend.ObjectInfo{}, err
	}
	info, err := b.client.StatObject(ctx, b.bucket, b.key(id), minio.StatObjectOptions{})
	if err != nil {
		if resp := minio.ToErrorResponse(err); resp.StatusCode == http.StatusNotFound {
			return backend.ObjectInfo{}, fmt.Errorf("%s stat %s: %w", b.name, id, backend.ErrNotFound)
		}
		return backend.ObjectInfo{}, b.mapErr("stat", id, err)
	}
	return backend.ObjectInfo{ID: id, Size: info.Size, ModTime: info.LastModified}, nil
}

// List implements backend.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for obj := range b.client.ListObjects(lctx, b.bucket, minio.ListObjectsOptions{Prefix: b.prefix + prefix, Recursive: true}) {
		if obj.Err != nil {
			return b.mapErr("list", backend.ObjectID(prefix), obj.Err)
		}
		id := strings.TrimPrefix(obj.Key, b.prefix)
		if err := fn(backend.ObjectInfo{ID: backend.ObjectID(id), Size: obj.Size, ModTime: obj.LastModified}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Usage implements backend.UsageReporter: S3 buckets have no capacity.
func (b *Backend) Usage(context.Context) (backend.Usage, error) {
	return backend.Usage{}, backend.ErrNotSupported
}

var _ backend.Backend = (*Backend)(nil)
