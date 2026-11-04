package cloudsim

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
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

// oneDriveStore is a OneDrive account's app folder, the only space
// TritonDrive asks for, and the account's recycle bin. Folders are only
// metadata; a file's content is in dir/<id>, its metadata in dir/<id>.json,
// and the content it had before it was last replaced in dir/<id>.prev. A
// file in the recycle bin keeps its content: the bin counts against the
// account's space, as OneDrive's does.
type oneDriveStore struct {
	dir string

	mu    sync.Mutex
	items map[string]*odItem // by id: folders, files, and files in the bin
	paths map[string]string  // a folder's or file's path to its id, outside the bin
}

// odItem is a folder or a file in the app folder: a folder's path is its
// name, a file's is "folder/name".
type odItem struct {
	ID       string    `json:"id"`
	Path     string    `json:"path"`
	Folder   bool      `json:"folder,omitempty"`
	Size     int64     `json:"size"`
	Created  time.Time `json:"created"`
	Modified time.Time `json:"modified"`
	// Binned is when it went to the recycle bin; zero outside it.
	Binned time.Time `json:"binned,omitzero"`
}

func (it *odItem) name() string { return it.Path[strings.LastIndex(it.Path, "/")+1:] }

func openOneDrive(dir string) (*oneDriveStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	d := &oneDriveStore{dir: dir, items: map[string]*odItem{}, paths: map[string]string{}}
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
		var it odItem
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || json.Unmarshal(b, &it) != nil || it.ID != id {
			continue
		}
		if !it.Folder {
			info, err := os.Stat(d.data(id))
			if err != nil {
				continue
			}
			it.Size = info.Size()
		}
		d.items[id] = &it
		if it.Binned.IsZero() {
			d.paths[it.Path] = id
		}
	}
	return d, nil
}

func (d *oneDriveStore) data(id string) string { return filepath.Join(d.dir, id) }

// odKey is the object a file's name holds: TritonDrive writes bytes other
// than a-z, 0-9, - and _ as ~xx. Data faults select objects by it.
func odKey(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] == '~' && i+2 < len(name) {
			if v, err := strconv.ParseUint(name[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

func (d *oneDriveStore) objects() ([]object, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]object, 0, len(d.items))
	for _, it := range d.items {
		if !it.Folder && it.Binned.IsZero() {
			out = append(out, object{Key: odKey(it.name()), Size: it.Size, Mod: it.Modified, file: d.data(it.ID)})
		}
	}
	return out, nil
}

// remove deletes a file for good, as a data fault: it does not go to the
// recycle bin.
func (d *oneDriveStore) remove(o object) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.purge(filepath.Base(o.file))
}

// purge deletes an item for good. d.mu is held.
func (d *oneDriveStore) purge(id string) error {
	it := d.items[id]
	if it == nil {
		return nil
	}
	delete(d.items, id)
	if d.paths[it.Path] == id {
		delete(d.paths, it.Path)
	}
	for _, p := range []string{d.data(id), d.data(id) + ".json", d.data(id) + ".prev"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// emptied ends a wipe: the folders and the recycle bin go too, as when the
// account's owner deletes the app's folder and empties the bin.
func (d *oneDriveStore) emptied() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id := range d.items {
		if err := d.purge(id); err != nil {
			return err
		}
	}
	return nil
}

// changed takes a file's size from its content. Its time stays: the damage
// is silent.
func (d *oneDriveStore) changed(o object) error {
	info, err := os.Stat(o.file)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if it := d.items[filepath.Base(o.file)]; it != nil {
		it.Size = info.Size()
		return d.save(it)
	}
	return nil
}

func (d *oneDriveStore) previous(o object) (string, bool) {
	_, err := os.Stat(o.file + ".prev")
	return o.file + ".prev", err == nil
}

// usage is what the app folder holds, outside the recycle bin.
func (d *oneDriveStore) usage() (int64, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64
	files := 0
	for _, it := range d.items {
		if !it.Folder && it.Binned.IsZero() {
			n += it.Size
			files++
		}
	}
	return n, files
}

// bin is what the recycle bin holds.
func (d *oneDriveStore) bin() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64
	for _, it := range d.items {
		if !it.Binned.IsZero() {
			n += it.Size
		}
	}
	return n
}

// save writes an item's metadata. d.mu is held.
func (d *oneDriveStore) save(it *odItem) error {
	b, _ := json.Marshal(it)
	tmp := d.data(it.ID) + ".json.tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, d.data(it.ID)+".json")
}

func (d *oneDriveStore) byPath(path string) (odItem, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if it := d.items[d.paths[path]]; it != nil {
		return *it, true
	}
	return odItem{}, false
}

// byID finds an item outside the recycle bin.
func (d *oneDriveStore) byID(id string) (odItem, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if it := d.items[id]; it != nil && it.Binned.IsZero() {
		return *it, true
	}
	return odItem{}, false
}

// mkdir makes a folder: false if one of the name is there already.
func (d *oneDriveStore) mkdir(name string) (odItem, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if it := d.items[d.paths[name]]; it != nil {
		return *it, false, nil
	}
	now := time.Now().UTC()
	it := &odItem{ID: newItemID(), Path: name, Folder: true, Created: now, Modified: now}
	d.items[it.ID], d.paths[name] = it, it.ID
	return *it, true, d.save(it)
}

// children are a folder's files, by name.
func (d *oneDriveStore) children(folder string) []odItem {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []odItem
	for _, it := range d.items {
		if !it.Folder && it.Binned.IsZero() && strings.HasPrefix(it.Path, folder+"/") {
			out = append(out, *it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// receive writes an upload's content to a temporary file.
func (d *oneDriveStore) receive(r io.Reader) (string, int64, error) {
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

var (
	errNoFolder = errors.New("no such folder")
	errFull     = errors.New("the account is full")
)

// commit makes tmp the content of the file at path: a new file, or the
// next version of the one there, which keeps its id. The folder must be
// there. total is the account's space: the file must fit in it with the
// rest, the recycle bin included.
func (d *oneDriveStore) commit(tmp string, size int64, path string, total int64) (odItem, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	folder, _, _ := strings.Cut(path, "/")
	if d.items[d.paths[folder]] == nil {
		os.Remove(tmp)
		return odItem{}, false, errNoFolder
	}
	var used int64
	for _, it := range d.items {
		used += it.Size
	}
	now := time.Now().UTC()
	it := d.items[d.paths[path]]
	if it != nil {
		used -= it.Size
	}
	if used+size > total {
		os.Remove(tmp)
		return odItem{}, false, errFull
	}
	created := it == nil
	if created {
		it = &odItem{ID: newItemID(), Path: path, Created: now}
	} else if err := os.Rename(d.data(it.ID), d.data(it.ID)+".prev"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.Remove(tmp)
		return odItem{}, false, err
	}
	if err := os.Rename(tmp, d.data(it.ID)); err != nil {
		os.Remove(tmp)
		return odItem{}, false, err
	}
	it.Size, it.Modified = size, now
	d.items[it.ID], d.paths[path] = it, it.ID
	return *it, created, d.save(it)
}

// toBin moves a file to the recycle bin: false if it is not there.
func (d *oneDriveStore) toBin(id string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.items[id]
	if it == nil || !it.Binned.IsZero() || it.Folder {
		return false, nil
	}
	it.Binned = time.Now().UTC()
	delete(d.paths, it.Path)
	return true, d.save(it)
}

// deleteForGood deletes a file outside the recycle bin for good: false if
// it is not there.
func (d *oneDriveStore) deleteForGood(id string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.items[id]
	if it == nil || !it.Binned.IsZero() || it.Folder {
		return false, nil
	}
	return true, d.purge(id)
}

// newItemID is an id shaped like a personal OneDrive's: the drive's id, !,
// a number.
func newItemID() string {
	return fmt.Sprintf("C0FFEE5EED5%05X!%d", rand.IntN(1<<20), rand.Int64N(1<<40))
}

// ---- Graph ------------------------------------------------------------------

// graphFace is Graph's answers to the faults: its JSON errors. Throttling
// comes both ways Graph throttles: 429, and 503 with a Retry-After.
type graphFace struct{}

func graphError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": code, "message": message,
		"innerError": map[string]any{"date": time.Now().UTC().Format(time.RFC3339), "request-id": random(8)},
	}})
}

func (graphFace) serverError(w http.ResponseWriter) {
	graphError(w, http.StatusInternalServerError, "generalException", "An unspecified error has occurred.")
}

func (graphFace) throttled(w http.ResponseWriter, after time.Duration) {
	secs := max(int(after.Round(time.Second)/time.Second), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	if rand.IntN(2) == 0 {
		graphError(w, http.StatusServiceUnavailable, "serviceNotAvailable", "The service is busy. Try again later.")
		return
	}
	graphError(w, http.StatusTooManyRequests, "activityLimitReached", "The app or user has been throttled.")
}

func (graphFace) unavailable(w http.ResponseWriter) {
	graphError(w, http.StatusServiceUnavailable, "serviceNotAvailable", "The service is not available.")
}

func (graphFace) revoked(w http.ResponseWriter) {
	graphError(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "Access token is empty or invalid.")
}

func (graphFace) full(w http.ResponseWriter) {
	graphError(w, http.StatusInsufficientStorage, "quotaLimitReached", "Insufficient Space Available")
}

// capped: OneDrive has no daily upload cap of its own; past one it
// throttles.
func (graphFace) capped(w http.ResponseWriter) { graphFace{}.throttled(w, 0) }

// graphWrite reports uploads, and leaves the space to the store, which
// knows what a replace frees and what the recycle bin holds.
func graphWrite(r *http.Request) (bool, int64) { return r.Method == http.MethodPut, -1 }

// oneDriveTotal is an account's space: its quota, or 1 TiB, a Microsoft 365
// subscriber's.
func oneDriveTotal(a *account) int64 {
	c, _, _ := a.state()
	if c.Quota > 0 {
		return int64(c.Quota)
	}
	return 1 << 40
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// itemJSON is an item as Graph shows it.
func itemJSON(it odItem) map[string]any {
	out := map[string]any{
		"id": it.ID, "name": it.name(), "size": it.Size,
		"createdDateTime": it.Created.Format(time.RFC3339Nano), "lastModifiedDateTime": it.Modified.Format(time.RFC3339Nano),
	}
	if it.Folder {
		out["folder"] = map[string]any{}
		out["parentReference"] = map[string]any{"path": "/drive/special/approot:"}
	} else {
		folder, _, _ := strings.Cut(it.Path, "/")
		out["file"] = map[string]any{"mimeType": "application/octet-stream"}
		out["parentReference"] = map[string]any{"path": "/drive/special/approot:/" + folder}
	}
	return out
}

// graph serves Graph v1.0 for the account a request's access token belongs
// to: the user, the drive and its quota, and the app folder's items by
// path and by id.
func (m *microsoft) graph(w http.ResponseWriter, r *http.Request) {
	a := m.who(r)
	if a == nil || a.Kind != KindOneDrive {
		graphError(w, http.StatusUnauthorized, "InvalidAuthenticationToken", "Access token is empty or invalid.")
		return
	}
	ds := a.store.(*oneDriveStore)
	const app = "/v1.0/me/drive/special/approot"
	p := r.URL.Path
	switch {
	case p == "/v1.0/me" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"id": derive(a.Name, "user")[:16], "displayName": a.Name,
			"userPrincipalName": a.Email, "mail": nil})
	case p == "/v1.0/me/drive" && r.Method == http.MethodGet:
		total := oneDriveTotal(a)
		live, _ := ds.usage()
		bin := ds.bin()
		used := live + bin
		state := "normal"
		switch {
		case used >= total:
			state = "exceeded"
		case used >= total*98/100:
			state = "critical"
		case used >= total*90/100:
			state = "nearing"
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": derive(a.Name, "drive")[:16], "driveType": "personal",
			"quota": map[string]any{"total": total, "used": used, "remaining": max(total-used, 0), "deleted": bin, "state": state}})
	case p == app && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"id": "C0FFEE!app", "name": "TritonDrive bench", "folder": map[string]any{}})
	case p == app+"/children" && r.Method == http.MethodPost:
		var in struct {
			Name     string          `json:"name"`
			Folder   json.RawMessage `json:"folder"`
			Conflict string          `json:"@microsoft.graph.conflictBehavior"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil || in.Name == "" || in.Folder == nil || strings.Contains(in.Name, "/") {
			graphError(w, http.StatusBadRequest, "invalidRequest", "Give a folder's name, and folder: {}.")
			return
		}
		it, made, err := ds.mkdir(in.Name)
		switch {
		case err != nil:
			graphError(w, http.StatusInternalServerError, "generalException", err.Error())
		case !made && in.Conflict == "fail":
			graphError(w, http.StatusConflict, "nameAlreadyExists", "An item with the same name already exists under the parent.")
		case !made:
			writeJSON(w, http.StatusOK, itemJSON(it))
		default:
			writeJSON(w, http.StatusCreated, itemJSON(it))
		}
	case strings.HasPrefix(p, app+":/"):
		rest := strings.TrimPrefix(p, app+":/")
		i := strings.LastIndex(rest, ":")
		if i < 0 {
			graphError(w, http.StatusBadRequest, "invalidRequest", "An address by path ends with a colon.")
			return
		}
		m.byPath(w, r, a, ds, rest[:i], rest[i+1:])
	case strings.HasPrefix(p, "/v1.0/me/drive/items/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(p, "/v1.0/me/drive/items/"), "/")
		m.byID(w, r, a, ds, id, action)
	default:
		graphError(w, http.StatusBadRequest, "invalidRequest", "Unsupported request: "+r.Method+" "+p)
	}
}

func (m *microsoft) byPath(w http.ResponseWriter, r *http.Request, a *account, ds *oneDriveStore, path, suffix string) {
	folder, _, isFile := strings.Cut(path, "/")
	switch {
	case !isFile && suffix == "/children" && r.Method == http.MethodGet:
		if _, ok := ds.byPath(folder); !ok {
			graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		listChildren(w, r, m.graphBase(), ds, folder)
	case suffix == "" && r.Method == http.MethodGet:
		it, ok := ds.byPath(path)
		if !ok {
			graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		writeJSON(w, http.StatusOK, itemJSON(it))
	case !isFile:
		graphError(w, http.StatusBadRequest, "invalidRequest", "Unsupported request on a folder.")
	case suffix == "/content" && r.Method == http.MethodGet:
		it, ok := ds.byPath(path)
		if !ok {
			graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		w.Header().Set("Location", m.downloadURL(a, it.ID))
		w.WriteHeader(http.StatusFound)
	case suffix == "/content" && r.Method == http.MethodPut:
		if r.ContentLength > 250e6 {
			graphError(w, http.StatusRequestEntityTooLarge, "invalidRequest", "Use an upload session for files over 250 MB.")
			return
		}
		tmp, n, err := ds.receive(io.LimitReader(r.Body, 250e6+1))
		if err != nil {
			if r.Context().Err() == nil {
				graphError(w, http.StatusBadRequest, "invalidRequest", "The upload was cut short.")
			}
			return
		}
		m.commit(w, a, ds, tmp, n, path)
	case suffix == "/createUploadSession" && r.Method == http.MethodPost:
		if _, ok := ds.byPath(folder); !ok {
			graphError(w, http.StatusNotFound, "itemNotFound", "The parent folder could not be found.")
			return
		}
		sid, expires := m.startUpload(a, path)
		writeJSON(w, http.StatusOK, map[string]any{"uploadUrl": m.uploadBase() + "/rup/" + sid,
			"expirationDateTime": expires.UTC().Format(time.RFC3339), "nextExpectedRanges": []string{"0-"}})
	default:
		graphError(w, http.StatusBadRequest, "invalidRequest", "Unsupported request: "+r.Method+" "+suffix)
	}
}

// commit makes an upload's content the file at path, as Graph answers it.
func (m *microsoft) commit(w http.ResponseWriter, a *account, ds *oneDriveStore, tmp string, n int64, path string) {
	it, created, err := ds.commit(tmp, n, path, oneDriveTotal(a))
	switch {
	case errors.Is(err, errNoFolder):
		graphError(w, http.StatusNotFound, "itemNotFound", "The parent folder could not be found.")
	case errors.Is(err, errFull):
		a.fault("quota")
		graphFace{}.full(w)
	case err != nil:
		graphError(w, http.StatusInternalServerError, "generalException", err.Error())
	case created:
		writeJSON(w, http.StatusCreated, itemJSON(it))
	default:
		writeJSON(w, http.StatusOK, itemJSON(it))
	}
}

// byID serves an item by id: read it, delete it to the recycle bin, or
// delete it for good -- unless the account takes only the first
// (RecycleOnly).
func (m *microsoft) byID(w http.ResponseWriter, r *http.Request, a *account, ds *oneDriveStore, id, action string) {
	var ok bool
	var err error
	switch {
	case action == "" && r.Method == http.MethodGet:
		it, found := ds.byID(id)
		if !found {
			graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
			return
		}
		writeJSON(w, http.StatusOK, itemJSON(it))
		return
	case action == "" && r.Method == http.MethodDelete:
		ok, err = ds.toBin(id)
	case action == "permanentDelete" && r.Method == http.MethodPost:
		if c, _, _ := a.state(); c.RecycleOnly {
			graphError(w, http.StatusBadRequest, "invalidRequest", "permanentDelete is not supported for this drive.")
			return
		}
		ok, err = ds.deleteForGood(id)
	default:
		graphError(w, http.StatusBadRequest, "invalidRequest", "Unsupported request: "+r.Method+" "+action)
		return
	}
	switch {
	case err != nil:
		graphError(w, http.StatusInternalServerError, "generalException", err.Error())
	case !ok:
		graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// listChildren answers a folder's children, by name, in pages of $top
// (200 at most, as Graph's are); a page's nextLink carries the last name,
// so files made or removed meanwhile do not shift the pages.
func listChildren(w http.ResponseWriter, r *http.Request, base string, ds *oneDriveStore, folder string) {
	q := r.URL.Query()
	top, err := strconv.Atoi(q.Get("$top"))
	if err != nil || top <= 0 {
		top = 200
	}
	top = min(top, 1000)
	all := ds.children(folder)
	start := 0
	if tok, err := base64.RawURLEncoding.DecodeString(q.Get("$skiptoken")); err == nil && len(tok) > 0 {
		start = sort.Search(len(all), func(i int) bool { return all[i].Path > string(tok) })
	}
	end := min(start+top, len(all))
	value := make([]any, 0, end-start)
	for _, it := range all[start:end] {
		value = append(value, itemJSON(it))
	}
	out := map[string]any{"value": value}
	if end < len(all) {
		next := r.URL.Query()
		next.Set("$skiptoken", base64.RawURLEncoding.EncodeToString([]byte(all[end-1].Path)))
		out["@odata.nextLink"] = base + r.URL.Path + "?" + next.Encode()
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- Downloads and upload sessions ---------------------------------------------

// The addresses Graph hands out carry their own authority: a request to
// one with Graph's sign-in is refused, as Microsoft's may be.
func refuseSignIn(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Authorization") == "" {
		return false
	}
	graphError(w, http.StatusUnauthorized, "unauthenticated", "This address takes no Authorization header.")
	return true
}

// download serves a file from a download address, with ranges.
func (m *microsoft) download(w http.ResponseWriter, r *http.Request) {
	if refuseSignIn(w, r) {
		return
	}
	a, id := m.downloading(strings.TrimPrefix(r.URL.Path, "/dl/"))
	if a == nil {
		graphError(w, http.StatusUnauthorized, "unauthenticated", "The download address has expired.")
		return
	}
	ds := a.store.(*oneDriveStore)
	if _, ok := ds.byID(id); !ok {
		graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
		return
	}
	f, err := os.Open(ds.data(id))
	if err != nil {
		graphError(w, http.StatusNotFound, "itemNotFound", "The resource could not be found.")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, f)
}

// upload is an upload session: where it puts the file, and what it has
// received.
type upload struct {
	a       *account
	path    string
	expires time.Time

	mu       sync.Mutex
	tmp      string
	received int64
	total    int64 // -1 until the first piece
}

const (
	uploadPiece = 320 << 10 // pieces but the last are multiples of it
	uploadMax   = 60 << 20  // and smaller than this
)

var pieceRange = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)$`)

// piece takes a piece of an upload session, in order, or cancels it.
func (m *microsoft) piece(w http.ResponseWriter, r *http.Request) {
	if refuseSignIn(w, r) {
		return
	}
	sid := strings.TrimPrefix(r.URL.Path, "/rup/")
	u := m.uploading(sid)
	if u == nil {
		graphError(w, http.StatusNotFound, "itemNotFound", "The upload session was not found.")
		return
	}
	ds := u.a.store.(*oneDriveStore)
	u.mu.Lock()
	defer u.mu.Unlock()
	if r.Method == http.MethodDelete {
		if u.tmp != "" {
			os.Remove(u.tmp)
		}
		m.endUpload(sid)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPut {
		graphError(w, http.StatusBadRequest, "invalidRequest", "Send pieces with PUT.")
		return
	}
	mt := pieceRange.FindStringSubmatch(r.Header.Get("Content-Range"))
	if mt == nil {
		graphError(w, http.StatusBadRequest, "invalidRequest", "A piece needs a Content-Range: bytes first-last/total.")
		return
	}
	start, _ := strconv.ParseInt(mt[1], 10, 64)
	end, _ := strconv.ParseInt(mt[2], 10, 64)
	total, _ := strconv.ParseInt(mt[3], 10, 64)
	n := end - start + 1
	switch {
	case start != u.received || end < start || end >= total || u.total >= 0 && total != u.total:
		graphError(w, http.StatusRequestedRangeNotSatisfiable, "invalidRange", fmt.Sprintf("Expected the piece from byte %d.", u.received))
		return
	case n >= uploadMax || end != total-1 && n%uploadPiece != 0:
		graphError(w, http.StatusBadRequest, "invalidRequest", "Pieces are multiples of 320 KiB, under 60 MiB, but the last.")
		return
	case r.ContentLength >= 0 && r.ContentLength != n:
		graphError(w, http.StatusBadRequest, "invalidRequest", "The piece's length is not its Content-Range's.")
		return
	}
	if u.tmp == "" {
		f, err := os.CreateTemp(ds.dir, "session-*.tmp")
		if err != nil {
			graphError(w, http.StatusInternalServerError, "generalException", err.Error())
			return
		}
		f.Close()
		u.tmp = f.Name()
	}
	f, err := os.OpenFile(u.tmp, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		graphError(w, http.StatusInternalServerError, "generalException", err.Error())
		return
	}
	copied, err := io.Copy(f, io.LimitReader(r.Body, n))
	f.Close()
	if err != nil || copied != n {
		os.Truncate(u.tmp, u.received) // the piece is lost; the session stays
		if r.Context().Err() == nil {
			graphError(w, http.StatusBadRequest, "invalidRequest", "The piece was cut short.")
		}
		return
	}
	u.received, u.total = end+1, total
	if u.received < total {
		writeJSON(w, http.StatusAccepted, map[string]any{"expirationDateTime": u.expires.UTC().Format(time.RFC3339),
			"nextExpectedRanges": []string{fmt.Sprintf("%d-", u.received)}})
		return
	}
	tmp := u.tmp
	u.tmp = ""
	m.endUpload(sid)
	m.commit(w, u.a, ds, tmp, u.received, u.path)
}
