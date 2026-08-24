package cloudsim

import (
	crand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// driveStore is a Drive account's appDataFolder, the only space TritonDrive
// asks for: each file's content in dir/<id>, its metadata in dir/<id>.json,
// and the content it had before its last update in dir/<id>.prev.
type driveStore struct {
	dir string

	mu    sync.Mutex
	files map[string]*driveFile
}

type driveFile struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Created  time.Time `json:"created"`
	Modified time.Time `json:"modified"`
}

func openDrive(dir string) (*driveStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	d := &driveStore{dir: dir, files: map[string]*driveFile{}}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".tmp") {
			os.Remove(filepath.Join(dir, e.Name())) // an upload a restart cut short
			continue
		}
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		var f driveFile
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || json.Unmarshal(b, &f) != nil || f.ID != id {
			continue
		}
		if info, err := os.Stat(d.data(id)); err == nil {
			f.Size = info.Size()
			d.files[id] = &f
		}
	}
	return d, nil
}

func (d *driveStore) data(id string) string { return filepath.Join(d.dir, id) }

func (d *driveStore) objects() ([]object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]object, 0, len(d.files))
	for _, f := range d.files {
		out = append(out, object{Key: f.Name, Size: f.Size, Mod: f.Modified, file: d.data(f.ID)})
	}
	return out, nil
}

func (d *driveStore) remove(o object) error {
	id := filepath.Base(o.file)
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.files, id)
	for _, p := range []string{o.file, o.file + ".json", o.file + ".prev"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// changed takes an object's size from its file. Its time stays: the damage
// is silent.
func (d *driveStore) changed(o object) error {
	info, err := os.Stat(o.file)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.files[filepath.Base(o.file)]; f != nil {
		f.Size = info.Size()
		return d.save(f)
	}
	return nil
}

func (d *driveStore) previous(o object) (string, bool) {
	_, err := os.Stat(o.file + ".prev")
	return o.file + ".prev", err == nil
}

func (d *driveStore) usage() (int64, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64
	for _, f := range d.files {
		n += f.Size
	}
	return n, len(d.files)
}

// save writes a file's metadata. d.mu is held.
func (d *driveStore) save(f *driveFile) error {
	b, _ := json.Marshal(f)
	tmp := d.data(f.ID) + ".json.tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, d.data(f.ID)+".json")
}

func (d *driveStore) list() []driveFile {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]driveFile, 0, len(d.files))
	for _, f := range d.files {
		out = append(out, *f)
	}
	return out
}

func (d *driveStore) get(id string) (driveFile, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[id]
	if !ok {
		return driveFile{}, false
	}
	return *f, true
}

// receive writes an upload's content to a temporary file.
func (d *driveStore) receive(r io.Reader) (string, int64, error) {
	f, err := os.CreateTemp(d.dir, "upload-*.tmp")
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", 0, err
	}
	return f.Name(), n, nil
}

var errNoFile = errors.New("no such file")

// commit makes tmp a file's content: a new file named name when id is "",
// else file id's next version, renamed if name is given.
func (d *driveStore) commit(tmp string, size int64, id, name string) (driveFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now().UTC()
	f := d.files[id]
	switch {
	case id == "":
		f = &driveFile{ID: newFileID(), Name: name, Created: now}
		if f.Name == "" {
			f.Name = "Untitled"
		}
	case f == nil:
		os.Remove(tmp)
		return driveFile{}, errNoFile
	default:
		if err := os.Rename(d.data(id), d.data(id)+".prev"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			os.Remove(tmp)
			return driveFile{}, err
		}
		if name != "" {
			f.Name = name
		}
	}
	if err := os.Rename(tmp, d.data(f.ID)); err != nil {
		os.Remove(tmp)
		return driveFile{}, err
	}
	f.Size, f.Modified = size, now
	d.files[f.ID] = f
	return *f, d.save(f)
}

func (d *driveStore) rename(id, name string) (driveFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f := d.files[id]
	if f == nil {
		return driveFile{}, errNoFile
	}
	if name != "" {
		f.Name = name
	}
	f.Modified = time.Now().UTC()
	return *f, d.save(f)
}

func (d *driveStore) delete(id string) bool {
	f, ok := d.get(id)
	if ok {
		d.remove(object{file: d.data(f.ID)})
	}
	return ok
}

// newFileID is an id shaped like Drive's: 33 URL-safe characters.
func newFileID() string {
	b := make([]byte, 24)
	crand.Read(b)
	return "1" + base64.RawURLEncoding.EncodeToString(b)
}

// ---- The API ----------------------------------------------------------------

// driveFace is Drive's answers to the faults: JSON errors with Google's
// reasons. Throttling comes both ways Google throttles: 403
// userRateLimitExceeded and 429 rateLimitExceeded.
type driveFace struct{}

func driveError(w http.ResponseWriter, status int, reason, message string) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": status, "message": message,
		"errors": []any{map[string]any{"domain": "global", "reason": reason, "message": message}},
	}})
}

func (driveFace) serverError(w http.ResponseWriter) {
	driveError(w, http.StatusInternalServerError, "internalError", "Internal Error")
}

func (driveFace) throttled(w http.ResponseWriter, after time.Duration) {
	if after > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(after.Round(time.Second)/time.Second)))
	}
	if rand.IntN(2) == 0 {
		driveError(w, http.StatusForbidden, "userRateLimitExceeded", "User rate limit exceeded.")
		return
	}
	driveError(w, http.StatusTooManyRequests, "rateLimitExceeded", "Rate limit exceeded.")
}

func (driveFace) unavailable(w http.ResponseWriter) {
	driveError(w, http.StatusServiceUnavailable, "backendError", "Service Unavailable")
}

func (driveFace) revoked(w http.ResponseWriter) {
	driveError(w, http.StatusUnauthorized, "authError", "Invalid Credentials")
}

func (driveFace) full(w http.ResponseWriter) {
	driveError(w, http.StatusForbidden, "storageQuotaExceeded", "The user's Drive storage quota has been exceeded.")
}

// capped is the 750 GB a day: a 403 rate limit, with no Retry-After.
func (driveFace) capped(w http.ResponseWriter) {
	driveError(w, http.StatusForbidden, "userRateLimitExceeded", "User rate limit exceeded.")
}

// driveWrite reports uploads, and leaves the quota to the Drive API, which
// knows an upload's content apart from its metadata, and what an update
// replaces.
func driveWrite(r *http.Request) (bool, int64) { return strings.HasPrefix(r.URL.Path, "/upload/"), -1 }

// fits reports whether n bytes, as file id's content or a new file's, keep
// the account within its quota; else it answers that the account is full.
func fits(w http.ResponseWriter, a *account, ds *driveStore, id string, n int64) bool {
	c, _, _ := a.state()
	if c.Quota <= 0 {
		return true
	}
	used, _ := ds.usage()
	if f, ok := ds.get(id); ok {
		used -= f.Size
	}
	if used+n <= int64(c.Quota) {
		return true
	}
	a.fault("quota")
	driveFace{}.full(w)
	return false
}

func writeFile(w http.ResponseWriter, status int, f driveFile) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(fileJSON(f))
}

func fileJSON(f driveFile) map[string]any {
	return map[string]any{
		"kind": "drive#file", "id": f.ID, "name": f.Name, "mimeType": "application/octet-stream",
		"parents": []string{"appDataFolder"}, "size": strconv.FormatInt(f.Size, 10),
		"createdTime": f.Created.Format(time.RFC3339Nano), "modifiedTime": f.Modified.Format(time.RFC3339Nano),
	}
}

// api serves Drive v3 for the account the request's access token (or its
// upload session) belongs to: about, files in the appDataFolder, and
// uploads -- multipart, media and resumable.
func (g *google) api(w http.ResponseWriter, r *http.Request) {
	a := g.who(r)
	if a == nil || a.Kind != KindDrive {
		driveError(w, http.StatusUnauthorized, "authError", "Request had invalid authentication credentials.")
		return
	}
	ds := a.store.(*driveStore)
	p := r.URL.Path
	switch {
	case p == "/drive/v3/about" && r.Method == http.MethodGet:
		g.about(w, a)
	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		listFiles(w, r, ds)
	case strings.HasPrefix(p, "/drive/v3/files/"):
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("alt") == "media" {
				download(w, r, ds, id)
				return
			}
			if f, ok := ds.get(id); ok {
				writeFile(w, http.StatusOK, f)
				return
			}
			driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
		case http.MethodDelete:
			if !ds.delete(id) {
				driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPatch:
			var meta struct {
				Name string `json:"name"`
			}
			json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&meta)
			f, err := ds.rename(id, meta.Name)
			if err != nil {
				driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
				return
			}
			writeFile(w, http.StatusOK, f)
		default:
			driveError(w, http.StatusMethodNotAllowed, "badRequest", "Method not allowed.")
		}
	case p == "/upload/drive/v3/files" || strings.HasPrefix(p, "/upload/drive/v3/files/"):
		id := strings.TrimPrefix(strings.TrimPrefix(p, "/upload/drive/v3/files"), "/")
		if sid := r.URL.Query().Get("upload_id"); sid != "" && r.Method == http.MethodPut {
			g.resume(w, r, ds, sid)
			return
		}
		if (id == "") != (r.Method == http.MethodPost) || r.Method != http.MethodPost && r.Method != http.MethodPatch {
			driveError(w, http.StatusBadRequest, "badRequest", "Create with POST, update with PATCH.")
			return
		}
		g.upload(w, r, ds, id)
	default:
		driveError(w, http.StatusNotFound, "notFound", "Not Found")
	}
}

func (g *google) about(w http.ResponseWriter, a *account) {
	c, _, _ := a.state()
	used, _ := a.store.usage()
	quota := map[string]string{"usage": strconv.FormatInt(used, 10), "usageInDrive": strconv.FormatInt(used, 10), "usageInDriveTrash": "0"}
	if c.Quota > 0 {
		quota["limit"] = strconv.FormatInt(int64(c.Quota), 10)
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	json.NewEncoder(w).Encode(map[string]any{
		"kind":         "drive#about",
		"user":         map[string]any{"kind": "drive#user", "displayName": a.Name, "emailAddress": a.Email, "me": true},
		"storageQuota": quota,
	})
}

var nameQuery = regexp.MustCompile(`name\s*=\s*'((?:[^'\\]|\\.)*)'`)

// listFiles answers files.list: the appDataFolder's files, by name if the
// query asks for one, newest first for orderBy=modifiedTime desc and by
// name otherwise, in pages.
func listFiles(w http.ResponseWriter, r *http.Request, ds *driveStore) {
	q := r.URL.Query()
	var files []driveFile
	if strings.Contains(q.Get("spaces"), "appDataFolder") || strings.Contains(q.Get("q"), "'appDataFolder' in parents") {
		files = ds.list()
	}
	if m := nameQuery.FindStringSubmatch(q.Get("q")); m != nil {
		name := strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(m[1])
		kept := files[:0]
		for _, f := range files {
			if f.Name == name {
				kept = append(kept, f)
			}
		}
		files = kept
	}
	size, err := strconv.Atoi(q.Get("pageSize"))
	if err != nil || size <= 0 {
		size = 100
	}
	size = min(size, 1000)
	var page []driveFile
	next := ""
	if strings.HasPrefix(q.Get("orderBy"), "modifiedTime desc") {
		sort.Slice(files, func(i, j int) bool {
			if files[i].Modified.Equal(files[j].Modified) {
				return files[i].ID > files[j].ID
			}
			return files[i].Modified.After(files[j].Modified)
		})
		start, _ := strconv.Atoi(q.Get("pageToken"))
		start = min(max(start, 0), len(files))
		end := min(start+size, len(files))
		page = files[start:end]
		if end < len(files) {
			next = strconv.Itoa(end)
		}
	} else {
		// By name and id, each page after the last one's: files made or
		// removed meanwhile do not shift the pages.
		sort.Slice(files, func(i, j int) bool {
			if files[i].Name == files[j].Name {
				return files[i].ID < files[j].ID
			}
			return files[i].Name < files[j].Name
		})
		start := 0
		if tok, err := base64.RawURLEncoding.DecodeString(q.Get("pageToken")); err == nil && len(tok) > 0 {
			name, id, _ := strings.Cut(string(tok), "\x00")
			start = sort.Search(len(files), func(i int) bool {
				return files[i].Name > name || files[i].Name == name && files[i].ID > id
			})
		}
		end := min(start+size, len(files))
		page = files[start:end]
		if end < len(files) {
			last := page[len(page)-1]
			next = base64.RawURLEncoding.EncodeToString([]byte(last.Name + "\x00" + last.ID))
		}
	}
	out := make([]any, 0, len(page))
	for _, f := range page {
		out = append(out, fileJSON(f))
	}
	res := map[string]any{"kind": "drive#fileList", "incompleteSearch": false, "files": out}
	if next != "" {
		res["nextPageToken"] = next
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	json.NewEncoder(w).Encode(res)
}

// download answers alt=media, with ranges.
func download(w http.ResponseWriter, r *http.Request, ds *driveStore, id string) {
	if _, ok := ds.get(id); !ok {
		driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
		return
	}
	f, err := os.Open(ds.data(id))
	if err != nil {
		driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

type fileMeta struct {
	Name    string   `json:"name"`
	Parents []string `json:"parents"`
}

// check refuses a new file outside the appDataFolder: the app's scope
// reaches nothing else.
func (m fileMeta) check(w http.ResponseWriter, create bool) bool {
	if create && (len(m.Parents) != 1 || m.Parents[0] != "appDataFolder") {
		driveError(w, http.StatusForbidden, "insufficientPermissions", "The app's scope covers only the appDataFolder.")
		return false
	}
	return true
}

func (g *google) upload(w http.ResponseWriter, r *http.Request, ds *driveStore, id string) {
	create := id == ""
	switch r.URL.Query().Get("uploadType") {
	case "multipart", "":
		ct, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || ct != "multipart/related" {
			driveError(w, http.StatusBadRequest, "badContent", "A multipart upload is multipart/related.")
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		part, err := mr.NextPart()
		var meta fileMeta
		if err == nil {
			err = json.NewDecoder(io.LimitReader(part, 1<<20)).Decode(&meta)
		}
		if err != nil {
			driveError(w, http.StatusBadRequest, "badContent", "The metadata part is missing or unreadable.")
			return
		}
		if !meta.check(w, create) {
			return
		}
		part, err = mr.NextPart()
		if err != nil {
			driveError(w, http.StatusBadRequest, "badContent", "The media part is missing.")
			return
		}
		g.store(w, r, ds, part, id, meta.Name)
	case "media":
		if create {
			driveError(w, http.StatusForbidden, "insufficientPermissions", "The app's scope covers only the appDataFolder.")
			return
		}
		g.store(w, r, ds, r.Body, id, "")
	case "resumable":
		var meta fileMeta
		if r.ContentLength != 0 {
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&meta); err != nil && !errors.Is(err, io.EOF) {
				driveError(w, http.StatusBadRequest, "parseError", "The metadata is unreadable.")
				return
			}
		}
		if !meta.check(w, create) {
			return
		}
		if !create {
			if _, ok := ds.get(id); !ok {
				driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
				return
			}
		}
		total := int64(-1)
		if n, err := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64); err == nil {
			total = n
			if !fits(w, g.who(r), ds, id, n) {
				return
			}
		}
		sid := g.startSession(g.who(r), id, meta.Name, total)
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		w.Header().Set("Location", fmt.Sprintf("%s://%s%s?uploadType=resumable&upload_id=%s", scheme, r.Host, r.URL.Path, sid))
		w.WriteHeader(http.StatusOK)
	default:
		driveError(w, http.StatusBadRequest, "invalidParameter", "Unknown uploadType.")
	}
}

// store receives content and commits it as a new file, or file id's update.
func (g *google) store(w http.ResponseWriter, r *http.Request, ds *driveStore, body io.Reader, id, name string) {
	tmp, n, err := ds.receive(body)
	if err != nil {
		if r.Context().Err() == nil {
			driveError(w, http.StatusBadRequest, "badContent", "The upload was cut short.")
		}
		return
	}
	if !fits(w, g.who(r), ds, id, n) {
		os.Remove(tmp)
		return
	}
	f, err := ds.commit(tmp, n, id, name)
	switch {
	case errors.Is(err, errNoFile):
		driveError(w, http.StatusNotFound, "notFound", "File not found: "+id+".")
	case err != nil:
		driveError(w, http.StatusInternalServerError, "internalError", err.Error())
	default:
		writeFile(w, http.StatusOK, f)
	}
}

// session is a resumable upload: what it makes, and what it has received.
type session struct {
	a        *account
	id, name string // id for an update; name for a new file or a rename
	total    int64  // -1 until known
	started  time.Time

	mu       sync.Mutex
	tmp      string
	received int64
	done     *driveFile
}

var contentRange = regexp.MustCompile(`^bytes (?:(\d+)-(\d+)|\*)/(\d+|\*)$`)

// resume takes an upload session's content: all at once, or in chunks
// with Content-Range, each answered 308 with what has arrived until the
// last.
func (g *google) resume(w http.ResponseWriter, r *http.Request, ds *driveStore, sid string) {
	s := g.session(sid)
	if s == nil {
		driveError(w, http.StatusNotFound, "notFound", "No such upload session.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		writeFile(w, http.StatusOK, *s.done)
		return
	}
	start, total := s.received, s.total
	if cr := r.Header.Get("Content-Range"); cr != "" {
		m := contentRange.FindStringSubmatch(cr)
		if m == nil {
			driveError(w, http.StatusBadRequest, "badContent", "Unreadable Content-Range.")
			return
		}
		if m[3] != "*" {
			total, _ = strconv.ParseInt(m[3], 10, 64)
		}
		if m[1] == "" { // a status query, or the end of an upload of known length
			if total >= 0 && s.received == total {
				g.finish(w, ds, s, sid)
				return
			}
			resumeIncomplete(w, s.received)
			return
		}
		start, _ = strconv.ParseInt(m[1], 10, 64)
		if start != s.received {
			driveError(w, http.StatusBadRequest, "badContent", fmt.Sprintf("Expected the content from byte %d.", s.received))
			return
		}
	} else {
		start, total = 0, -2 // the whole content, whatever its length
		if s.tmp != "" {
			os.Remove(s.tmp)
			s.tmp, s.received = "", 0
		}
	}
	if s.tmp == "" {
		f, err := os.CreateTemp(ds.dir, "session-*.tmp")
		if err != nil {
			driveError(w, http.StatusInternalServerError, "internalError", err.Error())
			return
		}
		f.Close()
		s.tmp = f.Name()
	}
	f, err := os.OpenFile(s.tmp, os.O_WRONLY, 0)
	if err != nil {
		driveError(w, http.StatusInternalServerError, "internalError", err.Error())
		return
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		f.Close()
		driveError(w, http.StatusInternalServerError, "internalError", err.Error())
		return
	}
	copied, err := io.Copy(f, r.Body)
	f.Close()
	if err != nil {
		os.Truncate(s.tmp, s.received) // the chunk is lost; the session stays
		if r.Context().Err() == nil {
			driveError(w, http.StatusBadRequest, "badContent", "The upload was cut short.")
		}
		return
	}
	s.received = start + copied
	if total == -2 || total >= 0 && s.received >= total {
		g.finish(w, ds, s, sid)
		return
	}
	s.total = total
	resumeIncomplete(w, s.received)
}

func resumeIncomplete(w http.ResponseWriter, received int64) {
	if received > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", received-1))
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusPermanentRedirect)
}

// finish commits a session's content. s.mu is held.
func (g *google) finish(w http.ResponseWriter, ds *driveStore, s *session, sid string) {
	if s.tmp == "" {
		f, err := os.CreateTemp(ds.dir, "session-*.tmp")
		if err != nil {
			driveError(w, http.StatusInternalServerError, "internalError", err.Error())
			return
		}
		f.Close()
		s.tmp = f.Name()
	}
	if !fits(w, s.a, ds, s.id, s.received) {
		os.Remove(s.tmp)
		s.tmp = ""
		g.endSession(sid)
		return
	}
	f, err := ds.commit(s.tmp, s.received, s.id, s.name)
	s.tmp = ""
	switch {
	case errors.Is(err, errNoFile):
		g.endSession(sid)
		driveError(w, http.StatusNotFound, "notFound", "File not found: "+s.id+".")
	case err != nil:
		g.endSession(sid)
		driveError(w, http.StatusInternalServerError, "internalError", err.Error())
	default:
		s.done = &f
		writeFile(w, http.StatusOK, f)
	}
}
