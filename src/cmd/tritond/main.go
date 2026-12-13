// Command tritond is the TritonDrive daemon: the web application and its
// API, WebDAV and SFTP shares, and the storage pool beneath them, in one
// process. Configuration is environment variables (see docs/operations):
//
//	TD_DATA_DIR      state directory                 /var/lib/tritondrive
//	TD_LISTEN        web, API and WebDAV address     :8080
//	TD_SFTP_LISTEN   SFTP address, or "off"          :2222
//	TD_SFTP_PUBLIC_PORT  SFTP port shown to people   the listening port
//	TD_NFS_LISTEN    NFS address (NFSv4.2 and 4.1,   off
//	                 NFSv3 and MOUNT, on one port),
//	                 e.g. :2049
//	TD_NFS_PUBLIC_PORT   NFS port shown to people    the listening port
//	TD_NVME_LISTEN   disks over NVMe/TCP (ADR-0056)  off
//	                 address, e.g. :4420; no sign-in:
//	                 serve it on a trusted network only
//	TD_NVME_DISCOVERY_LISTEN  NVMe/TCP discovery     port 8009 on the
//	                 address, or "off"               same host
//	TD_NVME_PUBLIC_PORT  NVMe/TCP port shown to      the listening port
//	                 people and told by discovery
//	TD_NVME_ADDRESS  address machines connect to     TD_NAS_ADDRESS, else
//	                 disks at; an IP address is      the public URL's host;
//	                 told by discovery too           discovery: the one it
//	                                                 was reached at
//	TD_S3_LISTEN     S3 address, or "off"            :9000
//	                 (shares are buckets, ADR-0032)
//	TD_S3_PUBLIC_URL S3 endpoint shown to people     TD_NAS_ADDRESS, else the
//	                                                 public URL's host, and
//	                                                 the S3 port
//	TD_S3_REGION     region S3 clients sign for      us-east-1
//	TD_S3_DOMAIN     also serve <bucket>.<domain>    (path-style only)
//	TD_NFS_LOCKS     NFSv3 clients' locks: the lock  on
//	                 manager over TCP and UDP on the
//	                 NFS port, and a port mapper on 111
//	                 (NFSv4 locks in the protocol)
//	TD_NFS_DELEGATIONS  NFSv4 read delegations:      on
//	                 clients cache files, told
//	                 before they change (ADR-0043)
//	TD_SMB           SMB shares through Samba:       off
//	                 on needs Linux, root, /dev/fuse and CAP_SYS_ADMIN
//	                 (the runtime-smb image)
//	TD_SMB_PORT      Samba's port                    445
//	TD_SMB_RUN_DIR   mount and Samba state (tmpfs)   /run/tritondrive
//	TD_PUBLIC_URL    how people reach the web app    (none)
//	TD_NAS_ADDRESS   the NAS's own address, shown    the public URL's host
//	                 in SFTP, NFS, SMB, S3 and disk
//	                 addresses: an IP address or a
//	                 host name, for a web app behind
//	                 a proxy on another address
//	TD_TRUSTED_PROXIES  proxies trusted to say who   none
//	                 a web or WebDAV request is from
//	                 (X-Forwarded-For), for counting
//	                 wrong passwords (ADR-0057):
//	                 addresses or networks, comma-separated
//	TD_KEK           this node's key, which opens    kek.key in TD_DATA_DIR,
//	                 its key slots (ADR-0044):       created on first start
//	                 local:///path or env://VAR;
//	                 only at the automatic level
//	TD_SECURITY_LEVEL  how it unlocks after a        chosen in the web app
//	                 restart (ADR-0049): automatic,
//	                 network, admin or recovery;
//	                 the web app can't change it
//	TD_UNLOCK_ALSO   who else may unlock it, at      neither
//	                 network and admin: services,
//	                 users, or both
//	TD_TANG          Tang servers to add, for        none
//	                 network: http://host#thumbprint,
//	                 comma-separated
//	TD_CACHE_SIZE    local block cache, e.g. 4GiB    2GiB; 0 disables
//	TD_PACK          pack small blocks (ADR-0022):   on (needs the cache)
//	                 they are acknowledged once on
//	                 local disk, uploaded within seconds
//	TD_WRITE_LOG     log small synced writes         on (needs the cache)
//	                 (ADR-0054): merged into blocks
//	                 within seconds
//	TD_TLS_CERT,
//	TD_TLS_KEY       serve HTTPS directly            (plain HTTP)
//	TD_LOG_LEVEL     debug, info, warn, error        info
//	TD_DATABASE      database driver (ADR-0016)      sqlite: files in TD_DATA_DIR
//	TD_DATABASE_URL  server database, for drivers that use one
//
// Observability (ADR-0017):
//
//	TD_METRICS_TOKEN       serve /metrics for Prometheus, to requests
//	TD_METRICS_TOKEN_FILE  bearing this token (or one read from a file)   off
//	TD_DEBUG_LISTEN        a separate address for pprof and /metrics,     off
//	                       without sign-in: bind it to localhost
//
// Signing in through an OpenID Connect provider such as authentik (all
// optional; setting TD_OIDC_ISSUER turns it on and password sign-in to the
// web application off):
//
//	TD_OIDC_ISSUER              issuer URL, exactly as the provider states it
//	TD_OIDC_CLIENT_ID           client ID
//	TD_OIDC_CLIENT_SECRET       client secret, or
//	TD_OIDC_CLIENT_SECRET_FILE  a file holding it (Docker secrets)
//	TD_OIDC_ADMIN_GROUP         members of this group are administrators (required)
//	TD_OIDC_NAME                shown on the sign-in button      single sign-on
//	TD_OIDC_SCOPES              space-separated scopes           openid profile email
//	TD_OIDC_GROUPS_CLAIM        claim listing groups             groups
//
// Subcommands: version; healthcheck; login-link <administrator>, which
// prints a one-time sign-in link for when the provider is down or a
// password is lost.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	// Time zones for TZ whatever the image has: volume snapshot schedules
	// start their days and weeks in the server's zone (ADR-0021).
	_ "time/tzdata"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/httpapi"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/nvme"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/s3"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/sftp"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/smb"
	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter/webdav"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/observability"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/webui"
)

// version is set at build time via -ldflags.
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-version", "--version", "version":
			fmt.Printf("tritond %s\n", version)
			return
		case "healthcheck": // for the container image, which has no shell or curl
			if err := healthcheck(os.Getenv); err != nil {
				fmt.Fprintln(os.Stderr, "unhealthy:", err)
				os.Exit(1)
			}
			return
		case "login-link":
			if err := loginLink(context.Background(), os.Getenv, os.Args[2:], os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, "tritond login-link:", err)
				os.Exit(1)
			}
			return
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, "tritond:", err)
		os.Exit(1)
	}
}

// options is the daemon's configuration.
type options struct {
	dataDir, listen, sftpListen, publicURL, kek   string
	nfsListen, smbRunDir                          string
	nvmeListen, nvmeDiscovery, nvmeAddress        string // nvmeListen "off": no NVMe/TCP
	nasAddress                                    string
	nvmePublicPort                                int
	s3Listen, s3PublicURL, s3Region, s3Domain     string // s3Listen "" or "off": no S3
	smb, pack, writeLog, nfsLocks, nfsDelegations bool
	cacheBytes                                    int64
	sftpPublicPort, nfsPublicPort, smbPort        int
	tlsCert, tlsKey                               string
	logLevel                                      slog.Level
	oidc                                          *server.OIDCConfig
	security                                      *server.SecurityConfig
	database, databaseURL                         string
	metricsToken, debugListen                     string
	trustedProxies                                []netip.Prefix
	// test tuning
	crypto       crypto.Options
	passwordCost int
}

func loadOptions(env func(string) string) (options, error) {
	get := func(k, def string) string {
		if v := strings.TrimSpace(env(k)); v != "" {
			return v
		}
		return def
	}
	o := options{
		dataDir:     get("TD_DATA_DIR", "/var/lib/tritondrive"),
		listen:      get("TD_LISTEN", ":8080"),
		sftpListen:  get("TD_SFTP_LISTEN", ":2222"),
		nfsListen:   get("TD_NFS_LISTEN", "off"),
		nvmeListen:  get("TD_NVME_LISTEN", "off"),
		nvmeAddress: get("TD_NVME_ADDRESS", ""),
		nasAddress:  get("TD_NAS_ADDRESS", ""),
		s3Listen:    get("TD_S3_LISTEN", ":9000"),
		s3PublicURL: strings.TrimRight(get("TD_S3_PUBLIC_URL", ""), "/"),
		s3Region:    get("TD_S3_REGION", "us-east-1"),
		s3Domain:    get("TD_S3_DOMAIN", ""),
		smbRunDir:   get("TD_SMB_RUN_DIR", "/run/tritondrive"),
		publicURL:   strings.TrimRight(get("TD_PUBLIC_URL", ""), "/"),
		kek:         get("TD_KEK", ""),
		tlsCert:     get("TD_TLS_CERT", ""),
		tlsKey:      get("TD_TLS_KEY", ""),
		database:    get("TD_DATABASE", "sqlite"),
		databaseURL: get("TD_DATABASE_URL", ""),
		debugListen: get("TD_DEBUG_LISTEN", ""),
	}
	if o.database == "sqlite" && o.databaseURL != "" {
		return o, errors.New("TD_DATABASE_URL is for server databases; SQLite keeps its files in TD_DATA_DIR")
	}
	var err error
	if o.metricsToken, err = secret(get, "TD_METRICS_TOKEN"); err != nil {
		return o, err
	}
	if o.metricsToken != "" && len(o.metricsToken) < 16 {
		return o, errors.New("TD_METRICS_TOKEN: use at least 16 characters")
	}
	for name, dst := range map[string]*bool{"TD_SMB": &o.smb, "TD_PACK": &o.pack, "TD_WRITE_LOG": &o.writeLog, "TD_NFS_LOCKS": &o.nfsLocks, "TD_NFS_DELEGATIONS": &o.nfsDelegations} {
		def := "off"
		if name == "TD_PACK" || name == "TD_WRITE_LOG" || name == "TD_NFS_LOCKS" || name == "TD_NFS_DELEGATIONS" {
			def = "on"
		}
		switch v := get(name, def); v {
		case "on":
			*dst = true
		case "off":
		default:
			return o, fmt.Errorf("%s %q: want on or off", name, v)
		}
	}
	for name, port := range map[string]*int{"TD_SFTP_PUBLIC_PORT": &o.sftpPublicPort, "TD_NFS_PUBLIC_PORT": &o.nfsPublicPort, "TD_SMB_PORT": &o.smbPort,
		"TD_NVME_PUBLIC_PORT": &o.nvmePublicPort} {
		if p := get(name, ""); p != "" {
			if *port, err = strconv.Atoi(p); err != nil || *port <= 0 || *port > 65535 {
				return o, fmt.Errorf("%s %q: want a port number", name, p)
			}
		}
	}
	// Discovery is on port 8009 of NVMe/TCP's host, where nvme-cli looks
	// for it.
	o.nvmeDiscovery = "off"
	if o.nvmeListen != "off" {
		host, _, err := net.SplitHostPort(o.nvmeListen)
		if err != nil {
			return o, fmt.Errorf("TD_NVME_LISTEN %q: want an address such as :4420", o.nvmeListen)
		}
		o.nvmeDiscovery = get("TD_NVME_DISCOVERY_LISTEN", net.JoinHostPort(host, "8009"))
	}
	for _, a := range []struct{ name, value string }{{"TD_NAS_ADDRESS", o.nasAddress}, {"TD_NVME_ADDRESS", o.nvmeAddress}} {
		if _, err := netip.ParseAddr(a.value); err != nil && (strings.ContainsAny(a.value, " /:@") || strings.HasPrefix(a.value, "-")) {
			return o, fmt.Errorf("%s %q: want an IP address or a host name", a.name, a.value)
		}
	}
	if o.trustedProxies, err = httpapi.ParseProxies(get("TD_TRUSTED_PROXIES", "")); err != nil {
		return o, fmt.Errorf("TD_TRUSTED_PROXIES: %w", err)
	}
	if o.cacheBytes, err = parseSize(get("TD_CACHE_SIZE", "2GiB")); err != nil {
		return o, fmt.Errorf("TD_CACHE_SIZE: %w", err)
	}
	if err := o.logLevel.UnmarshalText([]byte(get("TD_LOG_LEVEL", "info"))); err != nil {
		return o, fmt.Errorf("TD_LOG_LEVEL: %w", err)
	}
	for name, v := range map[string]string{"TD_PUBLIC_URL": o.publicURL, "TD_S3_PUBLIC_URL": o.s3PublicURL} {
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return o, fmt.Errorf("%s %q: want an http or https URL", name, v)
		}
	}
	if (o.tlsCert == "") != (o.tlsKey == "") {
		return o, errors.New("set both TD_TLS_CERT and TD_TLS_KEY, or neither")
	}
	if o.oidc, err = loadOIDC(get, o.publicURL); err != nil {
		return o, err
	}
	if o.security, err = server.ParseSecurity(get("TD_SECURITY_LEVEL", ""), get("TD_UNLOCK_ALSO", ""), get("TD_TANG", "")); err != nil {
		return o, err
	}
	if o.kek != "" && o.security != nil && o.security.Level != keys.LevelAutomatic {
		return o, fmt.Errorf("TD_KEK names a key that unlocks TritonDrive by itself, so it can't go with TD_SECURITY_LEVEL=%s: remove TD_KEK, or set TD_SECURITY_LEVEL=automatic", o.security.Level)
	}
	return o, nil
}

// secret reads a secret from the variable name, or from the file named by
// name_FILE (Docker secrets); not both.
func secret(get func(k, def string) string, name string) (string, error) {
	v, f := get(name, ""), get(name+"_FILE", "")
	if f == "" {
		return v, nil
	}
	if v != "" {
		return "", fmt.Errorf("set %s or %s_FILE, not both", name, name)
	}
	raw, err := os.ReadFile(f)
	if err != nil {
		return "", fmt.Errorf("%s_FILE: %w", name, err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// loadOIDC reads the TD_OIDC_* settings; nil when TD_OIDC_ISSUER is unset.
func loadOIDC(get func(k, def string) string, publicURL string) (*server.OIDCConfig, error) {
	iss := get("TD_OIDC_ISSUER", "")
	if iss == "" {
		return nil, nil
	}
	c := &server.OIDCConfig{
		Issuer: iss, ClientID: get("TD_OIDC_CLIENT_ID", ""), ClientSecret: get("TD_OIDC_CLIENT_SECRET", ""),
		AdminGroup: get("TD_OIDC_ADMIN_GROUP", ""), Name: get("TD_OIDC_NAME", "single sign-on"),
		GroupsClaim: get("TD_OIDC_GROUPS_CLAIM", "groups"),
	}
	if sc := get("TD_OIDC_SCOPES", ""); sc != "" {
		c.Scopes = strings.Fields(sc)
	}
	var err error
	if c.ClientSecret, err = secret(get, "TD_OIDC_CLIENT_SECRET"); err != nil {
		return nil, err
	}
	if u, err := url.Parse(iss); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("TD_OIDC_ISSUER %q: want an http or https URL", iss)
	}
	switch {
	case c.ClientID == "":
		return nil, errors.New("TD_OIDC_ISSUER needs TD_OIDC_CLIENT_ID")
	case c.AdminGroup == "":
		return nil, errors.New("TD_OIDC_ISSUER needs TD_OIDC_ADMIN_GROUP: members of that group are administrators")
	case publicURL == "":
		return nil, errors.New("TD_OIDC_ISSUER needs TD_PUBLIC_URL: the provider sends people back to it")
	}
	return c, nil
}

// loginLink prints a one-time link that signs an administrator in to the
// web application, for when the identity provider is down or a password
// is lost. Run it where the daemon runs, for example
// `docker exec tritondrive tritond login-link alice`.
func loginLink(ctx context.Context, env func(string) string, args []string, out io.Writer) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: tritond login-link <administrator>")
	}
	o, err := loadOptions(env)
	if err != nil {
		return err
	}
	tok, err := server.CreateLoginLink(ctx, server.LinkTarget{DataDir: o.dataDir, Database: o.database, DatabaseURL: o.databaseURL}, args[0])
	if err != nil {
		return err
	}
	base := o.publicURL
	if base == "" {
		scheme := "http"
		if o.tlsCert != "" {
			scheme = "https"
		}
		_, port, _ := net.SplitHostPort(o.listen)
		base = scheme + "://localhost:" + port
	}
	fmt.Fprintf(out, "Open this link within 10 minutes to sign in as %s. It works once.\n\n  %s/api/auth/link?token=%s\n",
		strings.ToLower(args[0]), base, tok)
	return nil
}

// parseSize reads "2GiB", "500MB", "1024" (bytes) or "0".
func parseSize(s string) (int64, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		m      int64
	}{{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.m
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("want a size such as 2GiB")
	}
	return n * mult, nil
}

// startDebug serves Go's profiler and the metrics, without sign-in, on
// TD_DEBUG_LISTEN, when set. Lock contention and blocking are sampled
// while it is on.
func startDebug(o options, m *observability.Metrics, log *slog.Logger) (*http.Server, error) {
	if o.debugListen == "" {
		return nil, nil
	}
	ln, err := net.Listen("tcp", o.debugListen)
	if err != nil {
		return nil, fmt.Errorf("TD_DEBUG_LISTEN: %w", err)
	}
	runtime.SetMutexProfileFraction(10)
	runtime.SetBlockProfileRate(int(time.Millisecond))
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("GET /metrics", m.Handler())
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 15 * time.Second, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}
	go hs.Serve(ln)
	log.Warn("debug endpoints are on, without sign-in; keep this address private", "addr", ln.Addr().String())
	return hs, nil
}

// healthcheck asks the local daemon's /healthz.
func healthcheck(env func(string) string) error {
	o, err := loadOptions(env)
	if err != nil {
		return err
	}
	_, port, err := net.SplitHostPort(o.listen)
	if err != nil {
		return err
	}
	scheme := "http"
	if o.tlsCert != "" {
		scheme = "https"
	}
	hc := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := hc.Get(scheme + "://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// listening is where a started daemon listens; empty for what is off.
type listening struct {
	http, sftp, nfs, portmap, s3, nvme, nvmeDiscovery string
}

// s3On reports whether the daemon serves S3.
func (o options) s3On() bool { return o.s3Listen != "" && o.s3Listen != "off" }

// diskAddress is the address machines connect to disks at, if set:
// TD_NVME_ADDRESS, else TD_NAS_ADDRESS.
func (o options) diskAddress() string {
	if o.nvmeAddress != "" {
		return o.nvmeAddress
	}
	return o.nasAddress
}

// s3URL is the S3 endpoint shown with shares: TD_S3_PUBLIC_URL, or the
// NAS address (else the public URL's host) with the S3 port; "" with S3
// off.
func (o options) s3URL() string {
	switch {
	case !o.s3On():
		return ""
	case o.s3PublicURL != "":
		return o.s3PublicURL
	}
	host := o.nasAddress
	if u, err := url.Parse(o.publicURL); host == "" && err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	if host == "" {
		host = "localhost"
	}
	_, port, err := net.SplitHostPort(o.s3Listen)
	if err != nil || port == "0" {
		port = "9000"
	}
	scheme := "http"
	if o.tlsCert != "" {
		scheme = "https"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// run serves until ctx ends. ready, if set, is told the listening addresses.
func run(ctx context.Context, env func(string) string, logOut io.Writer, ready func(listening)) error {
	o, err := loadOptions(env)
	if err != nil {
		return err
	}
	return serve(ctx, o, logOut, ready)
}

// allVolumes lists every volume of the pool, none before there is one.
func allVolumes(srv *server.Server) func(context.Context) ([]*vfs.Volume, error) {
	return func(ctx context.Context) ([]*vfs.Volume, error) {
		f, err := srv.FS()
		if errors.Is(err, server.ErrNoPool) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		infos, err := f.Volumes(ctx)
		if err != nil {
			return nil, err
		}
		var out []*vfs.Volume
		for _, i := range infos {
			if v, err := f.Volume(ctx, i.Name); err == nil {
				out = append(out, v)
			}
		}
		return out, nil
	}
}

// portmapPort is where NFS clients ask for the lock manager.
var portmapPort = "111"

// serveNFSLocks serves NFSv3 clients' locks (ADR-0030): the lock manager
// and status monitor over UDP on the NFS port, and the port mapper on port
// 111, over TCP and UDP. A port taken -- by the host's rpcbind, say -- is
// logged and left: NFSv3 clients then mount with nolock, as before. It
// returns the port mapper's address. NFSv4 clients lock in the protocol
// itself (ADR-0031).
func serveNFSLocks(ns *nfs.Server, nfsListen string, log *slog.Logger) string {
	host, _, _ := net.SplitHostPort(nfsListen)
	pmap := net.JoinHostPort(host, portmapPort)
	if pc, err := net.ListenPacket("udp", nfsListen); err != nil {
		log.Warn("NFS: the NFS port is taken over UDP; clients' reboot notices go unheard, so a rebooted client's locks stay until released", "err", err)
	} else {
		go ns.ServeUDP(pc)
	}
	l, err := net.Listen("tcp", pmap)
	if err != nil {
		log.Warn("NFS: the port mapper's port "+pmap+" is taken; NFS clients cannot lock, and mount with nolock", "err", err)
		return ""
	}
	go ns.ServePortmapper(l)
	if pc, err := net.ListenPacket("udp", pmap); err != nil {
		log.Warn("NFS: the port mapper's port "+pmap+" is taken over UDP; clients asking over UDP mount with nolock", "err", err)
	} else {
		go ns.ServePortmapperUDP(pc)
	}
	return l.Addr().String()
}

// listen opens a protocol's listener unless addr is "off", and returns it
// with the port to show people: public if set, else the listening one.
func listen(name, addr string, public int) (net.Listener, int, error) {
	if addr == "off" {
		return nil, 0, nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", name, err)
	}
	if public > 0 {
		return ln, public, nil
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

func serve(ctx context.Context, o options, logOut io.Writer, ready func(listening)) error {
	log := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: o.logLevel}))
	if err := os.MkdirAll(o.dataDir, 0o700); err != nil {
		return err
	}
	keeper, err := keys.OpenKeeper(keys.KeeperOptions{Dir: o.dataDir, KeyURI: o.kek, Logger: log})
	if err != nil {
		return err
	}
	sftpLn, sftpPort, err := listen("SFTP", o.sftpListen, o.sftpPublicPort)
	if err != nil {
		return err
	}
	if sftpLn != nil {
		defer sftpLn.Close()
	}
	nfsLn, nfsPort, err := listen("NFS", o.nfsListen, o.nfsPublicPort)
	if err != nil {
		return err
	}
	if nfsLn != nil {
		defer nfsLn.Close()
	}
	nvmeLn, nvmePort, err := listen("NVMe/TCP", o.nvmeListen, o.nvmePublicPort)
	if err != nil {
		return err
	}
	var discLn net.Listener
	if nvmeLn != nil {
		defer nvmeLn.Close()
		if o.nvmeDiscovery != "off" {
			if discLn, _, err = listen("NVMe/TCP discovery", o.nvmeDiscovery, 0); err != nil {
				return err
			}
			defer discLn.Close()
		}
	}
	metrics := observability.New(nil)
	srv, err := server.Open(ctx, server.Config{
		DataDir: o.dataDir, Keeper: keeper, PublicURL: o.publicURL, SFTPPort: sftpPort, NFSPort: nfsPort, SMB: o.smb, S3URL: o.s3URL(),
		NVMePort: nvmePort, NVMeAddress: o.nvmeAddress, NASAddress: o.nasAddress,
		CacheBytes: o.cacheBytes, Pack: o.pack, WriteLog: o.writeLog, Logger: log, Crypto: o.crypto, PasswordCost: o.passwordCost, OIDC: o.oidc,
		Database: o.database, DatabaseURL: o.databaseURL, Metrics: metrics, Security: o.security,
	})
	if err != nil {
		return err
	}
	defer srv.Close()

	if o.smb {
		smbSrv, err := smb.Start(ctx, smb.Config{Directory: srv, Observe: metrics.Shares(), Logger: log, RunDir: o.smbRunDir, Port: o.smbPort, Changes: srv.WatchFiles})
		if err != nil {
			return fmt.Errorf("SMB: %w", err)
		}
		defer func() {
			if err := smbSrv.Close(); err != nil {
				log.Warn("SMB: stopping failed", "err", err)
			}
		}()
	}

	// Saved locks find their volumes again (ADR-0030); without a pool they
	// stay saved for the next start.
	volume := func(name string) (*vfs.Volume, error) {
		f, err := srv.FS()
		if err != nil {
			return nil, err
		}
		return f.Volume(ctx, name)
	}
	var ns *nfs.Server
	var portmap string
	if nfsLn != nil {
		cfg := nfs.Config{Directory: srv, Observe: metrics.Shares(), Logger: log, Port: nfsPort, Keeper: srv}
		if o.nfsDelegations {
			cfg.Guard = srv.GuardFiles
		}
		ns = nfs.New(cfg)
		defer func() {
			if err := ns.Close(); err != nil {
				log.Warn("NFS: committing open files failed", "err", err)
			}
		}()
		// Clients' saved locks are held again, and NFSv4 clients have a
		// grace period to reclaim theirs (ADR-0030, ADR-0031).
		if err := ns.Restore(ctx, volume); err != nil {
			log.Warn("NFS: restoring clients' locks", "err", err)
		}
		if o.nfsLocks {
			portmap = serveNFSLocks(ns, o.nfsListen, log)
		}
	}

	// Disks over NVMe/TCP (ADR-0056) end before the pool closes, which
	// commits what they buffered.
	var nv *nvme.Server
	if nvmeLn != nil {
		cfg := nvme.Config{Directory: srv, Observe: metrics.Shares(), Logger: log, Port: nvmePort, Version: version}
		if a, err := netip.ParseAddr(o.diskAddress()); err == nil {
			cfg.Address = a
		}
		nv = nvme.New(cfg)
		srv.ServeDisks(nv)
		defer nv.Close()
	}

	// Who each web and WebDAV request is from, for counting wrong
	// passwords (ADR-0057).
	proxies := &httpapi.Proxies{Trusted: o.trustedProxies, Log: log}
	api := &httpapi.API{S: srv, SecureCookies: strings.HasPrefix(o.publicURL, "https://") || o.tlsCert != "",
		Version: version, SFTPPort: sftpPort, NFSPort: nfsPort, NFSLocks: portmap != "", NVMePort: nvmePort, SMB: o.smb, S3: o.s3URL(), Log: log,
		Proxies: proxies}
	mux := http.NewServeMux()
	mux.Handle("/api/", metrics.API(api.Handler()))
	dav := &webdav.Handler{Dir: srv, Prefix: "/dav", Observe: metrics.Shares(), Keeper: srv, Log: func(r *http.Request, err error) {
		log.Debug("webdav", "method", r.Method, "path", r.URL.Path, "err", err)
	}}
	if err := dav.Restore(ctx, volume); err != nil {
		log.Warn("WebDAV: restoring clients' locks", "err", err)
	}
	mux.Handle("/dav/", dav)
	mux.Handle("/dav", dav) // answered, not redirected: Windows asks without the slash (ADR-0064)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	mux.Handle("GET /metrics", observability.Protect(o.metricsToken, metrics.Handler()))
	mux.Handle("/", webui.Handler())
	debug, err := startDebug(o, metrics, log)
	if err != nil {
		return err
	}
	if debug != nil {
		defer debug.Close()
	}
	httpLn, err := net.Listen("tcp", o.listen)
	if err != nil {
		return fmt.Errorf("HTTP: %w", err)
	}
	hs := &http.Server{Handler: proxies.Wrap(mux), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn)}

	errs := make(chan error, 8)
	go func() {
		if o.tlsCert != "" {
			errs <- hs.ServeTLS(httpLn, o.tlsCert, o.tlsKey)
		} else {
			errs <- hs.Serve(httpLn)
		}
	}()
	at := listening{http: httpLn.Addr().String()}
	var ss *sftp.Server
	if sftpLn != nil {
		key, err := sftp.LoadOrCreateHostKey(filepath.Join(o.dataDir, "ssh_host_ed25519_key"))
		if err != nil {
			hs.Close()
			return err
		}
		ss = &sftp.Server{Dir: srv, HostKey: key, Observe: metrics.Shares(), Logf: func(f string, a ...any) { log.Info(fmt.Sprintf(f, a...)) }}
		go func() { errs <- ss.Serve(ctx, sftpLn) }()
		at.sftp = sftpLn.Addr().String()
	}
	if ns != nil {
		go func() { errs <- ns.Serve(nfsLn) }()
		at.nfs, at.portmap = nfsLn.Addr().String(), portmap
	}
	if nv != nil {
		go func() { errs <- nv.Serve(nvmeLn) }()
		at.nvme = nvmeLn.Addr().String()
		if discLn != nil {
			go func() { errs <- nv.Serve(discLn) }()
			at.nvmeDiscovery = discLn.Addr().String()
		}
	}
	// S3 (ADR-0032) runs until it is stopped, before the shares' volumes
	// close.
	s3ctx, s3stop := context.WithCancel(ctx)
	s3done := make(chan struct{})
	if o.s3On() {
		up := make(chan net.Addr, 1)
		go func() {
			defer close(s3done)
			err := s3.Serve(s3ctx, s3.Config{Dir: srv, Listen: o.s3Listen, CertFile: o.tlsCert, KeyFile: o.tlsKey,
				Region: o.s3Region, Domain: o.s3Domain, Observe: metrics.Shares(), Log: log,
				Volumes:   allVolumes(srv),
				Listening: func(a net.Addr) { up <- a }})
			if err != nil {
				errs <- fmt.Errorf("S3: %w", err)
			}
		}()
		select {
		case a := <-up:
			at.s3 = a.String()
		case <-s3done:
		case <-time.After(30 * time.Second):
			errs <- errors.New("S3: the gateway did not start")
		}
	} else {
		close(s3done)
	}
	defer func() {
		s3stop()
		select {
		case <-s3done:
		case <-time.After(20 * time.Second):
			log.Warn("S3: the gateway did not stop")
		}
	}()
	signIn := "password"
	if o.oidc != nil {
		signIn = "oidc " + o.oidc.Issuer
	}
	log.Info("tritond started", "version", version, "http", at.http, "sftp", at.sftp, "nfs", at.nfs, "portmap", at.portmap, "s3", at.s3,
		"nvme", at.nvme, "nvme_discovery", at.nvmeDiscovery, "data", o.dataDir,
		"sign_in", signIn, "metrics", o.metricsToken != "")
	if ready != nil {
		ready(at)
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}
	log.Info("tritond stopping")
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	hs.Shutdown(shutdown)
	if ss != nil {
		ss.Shutdown(shutdown)
	}
	if errors.Is(runErr, http.ErrServerClosed) || errors.Is(runErr, sftp.ErrClosed) {
		runErr = nil
	}
	return runErr
}
