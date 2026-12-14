package gdrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

const (
	// Provider is the name the driver registers under.
	Provider = "gdrive"

	// Scope is the only OAuth scope requested: the app's own hidden folder.
	Scope = "https://www.googleapis.com/auth/drive.appdata"

	// Google's OAuth endpoints and the API base.
	AuthURL    = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL   = "https://oauth2.googleapis.com/token"
	DefaultAPI = "https://www.googleapis.com"

	// simpleUploadLimit is the largest body Drive accepts in a multipart or
	// media upload; larger objects use a resumable upload.
	simpleUploadLimit = 5 << 20
)

var settingKeys = map[string]bool{
	"client_id": true, "client_secret": true, "refresh_token": true, "api_base": true, "token_url": true,
}

func init() {
	backend.Register(Provider, func(ctx context.Context, cfg backend.Config) (backend.Backend, error) {
		return New(cfg.Name, cfg.Domain, cfg.Settings)
	})
}

// OAuthConfig is the OAuth client for Drive sign-in. tokenURL may be empty
// for Google's.
func OAuthConfig(clientID, clientSecret, redirectURL, tokenURL string) *oauth2.Config {
	if tokenURL == "" {
		tokenURL = TokenURL
	}
	return &oauth2.Config{
		ClientID: clientID, ClientSecret: clientSecret, RedirectURL: redirectURL,
		Scopes:   []string{Scope},
		Endpoint: oauth2.Endpoint{AuthURL: AuthURL, TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
}

// AuthCodeURL is where to send the person to sign in. Offline access and a
// forced consent screen make Google return a refresh token every time. A
// Google address in hint, when not empty, is suggested for the sign-in:
// signing an account in again names it (ADR-0042).
func AuthCodeURL(cfg *oauth2.Config, state, hint string) string {
	opts := []oauth2.AuthCodeOption{oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent")}
	if hint != "" {
		opts = append(opts, oauth2.SetAuthURLParam("login_hint", hint))
	}
	return cfg.AuthCodeURL(state, opts...)
}

// Exchange completes sign-in: it trades the authorization code for tokens and
// looks up the account's email address, which names its failure domain.
func Exchange(ctx context.Context, cfg *oauth2.Config, code, apiBase string) (refreshToken, email string, err error) {
	tok, err := cfg.Exchange(ctx, code)
	if err != nil {
		return "", "", fmt.Errorf("gdrive: sign-in: %w", err)
	}
	if tok.RefreshToken == "" {
		return "", "", fmt.Errorf("gdrive: sign-in returned no refresh token; remove the app's access in the Google account and connect again")
	}
	if apiBase == "" {
		apiBase = DefaultAPI
	}
	b := &Backend{name: "sign-in", api: apiBase, hc: cfg.Client(ctx, tok)}
	var about struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	if err := b.getJSON(ctx, "about", "", b.api+"/drive/v3/about?fields=user(emailAddress)", &about); err != nil {
		return "", "", err
	}
	return tok.RefreshToken, about.User.EmailAddress, nil
}

// Backend is one Google Drive account.
type Backend struct {
	name, domain string
	api          string
	hc           *http.Client
	conns        *http.Transport // the account's own (ADR-0069)
	simpleLimit  int

	mu  sync.Mutex
	ids map[backend.ObjectID]string // object name -> Drive file id
}

// New builds a Drive backend from its settings.
func New(name, domain string, s map[string]string) (*Backend, error) {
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
	cfg := OAuthConfig(s["client_id"], s["client_secret"], "", s["token_url"])
	// Requests to Drive and to Google's token endpoint alike fail as no
	// answer once they move nothing for a while (ADR-0041), over
	// connections of the account's own, HTTP/1.1 (ADR-0069).
	conns := backend.Connections(true)
	watched := &http.Client{Transport: backend.Watch(conns, backend.NoAnswerAfter)}
	hc := cfg.Client(context.WithValue(context.Background(), oauth2.HTTPClient, watched),
		&oauth2.Token{RefreshToken: s["refresh_token"]})
	return &Backend{name: name, domain: domain, api: strings.TrimSuffix(api, "/"), hc: hc, conns: conns,
		simpleLimit: simpleUploadLimit, ids: map[backend.ObjectID]string{}}, nil
}

// Name implements backend.Backend.
func (b *Backend) Name() string { return b.name }

// Domain implements backend.Backend.
func (b *Backend) Domain() string { return b.domain }

// ---- HTTP and errors ---------------------------------------------------------

type retryAfter struct {
	error
	after time.Duration
}

func (r retryAfter) Unwrap() error             { return r.error }
func (r retryAfter) RetryAfter() time.Duration { return r.after }

// apiError turns a non-2xx Drive response into the backend error contract.
func (b *Backend) apiError(op string, id backend.ObjectID, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	json.Unmarshal(body, &e)
	reason := ""
	if len(e.Error.Errors) > 0 {
		reason = e.Error.Errors[0].Reason
	}
	var kind error
	switch {
	case resp.StatusCode == http.StatusNotFound:
		kind = backend.ErrNotFound
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		kind = backend.ErrInvalidRange
	case resp.StatusCode == http.StatusTooManyRequests,
		resp.StatusCode == http.StatusForbidden && (reason == "rateLimitExceeded" || reason == "userRateLimitExceeded"):
		kind = backend.ErrThrottled
	case resp.StatusCode == http.StatusForbidden && reason == "storageQuotaExceeded":
		kind = backend.ErrCapacity
	case resp.StatusCode == http.StatusUnauthorized:
		// The access token is refused: a revoked grant, until the token
		// would have expired anyway.
		kind = backend.ErrCredentials
	case resp.StatusCode >= 500:
		kind = backend.ErrUnavailable
	}
	msg := fmt.Sprintf("%s %s %s: HTTP %d %s %s", b.name, op, id, resp.StatusCode, reason, e.Error.Message)
	if kind == nil {
		return errors.New(msg)
	}
	err := fmt.Errorf("%w: %s", kind, msg)
	if secs, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && kind == backend.ErrThrottled {
		return retryAfter{err, time.Duration(secs) * time.Second}
	}
	return err
}

// do sends a request. Network failures, including a failed token refresh
// because Google is unreachable, are ErrUnavailable.
func (b *Backend) do(ctx context.Context, method, u string, body io.Reader, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, backend.ErrNoAnswer) {
			return nil, fmt.Errorf("%s: %w", b.name, err)
		}
		var rerr *oauth2.RetrieveError
		if errors.As(err, &rerr) && rerr.Response != nil && rerr.Response.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%s: %w: Google's token endpoint: %v", b.name, backend.ErrThrottled, err)
		}
		if errors.As(err, &rerr) && rerr.Response != nil && rerr.Response.StatusCode < 500 {
			return nil, fmt.Errorf("%s: %w: Google refused the account's credentials: %v", b.name, backend.ErrCredentials, err)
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
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---- Name to file id ---------------------------------------------------------

type driveFile struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Size         string    `json:"size"`
	ModifiedTime time.Time `json:"modifiedTime"`
}

func (f driveFile) info() backend.ObjectInfo {
	n, _ := strconv.ParseInt(f.Size, 10, 64)
	return backend.ObjectInfo{ID: backend.ObjectID(f.Name), Size: n, ModTime: f.ModifiedTime}
}

func quote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s)
}

// find looks an object up by name. Drive allows duplicate names; if a failed
// write left more than one, the newest wins and the rest are removed.
func (b *Backend) find(ctx context.Context, id backend.ObjectID) (driveFile, bool, error) {
	q := fmt.Sprintf("name = '%s' and 'appDataFolder' in parents and trashed = false", quote(string(id)))
	u := b.api + "/drive/v3/files?" + url.Values{
		"spaces": {"appDataFolder"}, "q": {q}, "orderBy": {"modifiedTime desc"},
		"fields": {"files(id,name,size,modifiedTime)"}, "pageSize": {"10"},
	}.Encode()
	var res struct {
		Files []driveFile `json:"files"`
	}
	if err := b.getJSON(ctx, "find", id, u, &res); err != nil {
		return driveFile{}, false, err
	}
	if len(res.Files) == 0 {
		b.forget(id)
		return driveFile{}, false, nil
	}
	for _, dup := range res.Files[1:] {
		b.deleteFile(ctx, dup.ID)
	}
	b.remember(id, res.Files[0].ID)
	return res.Files[0], true, nil
}

func (b *Backend) fileID(ctx context.Context, id backend.ObjectID) (string, bool, error) {
	b.mu.Lock()
	fid, ok := b.ids[id]
	b.mu.Unlock()
	if ok {
		return fid, true, nil
	}
	f, ok, err := b.find(ctx, id)
	return f.ID, ok, err
}

func (b *Backend) remember(id backend.ObjectID, fid string) {
	b.mu.Lock()
	b.ids[id] = fid
	b.mu.Unlock()
}

func (b *Backend) forget(id backend.ObjectID) {
	b.mu.Lock()
	delete(b.ids, id)
	b.mu.Unlock()
}

// ---- Backend -------------------------------------------------------------------

// Put implements backend.Backend.
func (b *Backend) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fid, exists, err := b.fileID(ctx, id)
	if err != nil {
		return err
	}
	if exists {
		err := b.update(ctx, id, fid, data)
		if !errors.Is(err, backend.ErrNotFound) {
			return err
		}
		b.forget(id) // deleted behind our back: create it again
	}
	fid, err = b.create(ctx, id, data)
	if err != nil {
		return err
	}
	b.remember(id, fid)
	return nil
}

func (b *Backend) create(ctx context.Context, id backend.ObjectID, data []byte) (string, error) {
	meta, _ := json.Marshal(map[string]any{"name": string(id), "parents": []string{"appDataFolder"}})
	if len(data) > b.simpleLimit {
		return b.resumable(ctx, http.MethodPost, b.api+"/upload/drive/v3/files?uploadType=resumable&fields=id", id, meta, data)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	part.Write(meta)
	part, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	part.Write(data)
	mw.Close()
	resp, err := b.do(ctx, http.MethodPost, b.api+"/upload/drive/v3/files?uploadType=multipart&fields=id", &body,
		http.Header{"Content-Type": {"multipart/related; boundary=" + mw.Boundary()}})
	if err != nil {
		return "", err
	}
	return b.createdID("put", id, resp)
}

func (b *Backend) createdID(op string, id backend.ObjectID, resp *http.Response) (string, error) {
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", b.apiError(op, id, resp)
	}
	var f driveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); errors.Is(err, backend.ErrNoAnswer) {
		return "", fmt.Errorf("%s %s %s: %w", b.name, op, id, err)
	} else if err != nil || f.ID == "" {
		return "", fmt.Errorf("%s %s %s: %w: unreadable response", b.name, op, id, backend.ErrUnavailable)
	}
	return f.ID, nil
}

func (b *Backend) update(ctx context.Context, id backend.ObjectID, fid string, data []byte) error {
	base := b.api + "/upload/drive/v3/files/" + url.PathEscape(fid)
	if len(data) > b.simpleLimit {
		_, err := b.resumable(ctx, http.MethodPatch, base+"?uploadType=resumable&fields=id", id, []byte("{}"), data)
		return err
	}
	resp, err := b.do(ctx, http.MethodPatch, base+"?uploadType=media&fields=id", bytes.NewReader(data),
		http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return err
	}
	_, err = b.createdID("put", id, resp)
	return err
}

// resumable starts a resumable upload session and sends data in one request.
func (b *Backend) resumable(ctx context.Context, method, u string, id backend.ObjectID, meta, data []byte) (string, error) {
	resp, err := b.do(ctx, method, u, bytes.NewReader(meta), http.Header{
		"Content-Type": {"application/json; charset=UTF-8"}, "X-Upload-Content-Type": {"application/octet-stream"},
		"X-Upload-Content-Length": {strconv.Itoa(len(data))},
	})
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", b.apiError("put", id, resp)
	}
	session := resp.Header.Get("Location")
	if session == "" {
		return "", fmt.Errorf("%s put %s: %w: no upload session", b.name, id, backend.ErrUnavailable)
	}
	resp, err = b.do(ctx, http.MethodPut, session, bytes.NewReader(data), http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return "", err
	}
	return b.createdID("put", id, resp)
}

// Get implements backend.Backend.
func (b *Backend) Get(ctx context.Context, id backend.ObjectID, offset, length int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if offset < 0 || length < -1 {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, backend.ErrInvalidRange)
	}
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
	fid, ok, err := b.fileID(ctx, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, backend.ErrNotFound)
	}
	h := http.Header{}
	switch {
	case length > 0:
		h.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	case offset > 0:
		h.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := b.do(ctx, http.MethodGet, b.api+"/drive/v3/files/"+url.PathEscape(fid)+"?alt=media", nil, h)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		b.forget(id)
	}
	if resp.StatusCode/100 != 2 {
		return nil, b.apiError("get", id, resp)
	}
	data, err := io.ReadAll(resp.Body)
	if errors.Is(err, backend.ErrNoAnswer) {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, err)
	} else if err != nil {
		return nil, fmt.Errorf("%s get %s: %w: %v", b.name, id, backend.ErrUnavailable, err)
	}
	if length > 0 && int64(len(data)) != length {
		return nil, fmt.Errorf("%s get %s: %w: %d bytes at %d, object shorter", b.name, id, backend.ErrInvalidRange, length, offset)
	}
	return data, nil
}

func (b *Backend) deleteFile(ctx context.Context, fid string) (*http.Response, error) {
	resp, err := b.do(ctx, http.MethodDelete, b.api+"/drive/v3/files/"+url.PathEscape(fid), nil, nil)
	if err == nil {
		resp.Body.Close()
	}
	return resp, err
}

// Delete implements backend.Backend.
func (b *Backend) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fid, ok, err := b.fileID(ctx, id)
	if err != nil || !ok {
		return err
	}
	resp, err := b.deleteFile(ctx, fid)
	if err != nil {
		return err
	}
	b.forget(id)
	if resp.StatusCode/100 != 2 && resp.StatusCode != http.StatusNotFound {
		return b.apiError("delete", id, resp)
	}
	return nil
}

// Stat implements backend.Backend.
func (b *Backend) Stat(ctx context.Context, id backend.ObjectID) (backend.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return backend.ObjectInfo{}, err
	}
	f, ok, err := b.find(ctx, id)
	if err != nil {
		return backend.ObjectInfo{}, err
	}
	if !ok {
		return backend.ObjectInfo{}, fmt.Errorf("%s stat %s: %w", b.name, id, backend.ErrNotFound)
	}
	return f.info(), nil
}

// List implements backend.Backend. Drive cannot filter names by prefix
// reliably, so the whole folder is paged through and filtered here.
func (b *Backend) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var all []driveFile
	token := ""
	for {
		v := url.Values{
			"spaces": {"appDataFolder"}, "q": {"'appDataFolder' in parents and trashed = false"},
			"fields": {"nextPageToken,files(id,name,size,modifiedTime)"}, "pageSize": {"1000"},
		}
		if token != "" {
			v.Set("pageToken", token)
		}
		var page struct {
			NextPageToken string      `json:"nextPageToken"`
			Files         []driveFile `json:"files"`
		}
		if err := b.getJSON(ctx, "list", backend.ObjectID(prefix), b.api+"/drive/v3/files?"+v.Encode(), &page); err != nil {
			return err
		}
		all = append(all, page.Files...)
		if token = page.NextPageToken; token == "" {
			break
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	for _, f := range all {
		if !strings.HasPrefix(f.Name, prefix) {
			continue
		}
		b.remember(backend.ObjectID(f.Name), f.ID)
		if err := fn(f.info()); err != nil {
			return err
		}
	}
	return nil
}

// Usage implements backend.UsageReporter from the account's storage quota.
// An account without a limit reports Total 0 (unlimited).
func (b *Backend) Usage(ctx context.Context) (backend.Usage, error) {
	var about struct {
		StorageQuota struct {
			Limit string `json:"limit"`
			Usage string `json:"usage"`
		} `json:"storageQuota"`
	}
	if err := b.getJSON(ctx, "usage", "", b.api+"/drive/v3/about?fields=storageQuota", &about); err != nil {
		return backend.Usage{}, err
	}
	limit, _ := strconv.ParseInt(about.StorageQuota.Limit, 10, 64)
	used, _ := strconv.ParseInt(about.StorageQuota.Usage, 10, 64)
	return backend.Usage{Total: limit, Used: used}, nil
}

var (
	_ backend.Backend       = (*Backend)(nil)
	_ backend.UsageReporter = (*Backend)(nil)
)
