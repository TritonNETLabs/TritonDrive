package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Users' and groups' numeric ids (ADR-0026): the owners and groups of files,
// the subjects of ACL entries, and the Unix users and groups Samba acts as.
// Ids come from counters kept as settings and are never given out twice,
// so an ACL entry or a file left by a deleted user never means anyone else.

const (
	// uidSetting holds the last user id given out. Its name is from when
	// only SMB users had one.
	uidSetting = "smb.last-uid"
	// gidSetting holds the last group id given out.
	gidSetting = "groups.last-gid"
	// UIDBase is the first user id, far above the ids a container's own
	// accounts use.
	UIDBase = 100000
	// GIDBase is the first group id, above every user id one node will give.
	GIDBase = 200000
	maxID   = 1<<31 - 2
)

// nextID gives out the next id of a counter.
func nextID(tx systemstore.Tx, setting string, base int64) (int64, error) {
	last, err := counter(tx, setting, base)
	if err != nil {
		return 0, err
	}
	if last >= maxID {
		return 0, fmt.Errorf("server: no ids left (%s)", setting)
	}
	return last + 1, tx.SetSetting(setting, []byte(strconv.FormatInt(last+1, 10)))
}

func counter(tx systemstore.Tx, setting string, base int64) (int64, error) {
	v, ok, err := tx.Setting(setting)
	if err != nil || !ok {
		return base, err
	}
	last, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("server: setting %s: %w", setting, err)
	}
	return max(last, base), nil
}

// newUser adds a user with a new user id.
func newUser(tx systemstore.Tx, u systemstore.User) (int64, systemstore.User, error) {
	uid, err := nextID(tx, uidSetting, UIDBase)
	if err != nil {
		return 0, u, err
	}
	u.UID = uid
	id, err := tx.CreateUser(u)
	return id, u, err
}

// ensureIDs gives every user and group without an id one, after the
// counters have moved past every id in use: users from before ids were for
// everyone, and those a pool import took an id from.
func (s *Server) ensureIDs(ctx context.Context) error {
	return s.update(ctx, func(tx systemstore.Tx) error {
		users, err := tx.Users()
		if err != nil {
			return err
		}
		if err := raise(tx, uidSetting, UIDBase, users, func(u systemstore.User) int64 { return u.UID }); err != nil {
			return err
		}
		for _, u := range users {
			if u.UID > 0 {
				continue
			}
			uid, err := nextID(tx, uidSetting, UIDBase)
			if err != nil {
				return err
			}
			if err := tx.SetUserUID(u.ID, uid); err != nil {
				return err
			}
		}
		groups, err := tx.Groups()
		if err != nil {
			return err
		}
		if err := raise(tx, gidSetting, GIDBase, groups, func(g systemstore.Group) int64 { return g.GID }); err != nil {
			return err
		}
		for _, g := range groups {
			if g.GID > 0 {
				continue
			}
			// A group whose id an import took: made again with a new one.
			gid, err := nextID(tx, gidSetting, GIDBase)
			if err != nil {
				return err
			}
			if err := tx.DeleteGroup(g.Name); err != nil {
				return err
			}
			g.GID = gid
			if _, err := tx.CreateGroup(g); err != nil {
				return err
			}
		}
		return nil
	})
}

// raise moves a counter past the largest id in use.
func raise[T any](tx systemstore.Tx, setting string, base int64, all []T, id func(T) int64) error {
	last, err := counter(tx, setting, base)
	if err != nil {
		return err
	}
	top := last
	for _, x := range all {
		top = max(top, id(x))
	}
	if top == last {
		return nil
	}
	return tx.SetSetting(setting, []byte(strconv.FormatInt(top, 10)))
}

// ---- Groups -----------------------------------------------------------------------

// Group is a set of users that permissions can name.
type Group struct {
	Name    string    `json:"name"`
	GID     int64     `json:"gid"`
	Members []string  `json:"members"`
	Created time.Time `json:"created"`
}

func toGroup(g systemstore.Group) Group {
	m := g.Members
	if m == nil {
		m = []string{}
	}
	return Group{Name: g.Name, GID: g.GID, Members: m, Created: g.Created}
}

func validGroup(name string) error {
	if !userName.MatchString(name) {
		return invalid("group names are 1-32 lower-case letters, digits, dots, hyphens and underscores, starting with a letter or digit")
	}
	return nil
}

func cleanMembers(members []string) []string {
	out := slices.Clone(members)
	slices.Sort(out)
	return slices.Compact(out)
}

// Groups lists every group by name, with its members.
func (s *Server) Groups(ctx context.Context) ([]Group, error) {
	out := []Group{}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		all, err := tx.Groups()
		for _, g := range all {
			out = append(out, toGroup(g))
		}
		return err
	})
	return out, err
}

// CreateGroup adds a group with a new group id.
func (s *Server) CreateGroup(ctx context.Context, name string, members []string) (Group, error) {
	if err := validGroup(name); err != nil {
		return Group{}, err
	}
	g := systemstore.Group{Name: name, Members: cleanMembers(members), Created: time.Unix(0, s.now().UnixNano()).UTC()}
	err := s.update(ctx, func(tx systemstore.Tx) error {
		gid, err := nextID(tx, gidSetting, GIDBase)
		if err != nil {
			return err
		}
		g.GID = gid
		_, err = tx.CreateGroup(g)
		return err
	})
	switch {
	case errors.Is(err, systemstore.ErrExists):
		return Group{}, fmt.Errorf("%w: group %s exists", ErrConflict, name)
	case errors.Is(err, systemstore.ErrNotFound):
		return Group{}, invalid("%v", err)
	case err != nil:
		return Group{}, err
	}
	s.changes.notify()
	s.Record(ctx, Entry{Area: AreaUsers, Action: "group.add", Text: "Added group " + name + ".", Changes: []Change{{What: "Members", To: list(g.Members)}}})
	return toGroup(g), nil
}

// SetGroupMembers replaces a group's members.
func (s *Server) SetGroupMembers(ctx context.Context, name string, members []string) (Group, error) {
	var g, was systemstore.Group
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		if was, err = tx.Group(name); err != nil {
			return err
		}
		if err := tx.SetGroupMembers(name, cleanMembers(members)); err != nil {
			if errors.Is(err, systemstore.ErrNotFound) {
				return invalid("%v", err)
			}
			return err
		}
		g, err = tx.Group(name)
		return err
	})
	if err != nil {
		return Group{}, err
	}
	s.changes.notify()
	var c changes
	c.add("Members", list(was.Members), list(g.Members))
	if len(c) == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaUsers, Action: "group.change", Text: "Changed group " + name + "'s members.", Changes: c})
	}
	return toGroup(g), nil
}

// DeleteGroup removes a group. Its id is not given out again, so entries
// naming it in permissions grant nobody.
func (s *Server) DeleteGroup(ctx context.Context, name string) error {
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.DeleteGroup(name) }); err != nil {
		return err
	}
	s.changes.notify()
	s.Record(ctx, Entry{Area: AreaUsers, Action: "group.delete", Text: "Deleted group " + name + "."})
	return nil
}

// IDNames maps user and group ids to names, for showing owners and
// permissions.
type IDNames struct {
	Users, Groups map[int64]string
}

// UserID and GroupID return the id of a user or group by name.
func (n IDNames) UserID(name string) (int64, bool)  { return find(n.Users, name) }
func (n IDNames) GroupID(name string) (int64, bool) { return find(n.Groups, name) }

func find(m map[int64]string, name string) (int64, bool) {
	for id, n := range m {
		if n == name {
			return id, true
		}
	}
	return 0, false
}

// Names returns every user's and group's name by id.
func (s *Server) Names(ctx context.Context) (IDNames, error) {
	n := IDNames{Users: map[int64]string{}, Groups: map[int64]string{}}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		users, err := tx.Users()
		if err != nil {
			return err
		}
		for _, u := range users {
			if u.UID > 0 {
				n.Users[u.UID] = u.Name
			}
		}
		groups, err := tx.Groups()
		for _, g := range groups {
			n.Groups[g.GID] = g.Name
		}
		return err
	})
	return n, err
}
