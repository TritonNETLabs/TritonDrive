package httpapi

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// The file browser's everyday work (ADR-0060): the trash, uploads that ask
// before replacing and go up in pieces, search, zip downloads and
// previews. Each route works on a volume for administrators and on a share
// for its users, like the other file routes (ADR-0051).

// ---- Where paths are ---------------------------------------------------------------

// top is the place's folder in its volume.
func (pl place) top() string { return path.Join("/", pl.root) }

// holds reports whether p, a path in the place's volume, is below the
// place's folder.
func (pl place) holds(p string) bool {
	return pl.top() == "/" || strings.HasPrefix(p, pl.top()+"/")
}

// shown is where p, a path in the place's volume, is as the place's user
// sees it.
func (pl place) shown(p string) string {
	if pl.top() == "/" {
		return p
	}
	if rel := strings.TrimPrefix(p, pl.top()); rel != "" {
		return rel
	}
	return "/"
}

// ---- The trash ----------------------------------------------------------------------

type trashJSON struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	Dir     bool      `json:"dir"`
	Size    int64     `json:"size"`
	Deleted time.Time `json:"deleted"`
	// By is who deleted it; in a share, only if it was the user.
	By string `json:"by,omitempty"`
}

// trashed lists what of the trash the place shows: in a share, what was
// deleted from inside its folder.
func (pl place) trashed(r *http.Request) ([]vfs.TrashItem, error) {
	items, err := pl.v.TrashItems(r.Context())
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(items, func(it vfs.TrashItem) bool { return !pl.holds(it.Path) }), nil
}

func (pl place) trashOut(r *http.Request, it vfs.TrashItem) trashJSON {
	j := trashJSON{ID: it.ID, Path: pl.shown(it.Path), Dir: it.Dir, Size: it.Size, Deleted: it.Deleted, By: it.By}
	if pl.share != "" && it.By != userOf(r).Name {
		j.By = ""
	}
	return j
}

// trashItem finds an entry of the place's trash by the request's id.
func (a *API) trashItem(w http.ResponseWriter, r *http.Request, pl place) (vfs.TrashItem, bool) {
	it, err := pl.v.TrashedItem(r.Context(), r.PathValue("id"))
	if err == nil && !pl.holds(it.Path) {
		err = vfs.ErrNotTrashed
	}
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "That is not in the trash.")
		return vfs.TrashItem{}, false
	}
	return it, true
}

func (a *API) trash(w http.ResponseWriter, r *http.Request, pl place) {
	items, err := pl.trashed(r)
	out := make([]trashJSON, 0, len(items))
	for _, it := range items {
		out = append(out, pl.trashOut(r, it))
	}
	a.respond(w, r, http.StatusOK, out, pl.unnamed(err))
}

func (a *API) untrash(w http.ResponseWriter, r *http.Request, pl place) {
	if pl.readOnly(w) {
		return
	}
	it, ok := a.trashItem(w, r, pl)
	if !ok {
		return
	}
	to, err := pl.v.Untrash(r.Context(), it.ID)
	a.respond(w, r, http.StatusOK, map[string]string{"path": pl.shown(to)}, pl.said(err, pl.shown(it.Path)))
}

func (a *API) deleteTrashed(w http.ResponseWriter, r *http.Request, pl place) {
	if pl.readOnly(w) {
		return
	}
	if it, ok := a.trashItem(w, r, pl); ok {
		a.respond(w, r, 0, nil, pl.said(pl.v.DeleteTrashed(r.Context(), it.ID), pl.shown(it.Path)))
	}
}

// emptyTrash deletes for good what of the trash the place shows, and
// says how many entries went and how many the user may not delete.
func (a *API) emptyTrash(w http.ResponseWriter, r *http.Request, pl place) {
	if pl.readOnly(w) {
		return
	}
	items, err := pl.trashed(r)
	if err != nil {
		a.fail(w, r, pl.unnamed(err))
		return
	}
	var out struct {
		Deleted int `json:"deleted"`
		Left    int `json:"left"`
	}
	for _, it := range items {
		err := pl.v.DeleteTrashed(r.Context(), it.ID)
		switch {
		case err == nil, errors.Is(err, fs.ErrNotExist):
			out.Deleted++
		case errors.Is(err, fs.ErrPermission):
			out.Left++
		default:
			a.fail(w, r, pl.said(err, pl.shown(it.Path)))
			return
		}
	}
	reply(w, http.StatusOK, out)
}

// ---- Uploads ------------------------------------------------------------------------

// pieceMax is the largest piece of an upload the node takes at once; the
// web app sends 16 MiB, a block (ADR-0071).
const pieceMax = 64 << 20

type uploadJSON struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Size int64  `json:"size"`
	Have int64  `json:"have"`
}

// existsParam reads what to do with a file already where an upload goes:
// fail (409 exists), replace (it goes to the trash) or keep (both).
func existsParam(s string, otherwise vfs.Exists) (vfs.Exists, bool) {
	switch s {
	case "":
		return otherwise, true
	case "fail":
		return vfs.ExistsFail, true
	case "replace":
		return vfs.ExistsReplace, true
	case "keep":
		return vfs.ExistsKeepBoth, true
	}
	return 0, false
}

// mayPut says, before any of an upload is sent, whether something where it
// goes stops it: a folder, or a file unless it is to be replaced or kept
// beside.
func (a *API) mayPut(w http.ResponseWriter, r *http.Request, pl place, p, asked string, exists vfs.Exists) bool {
	e, err := pl.v.Stat(r.Context(), p)
	switch {
	case err == nil && e.IsDir && exists != vfs.ExistsKeepBoth:
		fail(w, http.StatusConflict, "folder_exists", "A folder named "+strconv.Quote(path.Base(path.Clean("/"+asked)))+" is already there.")
		return false
	case err == nil && exists == vfs.ExistsFail:
		fail(w, http.StatusConflict, "exists", "A file named "+strconv.Quote(path.Base(path.Clean("/"+asked)))+" is already there.")
		return false
	}
	return true
}

// failPut answers an upload that could not be put in place.
func (a *API) failPut(w http.ResponseWriter, r *http.Request, pl place, err error, asked string) {
	name := strconv.Quote(path.Base(path.Clean("/" + asked)))
	switch {
	case errors.Is(err, vfs.ErrIsDir):
		fail(w, http.StatusConflict, "folder_exists", "A folder named "+name+" is already there.")
	case errors.Is(err, fs.ErrExist):
		fail(w, http.StatusConflict, "exists", "A file named "+name+" is already there.")
	case errors.Is(err, vfs.ErrUploadOffset):
		fail(w, http.StatusConflict, "offset", "That piece does not start where the upload is. Ask how much the node has.")
	case errors.Is(err, vfs.ErrUploadIncomplete):
		fail(w, http.StatusConflict, "incomplete", "The node does not have all of the file yet.")
	case errors.Is(err, vfs.ErrUploadSize):
		fail(w, http.StatusBadRequest, "invalid", "That is more than the file's size.")
	default:
		a.fail(w, r, pl.said(err, asked))
	}
}

// upload takes a whole file in one request, writes it in the upload area,
// and puts it in place once it is all there: readers see the old file or
// the new one. Without ?exists, a file there is replaced and goes to the
// trash.
func (a *API) upload(w http.ResponseWriter, r *http.Request, pl place) {
	if pl.readOnly(w) {
		return
	}
	asked := r.URL.Query().Get("path")
	exists, ok := existsParam(r.URL.Query().Get("exists"), vfs.ExistsReplace)
	if !ok || path.Clean("/"+asked) == "/" {
		fail(w, http.StatusBadRequest, "invalid", "name the file, and say exists=fail, replace or keep")
		return
	}
	if r.ContentLength < 0 {
		fail(w, http.StatusLengthRequired, "length_required", "say how long the file is (Content-Length)")
		return
	}
	v, ctx, by := pl.v, r.Context(), userOf(r).Name
	p := pl.atNew(r, asked)
	if !a.mayPut(w, r, pl, p, asked, exists) {
		return
	}
	u, err := v.StartUpload(ctx, p, r.ContentLength, by)
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	if _, err := v.WriteUpload(ctx, u.ID, 0, r.Body); err != nil {
		v.CancelUpload(ctx, u.ID)
		if !errors.Is(err, vfs.ErrNoSpace) && !errors.Is(err, vfs.ErrUploadSize) {
			err = fmt.Errorf("upload %s: %w", path.Clean("/"+asked), err)
		}
		a.failPut(w, r, pl, err, asked)
		return
	}
	to, err := v.FinishUpload(ctx, u.ID, exists, by)
	if err != nil {
		v.CancelUpload(ctx, u.ID)
		a.failPut(w, r, pl, err, asked)
		return
	}
	a.placed(w, r, pl, to, asked)
}

// placed answers with the entry an upload made.
func (a *API) placed(w http.ResponseWriter, r *http.Request, pl place, to, asked string) {
	e, err := pl.v.Stat(r.Context(), to)
	var names server.IDNames
	if err == nil {
		names, err = a.names(r, pl)
	}
	j := pl.entry(e, names)
	a.respond(w, r, http.StatusCreated, struct {
		entryJSON
		Path string `json:"path"`
	}{j, pl.shown(to)}, pl.said(err, asked))
}

// startUpload starts an upload in pieces: {path, size, exists}.
func (a *API) startUpload(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		Path   string `json:"path"`
		Size   int64  `json:"size"`
		Exists string `json:"exists"`
	}
	if pl.readOnly(w) || !decode(w, r, &body) {
		return
	}
	exists, ok := existsParam(body.Exists, vfs.ExistsFail)
	if !ok || path.Clean("/"+body.Path) == "/" || body.Size < 0 {
		fail(w, http.StatusBadRequest, "invalid", "name the file, give its size, and say exists=fail, replace or keep")
		return
	}
	p := pl.atNew(r, body.Path)
	if !a.mayPut(w, r, pl, p, body.Path, exists) {
		return
	}
	u, err := pl.v.StartUpload(r.Context(), p, body.Size, userOf(r).Name)
	a.respond(w, r, http.StatusCreated, pl.uploadOut(u), pl.said(err, body.Path))
}

func (pl place) uploadOut(u vfs.Upload) uploadJSON {
	return uploadJSON{ID: u.ID, Path: pl.shown(u.Path), Size: u.Size, Have: u.Have}
}

// uploadOf finds the request's upload: only who started it, through the
// place it was started in, sees it.
func (a *API) uploadOf(w http.ResponseWriter, r *http.Request, pl place) (vfs.Upload, bool) {
	u, err := pl.v.Upload(r.Context(), r.PathValue("id"))
	if err == nil && (u.By != userOf(r).Name || !pl.holds(u.Path)) {
		err = vfs.ErrNoUpload
	}
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "There is no such upload. It may have been finished, cancelled, or removed after a day without a piece.")
		return vfs.Upload{}, false
	}
	return u, true
}

func (a *API) uploadStatus(w http.ResponseWriter, r *http.Request, pl place) {
	if u, ok := a.uploadOf(w, r, pl); ok {
		reply(w, http.StatusOK, pl.uploadOut(u))
	}
}

// uploadPiece adds the body to an upload, at ?offset, which must be where
// the upload is.
func (a *API) uploadPiece(w http.ResponseWriter, r *http.Request, pl place) {
	if pl.readOnly(w) {
		return
	}
	u, ok := a.uploadOf(w, r, pl)
	if !ok {
		return
	}
	off, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || off < 0 {
		fail(w, http.StatusBadRequest, "invalid", "say where the piece starts (offset)")
		return
	}
	got, err := pl.v.WriteUpload(r.Context(), u.ID, off, http.MaxBytesReader(w, r.Body, pieceMax))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, "too_large", "send pieces of at most 64 MiB")
			return
		}
		a.failPut(w, r, pl, err, pl.shown(u.Path))
		return
	}
	reply(w, http.StatusOK, pl.uploadOut(got))
}

// finishUpload puts a whole upload in place: {exists}.
func (a *API) finishUpload(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		Exists string `json:"exists"`
	}
	if pl.readOnly(w) || !decode(w, r, &body) {
		return
	}
	exists, ok := existsParam(body.Exists, vfs.ExistsFail)
	if !ok {
		fail(w, http.StatusBadRequest, "invalid", "say exists=fail, replace or keep")
		return
	}
	u, ok := a.uploadOf(w, r, pl)
	if !ok {
		return
	}
	to, err := pl.v.FinishUpload(r.Context(), u.ID, exists, userOf(r).Name)
	if err != nil {
		a.failPut(w, r, pl, err, pl.shown(u.Path))
		return
	}
	a.placed(w, r, pl, to, pl.shown(u.Path))
}

func (a *API) cancelUpload(w http.ResponseWriter, r *http.Request, pl place) {
	if u, ok := a.uploadOf(w, r, pl); ok {
		a.respond(w, r, 0, nil, pl.v.CancelUpload(r.Context(), u.ID))
	}
}

// ---- Search -------------------------------------------------------------------------

// searchMax is how many entries a search returns at most.
const searchMax = 500

type foundJSON struct {
	entryJSON
	// Folder is the folder it is in.
	Folder string `json:"folder"`
}

// search finds entries below ?path whose names have every word of ?q.
func (a *API) search(w http.ResponseWriter, r *http.Request, pl place) {
	asked := r.URL.Query().Get("path")
	words := strings.Fields(r.URL.Query().Get("q"))
	if len(words) == 0 {
		fail(w, http.StatusBadRequest, "invalid", "say what to look for (q)")
		return
	}
	dir, err := pl.at(r, asked, true)
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	found, more, err := pl.v.Find(r.Context(), dir, words, searchMax)
	var names server.IDNames
	if err == nil {
		names, err = a.names(r, pl)
	}
	out := struct {
		Results []foundJSON `json:"results"`
		More    bool        `json:"more"`
	}{Results: make([]foundJSON, 0, len(found)), More: more}
	for _, f := range found {
		out.Results = append(out.Results, foundJSON{pl.entry(f.Entry, names), pl.shown(path.Dir(f.Path))})
	}
	a.respond(w, r, http.StatusOK, out, pl.said(err, asked))
}

// ---- Zip downloads ------------------------------------------------------------------

// zipDownload sends the folder ?path -- or, with ?name, those entries of
// it -- as one zip, built as it goes: stored, not compressed, ZIP64 past
// 4 GiB. Links are left out; what the user may not read is listed in
// NOT INCLUDED.txt.
func (a *API) zipDownload(w http.ResponseWriter, r *http.Request, pl place) {
	q := r.URL.Query()
	asked := q.Get("path")
	dir, err := pl.at(r, asked, true)
	var e vfs.Entry
	if err == nil {
		e, err = pl.v.Stat(r.Context(), dir)
	}
	if err == nil && !e.IsDir {
		err = &fs.PathError{Op: "zip", Path: dir, Err: vfs.ErrNotDir}
	}
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	names := q["name"]
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.Contains(n, "/") {
			fail(w, http.StatusBadRequest, "invalid", "name entries of the folder, without slashes")
			return
		}
	}
	if len(names) == 0 {
		list, err := pl.v.List(r.Context(), dir)
		if err != nil {
			a.fail(w, r, pl.said(err, asked))
			return
		}
		for _, e := range list {
			names = append(names, e.Name)
		}
	}
	sort.Strings(names)
	zipName := path.Base(pl.shown(dir))
	switch {
	case len(q["name"]) == 1:
		zipName = q["name"][0]
	case zipName == "/" && pl.share != "":
		zipName = pl.share
	case zipName == "/":
		zipName = pl.v.Name()
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(zipName+".zip"))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	z := &zipper{r: r, v: pl.v, zw: zip.NewWriter(w)}
	for _, n := range names {
		if err := z.add(path.Join(dir, n), n); err != nil {
			// The status is sent: all that is left is to stop. The
			// zip is cut short, which unzipping finds.
			a.Log.Warn("zip download stopped", "path", r.URL.Path, "err", err)
			return
		}
	}
	z.finish()
}

// zipper writes entries of a volume into a zip.
type zipper struct {
	r    *http.Request
	v    *vfs.Volume
	zw   *zip.Writer
	left []string // what was left out, and why
}

// add adds the entry at p, and everything below it, as name. It fails
// only when the zip can no longer be written.
func (z *zipper) add(p, name string) error {
	ctx := z.r.Context()
	e, err := z.v.Stat(ctx, p)
	switch {
	case err != nil:
		z.leave(name, err)
		return nil
	case e.IsLink():
		return nil
	case e.IsDir:
		list, err := z.v.List(ctx, p)
		if err != nil {
			z.leave(name+"/", err)
			return nil
		}
		if _, err := z.zw.CreateHeader(&zip.FileHeader{Name: name + "/", Method: zip.Store, Modified: e.ModTime}); err != nil {
			return err
		}
		for _, k := range list {
			if err := z.add(path.Join(p, k.Name), name+"/"+k.Name); err != nil {
				return err
			}
		}
		return nil
	}
	if e.Size > 0 {
		if err := z.v.CheckLocks(ctx, e.ID, 0, e.Size-1, false); err != nil {
			z.leave(name, err)
			return nil
		}
	}
	f, err := z.v.Open(ctx, p)
	if err != nil {
		z.leave(name, err)
		return nil
	}
	defer f.Close()
	h := &zip.FileHeader{Name: name, Method: zip.Store, Modified: e.ModTime}
	h.SetMode(e.Mode.Perm())
	out, err := z.zw.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return err
}

// leave notes an entry left out.
func (z *zipper) leave(name string, err error) {
	why := "it could not be read"
	switch {
	case errors.Is(err, vfs.ErrLockConflict):
		why = "it is in use: someone has it open and locked over another protocol"
	case errors.Is(err, fs.ErrPermission):
		why = "you may not read it"
	case errors.Is(err, fs.ErrNotExist):
		why = "it was deleted while the zip was made"
	}
	z.left = append(z.left, name+" -- "+why)
}

// finish lists what was left out, if anything, and ends the zip.
func (z *zipper) finish() {
	if len(z.left) > 0 {
		if out, err := z.zw.CreateHeader(&zip.FileHeader{Name: "NOT INCLUDED.txt", Method: zip.Store, Modified: time.Now()}); err == nil {
			io.WriteString(out, "These were left out of the zip:\r\n\r\n"+strings.Join(z.left, "\r\n")+"\r\n")
		}
	}
	z.zw.Close()
}

// ---- Previews -----------------------------------------------------------------------

// inlineTypes are the files a preview shows as what they are: pictures,
// PDFs, sound and video the browser plays. Nothing in them runs in the web
// app's origin.
var inlineTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".avif": "image/avif", ".bmp": "image/bmp",
	".pdf": "application/pdf",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac", ".wav": "audio/wav",
	".ogg": "audio/ogg", ".oga": "audio/ogg", ".opus": "audio/ogg", ".flac": "audio/flac",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm", ".ogv": "video/ogg", ".mov": "video/quicktime",
}

// previewHeaders sets how a file shown in a preview is served: as its own
// type if it is one of inlineTypes, otherwise as plain text, never
// sniffed. Only a PDF is not sandboxed: the browser's viewer needs scripts.
func previewHeaders(w http.ResponseWriter, name string) {
	ct, ok := inlineTypes[strings.ToLower(path.Ext(name))]
	if !ok {
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", "inline; filename*=UTF-8''"+url.PathEscape(name))
	if ct != "application/pdf" {
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
	}
}
