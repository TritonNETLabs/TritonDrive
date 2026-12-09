package httpapi

import (
	"fmt"
	"net/http"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Owners, groups and ACLs in the file browser (ADR-0026). Administrators
// see and change them; the file browser acts as the server, which no ACL
// keeps out, so an administrator can always put things right.

// idJSON is a user or group: its id, and its name if it still exists.
type idJSON struct {
	ID   int64  `json:"id"`
	Name string `json:"name,omitempty"`
}

// aceJSON is an ACL entry. Users and groups are named by name when saving,
// or by id for one that no longer exists.
type aceJSON struct {
	Type string `json:"type"` // allow or deny
	// Kind is user, group, owner (CREATOR OWNER when inherited only),
	// owning_group or everyone.
	Kind   string `json:"kind"`
	ID     int64  `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Rights uint32 `json:"rights"`
	// Files and Folders pass the entry on; OneLevel only to what is made
	// directly inside; InheritOnly keeps it off the folder it is on.
	Files       bool `json:"files,omitempty"`
	Folders     bool `json:"folders,omitempty"`
	OneLevel    bool `json:"one_level,omitempty"`
	InheritOnly bool `json:"inherit_only,omitempty"`
	Inherited   bool `json:"inherited,omitempty"`
}

type aclJSON struct {
	// Protected stops inheritance from the folder above.
	Protected bool      `json:"protected"`
	Entries   []aceJSON `json:"entries"`
}

type permissionsJSON struct {
	Owner *idJSON  `json:"owner"`
	Group *idJSON  `json:"group"`
	ACL   *aclJSON `json:"acl"` // null: no ACL, everyone the share lets in may do anything
}

var kinds = map[acl.Kind]string{acl.User: "user", acl.Group: "group", acl.Owner: "owner", acl.OwningGroup: "owning_group", acl.Everyone: "everyone"}

func badRequest(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{server.ErrInvalid}, args...)...)
}

func idOut(id int64, names map[int64]string) *idJSON {
	if id == 0 {
		return nil
	}
	return &idJSON{ID: id, Name: names[id]}
}

func aclOut(a *acl.ACL, names server.IDNames) *aclJSON {
	if a == nil {
		return nil
	}
	out := &aclJSON{Protected: a.Flags&acl.Protected != 0, Entries: []aceJSON{}}
	for _, e := range a.Entries {
		j := aceJSON{Type: "allow", Kind: kinds[e.Kind], ID: e.ID, Rights: uint32(e.Mask),
			Files: e.Flags&acl.FileInherit != 0, Folders: e.Flags&acl.DirInherit != 0, OneLevel: e.Flags&acl.NoPropagate != 0,
			InheritOnly: e.Flags&acl.InheritOnly != 0, Inherited: e.Flags&acl.Inherited != 0}
		if e.Deny {
			j.Type = "deny"
		}
		switch e.Kind {
		case acl.User:
			j.Name = names.Users[e.ID]
		case acl.Group:
			j.Name = names.Groups[e.ID]
		}
		out.Entries = append(out.Entries, j)
	}
	return out
}

func aclIn(j *aclJSON, names server.IDNames) (*acl.ACL, error) {
	a := &acl.ACL{Flags: acl.AutoInherited}
	if j.Protected {
		a.Flags |= acl.Protected
	}
	for i, e := range j.Entries {
		var x acl.Entry
		switch e.Type {
		case "allow":
		case "deny":
			x.Deny = true
		default:
			return nil, badRequest("entry %d: the type is allow or deny", i+1)
		}
		found := false
		for k, name := range kinds {
			if name == e.Kind {
				x.Kind, found = k, true
			}
		}
		if !found {
			return nil, badRequest("entry %d: unknown kind %q", i+1, e.Kind)
		}
		x.ID = e.ID
		if e.Name != "" {
			var ok bool
			switch x.Kind {
			case acl.User:
				x.ID, ok = names.UserID(e.Name)
			case acl.Group:
				x.ID, ok = names.GroupID(e.Name)
			}
			if !ok {
				return nil, badRequest("entry %d: no %s called %s", i+1, e.Kind, e.Name)
			}
		}
		x.Mask = acl.Mask(e.Rights)
		if e.Files {
			x.Flags |= acl.FileInherit
		}
		if e.Folders {
			x.Flags |= acl.DirInherit
		}
		if e.OneLevel {
			x.Flags |= acl.NoPropagate
		}
		if e.InheritOnly {
			x.Flags |= acl.InheritOnly
		}
		if e.Inherited {
			x.Flags |= acl.Inherited
		}
		a.Entries = append(a.Entries, x)
	}
	if err := a.Validate(); err != nil {
		return nil, badRequest("%v", err)
	}
	return a, nil
}

// permissions shows an entry's owner, group and ACL; ?snapshot= as it was.
func (a *API) permissions(w http.ResponseWriter, r *http.Request) {
	v, ok := a.volume(w, r)
	if !ok {
		return
	}
	p, err := at(r, v, r.URL.Query().Get("path"), false)
	var perm vfs.Permissions
	if err == nil {
		perm, err = v.Permissions(r.Context(), p)
	}
	var names server.IDNames
	if err == nil {
		names, err = a.S.Names(r.Context())
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	reply(w, http.StatusOK, permissionsJSON{Owner: idOut(perm.Owner, names.Users), Group: idOut(perm.Group, names.Groups), ACL: aclOut(perm.ACL, names)})
}

// setPermissions changes an entry's owner and group (by name; "" for
// none), and its ACL: replaced, removed, or -- with replace_below, for a
// folder -- passed down to everything below, replacing theirs.
func (a *API) setPermissions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Owner        *string  `json:"owner"`
		Group        *string  `json:"group"`
		ACL          *aclJSON `json:"acl"`
		RemoveACL    bool     `json:"remove_acl"`
		ReplaceBelow bool     `json:"replace_below"`
	}
	v, ok := a.volume(w, r)
	if !ok || !decode(w, r, &body) {
		return
	}
	names, err := a.S.Names(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	p, err := at(r, v, r.URL.Query().Get("path"), false)
	var perm vfs.Permissions
	if err == nil {
		perm, err = v.Permissions(r.Context(), p)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	owner, group := perm.Owner, perm.Group
	if body.Owner != nil {
		if owner, ok = names.UserID(*body.Owner); !ok && *body.Owner != "" {
			fail(w, http.StatusBadRequest, "invalid", "no user called "+*body.Owner)
			return
		}
	}
	if body.Group != nil {
		if group, ok = names.GroupID(*body.Group); !ok && *body.Group != "" {
			fail(w, http.StatusBadRequest, "invalid", "no group called "+*body.Group)
			return
		}
	}
	var next *acl.ACL
	if body.ACL != nil {
		if next, err = aclIn(body.ACL, names); err != nil {
			a.fail(w, r, err)
			return
		}
	}
	if err := v.Chown(r.Context(), p, owner, group); err != nil {
		a.fail(w, r, err)
		return
	}
	switch {
	case body.ACL == nil && !body.RemoveACL:
	case body.ReplaceBelow:
		err = v.SetACLTree(r.Context(), p, next)
	default:
		err = v.SetACL(r.Context(), p, next)
	}
	if err == nil {
		a.recordPermissions(r, v.Name(), p, perm, owner, group, next, body.ACL != nil || body.RemoveACL, body.ReplaceBelow, names)
	}
	a.respond(w, r, 0, nil, err)
}

// ---- Groups -----------------------------------------------------------------------

func (a *API) groups(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Groups(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) createGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string   `json:"name"`
		Members []string `json:"members"`
	}
	if decode(w, r, &body) {
		v, err := a.S.CreateGroup(r.Context(), body.Name, body.Members)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) setGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Members []string `json:"members"`
	}
	if decode(w, r, &body) {
		v, err := a.S.SetGroupMembers(r.Context(), r.PathValue("name"), body.Members)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) deleteGroup(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteGroup(r.Context(), r.PathValue("name")))
}
