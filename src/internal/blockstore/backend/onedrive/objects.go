package onedrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore/backend"
)

// driveItem is the part of Graph's driveItem the driver reads.
type driveItem struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"lastModifiedDateTime"`
	Folder   *struct{} `json:"folder"`
}

func (b *Backend) path(op string, id backend.ObjectID) (folder, name string, err error) {
	folder, name, err = objectPath(id)
	if err != nil {
		return "", "", fmt.Errorf("%s %s: %w", b.name, op, err)
	}
	return folder, name, nil
}

// Put implements backend.Backend. An object's folder is made before its
// first upload, rather than found missing by one: a server may answer an
// upload before taking its body, which would leave the request hanging. A
// folder that went is made again, and the upload tried again.
func (b *Backend) Put(ctx context.Context, id backend.ObjectID, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	folder, name, err := b.path("put", id)
	if err != nil {
		return err
	}
	if !b.known(folder) {
		if err := b.mkdir(ctx, folder); err != nil {
			return err
		}
	}
	err = b.upload(ctx, id, folder, name, data)
	if errors.Is(err, backend.ErrNotFound) {
		if err := b.mkdir(ctx, folder); err != nil {
			return err
		}
		err = b.upload(ctx, id, folder, name, data)
	}
	return err
}

func (b *Backend) known(folder string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dirs[folder]
}

func (b *Backend) setKnown(folder string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dirs[folder] = true
}

func (b *Backend) upload(ctx context.Context, id backend.ObjectID, folder, name string, data []byte) error {
	if len(data) > b.simpleLimit {
		return b.session(ctx, id, folder, name, data)
	}
	resp, err := b.do(ctx, http.MethodPut, b.item(folder, name)+"/content", bytes.NewReader(data),
		http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return b.apiError("put", id, resp)
	}
	return drain(b.name, "put", id, resp.Body)
}

// session uploads through an upload session, in pieces sent in order. One
// that fails ends the session; the caller's retry starts a new one.
func (b *Backend) session(ctx context.Context, id backend.ObjectID, folder, name string, data []byte) error {
	var s struct {
		UploadURL string `json:"uploadUrl"`
	}
	in := map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": "replace"}}
	if _, err := b.sendJSON(ctx, http.MethodPost, "put", id, b.item(folder, name)+"/createUploadSession", in, &s); err != nil {
		return err
	}
	if s.UploadURL == "" {
		return fmt.Errorf("%s put %s: %w: no upload session", b.name, id, backend.ErrUnavailable)
	}
	total := len(data)
	for off := 0; off < total; off += b.fragment {
		end := min(off+b.fragment, total)
		// The upload address carries its own authority: Graph's sign-in
		// is not sent to it.
		resp, err := b.send(ctx, b.plain, http.MethodPut, s.UploadURL, bytes.NewReader(data[off:end]), http.Header{
			"Content-Range": {fmt.Sprintf("bytes %d-%d/%d", off, end-1, total)},
		})
		if err != nil {
			b.cancelSession(s.UploadURL)
			return err
		}
		ok := resp.StatusCode/100 == 2
		if !ok {
			err = b.apiError("put", id, resp)
			if errors.Is(err, backend.ErrNotFound) { // the session is gone
				err = fmt.Errorf("%w: %v", backend.ErrUnavailable, err)
			}
		} else {
			err = drain(b.name, "put", id, resp.Body)
		}
		resp.Body.Close()
		if err != nil {
			b.cancelSession(s.UploadURL)
			return err
		}
		if end == total && resp.StatusCode == http.StatusAccepted {
			return fmt.Errorf("%s put %s: %w: the upload session wants more than the object", b.name, id, backend.ErrUnavailable)
		}
	}
	return nil
}

// cancelSession ends an upload session that failed, so its pieces don't
// wait in the account; Graph also ends it on its own after a while.
func (b *Backend) cancelSession(u string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if resp, err := b.send(ctx, b.plain, http.MethodDelete, u, nil, nil); err == nil {
		resp.Body.Close()
	}
}

// mkdir makes one of the folders objects are spread over; one already
// there is fine.
func (b *Backend) mkdir(ctx context.Context, folder string) error {
	in := map[string]any{"name": folder, "folder": map[string]any{}, "@microsoft.graph.conflictBehavior": "fail"}
	status, err := b.sendJSON(ctx, http.MethodPost, "mkdir", backend.ObjectID(folder), b.api+"/v1.0/me/drive/special/approot/children", in, nil)
	if status == http.StatusConflict {
		err = nil
	}
	if err == nil {
		b.setKnown(folder)
	}
	return err
}

// drain reads the rest of a body, so that a connection that stops
// answering mid-way fails the request.
func drain(name, op string, id backend.ObjectID, r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	if errors.Is(err, backend.ErrNoAnswer) {
		return fmt.Errorf("%s %s %s: %w", name, op, id, err)
	} else if err != nil {
		return fmt.Errorf("%s %s %s: %w: %v", name, op, id, backend.ErrUnavailable, err)
	}
	return nil
}

// Get implements backend.Backend. Graph answers with the address of the
// object's bytes, which takes a range.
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
	folder, name, err := b.path("get", id)
	if err != nil {
		return nil, err
	}
	resp, err := b.do(ctx, http.MethodGet, b.item(folder, name)+"/content", nil, nil)
	if err != nil {
		return nil, err
	}
	whole := false
	switch {
	case resp.StatusCode/100 == 3 && resp.Header.Get("Location") != "":
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		h := http.Header{}
		switch {
		case length > 0:
			h.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
		case offset > 0:
			h.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		if resp, err = b.send(ctx, b.plain, http.MethodGet, loc, nil, h); err != nil {
			return nil, err
		}
		whole = resp.StatusCode == http.StatusOK
	case resp.StatusCode == http.StatusOK:
		whole = true // the bytes themselves
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, b.apiError("get", id, resp)
	}
	data, err := io.ReadAll(resp.Body)
	if errors.Is(err, backend.ErrNoAnswer) {
		return nil, fmt.Errorf("%s get %s: %w", b.name, id, err)
	} else if err != nil {
		return nil, fmt.Errorf("%s get %s: %w: %v", b.name, id, backend.ErrUnavailable, err)
	}
	if whole && (offset > 0 || length > 0) {
		if offset > int64(len(data)) {
			return nil, fmt.Errorf("%s get %s: %w: offset %d of %d", b.name, id, backend.ErrInvalidRange, offset, len(data))
		}
		end := int64(len(data))
		if length > 0 {
			end = min(end, offset+length)
		}
		data = data[offset:end]
	}
	if length > 0 && int64(len(data)) != length {
		return nil, fmt.Errorf("%s get %s: %w: %d bytes at %d, object shorter", b.name, id, backend.ErrInvalidRange, length, offset)
	}
	return data, nil
}

// Delete implements backend.Backend. The object is deleted for good, so it
// takes no room in the recycle bin; if OneDrive refuses that, it and every
// later one goes to the recycle bin instead.
func (b *Backend) Delete(ctx context.Context, id backend.ObjectID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	folder, name, err := b.path("delete", id)
	if err != nil {
		return err
	}
	var it driveItem
	if err := b.getJSON(ctx, "delete", id, b.item(folder, name)+"?$select=id", &it); errors.Is(err, backend.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	at := b.api + "/v1.0/me/drive/items/" + it.ID
	if !b.binOnly.Load() {
		resp, err := b.do(ctx, http.MethodPost, at+"/permanentDelete", nil, nil)
		if err != nil {
			return err
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
			return nil
		case http.StatusBadRequest, http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusNotImplemented:
			b.binOnly.Store(true)
		default:
			return b.apiError("delete", id, resp)
		}
	}
	resp, err := b.do(ctx, http.MethodDelete, at, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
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
	folder, name, err := b.path("stat", id)
	if err != nil {
		return backend.ObjectInfo{}, err
	}
	var it driveItem
	if err := b.getJSON(ctx, "stat", id, b.item(folder, name)+"?$select=name,size,lastModifiedDateTime,folder", &it); err != nil {
		return backend.ObjectInfo{}, err
	}
	if it.Folder != nil {
		return backend.ObjectInfo{}, fmt.Errorf("%s stat %s: %w: a folder", b.name, id, backend.ErrNotFound)
	}
	return backend.ObjectInfo{ID: id, Size: it.Size, ModTime: it.Modified}, nil
}

// List implements backend.Backend. Every folder is listed: an object's
// folder follows from a hash of its name, not its prefix.
func (b *Backend) List(ctx context.Context, prefix string, fn func(backend.ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range folders {
		folder := fmt.Sprintf("%02x", i)
		items, err := b.listFolder(ctx, prefix, folder)
		if err != nil {
			return err
		}
		sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		for _, it := range items {
			if err := fn(it); err != nil {
				return err
			}
		}
	}
	return nil
}

// listFolder lists the objects in one folder whose ids start with prefix;
// a folder not made yet has none.
func (b *Backend) listFolder(ctx context.Context, prefix, folder string) ([]backend.ObjectInfo, error) {
	var out []backend.ObjectInfo
	u := fmt.Sprintf("%s/v1.0/me/drive/special/approot:/%s:/children?$top=%d&$select=name,size,lastModifiedDateTime,folder", b.api, folder, b.listPage)
	for u != "" {
		var page struct {
			Value []driveItem `json:"value"`
			Next  string      `json:"@odata.nextLink"`
		}
		err := b.getJSON(ctx, "list", backend.ObjectID(prefix), u, &page)
		if errors.Is(err, backend.ErrNotFound) && out == nil {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		b.setKnown(folder)
		for _, it := range page.Value {
			id, ok := objectID(it.Name)
			if !ok || it.Folder != nil || !strings.HasPrefix(string(id), prefix) {
				continue
			}
			if f, _, _ := objectPath(id); f != folder {
				continue // not where the driver puts it
			}
			out = append(out, backend.ObjectInfo{ID: id, Size: it.Size, ModTime: it.Modified})
		}
		if page.Next != "" && !strings.HasPrefix(page.Next, b.api+"/") {
			return nil, fmt.Errorf("%s list: %w: the next page is at %s", b.name, backend.ErrUnavailable, page.Next)
		}
		u = page.Next
	}
	return out, nil
}

// Usage implements backend.UsageReporter from the account's storage. Used
// is what is not left, so the recycle bin counts whether or not OneDrive
// counts it in its own figure; Bin is the recycle bin's part.
func (b *Backend) Usage(ctx context.Context) (backend.Usage, error) {
	var d struct {
		Quota struct {
			Total     int64  `json:"total"`
			Used      int64  `json:"used"`
			Remaining *int64 `json:"remaining"`
			Deleted   int64  `json:"deleted"`
		} `json:"quota"`
	}
	if err := b.getJSON(ctx, "usage", "", b.api+"/v1.0/me/drive?$select=quota", &d); err != nil {
		return backend.Usage{}, err
	}
	q := d.Quota
	used := q.Used
	if q.Total > 0 && q.Remaining != nil {
		used = max(q.Used, q.Total-*q.Remaining)
	}
	return backend.Usage{Total: q.Total, Used: used, Bin: q.Deleted}, nil
}
