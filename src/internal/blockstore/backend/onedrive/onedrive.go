package onedrive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

const (
	// Provider is the name the driver registers under.
	Provider = "onedrive"

	// Microsoft's sign-in for personal accounts, and Graph.
	AuthURL    = "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize"
	TokenURL   = "https://login.microsoftonline.com/consumers/oauth2/v2.0/token"
	DefaultAPI = "https://graph.microsoft.com"

	// SecretRefused is in the error of every request while Microsoft
	// refuses the app's client secret, expired or wrong: a new secret in
	// Settings, not a new sign-in, fixes every account (ADR-0053).
	SecretRefused = "Microsoft refuses the app's client secret"

	// simpleUploadLimit is the largest object sent in one request; larger
	// ones go through an upload session. Graph's documentation has said 4
	// MB and 250 MB: the driver keeps to the smaller.
	simpleUploadLimit = 4 << 20

	// fragmentSize is an upload session's piece: Graph wants multiples of
	// 320 KiB, and pieces under 60 MiB.
	fragmentSize = 32 * 320 << 10

	// folders is how many folders objects are spread over.
	folders = 256

	// pageSize is how many items a folder listing asks for at a time.
	pageSize = 1000
)

// Scopes are the only permissions asked for: the app's own folder, a
// refresh token, and the account's address, which names its failure domain.
var Scopes = []string{"Files.ReadWrite.AppFolder", "offline_access", "User.Read"}

var settingKeys = map[string]bool{
	"client_id": true, "client_secret": true, "refresh_token": true, "api_base": true, "token_url": true,
}

func init() {
	backend.Register(Provider, func(ctx context.Context, cfg backend.Config) (backend.Backend, error) {
		return New(cfg.Name, cfg.Domain, cfg.Settings, cfg.SaveSettings)
	})
}

// OAuthConfig is the OAuth client for Microsoft sign-in. authURL and
// tokenURL may be empty for Microsoft's.
func OAuthConfig(clientID, clientSecret, redirectURL, authURL, tokenURL string) *oauth2.Config {
	if authURL == "" {
		authURL = AuthURL
	}
	if tokenURL == "" {
		tokenURL = TokenURL
	}
	return &oauth2.Config{
		ClientID: clientID, ClientSecret: clientSecret, RedirectURL: redirectURL,
		Scopes:   Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: authURL, TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
}

// AuthCodeURL is where to send the person to sign in. With no hint the
// person picks the account, so several can be added from one browser; a
// Microsoft address in hint is suggested instead: signing an account in
// again names it (ADR-0042).
func AuthCodeURL(cfg *oauth2.Config, state, hint string) string {
	if hint != "" {
		return cfg.AuthCodeURL(state, oauth2.SetAuthURLParam("login_hint", hint))
	}
	return cfg.AuthCodeURL(state, oauth2.SetAuthURLParam("prompt", "select_account"))
}

// Exchange completes sign-in: it trades the authorization code for tokens,
// looks up the account's address, which names its failure domain, and
// opens the app's folder, which Graph makes on first use.
func Exchange(ctx context.Context, cfg *oauth2.Config, code, apiBase string) (refreshToken, email string, err error) {
	tok, err := cfg.Exchange(ctx, code)
	if err != nil {
		var rerr *oauth2.RetrieveError
		if errors.As(err, &rerr) && rerr.ErrorCode == "invalid_client" {
			return "", "", fmt.Errorf("onedrive: sign-in: %s: %v", SecretRefused, err)
		}
		return "", "", fmt.Errorf("onedrive: sign-in: %w", err)
	}
	if tok.RefreshToken == "" {
		return "", "", fmt.Errorf("onedrive: sign-in returned no refresh token")
	}
	if apiBase == "" {
		apiBase = DefaultAPI
	}
	b := &Backend{name: "sign-in", api: strings.TrimSuffix(apiBase, "/"), hc: cfg.Client(ctx, tok)}
	var me struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := b.getJSON(ctx, "about", "", b.api+"/v1.0/me?$select=mail,userPrincipalName", &me); err != nil {
		return "", "", err
	}
	email = me.Mail
	if email == "" {
		email = me.UserPrincipalName
	}
	if email == "" {
		return "", "", fmt.Errorf("onedrive: sign-in: Microsoft gave no address for the account")
	}
	var root struct{}
	if err := b.getJSON(ctx, "app folder", "", b.api+"/v1.0/me/drive/special/approot?$select=id", &root); err != nil {
		return "", "", err
	}
	return tok.RefreshToken, email, nil
}

// Backend is one OneDrive account.
type Backend struct {
	name, domain string
	api          string
	hc           *http.Client // Graph, signed in; redirects not followed
	src          *savingSource
	plain        *http.Client    // upload sessions and downloads, which carry their own authority
	conns        *http.Transport // the account's own (ADR-0069)
	simpleLimit  int
	fragment     int
	listPage     int

	// binOnly is set once OneDrive refuses a permanent delete: deletes go
	// to the recycle bin from then on.
	binOnly atomic.Bool

	mu   sync.Mutex
	dirs map[string]bool // folders known to be there
}

// New builds a OneDrive backend from its settings. save, when not nil,
// keeps each refresh token Microsoft replaces the last with.
func New(name, domain string, s map[string]string, save func(ctx context.Context, old, new map[string]string) error) (*Backend, error) {
	for k := range s {
		if !settingKeys[k] {
			return nil, fmt.Errorf("unknown setting %q", k)
		}
	}
	for _, k := range []string{"client_id", "client_secret", "refresh_token"} {
		if s[k] == "" {
			return nil, fmt.Errorf("setting %s is required", k)
		}
	}
	api := s["api_base"]
	if api == "" {
		api = DefaultAPI
	}
	cfg := OAuthConfig(s["client_id"], s["client_secret"], "", "", s["token_url"])
	// Requests to Graph, to Microsoft's token endpoint and to the upload
	// and download addresses alike fail as no answer once they move
	// nothing for a while (ADR-0041), over connections of the account's
	// own (ADR-0069).
	conns := backend.Connections(false)
	watched := &http.Client{Transport: backend.Watch(conns, backend.NoAnswerAfter)}
	inner := cfg.TokenSource(context.WithValue(context.Background(), oauth2.HTTPClient, watched),
		&oauth2.Token{RefreshToken: s["refresh_token"]})
	src := &savingSource{inner: inner, save: save, kept: s["refresh_token"]}
	hc := &http.Client{
		Transport:     &oauth2.Transport{Source: src, Base: watched.Transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Backend{name: name, domain: domain, api: strings.TrimSuffix(api, "/"), hc: hc, plain: watched, src: src, conns: conns,
		simpleLimit: simpleUploadLimit, fragment: fragmentSize, listPage: pageSize, dirs: map[string]bool{}}, nil
}

// savingSource hands the refresh tokens Microsoft gives to save: Microsoft
// replaces the token each time it is used, and an old one lapses after 90
// days without use, so the newest must be kept (ADR-0053). Saves run in
// the background, the newest token each time, so no request waits on one;
// a save that fails is tried again with the next token.
type savingSource struct {
	inner oauth2.TokenSource
	save  func(ctx context.Context, old, new map[string]string) error

	mu     sync.Mutex
	kept   string // the refresh token the owner keeps
	latest string // the newest one Microsoft gave
	failed string // the one a save failed for
	saving bool
}

func (s *savingSource) Token() (*oauth2.Token, error) {
	t, err := s.inner.Token()
	if err != nil || s.save == nil || t.RefreshToken == "" {
		return t, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.RefreshToken != s.latest {
		s.latest = t.RefreshToken
		if !s.saving && s.latest != s.kept {
			s.saving = true
			go s.saveNewest()
		}
	}
	return t, nil
}

// saveNewest saves the newest token until the owner keeps it, or a save
// for it fails.
func (s *savingSource) saveNewest() {
	for {
		s.mu.Lock()
		old, next := s.kept, s.latest
		if next == old || next == s.failed {
			s.saving = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := s.save(ctx, map[string]string{"refresh_token": old}, map[string]string{"refresh_token": next})
		cancel()
		s.mu.Lock()
		if err == nil {
			s.kept = next
		} else {
			s.failed = next
		}
		s.mu.Unlock()
	}
}

// Name implements backend.Backend.
func (b *Backend) Name() string { return b.name }

// Domain implements backend.Backend.
func (b *Backend) Domain() string { return b.domain }

// ---- Names ---------------------------------------------------------------------

// objectPath is where an object lives in the app's folder: in one of 256
// folders, "00" to "ff", by a hash of its id, so none holds more than a
// share of the objects; under a name that keeps lower-case letters, digits,
// '-' and '_', and writes every other byte as '~' and two hex digits.
// OneDrive refuses some characters and ignores case; such names it takes
// as they are, and two ids never share one.
func objectPath(id backend.ObjectID) (folder, name string, err error) {
	if id == "" {
		return "", "", fmt.Errorf("empty object id")
	}
	var sb strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if plain(c) {
			sb.WriteByte(c)
		} else {
			fmt.Fprintf(&sb, "~%02x", c)
		}
	}
	if sb.Len() > 250 {
		return "", "", fmt.Errorf("object id %q is too long for OneDrive", id)
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%02x", sum[0]), sb.String(), nil
}

// plain reports whether objectPath keeps a byte as it is.
func plain(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}

// objectID reverses objectPath's name; ok is false for a name it never
// makes, such as a file the person put in the folder.
func objectID(name string) (backend.ObjectID, bool) {
	var out []byte
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case plain(c):
			out = append(out, c)
		case c == '~' && i+2 < len(name):
			v, err := strconv.ParseUint(name[i+1:i+3], 16, 8)
			if err != nil || name[i+1:i+3] != strings.ToLower(name[i+1:i+3]) || plain(byte(v)) {
				return "", false
			}
			out = append(out, byte(v))
			i += 2
		default:
			return "", false
		}
	}
	return backend.ObjectID(out), len(out) > 0
}

// item is the Graph address of an object, for appending a path such as
// "/content".
func (b *Backend) item(folder, name string) string {
	return b.api + "/v1.0/me/drive/special/approot:/" + folder + "/" + name + ":"
}

// ---- HTTP and errors ---------------------------------------------------------

type retryAfter struct {
	error
	after time.Duration
}

func (r retryAfter) Unwrap() error             { return r.error }
func (r retryAfter) RetryAfter() time.Duration { return r.after }

// graphError is Graph's error body.
type graphError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// apiError turns a non-2xx Graph response into the backend error contract.
func (b *Backend) apiError(op string, id backend.ObjectID, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e graphError
	json.Unmarshal(body, &e)
	code := e.Error.Code
	var kind error
	switch {
	case resp.StatusCode == http.StatusNotFound:
		kind = backend.ErrNotFound
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		kind = backend.ErrInvalidRange
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == 509, // bandwidthLimitExceeded
		resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "":
		kind = backend.ErrThrottled
	case resp.StatusCode == http.StatusInsufficientStorage, code == "quotaLimitReached", code == "insufficientStorage":
		kind = backend.ErrCapacity
	case resp.StatusCode == http.StatusUnauthorized:
		// The access token is refused: a revoked grant, until the token
		// would have expired anyway.
		kind = backend.ErrCredentials
	case resp.StatusCode == http.StatusLocked, resp.StatusCode == http.StatusConflict, resp.StatusCode >= 500:
		kind = backend.ErrUnavailable
	}
	msg := fmt.Sprintf("%s %s %s: HTTP %d %s %s", b.name, op, id, resp.StatusCode, code, e.Error.Message)
	if kind == nil {
		return errors.New(msg)
	}
	err := fmt.Errorf("%w: %s", kind, msg)
	if secs, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && kind == backend.ErrThrottled {
		return retryAfter{err, time.Duration(secs) * time.Second}
	}
	return err
}

// do sends a request to Graph, signed in. Network failures, including a
// failed token refresh because Microsoft is unreachable, are
// ErrUnavailable.
func (b *Backend) do(ctx context.Context, method, u string, body io.Reader, header http.Header) (*http.Response, error) {
	return b.send(ctx, b.hc, method, u, body, header)
}

func (b *Backend) send(ctx context.Context, hc *http.Client, method, u string, body io.Reader, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, backend.ErrNoAnswer) {
			return nil, fmt.Errorf("%s: %w", b.name, err)
		}
		var rerr *oauth2.RetrieveError
		if errors.As(err, &rerr) && rerr.Response != nil {
			switch {
			case rerr.Response.StatusCode == http.StatusTooManyRequests:
				return nil, fmt.Errorf("%s: %w: Microsoft's token endpoint: %v", b.name, backend.ErrThrottled, err)
			case rerr.ErrorCode == "invalid_client":
				return nil, fmt.Errorf("%s: %w: %s: %v", b.name, backend.ErrCredentials, SecretRefused, err)
			case rerr.Response.StatusCode < 500:
				return nil, fmt.Errorf("%s: %w: Microsoft refused the account's sign-in: %v", b.name, backend.ErrCredentials, err)
			}
		}
		return nil, fmt.Errorf("%s: %w: %v", b.name, backend.ErrUnavailable, err)
	}
	return resp, nil
}

func (b *Backend) getJSON(ctx context.Context, op string, id backend.ObjectID, u string, out any) error {
	resp, err := b.do(ctx, http.MethodGet, u, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return b.apiError(op, id, resp)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); errors.Is(err, backend.ErrNoAnswer) {
		return fmt.Errorf("%s %s %s: %w", b.name, op, id, err)
	} else if err != nil {
		return fmt.Errorf("%s %s %s: %w: unreadable response: %v", b.name, op, id, backend.ErrUnavailable, err)
	}
	return nil
}

// sendJSON sends a request with a JSON body and decodes the answer into out
// when not nil.
func (b *Backend) sendJSON(ctx context.Context, method, op string, id backend.ObjectID, u string, in, out any) (int, error) {
	raw, _ := json.Marshal(in)
	resp, err := b.do(ctx, method, u, bytes.NewReader(raw), http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return resp.StatusCode, b.apiError(op, id, resp)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, fmt.Errorf("%s %s %s: %w: unreadable response: %v", b.name, op, id, backend.ErrUnavailable, err)
		}
	}
	return resp.StatusCode, nil
}

var (
	_ backend.Backend       = (*Backend)(nil)
	_ backend.UsageReporter = (*Backend)(nil)
)
