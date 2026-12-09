package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// thumbnail serves a picture's thumbnail (ADR-0062): a JPEG the node
// decoded and encoded, so nothing of the file reaches the browser but
// pixels. The file browser asks with the file's time in the address, so a
// changed picture is asked for anew; the ETag answers the rest.
func (a *API) thumbnail(w http.ResponseWriter, r *http.Request, pl place) {
	asked := r.URL.Query().Get("path")
	p, err := pl.at(r, asked, true)
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	data, tag, err := pl.v.Thumbnail(r.Context(), p)
	if errors.Is(err, vfs.ErrNoThumbnail) {
		fail(w, http.StatusNotFound, "no_thumbnail", "This file has no thumbnail.")
		return
	}
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("ETag", `"`+tag+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}
