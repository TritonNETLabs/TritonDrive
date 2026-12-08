package httpapi

import (
	"net/http"
	"path"
	"strings"
)

// Copies (ADR-0062). In a volume or share a copy shares the blocks of
// what it copies, so it takes no time whatever the size. An administrator
// may copy out of a snapshot into the live volume, and into another
// volume: in the background, as a job the Copies page follows.

type copyJSON struct {
	// Path is where the copy went: the name it kept, or a numbered one.
	Path string `json:"path"`
}

// copyTo copies a file or folder into a folder. With ?snapshot=id, an
// administrator copies it out of that snapshot into the live volume. With
// volume, another volume, an administrator starts a copy of from and
// sources into that volume's folder into, in the background (202).
func (a *API) copyTo(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		From    string   `json:"from"`
		Sources []string `json:"sources"`
		Into    string   `json:"into"`
		Volume  string   `json:"volume"`
	}
	if pl.readOnly(w) || !decode(w, r, &body) {
		return
	}
	if body.Volume != "" && body.Volume != pl.v.Name() {
		if pl.share != "" {
			fail(w, http.StatusBadRequest, "invalid", "Copies stay in the share.")
			return
		}
		sources := body.Sources
		if body.From != "" {
			sources = append([]string{body.From}, sources...)
		}
		job, err := a.S.StartCopy(r.Context(), userOf(r).Name, pl.v, sources, body.Volume, body.Into)
		a.respond(w, r, http.StatusAccepted, job, err)
		return
	}
	if path.Clean("/"+body.From) == "/" {
		fail(w, http.StatusBadRequest, "invalid", "Name a file or folder to copy.")
		return
	}
	from, err := pl.at(r, body.From, false) // a link is copied, not what it leads to
	if err != nil {
		a.fail(w, r, pl.said(err, body.From))
		return
	}
	// Where the copy goes is in the live volume, even from a snapshot.
	dst := pl
	snap, inSnapshot := pl.v.SnapshotInfo()
	if inSnapshot {
		live, err := a.S.Volume(r.Context(), pl.v.Name())
		if err != nil {
			a.fail(w, r, err)
			return
		}
		dst.v = live
	}
	into, err := dst.at(r, body.Into, true)
	if err != nil {
		a.fail(w, r, pl.said(err, body.Into))
		return
	}
	if !inSnapshot && (into == from || strings.HasPrefix(into, from+"/")) {
		fail(w, http.StatusBadRequest, "invalid", "A folder can't be copied into itself.")
		return
	}
	to, err := pl.v.Copy(r.Context(), from, into)
	if err != nil {
		a.fail(w, r, pl.said(err, body.From))
		return
	}
	if inSnapshot {
		a.S.RecordRestore(r.Context(), pl.v.Name(), snap.ID, from, to, false)
	}
	reply(w, http.StatusOK, copyJSON{Path: dst.shown(to)})
}

// copyJobs lists the copies to other volumes: those running, with their
// progress, and how the last ones ended.
func (a *API) copyJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := a.S.Copies(r.Context())
	a.respond(w, r, http.StatusOK, jobs, err)
}

// cancelCopy stops a copy to another volume; what was copied stays.
func (a *API) cancelCopy(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.CancelCopy(r.Context(), r.PathValue("id")))
}
