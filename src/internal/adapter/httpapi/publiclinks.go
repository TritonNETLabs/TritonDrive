package httpapi

import (
	"errors"
	"net/http"
	"path"
	"strconv"
	"strings"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// Public links (ADR-0061). People make and manage their links under
// /api/me/links, administrators see and remove everyone's under
// /api/links, and anyone with a link's address opens it, read-only,
// under /api/l/{code}.

// linkCookie remembers a link's password. Each link has its own: its
// path is the link's routes.
const linkCookie = "td_link"

func (a *API) linksSetting(w http.ResponseWriter, r *http.Request) {
	on, err := a.S.LinksOn(r.Context())
	a.respond(w, r, http.StatusOK, map[string]bool{"on": on}, err)
}

func (a *API) setLinksSetting(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, http.StatusOK, map[string]bool{"on": body.On}, a.S.SetLinksOn(r.Context(), body.On))
	}
}

func (a *API) myLinks(w http.ResponseWriter, r *http.Request) {
	ls, err := a.S.Links(r.Context(), userOf(r).Name, false)
	a.respond(w, r, http.StatusOK, ls, err)
}

func (a *API) allLinks(w http.ResponseWriter, r *http.Request) {
	ls, err := a.S.Links(r.Context(), userOf(r).Name, true)
	a.respond(w, r, http.StatusOK, ls, err)
}

func (a *API) createLink(w http.ResponseWriter, r *http.Request) {
	var req server.LinkRequest
	if decode(w, r, &req) {
		l, err := a.S.CreateLink(r.Context(), userOf(r).Name, req)
		a.respond(w, r, http.StatusCreated, l, err)
	}
}

// linkID reads the {id} of a link's route.
func linkID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such link")
	}
	return id, err == nil
}

func (a *API) changeLink(w http.ResponseWriter, r *http.Request) {
	var req server.LinkRequest
	if id, ok := linkID(w, r); ok && decode(w, r, &req) {
		if req.Share != "" || req.Volume != "" || req.Path != "" {
			fail(w, http.StatusBadRequest, "invalid", "a link's entry can't change: make another link")
			return
		}
		l, err := a.S.ChangeLink(r.Context(), userOf(r).Name, id, req)
		a.respond(w, r, http.StatusOK, l, err)
	}
}

func (a *API) deleteMyLink(w http.ResponseWriter, r *http.Request) {
	if id, ok := linkID(w, r); ok {
		a.respond(w, r, 0, nil, a.S.DeleteLink(r.Context(), userOf(r).Name, id))
	}
}

func (a *API) deleteLink(w http.ResponseWriter, r *http.Request) {
	if id, ok := linkID(w, r); ok {
		a.respond(w, r, 0, nil, a.S.DeleteLink(r.Context(), "", id))
	}
}

// ---- Opening a link -----------------------------------------------------------------

// failLink says why a link doesn't open, plainly: whoever opens it knows
// nothing of TritonDrive.
func (a *API) failLink(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, server.ErrLinkGone):
		fail(w, http.StatusNotFound, "link_gone", "This link no longer exists.")
	case errors.Is(err, server.ErrLinkExpired):
		fail(w, http.StatusGone, "link_expired", "This link has expired.")
	case errors.Is(err, server.ErrLinkPassword):
		fail(w, http.StatusUnauthorized, "link_password", "This link needs a password.")
	case errors.Is(err, server.ErrLinkWrong):
		fail(w, http.StatusUnauthorized, "link_wrong", "That password isn't right.")
	case errors.Is(err, server.ErrLinkUnavailable):
		fail(w, http.StatusServiceUnavailable, "link_unavailable", "This link isn't available now. Try again later.")
	default:
		a.fail(w, r, err)
	}
}

// openLink opens the request's link, with its password's cookie if it
// has one.
func (a *API) openLink(w http.ResponseWriter, r *http.Request) (server.LinkEntry, bool) {
	var cookie string
	if c, err := r.Cookie(linkCookie); err == nil {
		cookie = c.Value
	}
	e, err := a.S.OpenLink(r.Context(), r.PathValue("code"), cookie)
	if err != nil {
		a.failLink(w, r, err)
		return e, false
	}
	return e, true
}

// linkPassword checks a link's password, and remembers it in a cookie for
// this link only.
func (a *API) linkPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	code := r.PathValue("code")
	value, until, err := a.S.LinkPassword(r.Context(), code, body.Password)
	if err != nil {
		a.failLink(w, r, err)
		return
	}
	if value != "" {
		http.SetCookie(w, &http.Cookie{
			Name: linkCookie, Value: value, Path: "/api/l/" + code, HttpOnly: true, Secure: a.SecureCookies,
			SameSite: http.SameSiteLaxMode, Expires: until,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

// linkJSON is what a link opens, for whoever opens it.
type linkJSON struct {
	Name  string    `json:"name"`
	Dir   bool      `json:"dir"`
	Entry entryJSON `json:"entry"`
}

func (a *API) linkInfo(w http.ResponseWriter, r *http.Request) {
	e, ok := a.openLink(w, r)
	if !ok {
		return
	}
	st, err := e.Volume.Stat(e.Context(r.Context()), e.Path)
	if err != nil {
		a.failLink(w, r, server.ErrLinkGone)
		return
	}
	j := entryOut(st, server.IDNames{})
	j.Owner, j.Group, j.Name = "", "", e.Name
	reply(w, http.StatusOK, linkJSON{Name: e.Name, Dir: e.Dir, Entry: j})
}

// inLink runs a file route on what a link opens, as its maker and
// read-only: a folder and what is in it, or a file alone, whatever ?path
// says. Downloads -- files not shown in the page, and zips -- are counted.
func (a *API) inLink(h func(http.ResponseWriter, *http.Request, place), folderOnly, counted bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e, ok := a.openLink(w, r)
		if !ok {
			return
		}
		r = r.WithContext(e.Context(r.Context()))
		pl := place{v: e.Volume, root: e.Path, share: e.Name}
		if !e.Dir {
			if folderOnly {
				fail(w, http.StatusBadRequest, "invalid", "This link is to a file.")
				return
			}
			if p := r.URL.Query().Get("path"); path.Clean("/"+p) != "/" {
				fail(w, http.StatusNotFound, "not_found", "This link is to one file only.")
				return
			}
			pl.root = path.Dir(e.Path)
			q := r.URL.Query()
			q.Set("path", "/"+path.Base(e.Path))
			r.URL.RawQuery = q.Encode()
		}
		if !counted || r.URL.Query().Get("inline") == "1" || !firstByte(r) {
			h(w, r, pl)
			return
		}
		sw := &statusWriter{ResponseWriter: w}
		h(sw, r, pl)
		if sw.status == http.StatusOK || sw.status == http.StatusPartialContent {
			a.S.LinkDownloaded(r.Context(), e.ID)
		}
	}
}

// firstByte reports whether a request asks for its file from the start:
// a download resumed, or read in ranges, counts once.
func firstByte(r *http.Request) bool {
	rg := r.Header.Get("Range")
	return rg == "" || strings.HasPrefix(rg, "bytes=0-")
}
