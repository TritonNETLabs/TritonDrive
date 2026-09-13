package gdrive

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDrive implements the subset of the Drive v3 API and Google's token
// endpoint that the driver uses, in memory, with fault injection.
type fakeDrive struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	files    map[string]*fakeFile
	nextID   int
	sessions map[string]*session
	limit    int64 // storage limit; 0 = unlimited
	foreign  int64 // other usage in the account
	faults   []fault
	calls    map[string]int
	// stalled, while set, makes every request -- the token endpoint's too --
	// take its body and send nothing back, or send part of a download, until
	// the client goes or stalled is closed.
	stalled chan struct{}
}

type fakeFile struct {
	id, name string
	data     []byte
	modified time.Time
}

type session struct {
	update string // file id for an update, "" for a create
	name   string
}

type fault struct {
	status     int
	reason     string
	retryAfter string
}

func newFakeDrive(t *testing.T) *fakeDrive {
	d := &fakeDrive{t: t, files: map[string]*fakeFile{}, sessions: map[string]*session{}, calls: map[string]int{}}
	d.srv = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *fakeDrive) settings() map[string]string {
	return map[string]string{"client_id": "cid", "client_secret": "secret", "refresh_token": "rt",
		"api_base": d.srv.URL, "token_url": d.srv.URL + "/token"}
}

func (d *fakeDrive) fail(n int, f fault) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := 0; i < n; i++ {
		d.faults = append(d.faults, f)
	}
}

func (d *fakeDrive) count(kind string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[kind]
}

func driveErr(w http.ResponseWriter, status int, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	fmt.Fprintf(w, `{"error":{"code":%d,"message":"fake %s","errors":[{"reason":"%s"}]}}`, status, reason, reason)
}

var nameQuery = regexp.MustCompile(`name = '((?:[^'\\]|\\.)*)'`)

func (d *fakeDrive) serve(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	stalled := d.stalled
	d.mu.Unlock()
	if stalled != nil {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/") {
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
	if r.URL.Path == "/token" {
		d.token(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer access-token" {
		driveErr(w, 401, "authError")
		return
	}
	d.mu.Lock()
	if len(d.faults) > 0 {
		f := d.faults[0]
		d.faults = d.faults[1:]
		d.mu.Unlock()
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		driveErr(w, f.status, f.reason)
		return
	}
	d.mu.Unlock()

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/about":
		d.about(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/drive/v3/files":
		d.list(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		d.download(w, r, strings.TrimPrefix(r.URL.Path, "/drive/v3/files/"))
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/drive/v3/files/"):
		d.delete(w, strings.TrimPrefix(r.URL.Path, "/drive/v3/files/"))
	case r.Method == http.MethodPost && r.URL.Path == "/upload/drive/v3/files":
		d.upload(w, r, "")
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/upload/drive/v3/files/"):
		d.upload(w, r, strings.TrimPrefix(r.URL.Path, "/upload/drive/v3/files/"))
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/session/"):
		d.finishSession(w, r, strings.TrimPrefix(r.URL.Path, "/upload/session/"))
	default:
		driveErr(w, 400, "badRequest")
	}
}

func (d *fakeDrive) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	ok := (r.Form.Get("grant_type") == "refresh_token" && r.Form.Get("refresh_token") == "rt") ||
		(r.Form.Get("grant_type") == "authorization_code" && r.Form.Get("code") == "good-code")
	if !ok || r.Form.Get("client_id") != "cid" {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"invalid_grant"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	refresh := ""
	if r.Form.Get("grant_type") == "authorization_code" {
		refresh = `,"refresh_token":"rt"`
	}
	fmt.Fprintf(w, `{"access_token":"access-token","token_type":"Bearer","expires_in":3600%s}`, refresh)
}

func (d *fakeDrive) used() int64 {
	n := d.foreign
	for _, f := range d.files {
		n += int64(len(f.data))
	}
	return n
}

func (d *fakeDrive) about(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(r.URL.Query().Get("fields"), "user") {
		fmt.Fprint(w, `{"user":{"emailAddress":"person@example.com"}}`)
		return
	}
	limit := ""
	if d.limit > 0 {
		limit = fmt.Sprintf(`"limit":"%d",`, d.limit)
	}
	fmt.Fprintf(w, `{"storageQuota":{%s"usage":"%d"}}`, limit, d.used())
}

func (f *fakeFile) json() map[string]any {
	return map[string]any{"id": f.id, "name": f.name, "size": strconv.Itoa(len(f.data)), "modifiedTime": f.modified.Format(time.RFC3339Nano)}
}

func (d *fakeDrive) list(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls["list"]++
	q := r.URL.Query()
	var name *string
	if m := nameQuery.FindStringSubmatch(q.Get("q")); m != nil {
		n := strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(m[1])
		name = &n
	}
	var out []*fakeFile
	for _, f := range d.files {
		if name == nil || f.name == *name {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].modified.Equal(out[j].modified) {
			return out[i].id > out[j].id
		}
		return out[i].modified.After(out[j].modified)
	})
	size, _ := strconv.Atoi(q.Get("pageSize"))
	start, _ := strconv.Atoi(q.Get("pageToken"))
	end := min(len(out), start+size)
	res := map[string]any{"files": []any{}}
	files := []any{}
	for _, f := range out[start:end] {
		files = append(files, f.json())
	}
	res["files"] = files
	if end < len(out) {
		res["nextPageToken"] = strconv.Itoa(end)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(res)
}

var rangeRe = regexp.MustCompile(`^bytes=(\d+)-(\d*)$`)

func (d *fakeDrive) download(w http.ResponseWriter, r *http.Request, id string) {
	d.mu.Lock()
	f, ok := d.files[id]
	var data []byte
	if ok {
		data = append([]byte(nil), f.data...)
	}
	d.calls["download"]++
	d.mu.Unlock()
	if !ok || r.URL.Query().Get("alt") != "media" {
		driveErr(w, 404, "notFound")
		return
	}
	rg := r.Header.Get("Range")
	if rg == "" {
		w.Write(data)
		return
	}
	m := rangeRe.FindStringSubmatch(rg)
	start, _ := strconv.Atoi(m[1])
	end := len(data) - 1
	if m[2] != "" {
		end, _ = strconv.Atoi(m[2])
		end = min(end, len(data)-1)
	}
	if start >= len(data) {
		driveErr(w, 416, "requestedRangeNotSatisfiable")
		return
	}
	w.WriteHeader(http.StatusPartialContent)
	w.Write(data[start : end+1])
}

func (d *fakeDrive) delete(w http.ResponseWriter, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[id]; !ok {
		driveErr(w, 404, "notFound")
		return
	}
	delete(d.files, id)
	w.WriteHeader(204)
}

func (d *fakeDrive) store(w http.ResponseWriter, updateID, name string, data []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	old := int64(0)
	if f, ok := d.files[updateID]; ok {
		old = int64(len(f.data))
	} else if updateID != "" {
		driveErr(w, 404, "notFound")
		return
	}
	if d.limit > 0 && d.used()-old+int64(len(data)) > d.limit {
		driveErr(w, 403, "storageQuotaExceeded")
		return
	}
	f := d.files[updateID]
	if f == nil {
		d.nextID++
		f = &fakeFile{id: fmt.Sprintf("f%04d", d.nextID), name: name}
		d.files[f.id] = f
	}
	f.data, f.modified = data, time.Now()
	d.calls["upload"]++
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"id":%q}`, f.id)
}

func (d *fakeDrive) upload(w http.ResponseWriter, r *http.Request, updateID string) {
	switch r.URL.Query().Get("uploadType") {
	case "multipart":
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		p, err := mr.NextPart()
		if err != nil {
			driveErr(w, 400, "badMultipart")
			return
		}
		var meta struct {
			Name    string   `json:"name"`
			Parents []string `json:"parents"`
		}
		json.NewDecoder(p).Decode(&meta)
		if len(meta.Parents) != 1 || meta.Parents[0] != "appDataFolder" {
			driveErr(w, 400, "notAppData")
			return
		}
		p, _ = mr.NextPart()
		data, _ := io.ReadAll(p)
		d.store(w, "", meta.Name, data)
	case "media":
		data, _ := io.ReadAll(r.Body)
		d.store(w, updateID, "", data)
	case "resumable":
		var meta struct {
			Name string `json:"name"`
		}
		json.NewDecoder(r.Body).Decode(&meta)
		d.mu.Lock()
		d.nextID++
		sid := fmt.Sprintf("s%d", d.nextID)
		d.sessions[sid] = &session{update: updateID, name: meta.Name}
		d.calls["resumable"]++
		d.mu.Unlock()
		w.Header().Set("Location", d.srv.URL+"/upload/session/"+sid)
		w.WriteHeader(200)
	default:
		driveErr(w, 400, "badUploadType")
	}
}

func (d *fakeDrive) finishSession(w http.ResponseWriter, r *http.Request, sid string) {
	d.mu.Lock()
	s, ok := d.sessions[sid]
	delete(d.sessions, sid)
	d.mu.Unlock()
	if !ok {
		driveErr(w, 404, "noSession")
		return
	}
	data, _ := io.ReadAll(r.Body)
	d.store(w, s.update, s.name, data)
}
