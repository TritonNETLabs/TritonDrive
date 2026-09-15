package cloudsim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/backend/meta"
	"github.com/versity/versitygw/backend/posix"
	"github.com/versity/versitygw/embedgw"
	"github.com/versity/versitygw/s3api"
	"github.com/versity/versitygw/s3err"
)

// ServeS3 serves every S3 account until ctx ends: one versitygw gateway over
// its file-system backend, objects as plain files under dir/s3, on a private
// port, behind a proxy on listen that applies the accounts' faults and
// keeps each object's previous version. Each account owns its bucket, made
// here if missing.
func (s *Sim) ServeS3(ctx context.Context, listen, dir string, listening func(net.Addr)) error {
	root := filepath.Join(dir, "s3")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	be, err := posix.New(abs, meta.XattrMeta{}, posix.PosixOpts{AbsolutePaths: true})
	if err != nil {
		return fmt.Errorf("cloudsim: the S3 store: %w", err)
	}
	defer be.Shutdown()
	for _, a := range s.accounts {
		if a.Kind != KindS3 {
			continue
		}
		acl, _ := json.Marshal(auth.ACL{Owner: a.owner})
		err := be.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &a.Bucket, CreateBucketConfiguration: &types.CreateBucketConfiguration{}}, acl)
		if err != nil && !errors.Is(err, s3err.GetAPIError(s3err.ErrBucketAlreadyOwnedByYou)) && !errors.Is(err, s3err.GetAPIError(s3err.ErrBucketAlreadyExists)) {
			return fmt.Errorf("cloudsim: bucket %s: %w", a.Bucket, err)
		}
	}
	public, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer public.Close()

	gw := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- embedgw.RunVersityGW(ctx, be, &embedgw.Config{
			RootUserAccess: "SIMROOT" + random(6), RootUserSecret: random(20), Region: "us-east-1",
			Ports: []string{"127.0.0.1:0"}, AdminPorts: []string{"@cloudsim-admin-" + random(6)},
			MaxConnections: 65536, MaxRequests: 8192, MultipartMaxParts: 10000, AdminMaxConnections: 4, AdminMaxRequests: 4,
			Quiet: true, KeepAlive: true, IAMService: keys{s},
			S3Options: []s3api.Option{s3api.WithOnListenAddrs(func(addrs []net.Addr) { gw <- addrs[0] })},
		})
	}()
	var target *url.URL
	select {
	case a := <-gw:
		target = &url.URL{Scheme: "http", Host: a.String()}
	case err := <-done:
		return fmt.Errorf("cloudsim: the S3 gateway: %w", err)
	case <-time.After(30 * time.Second):
		return errors.New("cloudsim: the S3 gateway did not start")
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host // signed: the client's own
		},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				s3Error(w, http.StatusBadGateway, "InternalError", err.Error())
			}
		},
	}
	who := func(r *http.Request) *account {
		a, _ := s.keyed(accessKeyOf(r.Header.Get("Authorization"), r.URL.RawQuery))
		return a
	}
	forward := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := who(r)
		if a != nil && isObjectPut(r) {
			ds := a.store.(*dirStore)
			if _, key, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/"); ok {
				ds.keep(key)
			}
			_, size := s3Write(r)
			defer ds.wrote(size)
		}
		proxy.ServeHTTP(w, r)
	})
	hs := &http.Server{Handler: s.faults(s3Face{}, who, s3Write, forward), ReadHeaderTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		hs.Close()
	}()
	if listening != nil {
		listening(public.Addr())
	}
	if err := hs.Serve(public); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}

// isObjectPut reports a PutObject: a PUT of a whole object, not a part or a
// copy.
func isObjectPut(r *http.Request) bool {
	q := r.URL.Query()
	return r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") == "" && !q.Has("uploadId") &&
		!q.Has("tagging") && !q.Has("acl") && strings.Count(strings.Trim(r.URL.Path, "/"), "/") >= 1
}

// s3Write reports a request that stores data, and how much: a PUT with a
// body, chunk-signed ones by their decoded length.
func s3Write(r *http.Request) (bool, int64) {
	if r.Method != http.MethodPut || r.Header.Get("X-Amz-Copy-Source") != "" {
		return false, 0
	}
	if n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err == nil {
		return true, n
	}
	return r.ContentLength > 0, max(r.ContentLength, 0)
}

// s3Face is S3's answers to the faults, as AWS and MinIO give them.
type s3Face struct{}

func s3Error(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message><RequestId>%s</RequestId></Error>`,
		code, message, random(8))
}

func (s3Face) serverError(w http.ResponseWriter) {
	s3Error(w, http.StatusInternalServerError, "InternalError", "We encountered an internal error. Please try again.")
}

func (s3Face) throttled(w http.ResponseWriter, after time.Duration) {
	if after > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(after.Round(time.Second)/time.Second)))
	}
	s3Error(w, http.StatusServiceUnavailable, "SlowDown", "Please reduce your request rate.")
}

func (s3Face) unavailable(w http.ResponseWriter) {
	s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable", "Service is unable to handle request.")
}

func (s3Face) revoked(w http.ResponseWriter) {
	s3Error(w, http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.")
}

func (s3Face) full(w http.ResponseWriter) {
	s3Error(w, http.StatusInsufficientStorage, "XMinioStorageFull", "Storage backend has reached its minimum free drive threshold.")
}

// capped: S3 has no daily cap of its own; a cap set on an S3 account
// throttles.
func (f s3Face) capped(w http.ResponseWriter) { f.throttled(w, 0) }

// credential finds the access key in a signed request: in the
// Authorization header, or a presigned URL's X-Amz-Credential.
func accessKeyOf(authorization, rawQuery string) string {
	if _, rest, ok := strings.Cut(authorization, "Credential="); ok {
		key, _, _ := strings.Cut(rest, "/")
		return key
	}
	if q, err := url.ParseQuery(rawQuery); err == nil {
		if c := q.Get("X-Amz-Credential"); c != "" {
			key, _, _ := strings.Cut(c, "/")
			return key
		}
	}
	return ""
}

func random(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// keys is the gateway's account lookup: the S3 accounts' active keys. A
// key replaced by a new one is unknown to it; a revoked account is refused
// at the proxy, before the gateway. Whatever its key, an account acts as
// its first key's identity, which owns its bucket.
type keys struct{ s *Sim }

var errFixed = errors.New("cloudsim: accounts come from the topology")

func (k keys) GetUserAccount(access string) (auth.Account, error) {
	a, secret := k.s.keyed(access)
	if a == nil {
		return auth.Account{}, auth.ErrNoSuchUser
	}
	return auth.Account{Access: a.owner, Secret: secret, Role: auth.RoleUser}, nil
}
func (keys) ResolveAccounts(ids []string) ([]string, error)    { return ids, nil }
func (keys) CreateAccount(auth.Account) error                  { return errFixed }
func (keys) UpdateUserAccount(string, auth.MutableProps) error { return errFixed }
func (keys) DeleteUserAccount(string) error                    { return errFixed }
func (keys) ListUserAccounts() ([]auth.Account, error)         { return nil, nil }
func (keys) Shutdown() error                                   { return nil }

var _ auth.IAMService = keys{}
