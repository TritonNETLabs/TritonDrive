package cloudsim

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const driveScope = "https://www.googleapis.com/auth/drive.appdata"

var noRedirect = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// gcall sends a request to Google: a path on the test server, or a full URL.
func (b *bench) gcall(method, path, tok string, body io.Reader, header ...string) (*http.Response, []byte) {
	b.t.Helper()
	u := path
	if !strings.HasPrefix(u, "http") {
		u = b.google + path
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		b.t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func (b *bench) grant(v url.Values) (int, map[string]any) {
	b.t.Helper()
	resp, err := http.PostForm(b.google+"/token", v)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// refresh asks for an access token with a Drive account's refresh token
// now; refreshWith with a given one.
func (b *bench) refresh(name string) (int, map[string]any) {
	return b.refreshWith(b.report(name).RefreshToken)
}

func (b *bench) refreshWith(refresh string) (int, map[string]any) {
	c := b.sim.Google()
	return b.grant(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}})
}

// exchange trades a sign-in's authorization code for tokens.
func (b *bench) exchange(code string) (int, map[string]any) {
	c := b.sim.Google()
	return b.grant(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://nas.example/api/oauth/google/callback"},
		"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}})
}

// tokenFor is an access token for a Drive account.
func (b *bench) tokenFor(name string) string {
	b.t.Helper()
	status, res := b.refresh(name)
	tok, _ := res["access_token"].(string)
	if status != 200 || tok == "" {
		b.t.Fatalf("a token for %s: %d %v", name, status, res)
	}
	return tok
}

func reason(body []byte) string {
	var e struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	json.Unmarshal(body, &e)
	if len(e.Error.Errors) == 0 {
		return ""
	}
	return e.Error.Errors[0].Reason
}

type file struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Size         string    `json:"size"`
	ModifiedTime time.Time `json:"modifiedTime"`
}

func multipartBody(meta string, data []byte) (io.Reader, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	p, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	io.WriteString(p, meta)
	p, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	p.Write(data)
	mw.Close()
	return &buf, "multipart/related; boundary=" + mw.Boundary()
}

// create makes a file in the appDataFolder as TritonDrive does.
func (b *bench) create(tok, name string, data []byte) file {
	b.t.Helper()
	body, ct := multipartBody(fmt.Sprintf(`{"name":%q,"parents":["appDataFolder"]}`, name), data)
	resp, out := b.gcall("POST", "/upload/drive/v3/files?uploadType=multipart&fields=id", tok, body, "Content-Type", ct)
	var f file
	if resp.StatusCode != 200 || json.Unmarshal(out, &f) != nil || f.ID == "" {
		b.t.Fatalf("create %s: %d %s", name, resp.StatusCode, out)
	}
	return f
}

func (b *bench) download(tok, id string, header ...string) (int, []byte) {
	b.t.Helper()
	resp, out := b.gcall("GET", "/drive/v3/files/"+id+"?alt=media", tok, nil, header...)
	return resp.StatusCode, out
}

// find lists files as TritonDrive does: by name, newest first, or all of
// them page by page.
func (b *bench) find(tok, name string, pageSize int) []file {
	b.t.Helper()
	var all []file
	token := ""
	for {
		v := url.Values{"spaces": {"appDataFolder"}, "fields": {"nextPageToken,files(id,name,size,modifiedTime)"}, "pageSize": {fmt.Sprint(pageSize)}}
		if name != "" {
			v.Set("q", fmt.Sprintf("name = '%s' and 'appDataFolder' in parents and trashed = false", strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(name)))
			v.Set("orderBy", "modifiedTime desc")
		} else {
			v.Set("q", "'appDataFolder' in parents and trashed = false")
		}
		if token != "" {
			v.Set("pageToken", token)
		}
		resp, out := b.gcall("GET", "/drive/v3/files?"+v.Encode(), tok, nil)
		var page struct {
			NextPageToken string `json:"nextPageToken"`
			Files         []file `json:"files"`
		}
		if resp.StatusCode != 200 || json.Unmarshal(out, &page) != nil {
			b.t.Fatalf("list: %d %s", resp.StatusCode, out)
		}
		all = append(all, page.Files...)
		if token = page.NextPageToken; token == "" {
			return all
		}
	}
}

func authQuery(c GoogleClient, hint string) url.Values {
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {"https://nas.example/api/oauth/google/callback"},
		"response_type": {"code"}, "scope": {driveScope}, "state": {"st-1"}, "access_type": {"offline"}, "prompt": {"consent"}}
	if hint != "" {
		q.Set("login_hint", hint)
	}
	return q
}

// signIn goes through Google's sign-in as an account and returns the
// authorization code.
func (b *bench) signIn(email string) string {
	b.t.Helper()
	resp, out := b.gcall("GET", "/o/oauth2/v2/auth?"+authQuery(b.sim.Google(), email).Encode(), "", nil)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc == nil || loc.Query().Get("code") == "" {
		b.t.Fatalf("sign-in as %s: %d %s %v", email, resp.StatusCode, out, loc)
	}
	if loc.Host != "nas.example" || loc.Path != "/api/oauth/google/callback" || loc.Query().Get("state") != "st-1" {
		b.t.Errorf("redirected to %s", loc)
	}
	return loc.Query().Get("code")
}

func TestSignIn(t *testing.T) {
	b := start(t, Group{Kind: KindDrive, Count: 2})
	c := b.sim.Google()
	if c.AuthURL != b.google+"/o/oauth2/v2/auth" || c.TokenURL != b.google+"/token" || c.APIBase != b.google ||
		!strings.HasSuffix(c.ClientID, ".apps.googleusercontent.com") || len(c.Accounts) != 2 {
		t.Fatalf("client = %+v", c)
	}
	var reported GoogleClient
	json.Unmarshal(b.ctl("GET", "/google", "", 200), &reported)
	if reported.ClientSecret != c.ClientSecret {
		t.Errorf("the control API's client = %+v", reported)
	}

	// Without a hint, a page to choose an account on.
	resp, out := b.gcall("GET", "/o/oauth2/v2/auth?"+authQuery(c, "").Encode(), "", nil)
	if resp.StatusCode != 200 || !bytes.Contains(out, []byte("drive-1@cloudsim.test")) || !bytes.Contains(out, []byte("drive-2@cloudsim.test")) {
		t.Errorf("the chooser: %d %s", resp.StatusCode, out)
	}
	code := b.signIn("drive-2@cloudsim.test")
	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://nas.example/api/oauth/google/callback"},
		"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}}
	status, res := b.grant(exchange)
	if status != 200 || res["refresh_token"] != b.account("drive-2").RefreshToken || res["access_token"] == "" || res["expires_in"] != 600.0 || res["scope"] != driveScope {
		t.Fatalf("the exchange: %d %v", status, res)
	}
	resp, out = b.gcall("GET", "/drive/v3/about?fields=user(emailAddress)", res["access_token"].(string), nil)
	var about struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"user"`
	}
	if json.Unmarshal(out, &about); resp.StatusCode != 200 || about.User.EmailAddress != "drive-2@cloudsim.test" {
		t.Errorf("about: %d %s", resp.StatusCode, out)
	}
	if status, res := b.grant(exchange); status != 400 || res["error"] != "invalid_grant" {
		t.Errorf("a code used twice: %d %v", status, res)
	}
	exchange.Set("code", b.signIn("drive-1@cloudsim.test"))
	exchange.Set("redirect_uri", "https://elsewhere.example/cb")
	if status, res := b.grant(exchange); status != 400 || res["error"] != "invalid_grant" {
		t.Errorf("another redirect: %d %v", status, res)
	}
	exchange.Set("client_secret", "wrong")
	if status, res := b.grant(exchange); status != 401 || res["error"] != "invalid_client" {
		t.Errorf("a wrong secret: %d %v", status, res)
	}
	if status, res := b.grant(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"1//nope"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}}); status != 400 || res["error"] != "invalid_grant" {
		t.Errorf("an unknown refresh token: %d %v", status, res)
	}
	if status, res := b.grant(url.Values{"grant_type": {"password"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}}); status != 400 || res["error"] != "unsupported_grant_type" {
		t.Errorf("another grant: %d %v", status, res)
	}

	bad := authQuery(c, "drive-1@cloudsim.test")
	bad.Set("client_id", "someone-else")
	if resp, _ := b.gcall("GET", "/o/oauth2/v2/auth?"+bad.Encode(), "", nil); resp.StatusCode != 401 {
		t.Errorf("an unknown client: %d", resp.StatusCode)
	}
	resp, _ = b.gcall("GET", "/o/oauth2/v2/auth?"+authQuery(c, "cancel").Encode(), "", nil)
	if loc, _ := url.Parse(resp.Header.Get("Location")); resp.StatusCode != 302 || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "st-1" {
		t.Errorf("a cancelled sign-in: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestDriveFiles(t *testing.T) {
	b := start(t, Group{Kind: KindDrive, Count: 2, Quota: 1 << 20})
	tok, other := b.tokenFor("drive-1"), b.tokenFor("drive-2")

	resp, out := b.gcall("GET", "/drive/v3/about?fields=storageQuota", tok, nil)
	if resp.StatusCode != 200 || !bytes.Contains(out, []byte(`"limit":"1048576"`)) || !bytes.Contains(out, []byte(`"usage":"0"`)) {
		t.Errorf("about: %d %s", resp.StatusCode, out)
	}
	a := b.create(tok, "obj-a", []byte("hello"))
	if status, got := b.download(tok, a.ID); status != 200 || string(got) != "hello" {
		t.Errorf("download: %d %q", status, got)
	}
	if status, got := b.download(tok, a.ID, "Range", "bytes=1-3"); status != 206 || string(got) != "ell" {
		t.Errorf("a range: %d %q", status, got)
	}
	if status, _ := b.download(tok, a.ID, "Range", "bytes=10-"); status != 416 {
		t.Errorf("a range past the end: %d", status)
	}
	if status, _ := b.download(other, a.ID); status != 404 {
		t.Errorf("another account's file: %d", status)
	}
	if got := b.find(tok, "obj-a", 10); len(got) != 1 || got[0].ID != a.ID || got[0].Size != "5" {
		t.Errorf("find = %+v", got)
	}
	if got := b.find(other, "obj-a", 10); len(got) != 0 {
		t.Errorf("another account finds %+v", got)
	}
	time.Sleep(5 * time.Millisecond)
	dup := b.create(tok, "obj-a", []byte("again"))
	if got := b.find(tok, "obj-a", 10); len(got) != 2 || got[0].ID != dup.ID {
		t.Errorf("duplicates, newest first = %+v", got)
	}
	quoted := b.create(tok, `it's \ odd`, []byte("q"))
	if got := b.find(tok, `it's \ odd`, 10); len(got) != 1 || got[0].ID != quoted.ID {
		t.Errorf("a quoted name = %+v", got)
	}

	// Updates: media, then resumable.
	resp, out = b.gcall("PATCH", "/upload/drive/v3/files/"+a.ID+"?uploadType=media&fields=id", tok, strings.NewReader("HELLO WORLD"), "Content-Type", "application/octet-stream")
	if resp.StatusCode != 200 {
		t.Fatalf("a media update: %d %s", resp.StatusCode, out)
	}
	if _, got := b.download(tok, a.ID); string(got) != "HELLO WORLD" {
		t.Errorf("after the update: %q", got)
	}
	resp, _ = b.gcall("PATCH", "/upload/drive/v3/files/"+a.ID+"?uploadType=resumable&fields=id", tok, strings.NewReader("{}"),
		"Content-Type", "application/json; charset=UTF-8", "X-Upload-Content-Length", "7")
	session := resp.Header.Get("Location")
	if resp.StatusCode != 200 || !strings.Contains(session, "upload_id=") {
		t.Fatalf("a resumable update: %d %q", resp.StatusCode, session)
	}
	if resp, out := b.gcall("PUT", session, tok, strings.NewReader("resumed")); resp.StatusCode != 200 || !bytes.Contains(out, []byte(a.ID)) {
		t.Fatalf("its content: %d %s", resp.StatusCode, out)
	}
	if _, got := b.download(tok, a.ID); string(got) != "resumed" {
		t.Errorf("after the resumable update: %q", got)
	}

	// A resumable create, in one request and then in chunks.
	resumable := func(name string, size int) string {
		t.Helper()
		resp, out := b.gcall("POST", "/upload/drive/v3/files?uploadType=resumable&fields=id", tok,
			strings.NewReader(fmt.Sprintf(`{"name":%q,"parents":["appDataFolder"]}`, name)),
			"Content-Type", "application/json; charset=UTF-8", "X-Upload-Content-Length", fmt.Sprint(size))
		if resp.StatusCode != 200 || resp.Header.Get("Location") == "" {
			t.Fatalf("start %s: %d %s", name, resp.StatusCode, out)
		}
		return resp.Header.Get("Location")
	}
	big := bytes.Repeat([]byte("x"), 10)
	resp, out = b.gcall("PUT", resumable("whole", 10), "", bytes.NewReader(big)) // a session needs no token
	var whole file
	if json.Unmarshal(out, &whole); resp.StatusCode != 200 || whole.Name != "whole" || whole.Size != "10" {
		t.Errorf("a one-request upload: %d %s", resp.StatusCode, out)
	}
	s := resumable("chunked", 10)
	if resp, _ := b.gcall("PUT", s, tok, strings.NewReader("0123"), "Content-Range", "bytes 0-3/10"); resp.StatusCode != 308 || resp.Header.Get("Range") != "bytes=0-3" {
		t.Errorf("the first chunk: %d %q", resp.StatusCode, resp.Header.Get("Range"))
	}
	if resp, _ := b.gcall("PUT", s, tok, nil, "Content-Range", "bytes */10"); resp.StatusCode != 308 || resp.Header.Get("Range") != "bytes=0-3" {
		t.Errorf("a status query: %d %q", resp.StatusCode, resp.Header.Get("Range"))
	}
	if resp, _ := b.gcall("PUT", s, tok, strings.NewReader("9"), "Content-Range", "bytes 9-9/10"); resp.StatusCode != 400 {
		t.Errorf("a chunk out of order: %d", resp.StatusCode)
	}
	resp, out = b.gcall("PUT", s, tok, strings.NewReader("456789"), "Content-Range", "bytes 4-9/10")
	var chunked file
	if json.Unmarshal(out, &chunked); resp.StatusCode != 200 || chunked.Name != "chunked" {
		t.Fatalf("the last chunk: %d %s", resp.StatusCode, out)
	}
	if _, got := b.download(tok, chunked.ID); string(got) != "0123456789" {
		t.Errorf("the chunked file: %q", got)
	}
	if resp, out := b.gcall("PUT", s, tok, strings.NewReader("456789"), "Content-Range", "bytes 4-9/10"); resp.StatusCode != 200 || !bytes.Contains(out, []byte(chunked.ID)) {
		t.Errorf("the last chunk again: %d %s", resp.StatusCode, out)
	}

	// Everything, page by page, as by name.
	var names []string
	for _, f := range b.find(tok, "", 2) {
		names = append(names, f.Name)
	}
	if !sort.StringsAreSorted(names) || strings.Join(names, ",") != `chunked,it's \ odd,obj-a,obj-a,whole` {
		t.Errorf("all files, by pages of 2 = %q", names)
	}
	if len(b.find(tok, "", 1000)) != 5 {
		t.Error("one page of all files")
	}

	if resp, _ := b.gcall("DELETE", "/drive/v3/files/"+dup.ID, tok, nil); resp.StatusCode != 204 {
		t.Errorf("delete: %d", resp.StatusCode)
	}
	if resp, out := b.gcall("DELETE", "/drive/v3/files/"+dup.ID, tok, nil); resp.StatusCode != 404 || reason(out) != "notFound" {
		t.Errorf("delete again: %d %s", resp.StatusCode, out)
	}
	if resp, _ := b.gcall("PATCH", "/upload/drive/v3/files/"+dup.ID+"?uploadType=media", tok, strings.NewReader("x")); resp.StatusCode != 404 {
		t.Errorf("update a deleted file: %d", resp.StatusCode)
	}
	body, ct := multipartBody(`{"name":"outside"}`, []byte("x"))
	if resp, out := b.gcall("POST", "/upload/drive/v3/files?uploadType=multipart", tok, body, "Content-Type", ct); resp.StatusCode != 403 {
		t.Errorf("a file outside the appDataFolder: %d %s", resp.StatusCode, out)
	}
	if resp, out := b.gcall("GET", "/drive/v3/about", "", nil); resp.StatusCode != 401 || reason(out) != "authError" {
		t.Errorf("no token: %d %s", resp.StatusCode, out)
	}
	if resp, _ := b.gcall("GET", "/drive/v3/about", "ya29.forged", nil); resp.StatusCode != 401 {
		t.Errorf("a forged token: %d", resp.StatusCode)
	}

	// what is stored: resumed (7), q (1), whole (10), chunked (10).
	_, out = b.gcall("GET", "/drive/v3/about?fields=storageQuota", tok, nil)
	if !bytes.Contains(out, []byte(`"usage":"28"`)) {
		t.Errorf("about after it all: %s", out)
	}
	if r := b.report("drive-1"); r.Objects != 4 || r.Stored != 28 || r.Counters.Requests < 20 || r.Counters.BytesIn < 28 || r.Counters.BytesOut < 20 {
		t.Errorf("drive-1 = %+v", r)
	}
}

func TestDriveFaults(t *testing.T) {
	b := start(t, Group{Kind: KindDrive, Count: 1}, Group{Kind: KindDrive, Count: 1, TokenLifetime: Duration(time.Second)}, Group{Kind: KindDrive, Count: 1})
	tok := b.tokenFor("drive-1")
	about := func(tok string) (int, []byte) {
		resp, out := b.gcall("GET", "/drive/v3/about", tok, nil)
		return resp.StatusCode, out
	}

	t.Run("expiry", func(t *testing.T) {
		status, res := b.refresh("drive-2")
		if status != 200 || res["expires_in"] != 1.0 {
			t.Fatalf("a short token: %d %v", status, res)
		}
		short := res["access_token"].(string)
		if status, _ := about(short); status != 200 {
			t.Fatalf("a fresh token: %d", status)
		}
		time.Sleep(1200 * time.Millisecond)
		if status, out := about(short); status != 401 || reason(out) != "authError" {
			t.Errorf("an expired token: %d %s", status, out)
		}
	})
	t.Run("revoked", func(t *testing.T) {
		old, oldTok := b.report("drive-1").RefreshToken, tok
		b.ctl("PUT", "/accounts/drive-1/revoked", "", 200)
		if status, out := about(tok); status != 401 || reason(out) != "authError" {
			t.Errorf("a revoked grant's access token: %d %s", status, out)
		}
		revoked := func(what string) {
			t.Helper()
			if status, res := b.refreshWith(old); status != 400 || res["error"] != "invalid_grant" || res["error_description"] != "Token has been expired or revoked." {
				t.Errorf("%s, the old refresh token: %d %v", what, status, res)
			}
		}
		revoked("revoked")
		if status, _ := b.refresh("drive-2"); status != 200 {
			t.Errorf("another account's refresh: %d", status)
		}
		if r := b.report("drive-1"); !r.Revoked || r.RefreshToken != "" {
			t.Errorf("revoked: reported revoked %v, refresh token %q", r.Revoked, r.RefreshToken)
		}
		// Google's revocations are for good: lifting it gives nothing back.
		b.ctl("DELETE", "/accounts/drive-1/revoked", "", 200)
		if status, _ := about(tok); status != 401 {
			t.Errorf("lifted, the old access token: %d", status)
		}
		revoked("lifted")
		if r := b.report("drive-1"); !r.Revoked {
			t.Error("lifted: reported not revoked")
		}
		// Signing in again consents again: a new grant, with a new refresh
		// token.
		status, res := b.exchange(b.signIn("drive-1@cloudsim.test"))
		fresh, _ := res["refresh_token"].(string)
		if status != 200 || fresh == "" || fresh == old {
			t.Fatalf("signed in again: %d %v", status, res)
		}
		if r := b.report("drive-1"); r.Revoked || r.RefreshToken != fresh {
			t.Errorf("signed in again: reported revoked %v, refresh token %q", r.Revoked, r.RefreshToken)
		}
		revoked("signed in again")
		if status, _ := about(oldTok); status != 401 {
			t.Errorf("signed in again, the revoked grant's access token: %d", status)
		}
		tok = b.tokenFor("drive-1")
		if status, _ := about(tok); status != 200 {
			t.Errorf("signed in again, a new access token: %d", status)
		}
		// A sign-in whose code is traded only after the grant was revoked
		// again gets nothing.
		code := b.signIn("drive-1@cloudsim.test")
		b.ctl("PUT", "/accounts/drive-1/revoked", "", 200)
		if status, res := b.exchange(code); status != 400 || res["error"] != "invalid_grant" {
			t.Errorf("a code traded after a revocation: %d %v", status, res)
		}
		status, res = b.exchange(b.signIn("drive-1@cloudsim.test"))
		if status != 200 || res["refresh_token"] == fresh {
			t.Fatalf("signed in once more: %d %v", status, res)
		}
		tok = res["access_token"].(string)
	})
	t.Run("quota", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/drive-1/conditions", "", 200)
		b.ctl("PATCH", "/accounts/drive-1/conditions", `{"quota":"100B"}`, 200)
		body, ct := multipartBody(`{"name":"big","parents":["appDataFolder"]}`, make([]byte, 200))
		if resp, out := b.gcall("POST", "/upload/drive/v3/files?uploadType=multipart", tok, body, "Content-Type", ct); resp.StatusCode != 403 || reason(out) != "storageQuotaExceeded" {
			t.Errorf("past the quota: %d %s", resp.StatusCode, out)
		}
		if _, out := about(tok); !bytes.Contains(out, []byte(`"limit":"100"`)) {
			t.Errorf("about: %s", out)
		}
		b.create(tok, "small", make([]byte, 10))
	})
	t.Run("errors and throttling", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/drive-1/conditions", "", 200)
		b.ctl("PATCH", "/accounts/drive-1/conditions", `{"errors":1}`, 200)
		if status, out := about(tok); status != 500 || reason(out) != "internalError" {
			t.Errorf("an error: %d %s", status, out)
		}
		if status, _ := b.refresh("drive-1"); status != 200 {
			t.Errorf("the token endpoint takes only the account's state: %d", status)
		}
		b.ctl("PUT", "/accounts/drive-1/conditions", `{"throttle":1,"retry_after":"3s"}`, 200)
		seen := map[string]bool{}
		for range 40 {
			resp, out := b.gcall("GET", "/drive/v3/about", tok, nil)
			seen[fmt.Sprintf("%d %s", resp.StatusCode, reason(out))] = true
			if resp.Header.Get("Retry-After") != "3" {
				t.Fatalf("Retry-After %q", resp.Header.Get("Retry-After"))
			}
		}
		if !seen["403 userRateLimitExceeded"] || !seen["429 rateLimitExceeded"] || len(seen) != 2 {
			t.Errorf("throttled as %v", seen)
		}
	})
	t.Run("outage", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/drive-1/outage", "", 200)
		b.ctl("PUT", "/accounts/drive-1/outage", `{"for":"1m","mode":"error"}`, 200)
		if status, out := about(tok); status != 503 || reason(out) != "backendError" {
			t.Errorf("the API in an outage: %d %s", status, out)
		}
		if status, res := b.refresh("drive-1"); status != 503 || res["error"] != "temporarily_unavailable" {
			t.Errorf("the token endpoint in an outage: %d %v", status, res)
		}
		if status, _ := b.refresh("drive-2"); status != 200 {
			t.Errorf("another account in drive-1's outage: %d", status)
		}
	})
	t.Run("latency", func(t *testing.T) {
		defer b.ctl("DELETE", "/accounts/drive-1/conditions", "", 200)
		b.ctl("PATCH", "/accounts/drive-1/conditions", `{"latency":"200ms"}`, 200)
		begin := time.Now()
		b.refresh("drive-1")
		about(tok)
		if took := time.Since(begin); took < 400*time.Millisecond {
			t.Errorf("a refresh and a request at 200 ms took %v", took)
		}
	})
	t.Run("daily upload", func(t *testing.T) {
		// drive-3 has uploaded nothing today. The upload that crosses the
		// cap finishes; the next is refused, reads go on.
		b.ctl("PATCH", "/accounts/drive-3/conditions", `{"daily_upload":"100B"}`, 200)
		tok3 := b.tokenFor("drive-3")
		f := b.create(tok3, "first", make([]byte, 500))
		body, ct := multipartBody(`{"name":"second","parents":["appDataFolder"]}`, []byte("x"))
		if resp, out := b.gcall("POST", "/upload/drive/v3/files?uploadType=multipart", tok3, body, "Content-Type", ct); resp.StatusCode != 403 || reason(out) != "userRateLimitExceeded" || resp.Header.Get("Retry-After") != "" {
			t.Errorf("past the day's cap: %d %s", resp.StatusCode, out)
		}
		if status, _ := b.download(tok3, f.ID); status != 200 {
			t.Errorf("a read past the cap: %d", status)
		}
		if r := b.report("drive-3"); r.Counters.Faults["daily_upload"] != 1 {
			t.Errorf("faults = %v", r.Counters.Faults)
		}
		b.ctl("DELETE", "/accounts/drive-3/conditions", "", 200)
		b.create(tok3, "second", []byte("x"))
	})
}

func TestDriveData(t *testing.T) {
	b := start(t, Group{Kind: KindDrive, Count: 1})
	tok := b.tokenFor("drive-1")
	content := func(id string) string {
		t.Helper()
		status, got := b.download(tok, id)
		if status != 200 {
			t.Fatalf("download %s: %d", id, status)
		}
		return string(got)
	}
	fa := b.create(tok, "a-1", []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	fb := b.create(tok, "b-1", []byte("version one"))
	fc := b.create(tok, "c-1", []byte("cccccccccccccccc"))
	b.gcall("PATCH", "/upload/drive/v3/files/"+fb.ID+"?uploadType=media", tok, strings.NewReader("version two!"))
	damage := func(fault, sel string) Damage {
		t.Helper()
		var out []Damage
		json.Unmarshal(b.ctl("POST", "/accounts/drive-1/damage/"+fault, sel, 200), &out)
		if len(out) != 1 {
			t.Fatalf("%s: %+v", fault, out)
		}
		return out[0]
	}

	if d := damage("corrupt", `{"all":true,"prefix":"a-"}`); d.Affected != 1 || d.Keys[0] != "a-1" {
		t.Errorf("corrupt = %+v", d)
	}
	if got := content(fa.ID); len(got) != 32 || got == strings.Repeat("a", 32) || got[:16] != strings.Repeat("a", 16) {
		t.Errorf("corrupted: %q", got)
	}
	if d := damage("truncate", `{"count":1,"prefix":"c-"}`); d.Affected != 1 {
		t.Errorf("truncate = %+v", d)
	}
	if got := content(fc.ID); got != "cccccccc" {
		t.Errorf("truncated: %q", got)
	}
	if got := b.find(tok, "c-1", 10); len(got) != 1 || got[0].Size != "8" {
		t.Errorf("the truncated file's size: %+v", got)
	}
	if d := damage("stale", `{"all":true}`); d.Affected != 1 || d.Keys[0] != "b-1" {
		t.Errorf("stale, where only b-1 has a previous version = %+v", d)
	}
	if got := content(fb.ID); got != "version one" {
		t.Errorf("stale: %q", got)
	}

	// The store survives a restart.
	again, err := openDrive(filepath.Join(b.dir, "drive", "drive-1"))
	if err != nil {
		t.Fatal(err)
	}
	if n, count := again.usage(); count != 3 || n != 32+8+11 {
		t.Errorf("reopened: %d files, %d bytes", count, n)
	}
	if f, ok := again.get(fc.ID); !ok || f.Name != "c-1" || f.Size != 8 {
		t.Errorf("reopened c-1 = %+v", f)
	}

	if d := damage("delete", `{"count":1,"prefix":"a-"}`); d.Affected != 1 {
		t.Errorf("delete = %+v", d)
	}
	if status, _ := b.download(tok, fa.ID); status != 404 {
		t.Errorf("a deleted file: %d", status)
	}
	if _, err := os.Stat(filepath.Join(b.dir, "drive", "drive-1", fa.ID+".json")); err == nil {
		t.Error("a deleted file's metadata stays")
	}
	if d := damage("wipe", `{}`); d.Affected != 2 {
		t.Errorf("wipe = %+v", d)
	}
	if got := b.find(tok, "", 100); len(got) != 0 {
		t.Errorf("after the wipe: %+v", got)
	}
}

func TestCertificates(t *testing.T) {
	dir := t.TempDir()
	names := append(append([]string{}, GoogleNames...), "cloudsim", "127.0.0.1")
	cfg, err := Certificates(filepath.Join(dir, "ca"), filepath.Join(dir, "pub"), names)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := os.ReadFile(filepath.Join(dir, "pub", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pub", "ca-key.pem")); err == nil {
		t.Error("the CA's key is published")
	}
	if _, err := Certificates(filepath.Join(dir, "ca"), filepath.Join(dir, "pub"), names); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(filepath.Join(dir, "pub", "ca.pem")); !bytes.Equal(again, pub) {
		t.Error("a second start made another CA")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pub) {
		t.Fatal("ca.pem holds no certificate")
	}

	b := start(t, Group{Kind: KindDrive, Count: 1})
	sctx, cancel := context.WithCancel(ctx)
	at := make(chan net.Addr, 1)
	stopped := make(chan error, 1)
	go func() { stopped <- b.sim.ServeGoogle(sctx, "127.0.0.1:0", cfg, func(a net.Addr) { at <- a }) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("ServeGoogle: %v", err)
		}
	}()
	addr := (<-at).String()
	client := func(name string) *http.Client {
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: name},
			ForceAttemptHTTP2: true,
		}}
	}
	for _, name := range GoogleNames {
		resp, err := client(name).Get("https://" + addr + "/drive/v3/about")
		if err != nil {
			t.Errorf("as %s: %v", name, err)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != 401 || resp.Proto != "HTTP/2.0" {
			t.Errorf("as %s: %s %s", name, resp.Proto, resp.Status)
		}
	}
	if _, err := client("evil.example").Get("https://" + addr + "/drive/v3/about"); err == nil {
		t.Error("a name the certificate does not cover was accepted")
	}
}
