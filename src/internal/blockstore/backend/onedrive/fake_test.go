package onedrive

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGraph serves Microsoft's token endpoint and the Graph calls the
// driver makes, as Graph's documentation describes them: an app folder
// whose subfolders must be made before files go in them, uploads of up to
// 4 MiB in one request, upload sessions taking pieces of a multiple of 320
// KiB in order, downloads redirected to an address that takes a range and
// no sign-in, deletes that go to the recycle bin and count against the
// account, permanent deletes, and refresh tokens replaced on every use.
type fakeGraph struct {
	srv *httptest.Server

	mu     sync.Mutex
	email  string
	secret string // the client secret the token endpoint takes
	total  int64
	files  map[string]*fakeItem // "folder/name"
	dirs   map[string]bool
	bin    int64
	ids    int

	refresh   map[string]bool // refresh tokens that work
	access    map[string]bool
	issued    int
	lifetime  int  // access tokens' expires_in
	retireOld bool // a refresh token stops working once used
	revoked   bool // every refresh token is refused

	autoFolders bool // an upload to a missing folder makes it, else 404
	noPermanent bool // permanentDelete is refused as not allowed
	next        []fakeReply
	sessions    map[string]*fakeSession
	requests    []string // "METHOD path" of every Graph request
	stalled     chan struct{}
}

type fakeItem struct {
	id       string
	data     []byte
	modified time.Time
}

type fakeSession struct {
	folder, name string
	got          []byte
	total        int
}

// fakeReply is a failure the next Graph request gets.
type fakeReply struct {
	status     int
	code       string
	retryAfter string
}

func newFakeGraph(t *testing.T) *fakeGraph {
	g := &fakeGraph{email: "person@outlook.example", secret: "secret", total: 5 << 30,
		files: map[string]*fakeItem{}, dirs: map[string]bool{}, refresh: map[string]bool{"rt-0": true},
		access: map[string]bool{}, lifetime: 3600, sessions: map[string]*fakeSession{}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGraph) settings() map[string]string {
	return map[string]string{"client_id": "cid", "client_secret": "secret", "refresh_token": "rt-0",
		"api_base": g.srv.URL, "token_url": g.srv.URL + "/token"}
}

func (g *fakeGraph) used() int64 {
	n := g.bin
	for _, f := range g.files {
		n += int64(len(f.data))
	}
	return n
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func graphFail(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": "fake " + code}})
}

func (g *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	stalled := g.stalled
	g.mu.Unlock()
	if stalled != nil {
		if strings.HasPrefix(r.URL.Path, "/download/") {
			w.Header().Set("Content-Length", "1000")
			w.WriteHeader(http.StatusOK)
			w.Write(make([]byte, 100))
			w.(http.Flusher).Flush()
		} else {
			io.Copy(io.Discard, r.Body)
		}
		select {
		case <-r.Context().Done():
		case <-stalled:
		}
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	switch p := r.URL.Path; {
	case p == "/token":
		g.token(w, r)
	case strings.HasPrefix(p, "/download/"):
		g.download(w, r, strings.TrimPrefix(p, "/download/"))
	case strings.HasPrefix(p, "/upload/"):
		g.piece(w, r, strings.TrimPrefix(p, "/upload/"))
	case strings.HasPrefix(p, "/v1.0/"):
		g.requests = append(g.requests, r.Method+" "+strings.TrimPrefix(p, "/v1.0"))
		if !g.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")] {
			graphFail(w, http.StatusUnauthorized, "InvalidAuthenticationToken")
			return
		}
		if len(g.next) > 0 {
			f := g.next[0]
			g.next = g.next[1:]
			if f.retryAfter != "" {
				w.Header().Set("Retry-After", f.retryAfter)
			}
			graphFail(w, f.status, f.code)
			return
		}
		g.graph(w, r, strings.TrimPrefix(p, "/v1.0"))
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGraph) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	if r.Form.Get("client_secret") != g.secret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client",
			"error_description": "AADSTS7000222: The provided client secret keys for app 'cid' are expired."})
		return
	}
	switch {
	case r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "good-code":
	case r.Form.Get("grant_type") == "refresh_token" && g.refresh[r.Form.Get("refresh_token")] && !g.revoked:
		if g.retireOld {
			delete(g.refresh, r.Form.Get("refresh_token"))
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "AADSTS70000: refused"})
		return
	}
	g.issued++
	at, rt := fmt.Sprintf("at-%d", g.issued), fmt.Sprintf("rt-%d", g.issued)
	g.access[at], g.refresh[rt] = true, true
	writeJSON(w, http.StatusOK, map[string]any{"access_token": at, "token_type": "Bearer", "expires_in": g.lifetime,
		"refresh_token": rt, "scope": strings.Join(Scopes, " ")})
}

func (g *fakeGraph) itemJSON(name string, f *fakeItem) map[string]any {
	return map[string]any{"id": f.id, "name": name, "size": len(f.data), "lastModifiedDateTime": f.modified.Format(time.RFC3339Nano)}
}

func (g *fakeGraph) graph(w http.ResponseWriter, r *http.Request, p string) {
	const app = "/me/drive/special/approot"
	switch {
	case p == "/me" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"userPrincipalName": g.email, "mail": nil})
	case p == "/me/drive" && r.Method == http.MethodGet:
		used := g.used()
		writeJSON(w, 200, map[string]any{"quota": map[string]any{"total": g.total, "used": used,
			"remaining": g.total - used, "deleted": g.bin, "state": "normal"}})
	case p == app && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"id": "approot", "name": "TritonDrive", "folder": map[string]any{}})
	case p == app+"/children" && r.Method == http.MethodPost:
		var in map[string]any
		json.NewDecoder(r.Body).Decode(&in)
		name, _ := in["name"].(string)
		if g.dirs[name] {
			graphFail(w, http.StatusConflict, "nameAlreadyExists")
			return
		}
		g.dirs[name] = true
		writeJSON(w, 201, map[string]any{"id": "dir-" + name, "name": name, "folder": map[string]any{}})
	case strings.HasPrefix(p, app+":/"):
		rest := strings.TrimPrefix(p, app+":/")
		i := strings.LastIndex(rest, ":")
		if i < 0 {
			graphFail(w, 400, "invalidRequest")
			return
		}
		g.byPath(w, r, rest[:i], rest[i+1:])
	case strings.HasPrefix(p, "/me/drive/items/"):
		rest := strings.TrimPrefix(p, "/me/drive/items/")
		id, action, _ := strings.Cut(rest, "/")
		key := ""
		for k, f := range g.files {
			if f.id == id {
				key = k
			}
		}
		switch {
		case key == "":
			graphFail(w, 404, "itemNotFound")
		case action == "permanentDelete" && r.Method == http.MethodPost:
			if g.noPermanent {
				graphFail(w, 400, "invalidRequest")
				return
			}
			delete(g.files, key)
			w.WriteHeader(204)
		case action == "" && r.Method == http.MethodDelete:
			g.bin += int64(len(g.files[key].data))
			delete(g.files, key)
			w.WriteHeader(204)
		default:
			graphFail(w, 400, "invalidRequest")
		}
	default:
		graphFail(w, 404, "itemNotFound")
	}
}

// byPath serves an address by path: "folder/name" or "folder", then
// "/content", "/createUploadSession", "/children" or nothing.
func (g *fakeGraph) byPath(w http.ResponseWriter, r *http.Request, path, suffix string) {
	folder, name, isFile := strings.Cut(path, "/")
	switch {
	case !isFile && suffix == "/children" && r.Method == http.MethodGet:
		if !g.dirs[folder] {
			graphFail(w, 404, "itemNotFound")
			return
		}
		var names []string
		for k := range g.files {
			if f, n, _ := strings.Cut(k, "/"); f == folder {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		top, _ := strconv.Atoi(r.URL.Query().Get("$top"))
		if top <= 0 {
			top = 200
		}
		skip, _ := strconv.Atoi(r.URL.Query().Get("$skiptoken"))
		var value []map[string]any
		for _, n := range names[min(skip, len(names)):min(skip+top, len(names))] {
			value = append(value, g.itemJSON(n, g.files[folder+"/"+n]))
		}
		out := map[string]any{"value": value}
		if skip+top < len(names) {
			q := r.URL.Query()
			q.Set("$skiptoken", strconv.Itoa(skip+top))
			out["@odata.nextLink"] = g.srv.URL + r.URL.Path + "?" + q.Encode()
		}
		writeJSON(w, 200, out)
	case !isFile:
		graphFail(w, 400, "invalidRequest")
	case suffix == "" && r.Method == http.MethodGet:
		f := g.files[path]
		if f == nil {
			graphFail(w, 404, "itemNotFound")
			return
		}
		writeJSON(w, 200, g.itemJSON(name, f))
	case suffix == "/content" && r.Method == http.MethodGet:
		f := g.files[path]
		if f == nil {
			graphFail(w, 404, "itemNotFound")
			return
		}
		w.Header().Set("Location", g.srv.URL+"/download/"+f.id+"?sig=x")
		w.WriteHeader(http.StatusFound)
	case suffix == "/content" && r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		if len(data) > 4<<20 {
			graphFail(w, http.StatusRequestEntityTooLarge, "invalidRequest")
			return
		}
		g.store(w, folder, name, data)
	case suffix == "/createUploadSession" && r.Method == http.MethodPost:
		if !g.dirs[folder] && !g.autoFolders {
			graphFail(w, 404, "itemNotFound")
			return
		}
		g.ids++
		sid := fmt.Sprintf("s%d", g.ids)
		g.sessions[sid] = &fakeSession{folder: folder, name: name, total: -1}
		writeJSON(w, 200, map[string]any{"uploadUrl": g.srv.URL + "/upload/" + sid,
			"expirationDateTime": time.Now().Add(time.Hour).Format(time.RFC3339)})
	default:
		graphFail(w, 400, "invalidRequest")
	}
}

// store keeps a file, as an upload ends.
func (g *fakeGraph) store(w http.ResponseWriter, folder, name string, data []byte) {
	if !g.dirs[folder] {
		if !g.autoFolders {
			graphFail(w, 404, "itemNotFound")
			return
		}
		g.dirs[folder] = true
	}
	key := folder + "/" + name
	old := 0
	if f := g.files[key]; f != nil {
		old = len(f.data)
	}
	if g.used()-int64(old)+int64(len(data)) > g.total {
		graphFail(w, http.StatusInsufficientStorage, "quotaLimitReached")
		return
	}
	g.ids++
	f := &fakeItem{id: fmt.Sprintf("item-%d", g.ids), data: append([]byte(nil), data...), modified: time.Now()}
	g.files[key] = f
	writeJSON(w, 201, g.itemJSON(name, f))
}

func (g *fakeGraph) download(w http.ResponseWriter, r *http.Request, id string) {
	if r.Header.Get("Authorization") != "" {
		http.Error(w, "the download address takes no sign-in", http.StatusUnauthorized)
		return
	}
	var f *fakeItem
	for _, it := range g.files {
		if it.id == id {
			f = it
		}
	}
	if f == nil {
		http.NotFound(w, r)
		return
	}
	rg := r.Header.Get("Range")
	if rg == "" {
		w.Write(f.data)
		return
	}
	a, b, _ := strings.Cut(strings.TrimPrefix(rg, "bytes="), "-")
	start, _ := strconv.Atoi(a)
	end := len(f.data) - 1
	if b != "" {
		end, _ = strconv.Atoi(b)
	}
	if start >= len(f.data) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	end = min(end, len(f.data)-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(f.data)))
	w.WriteHeader(http.StatusPartialContent)
	w.Write(f.data[start : end+1])
}

func (g *fakeGraph) piece(w http.ResponseWriter, r *http.Request, sid string) {
	if r.Header.Get("Authorization") != "" {
		graphFail(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	s := g.sessions[sid]
	if s == nil {
		graphFail(w, 404, "itemNotFound")
		return
	}
	if r.Method == http.MethodDelete {
		delete(g.sessions, sid)
		w.WriteHeader(204)
		return
	}
	data, _ := io.ReadAll(r.Body)
	var start, end, total int
	if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &start, &end, &total); err != nil ||
		start != len(s.got) || end-start+1 != len(data) || (s.total >= 0 && total != s.total) {
		graphFail(w, http.StatusRequestedRangeNotSatisfiable, "invalidRange")
		return
	}
	if end != total-1 && len(data)%(320<<10) != 0 || len(data) >= 60<<20 {
		graphFail(w, 400, "invalidRequest")
		return
	}
	s.total = total
	s.got = append(s.got, data...)
	if len(s.got) < total {
		writeJSON(w, http.StatusAccepted, map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(s.got))}})
		return
	}
	delete(g.sessions, sid)
	g.store(w, s.folder, s.name, s.got)
}
