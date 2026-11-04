package cloudsim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

const msRedirect = "https://nas.example/api/oauth/microsoft/callback"

// mcall sends a request to Microsoft: a path on the test server, or a full
// URL.
func (b *bench) mcall(method, path, tok string, body io.Reader, header ...string) (*http.Response, []byte) {
	b.t.Helper()
	u := path
	if !strings.HasPrefix(u, "http") {
		u = b.microsoft + path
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

// msGrant asks Microsoft's token endpoint, with the app's current secret
// unless v has one.
func (b *bench) msGrant(v url.Values) (int, map[string]any) {
	b.t.Helper()
	c := b.sim.Microsoft()
	if !v.Has("client_id") {
		v.Set("client_id", c.ClientID)
	}
	if !v.Has("client_secret") {
		v.Set("client_secret", c.ClientSecret)
	}
	resp, err := http.PostForm(c.TokenURL, v)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (b *bench) msRefresh(refresh string) (int, map[string]any) {
	return b.msGrant(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
}

// msTokens trades a refresh token for an access token and the next
// refresh token.
func (b *bench) msTokens(refresh string) (access, next string) {
	b.t.Helper()
	status, res := b.msRefresh(refresh)
	access, _ = res["access_token"].(string)
	next, _ = res["refresh_token"].(string)
	if status != 200 || access == "" || next == "" || next == refresh {
		b.t.Fatalf("tokens: %d %v", status, res)
	}
	return access, next
}

// msSignIn goes through Microsoft's sign-in as an account and returns the
// authorization code.
func (b *bench) msSignIn(email string) string {
	b.t.Helper()
	c := b.sim.Microsoft()
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {msRedirect}, "response_type": {"code"},
		"scope": {"Files.ReadWrite.AppFolder offline_access User.Read"}, "state": {"st-1"}, "login_hint": {email}}
	resp, out := b.mcall("GET", c.AuthURL+"?"+q.Encode(), "", nil)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc == nil || loc.Query().Get("code") == "" {
		b.t.Fatalf("sign-in as %s: %d %s %v", email, resp.StatusCode, out, loc)
	}
	if loc.Host != "nas.example" || loc.Query().Get("state") != "st-1" {
		b.t.Errorf("redirected to %s", loc)
	}
	return loc.Query().Get("code")
}

func graphCode(body []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	json.Unmarshal(body, &e)
	return e.Error.Code
}

// TestMicrosoftSignIn: Microsoft's sign-in, a new refresh token at each
// refresh with the old ones still good until they lapse, the app's secret
// replaced, and access removed and given back.
func TestMicrosoftSignIn(t *testing.T) {
	b := start(t, Group{Kind: KindOneDrive, Count: 2}, Group{Kind: KindDrive, Count: 1})
	c := b.sim.Microsoft()
	if len(c.Accounts) != 2 || c.Accounts[0] != "onedrive-1@cloudsim.test" || c.SecretExpires.Before(time.Now().Add(700*24*time.Hour)) {
		t.Fatalf("the app: %+v", c)
	}

	// Without a hint, the OneDrive accounts to pick from: not Drive's.
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {msRedirect}, "response_type": {"code"}, "prompt": {"select_account"}}
	resp, page := b.mcall("GET", c.AuthURL+"?"+q.Encode(), "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(page), "onedrive-2@cloudsim.test") || strings.Contains(string(page), ">drive-1@") {
		t.Errorf("the chooser: %d %s", resp.StatusCode, page)
	}
	q.Set("login_hint", "drive-1@cloudsim.test")
	if resp, page = b.mcall("GET", c.AuthURL+"?"+q.Encode(), "", nil); resp.StatusCode != 200 || !strings.Contains(string(page), "Pick an account") {
		t.Errorf("a Drive account's address signs in to Microsoft: %d", resp.StatusCode)
	}
	q.Set("login_hint", "cancel")
	resp, _ = b.mcall("GET", c.AuthURL+"?"+q.Encode(), "", nil)
	if loc, _ := url.Parse(resp.Header.Get("Location")); loc == nil || loc.Query().Get("error") != "access_denied" {
		t.Errorf("cancelled: %d %v", resp.StatusCode, loc)
	}
	q.Set("client_id", "someone-else")
	if resp, _ = b.mcall("GET", c.AuthURL+"?"+q.Encode(), "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("an unknown app signs in: %d", resp.StatusCode)
	}

	// A code, once, for a refresh token; each refresh gives a new one, and
	// the old one still works.
	code := b.msSignIn("onedrive-1@cloudsim.test")
	status, res := b.msGrant(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {msRedirect}})
	first, _ := res["refresh_token"].(string)
	if status != 200 || first == "" || res["access_token"] == "" || res["expires_in"] != float64(3600) {
		t.Fatalf("exchange: %d %v", status, res)
	}
	if status, res = b.msGrant(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {msRedirect}}); status != 400 || res["error"] != "invalid_grant" {
		t.Errorf("a code used twice: %d %v", status, res)
	}
	signedIn := b.report("onedrive-1").RefreshIssued
	_, second := b.msTokens(first)
	if !b.report("onedrive-1").RefreshIssued.After(signedIn) {
		t.Errorf("refreshing, the newest refresh token's time stays %s", signedIn)
	}
	_, third := b.msTokens(second)
	if _, again := b.msTokens(first); again == third {
		t.Error("two refreshes gave the same refresh token")
	}
	access, _ := b.msTokens(third)
	if resp, out := b.mcall("GET", "/v1.0/me", access, nil); resp.StatusCode != 200 || !strings.Contains(string(out), `"userPrincipalName":"onedrive-1@cloudsim.test"`) {
		t.Errorf("/me: %d %s", resp.StatusCode, out)
	}

	// The secret: a wrong one is refused as invalid; the app's replaced,
	// the old one as expired.
	if status, res = b.msGrant(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {third}, "client_secret": {"wrong"}}); status != 401 ||
		res["error"] != "invalid_client" || !strings.Contains(fmt.Sprint(res["error_description"]), "AADSTS7000215") {
		t.Errorf("a wrong secret: %d %v", status, res)
	}
	old := c.ClientSecret
	var fresh MicrosoftClient
	json.Unmarshal(b.ctl("POST", "/microsoft/secret", "", 200), &fresh)
	if fresh.ClientSecret == old || fresh.ClientID != c.ClientID {
		t.Fatalf("a new secret: %+v", fresh)
	}
	if status, res = b.msGrant(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {third}, "client_secret": {old}}); status != 401 ||
		res["error"] != "invalid_client" || !strings.Contains(fmt.Sprint(res["error_description"]), "AADSTS7000222") {
		t.Errorf("the expired secret: %d %v", status, res)
	}
	_, fourth := b.msTokens(third) // the new secret, the same refresh token

	// Lapsed: refresh tokens issued before a time are refused; later ones
	// are not.
	cut := time.Now()
	time.Sleep(10 * time.Millisecond)
	_, fifth := b.msTokens(fourth)
	b.ctl("POST", "/accounts/onedrive-1/lapse", fmt.Sprintf(`{"before":%q}`, cut.Format(time.RFC3339Nano)), 200)
	for _, rt := range []string{first, fourth} {
		if status, res = b.msRefresh(rt); status != 400 || !strings.Contains(fmt.Sprint(res["error_description"]), "AADSTS70008") {
			t.Errorf("a lapsed refresh token: %d %v", status, res)
		}
	}
	if b.report("onedrive-1").Counters.Faults["lapsed"] != 2 {
		t.Errorf("faults %v", b.report("onedrive-1").Counters.Faults)
	}
	access, sixth := b.msTokens(fifth)
	b.ctl("POST", "/accounts/drive/lapse", "{}", 400)

	// Access removed: every token stops, even after unrevoke; a sign-in
	// gives new ones.
	b.ctl("PUT", "/accounts/onedrive-1/revoked", "", 200)
	if resp, out := b.mcall("GET", "/v1.0/me", access, nil); resp.StatusCode != 401 || graphCode(out) != "InvalidAuthenticationToken" {
		t.Errorf("/me, revoked: %d %s", resp.StatusCode, out)
	}
	if status, res = b.msRefresh(sixth); status != 400 || res["error"] != "invalid_grant" {
		t.Errorf("refreshing, revoked: %d %v", status, res)
	}
	b.ctl("DELETE", "/accounts/onedrive-1/revoked", "", 200)
	if status, _ = b.msRefresh(sixth); status != 400 {
		t.Errorf("refreshing, unrevoked: %d", status)
	}
	code = b.msSignIn("onedrive-1@cloudsim.test")
	status, res = b.msGrant(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {msRedirect}})
	if rt, _ := res["refresh_token"].(string); status != 200 || rt == "" || b.report("onedrive-1").Revoked {
		t.Fatalf("signed in again: %d %v", status, res)
	} else {
		access, _ = b.msTokens(rt)
	}
	if resp, _ := b.mcall("GET", "/v1.0/me", access, nil); resp.StatusCode != 200 {
		t.Errorf("/me, signed in again: %d", resp.StatusCode)
	}
	// The other account was never touched: the topology's token works.
	b.msTokens(b.account("onedrive-2").RefreshToken)
}

// TestOneDriveFiles: the app folder through Graph -- folders, uploads in
// one request and in sessions, downloads through their own address with
// ranges, pages of children, deletes to the recycle bin and for good, the
// quota -- and a wipe.
func TestOneDriveFiles(t *testing.T) {
	b := start(t, Group{Kind: KindOneDrive, Count: 1, Quota: 4 << 20})
	tok, _ := b.msTokens(b.account("onedrive-1").RefreshToken)
	const app = "/v1.0/me/drive/special/approot"
	item := func(path, suffix string) string { return app + ":/" + path + ":" + suffix }
	put := func(path string, data []byte) (int, map[string]any) {
		t.Helper()
		resp, out := b.mcall("PUT", item(path, "/content"), tok, bytes.NewReader(data))
		var it map[string]any
		json.Unmarshal(out, &it)
		return resp.StatusCode, it
	}

	if resp, out := b.mcall("GET", app, tok, nil); resp.StatusCode != 200 || !strings.Contains(string(out), `"folder"`) {
		t.Errorf("the app folder: %d %s", resp.StatusCode, out)
	}
	if status, _ := put("ab/x", []byte("data")); status != 404 {
		t.Errorf("a file put in a folder not there: %d", status)
	}
	mkdir := `{"name":"ab","folder":{},"@microsoft.graph.conflictBehavior":"fail"}`
	if resp, _ := b.mcall("POST", app+"/children", tok, strings.NewReader(mkdir)); resp.StatusCode != 201 {
		t.Fatalf("mkdir: %d", resp.StatusCode)
	}
	if resp, out := b.mcall("POST", app+"/children", tok, strings.NewReader(mkdir)); resp.StatusCode != 409 || graphCode(out) != "nameAlreadyExists" {
		t.Errorf("mkdir again: %d %s", resp.StatusCode, out)
	}
	status, first := put("ab/obj~2fone", []byte("first version"))
	if status != 201 || first["size"] != float64(13) {
		t.Fatalf("put: %d %v", status, first)
	}
	status, second := put("ab/obj~2fone", []byte("the second version"))
	if status != 200 || second["id"] != first["id"] {
		t.Errorf("replaced: %d %v, was %v", status, second, first["id"])
	}

	// Downloads go through their own address, with ranges, and refuse
	// Graph's sign-in.
	resp, _ := b.mcall("GET", item("ab/obj~2fone", "/content"), tok, nil)
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, b.microsoft+"/dl/") {
		t.Fatalf("content: %d %q", resp.StatusCode, loc)
	}
	if resp, out := b.mcall("GET", loc, "", nil, "Range", "bytes=4-9"); resp.StatusCode != 206 || string(out) != "second" {
		t.Errorf("a range: %d %q", resp.StatusCode, out)
	}
	if resp, out := b.mcall("GET", loc, "", nil, "Range", "bytes=99-"); resp.StatusCode != 416 {
		t.Errorf("past the end: %d %q", resp.StatusCode, out)
	}
	if resp, _ := b.mcall("GET", loc, tok, nil); resp.StatusCode != 401 {
		t.Errorf("a download with Graph's sign-in: %d", resp.StatusCode)
	}
	if objs, _ := b.sim.byName["onedrive-1"].store.objects(); len(objs) != 1 || objs[0].Key != "obj/one" {
		t.Errorf("objects: %+v", objs)
	}

	// An upload session: pieces of 320 KiB but the last, in order, without
	// Graph's sign-in.
	data := bytes.Repeat([]byte("0123456789abcdef"), (700<<10)/16)
	resp, out := b.mcall("POST", item("ab/big", "/createUploadSession"), tok, strings.NewReader(`{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`))
	var sess struct {
		UploadURL string `json:"uploadUrl"`
	}
	json.Unmarshal(out, &sess)
	if resp.StatusCode != 200 || !strings.HasPrefix(sess.UploadURL, b.microsoft+"/rup/") {
		t.Fatalf("createUploadSession: %d %s", resp.StatusCode, out)
	}
	piece := func(tok string, from, to int) (int, []byte) {
		resp, out := b.mcall("PUT", sess.UploadURL, tok, bytes.NewReader(data[from:to]), "Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(data)))
		return resp.StatusCode, out
	}
	if status, _ := piece(tok, 0, 320<<10); status != 401 {
		t.Errorf("a piece with Graph's sign-in: %d", status)
	}
	if status, _ := piece("", 0, 100<<10); status != 400 {
		t.Errorf("a piece not of 320 KiB: %d", status)
	}
	if status, out := piece("", 0, 320<<10); status != 202 || !strings.Contains(string(out), `"327680-"`) {
		t.Errorf("the first piece: %d %s", status, out)
	}
	if status, _ := piece("", 0, 320<<10); status != 416 {
		t.Errorf("the first piece again: %d", status)
	}
	piece("", 320<<10, 640<<10)
	if status, out := piece("", 640<<10, len(data)); status != 201 || !strings.Contains(string(out), fmt.Sprintf(`"size":%d`, len(data))) {
		t.Errorf("the last piece: %d %s", status, out)
	}
	if status, _ := piece("", 0, 320<<10); status != 404 {
		t.Errorf("a piece after the end: %d", status)
	}
	resp, out = b.mcall("POST", item("ab/cancelled", "/createUploadSession"), tok, strings.NewReader(`{}`))
	json.Unmarshal(out, &sess)
	before := b.report("onedrive-1").Counters.Deletes
	if resp, _ := b.mcall("DELETE", sess.UploadURL, "", nil); resp.StatusCode != 204 {
		t.Errorf("cancelling a session: %d", resp.StatusCode)
	}
	if b.report("onedrive-1").Counters.Deletes != before {
		t.Error("ending an upload session counts as a delete")
	}

	// Children in pages, the next page's address under Graph's.
	for i := range 5 {
		put(fmt.Sprintf("ab/f%d", i), []byte("x"))
	}
	var names []string
	next := item("ab", "/children") + "?$top=3&$select=name,size"
	for pages := 0; next != ""; pages++ {
		if pages > 5 {
			t.Fatal("too many pages")
		}
		resp, out := b.mcall("GET", next, tok, nil)
		var page struct {
			Value []struct {
				Name string `json:"name"`
			} `json:"value"`
			Next string `json:"@odata.nextLink"`
		}
		json.Unmarshal(out, &page)
		if resp.StatusCode != 200 || page.Next != "" && !strings.HasPrefix(page.Next, b.microsoft+"/v1.0/") {
			t.Fatalf("children: %d %s", resp.StatusCode, out)
		}
		for _, v := range page.Value {
			names = append(names, v.Name)
		}
		next = page.Next
	}
	if got := strings.Join(names, " "); got != "big f0 f1 f2 f3 f4 obj~2fone" {
		t.Errorf("children %s", got)
	}

	// Deletes: to the recycle bin, which counts against the space, or for
	// good -- refused with RecycleOnly.
	quota := func() map[string]any {
		_, out := b.mcall("GET", "/v1.0/me/drive?$select=quota", tok, nil)
		var d struct {
			Quota map[string]any `json:"quota"`
		}
		json.Unmarshal(out, &d)
		return d.Quota
	}
	used := quota()["used"].(float64)
	id := func(path string) string {
		_, out := b.mcall("GET", item(path, "?$select=id"), tok, nil)
		var it struct {
			ID string `json:"id"`
		}
		json.Unmarshal(out, &it)
		return it.ID
	}
	before = b.report("onedrive-1").Counters.Deletes
	if resp, _ := b.mcall("DELETE", "/v1.0/me/drive/items/"+id("ab/f0"), tok, nil); resp.StatusCode != 204 {
		t.Errorf("delete: %d", resp.StatusCode)
	}
	if q := quota(); q["deleted"] != float64(1) || q["used"] != used || q["total"] != float64(4<<20) || q["remaining"] != float64(4<<20)-used {
		t.Errorf("binned, the quota: %v", q)
	}
	if r := b.report("onedrive-1"); r.Bin != 1 {
		t.Errorf("the report's bin: %d", r.Bin)
	}
	if resp, _ := b.mcall("GET", item("ab/f0", ""), tok, nil); resp.StatusCode != 404 {
		t.Errorf("a binned file: %d", resp.StatusCode)
	}
	if resp, _ := b.mcall("POST", "/v1.0/me/drive/items/"+id("ab/f1")+"/permanentDelete", tok, nil); resp.StatusCode != 204 {
		t.Errorf("permanentDelete: %d", resp.StatusCode)
	}
	if q := quota(); q["deleted"] != float64(1) || q["used"] != used-1 {
		t.Errorf("deleted for good, the quota: %v", q)
	}
	b.ctl("PATCH", "/accounts/onedrive-1/conditions", `{"recycle_only":true}`, 200)
	if resp, out := b.mcall("POST", "/v1.0/me/drive/items/"+id("ab/f2")+"/permanentDelete", tok, nil); resp.StatusCode != 400 || graphCode(out) != "invalidRequest" {
		t.Errorf("permanentDelete, recycle only: %d %s", resp.StatusCode, out)
	}
	if got := b.report("onedrive-1").Counters.Deletes - before; got != 3 {
		t.Errorf("%d deletes counted", got)
	}
	if resp, _ := b.mcall("DELETE", "/v1.0/me/drive/items/nope", tok, nil); resp.StatusCode != 404 {
		t.Errorf("deleting what is not there: %d", resp.StatusCode)
	}

	// Full: the recycle bin counts.
	if status, it := put("ab/huge", make([]byte, 4<<20)); status != 507 {
		t.Errorf("past the quota: %d %v", status, it)
	}

	// A wipe takes the folders and the recycle bin too.
	b.ctl("POST", "/accounts/onedrive-1/damage/wipe", "{}", 200)
	if r := b.report("onedrive-1"); r.Objects != 0 || r.Bin != 0 || r.Stored != 0 {
		t.Errorf("wiped: %+v", r)
	}
	if status, _ := put("ab/x", []byte("data")); status != 404 {
		t.Errorf("a put in a wiped folder: %d", status)
	}
	if resp, _ := b.mcall("GET", item("ab", "/children"), tok, nil); resp.StatusCode != 404 {
		t.Errorf("a wiped folder's children: %d", resp.StatusCode)
	}

	// The data stays across a restart.
	b.mcall("POST", app+"/children", tok, strings.NewReader(mkdir))
	put("ab/kept", []byte("kept"))
	again, err := openOneDrive(b.sim.byName["onedrive-1"].store.(*oneDriveStore).dir)
	if err != nil {
		t.Fatal(err)
	}
	if it, ok := again.byPath("ab/kept"); !ok || it.Size != 4 {
		t.Errorf("after a restart: %+v %v", it, ok)
	}
	if _, ok := again.byPath("ab"); !ok {
		t.Error("after a restart the folder is gone")
	}
}

// TestOneDriveFaults: Graph's answers to the fault layer.
func TestOneDriveFaults(t *testing.T) {
	b := start(t, Group{Kind: KindOneDrive, Count: 1})
	tok, _ := b.msTokens(b.account("onedrive-1").RefreshToken)
	get := func() (*http.Response, []byte) { return b.mcall("GET", "/v1.0/me/drive", tok, nil) }
	b.ctl("PATCH", "/accounts/onedrive-1/conditions", `{"throttle":1,"retry_after":"3s"}`, 200)
	for range 6 {
		resp, out := get()
		if resp.StatusCode != 429 && resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "3" {
			t.Errorf("throttled: %d %s %q", resp.StatusCode, out, resp.Header.Get("Retry-After"))
		}
	}
	b.ctl("PUT", "/accounts/onedrive-1/conditions", `{"errors":1}`, 200)
	if resp, out := get(); resp.StatusCode != 500 || graphCode(out) != "generalException" {
		t.Errorf("an error: %d %s", resp.StatusCode, out)
	}
	b.ctl("DELETE", "/accounts/onedrive-1/conditions", "", 200)
	b.ctl("PUT", "/accounts/onedrive-1/outage", `{"for":"1m","mode":"error"}`, 200)
	if resp, _ := get(); resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "" {
		t.Errorf("an outage: %d", resp.StatusCode)
	}
	b.ctl("DELETE", "/accounts/onedrive-1/outage", "", 200)
	if resp, _ := get(); resp.StatusCode != 200 {
		t.Errorf("after the outage: %d", resp.StatusCode)
	}
	if resp, _ := b.mcall("GET", "/v1.0/me/drive", "", nil); resp.StatusCode != 401 {
		t.Errorf("without a token: %d", resp.StatusCode)
	}
	if got := b.ctl("GET", "/metrics", "", 200); !strings.Contains(string(got), `cloudsim_recycle_bin_bytes{account="onedrive-1",kind="onedrive"} 0`) {
		t.Errorf("metrics:\n%s", got)
	}
}
