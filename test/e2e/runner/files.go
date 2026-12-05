package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// The file browser's everyday work (ADR-0060): the trash, uploads in
// pieces, search and zip downloads, through the web app's file API.

// FileAPI is the web app's file API for a place: a volume, as an
// administrator sees it, or a share, as its user does. Paths are the
// place's.
type FileAPI struct {
	b    *Bench
	c    *http.Client
	base string
}

// VolumeFiles is the bench volume's files, as an administrator's file
// browser uses them.
func (b *Bench) VolumeFiles() *FileAPI {
	return &FileAPI{b: b, c: b.api, base: "/api/files/" + url.PathEscape(b.Creds.Volume)}
}

// ShareFiles is a share's files, as the user's file browser uses them.
func (u *User) ShareFiles(share string) *FileAPI {
	return &FileAPI{b: u.b, c: u.c, base: "/api/me/files/" + url.PathEscape(share)}
}

func (f *FileAPI) call(ctx context.Context, method, path string, body, out any) error {
	return call(ctx, f.c, f.b.URL, method, f.base+path, body, out, true)
}

// send sends a request with a raw body and decodes a JSON reply into out.
func (f *FileAPI) send(ctx context.Context, method, path string, body io.Reader, size int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, f.b.URL+f.base+path, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("X-TritonDrive", "1")
	resp, err := f.c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return &APIError{Method: method, Path: f.base + path, Status: resp.StatusCode, Body: string(raw)}
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Mkdir makes a folder, and the folders above it.
func (f *FileAPI) Mkdir(ctx context.Context, p string) error {
	return f.call(ctx, "POST", "/mkdir", map[string]string{"path": p}, nil)
}

// Put uploads a file in one request, as the web app does a small one.
// exists is what to do with a file already there: "fail" (409 exists),
// "replace" (it goes to the trash) or "keep" (both, the new one
// numbered). It returns where the file went.
func (f *FileAPI) Put(ctx context.Context, p string, data []byte, exists string) (string, error) {
	var placed struct {
		Path string `json:"path"`
	}
	q := "/content?path=" + url.QueryEscape(p) + "&exists=" + exists
	err := f.send(ctx, "PUT", q, bytes.NewReader(data), int64(len(data)), &placed)
	return placed.Path, err
}

// Get reads a file whole.
func (f *FileAPI) Get(ctx context.Context, p string) ([]byte, error) {
	return f.get(ctx, "/content?path="+url.QueryEscape(p))
}

func (f *FileAPI) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", f.b.URL+f.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-TritonDrive", "1")
	resp, err := f.c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &APIError{Method: "GET", Path: f.base + path, Status: resp.StatusCode, Body: string(data)}
	}
	return data, err
}

// Remove deletes a file or folder, as the web app does: to the trash.
func (f *FileAPI) Remove(ctx context.Context, p string) error {
	return f.call(ctx, "DELETE", "?path="+url.QueryEscape(p), nil, nil)
}

// TrashItem is something the trash keeps.
type TrashItem struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"` // where it was
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	Deleted time.Time `json:"deleted"`
	By      string    `json:"by"`
}

// Trash lists what the place's trash shows, the newest first.
func (f *FileAPI) Trash(ctx context.Context) ([]TrashItem, error) {
	var items []TrashItem
	err := f.call(ctx, "GET", "/trash", nil, &items)
	return items, err
}

// Restore puts something back where it was, or beside what is there
// now, and returns where it went.
func (f *FileAPI) Restore(ctx context.Context, id string) (string, error) {
	var out struct {
		Path string `json:"path"`
	}
	err := f.call(ctx, "POST", "/trash/"+url.PathEscape(id)+"/restore", nil, &out)
	return out.Path, err
}

// DeleteForever deletes something from the trash.
func (f *FileAPI) DeleteForever(ctx context.Context, id string) error {
	return f.call(ctx, "DELETE", "/trash/"+url.PathEscape(id), nil, nil)
}

// EmptyTrash deletes all the place's trash may: how much it deleted, and
// how much it left.
func (f *FileAPI) EmptyTrash(ctx context.Context) (deleted, left int, err error) {
	var out struct {
		Deleted int `json:"deleted"`
		Left    int `json:"left"`
	}
	err = f.call(ctx, "DELETE", "/trash", nil, &out)
	return out.Deleted, out.Left, err
}

// Upload is an upload in pieces: Have of its Size has come.
type Upload struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Have int64  `json:"have"`
}

// StartUpload starts an upload in pieces of a file of size bytes.
func (f *FileAPI) StartUpload(ctx context.Context, p string, size int64, exists string) (Upload, error) {
	var u Upload
	err := f.call(ctx, "POST", "/uploads", map[string]any{"path": p, "size": size, "exists": exists}, &u)
	return u, err
}

// UploadStatus says how much of an upload has come.
func (f *FileAPI) UploadStatus(ctx context.Context, id string) (Upload, error) {
	var u Upload
	err := f.call(ctx, "GET", "/uploads/"+url.PathEscape(id), nil, &u)
	return u, err
}

// SendPiece sends a piece of an upload, which must start where the
// upload is (409 offset otherwise).
func (f *FileAPI) SendPiece(ctx context.Context, id string, off int64, piece []byte) (Upload, error) {
	var u Upload
	q := "/uploads/" + url.PathEscape(id) + "?offset=" + strconv.FormatInt(off, 10)
	err := f.send(ctx, "PUT", q, bytes.NewReader(piece), int64(len(piece)), &u)
	return u, err
}

// errCut is how a piece cut short ends.
var errCut = errors.New("the connection dropped")

// CutPiece starts sending a piece of an upload but drops the connection
// after sent of its bytes, as a browser does when the network goes.
func (f *FileAPI) CutPiece(ctx context.Context, id string, off int64, piece []byte, sent int) error {
	pr, pw := io.Pipe()
	go func() {
		if _, err := pw.Write(piece[:sent]); err != nil {
			return
		}
		pw.CloseWithError(errCut)
	}()
	q := "/uploads/" + url.PathEscape(id) + "?offset=" + strconv.FormatInt(off, 10)
	err := f.send(ctx, "PUT", q, pr, int64(len(piece)), nil)
	pr.Close()
	var answer *APIError
	switch {
	case err == nil:
		return fmt.Errorf("a piece cut short after %d of %d bytes was taken", sent, len(piece))
	case errors.As(err, &answer):
		return fmt.Errorf("a piece cut short: %w", err) // TritonDrive answered
	}
	return nil
}

// FinishUpload puts a whole upload in place and returns where it went.
func (f *FileAPI) FinishUpload(ctx context.Context, id, exists string) (string, error) {
	var placed struct {
		Path string `json:"path"`
	}
	err := f.call(ctx, "POST", "/uploads/"+url.PathEscape(id)+"/finish", map[string]string{"exists": exists}, &placed)
	return placed.Path, err
}

// CancelUpload drops an upload and what came of it.
func (f *FileAPI) CancelUpload(ctx context.Context, id string) error {
	return f.call(ctx, "DELETE", "/uploads/"+url.PathEscape(id), nil, nil)
}

// Found is an entry a search found, and the folder it is in.
type Found struct {
	Name   string `json:"name"`
	Dir    bool   `json:"dir"`
	Size   int64  `json:"size"`
	Folder string `json:"folder"`
}

// Search finds the entries below dir whose names have every word of q;
// more says there were more than it returned.
func (f *FileAPI) Search(ctx context.Context, dir, q string) ([]Found, bool, error) {
	var out struct {
		Results []Found `json:"results"`
		More    bool    `json:"more"`
	}
	err := f.call(ctx, "GET", "/search?path="+url.QueryEscape(dir)+"&q="+url.QueryEscape(q), nil, &out)
	return out.Results, out.More, err
}

// Zip downloads a folder, or the named entries of it, as one zip.
func (f *FileAPI) Zip(ctx context.Context, dir string, names ...string) ([]byte, error) {
	q := "/zip?path=" + url.QueryEscape(dir)
	for _, n := range names {
		q += "&name=" + url.QueryEscape(n)
	}
	return f.get(ctx, q)
}
