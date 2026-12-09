package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// Public links (ADR-0061): an entry of a volume that anyone with the
// link's address may see, read-only, as the user who made it, with their
// rights at that moment. Links are off until an administrator turns them
// on; users make them in shares that allow it, administrators anywhere.

const (
	// settingLinks is "on" while links work.
	settingLinks = "public_links"
	// LinkDays is how long a new link works unless its maker says.
	LinkDays = 30
	// linkCookieFor is how long a link's password is remembered.
	linkCookieFor = 12 * time.Hour
	// linkTouch is how often a link's last use is written.
	linkTouch = time.Minute
	// linkCodeBytes is how random a link's code is: 128 bits.
	linkCodeBytes = 16
)

// What opening a link may say, besides refusing too many wrong passwords.
var (
	ErrLinkGone        = errors.New("this link no longer exists")
	ErrLinkExpired     = errors.New("this link has expired")
	ErrLinkPassword    = errors.New("this link needs its password")
	ErrLinkWrong       = errors.New("wrong password")
	ErrLinkUnavailable = errors.New("this link isn't available now; try again later")
	// errLinkOff is a link whose share no longer lets users make links.
	errLinkOff = fmt.Errorf("%w: its share allows no links now", ErrLinkGone)
)

// Link is a public link as its maker and administrators see it.
type Link struct {
	ID int64 `json:"id"`
	// URL is the link's address, for its maker only: relative when the
	// node's public URL is unknown.
	URL string `json:"url,omitempty"`
	By  string `json:"by"`
	// Share is the share it was made in; Volume, the volume of one an
	// administrator made on a volume.
	Share  string `json:"share,omitempty"`
	Volume string `json:"volume,omitempty"`
	// Path is where the entry is now, in its share or volume; "" once it
	// is gone.
	Path      string    `json:"path,omitempty"`
	Name      string    `json:"name"`
	Dir       bool      `json:"dir"`
	Password  bool      `json:"password"`
	Expires   time.Time `json:"expires,omitzero"`
	Created   time.Time `json:"created"`
	Downloads int64     `json:"downloads"`
	LastUsed  time.Time `json:"last_used,omitzero"`
	// State is "open"; "expired"; "gone" when the entry is in the trash
	// or deleted, or its maker can no longer read it; "off" when links
	// are off for the node or the share; "unavailable" while its private
	// volume is locked.
	State string `json:"state"`
}

// LinkRequest makes a link, or changes one.
type LinkRequest struct {
	// Share and Path name the entry as the maker sees it in one of their
	// shares; administrators may name a Volume instead.
	Share  string `json:"share,omitempty"`
	Volume string `json:"volume,omitempty"`
	Path   string `json:"path,omitempty"`
	// Password protects the link; "" removes it. Left out, a new link has
	// none and a changed one keeps its own.
	Password *string `json:"password,omitempty"`
	// Expires is when the link stops working, and Never keeps it working.
	// Left out, a new link works for LinkDays and a changed one keeps its
	// date.
	Expires *time.Time `json:"expires,omitempty"`
	Never   bool       `json:"never,omitempty"`
}

// LinkEntry is what an open link shows: an entry of a volume, seen by
// Actor.
type LinkEntry struct {
	ID     int64 // the link's
	Name   string
	Dir    bool
	Volume *vfs.Volume
	Path   string // where the entry is in the volume
	Actor  vfs.Actor
}

// Context returns ctx acting as the link's maker.
func (t LinkEntry) Context(ctx context.Context) context.Context { return vfs.WithActor(ctx, t.Actor) }

// links is what the server keeps in memory for links.
type links struct {
	once sync.Once
	key  [32]byte // signs the cookies of links' passwords; new on each start
	mu   sync.Mutex
	used map[int64]time.Time // when each link's use was last written
}

func (s *Server) linkKey() []byte {
	s.links.once.Do(func() { rand.Read(s.links.key[:]) })
	return s.links.key[:]
}

// LinksOn says whether links work on this node.
func (s *Server) LinksOn(ctx context.Context) (bool, error) {
	v, ok, err := s.setting(ctx, settingLinks)
	return ok && string(v) == "on", err
}

// SetLinksOn turns links on or off. Off, every link stops working and
// none can be made, but they are kept.
func (s *Server) SetLinksOn(ctx context.Context, on bool) error {
	was, err := s.LinksOn(ctx)
	if err != nil {
		return err
	}
	if was == on {
		s.unchanged(ctx)
		return nil
	}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		if on {
			return tx.SetSetting(settingLinks, []byte("on"))
		}
		return tx.DeleteSetting(settingLinks)
	})
	if err != nil {
		return err
	}
	if on {
		s.Record(ctx, Entry{Area: AreaShares, Action: "links.on", Text: "Turned public links on."})
	} else {
		s.Record(ctx, Entry{Area: AreaShares, Action: "links.off", Text: "Turned public links off: no link works until they are on again."})
	}
	return nil
}

// newLinkCode is the code in a link's address: 128 random bits.
func newLinkCode() string {
	b := make([]byte, linkCodeBytes)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func linkHash(code string) []byte {
	h := sha256.Sum256([]byte(code))
	return h[:]
}

// linkURL is a link's address.
func (s *Server) linkURL(code string) string {
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/l/" + code
}

// expiry is when a link made or changed with req stops working.
func (s *Server) expiry(req LinkRequest, was time.Time) (time.Time, error) {
	switch {
	case req.Never:
		return time.Time{}, nil
	case req.Expires == nil:
		return was, nil
	case !req.Expires.After(s.now()):
		return time.Time{}, invalid("pick an expiry date in the future")
	}
	return req.Expires.UTC(), nil
}

// CreateLink makes a link to an entry user may read: in one of their
// shares that allows links, or, for administrators, in a volume.
func (s *Server) CreateLink(ctx context.Context, user string, req LinkRequest) (Link, error) {
	if on, err := s.LinksOn(ctx); err != nil {
		return Link{}, err
	} else if !on {
		return Link{}, plainError{"Public links are off. An administrator can turn them on in Settings.", ErrConflict}
	}
	expires, err := s.expiry(req, s.now().Add(LinkDays*24*time.Hour))
	if err != nil {
		return Link{}, err
	}
	var hash []byte
	if req.Password != nil && *req.Password != "" {
		if hash, err = s.hash(*req.Password); err != nil {
			return Link{}, err
		}
	}
	t, shareID, err := s.toLink(ctx, user, req)
	if err != nil {
		return Link{}, err
	}
	rec, ok, err := s.poolRecord(ctx)
	if err == nil && !ok {
		err = ErrNoPool
	}
	if err != nil {
		return Link{}, err
	}
	code := newLinkCode()
	sealed, err := s.seal(ctx, []byte(code))
	if err != nil {
		return Link{}, err
	}
	l := systemstore.Link{Hash: linkHash(code), Code: sealed, ShareID: shareID, Share: req.Share, Volume: t.Volume.Name(), Pool: rec.PoolID,
		Inode: t.ID, Name: t.Name, Dir: t.Dir, Password: hash, Expires: expires, Created: s.now()}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if err != nil {
			return err
		}
		l.UserID, l.User = u.ID, u.Name
		l.ID, err = tx.CreateLink(l)
		return err
	})
	if err != nil {
		return Link{}, err
	}
	var c changes
	c.add("Password", "", yesNo(len(hash) > 0))
	c.add("Expires", "", expiresText(expires))
	s.Record(ctx, Entry{Area: AreaShares, Action: "link.add", Text: "Made a public link to " + linkWhere(l, req.Path) + ".", About: user, Changes: c})
	return s.linkOut(ctx, l, user, true), nil
}

// linkWhere says what a link opens: a path in a share or a volume.
func linkWhere(l systemstore.Link, p string) string {
	p = path.Clean("/" + p)
	if l.ShareID != 0 {
		return p + " in share " + l.Share
	}
	return p + " in volume " + l.Volume
}

func expiresText(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

// toLink finds the entry a link is to be made to, as user sees it, and
// checks they may read it. A link to a symbolic link is to what it
// leads to.
func (s *Server) toLink(ctx context.Context, user string, req LinkRequest) (t LinkEntry, shareID int64, err error) {
	switch {
	case req.Share != "":
		var gs []adapter.Grant
		if gs, err = s.Grants(ctx, user); err != nil {
			return t, 0, err
		}
		i := slices.IndexFunc(gs, func(g adapter.Grant) bool { return g.Share == req.Share })
		if i < 0 {
			return t, 0, fmt.Errorf("%w: you have no share named %q", ErrNotFound, req.Share)
		}
		g := gs[i]
		if !g.Links {
			return t, 0, plainError{"Share " + g.Share + " doesn't let its users make public links.", ErrDenied}
		}
		t.Volume, t.Actor, shareID = g.Volume, g.Actor, g.ID
		t.Actor.Protocol = "web"
		t.Path, err = g.Volume.Resolve(t.Context(ctx), g.Root, req.Path, true)
		if err == nil && t.Path == path.Clean("/"+g.Root) {
			t.Name = g.Share
		}
	case req.Volume != "":
		var u systemstore.User
		if err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(user); return err }); err != nil {
			return t, 0, err
		}
		if !u.Admin {
			return t, 0, plainError{"Only administrators may make links in a volume: make yours in a share.", ErrDenied}
		}
		if t.Volume, err = s.Volume(ctx, req.Volume); err != nil {
			return t, 0, err
		}
		t.Actor = vfs.Actor{User: u.UID, System: true, Protocol: "web"}
		t.Path, err = t.Volume.Resolve(t.Context(ctx), "/", req.Path, true)
		if err == nil && t.Path == "/" {
			t.Name = req.Volume
		}
	default:
		return t, 0, invalid("name the share, or the volume, the link is in")
	}
	if err != nil {
		return t, 0, err
	}
	e, err := t.Volume.Stat(t.Context(ctx), t.Path)
	if err != nil {
		return t, 0, err
	}
	if m, err := t.Volume.AccessID(t.Context(ctx), e.ID); err != nil {
		return t, 0, err
	} else if m&acl.ReadData == 0 {
		return t, 0, &fs.PathError{Op: "link", Path: path.Clean("/" + req.Path), Err: fs.ErrPermission}
	}
	t.ID, t.Dir = e.ID, e.IsDir
	if t.Name == "" {
		t.Name = e.Name
	}
	return t, shareID, nil
}

// linkTarget finds what a link opens now, as its maker sees it.
func (s *Server) linkTarget(ctx context.Context, l systemstore.Link) (LinkEntry, error) {
	t := LinkEntry{ID: l.ID, Dir: l.Dir}
	if s.Locked() {
		return t, ErrLinkUnavailable
	}
	f, err := s.FS()
	if err != nil {
		return t, ErrLinkGone
	}
	rec, ok, err := s.poolRecord(ctx)
	if err != nil {
		return t, err
	}
	if !ok || rec.PoolID != l.Pool {
		return t, ErrLinkGone
	}
	root := "/"
	if l.ShareID != 0 {
		gs, err := s.Grants(ctx, l.User)
		if err != nil {
			return t, err
		}
		i := slices.IndexFunc(gs, func(g adapter.Grant) bool { return g.ID == l.ShareID })
		if i < 0 {
			return t, ErrLinkGone
		}
		if !gs[i].Links {
			return t, errLinkOff
		}
		t.Volume, t.Actor, root = gs[i].Volume, gs[i].Actor, path.Clean("/"+gs[i].Root)
		t.Actor.Protocol = "web"
	} else {
		var u systemstore.User
		err := s.view(ctx, func(tx systemstore.Tx) (err error) { u, err = tx.UserByName(l.User); return err })
		if errors.Is(err, systemstore.ErrNotFound) || (err == nil && !u.Admin) {
			return t, ErrLinkGone
		}
		if err != nil {
			return t, err
		}
		if t.Volume, err = f.Volume(ctx, l.Volume); err != nil {
			return t, ErrLinkGone
		}
		t.Actor = vfs.Actor{User: u.UID, System: true, Protocol: "web"}
	}
	if t.Volume.Locked() {
		return t, ErrLinkUnavailable
	}
	actx := t.Context(ctx)
	p, err := t.Volume.PathOf(actx, l.Inode)
	switch {
	case errors.Is(err, vfs.ErrVolumeLocked):
		return t, ErrLinkUnavailable
	case errors.Is(err, fs.ErrNotExist):
		return t, ErrLinkGone
	case err != nil:
		return t, err
	}
	// In the trash, or moved out of the share.
	if vfs.InArea(p) || (root != "/" && p != root && !strings.HasPrefix(p, root+"/")) {
		return t, ErrLinkGone
	}
	if m, err := t.Volume.AccessID(actx, l.Inode); err != nil || m&acl.ReadData == 0 {
		return t, ErrLinkGone
	}
	t.Path, t.Name = p, path.Base(p)
	if p == root {
		t.Name = l.Name
	}
	return t, nil
}

// linkByCode finds a link by the code in its address, if it works.
func (s *Server) linkByCode(ctx context.Context, code string) (systemstore.Link, error) {
	var l systemstore.Link
	if s.Locked() {
		return l, ErrLinkUnavailable
	}
	if on, err := s.LinksOn(ctx); err != nil {
		return l, err
	} else if !on || len(code) != base64.RawURLEncoding.EncodedLen(linkCodeBytes) {
		return l, ErrLinkGone
	}
	err := s.view(ctx, func(tx systemstore.Tx) (err error) { l, err = tx.LinkByHash(linkHash(code)); return err })
	if errors.Is(err, systemstore.ErrNotFound) {
		return l, ErrLinkGone
	}
	if err != nil {
		return l, err
	}
	if !l.Expires.IsZero() && !s.now().Before(l.Expires) {
		return l, ErrLinkExpired
	}
	return l, nil
}

// OpenLink opens a link by the code in its address. A link with a
// password needs cookie, from LinkPassword.
func (s *Server) OpenLink(ctx context.Context, code, cookie string) (LinkEntry, error) {
	l, err := s.linkByCode(ctx, code)
	if err != nil {
		return LinkEntry{}, err
	}
	if len(l.Password) > 0 && !s.linkCookieOK(l, cookie) {
		return LinkEntry{}, ErrLinkPassword
	}
	t, err := s.linkTarget(ctx, l)
	if err == nil {
		s.usedLink(ctx, l.ID, 0)
	}
	return t, err
}

// LinkPassword checks a link's password and returns a cookie that opens
// it, with when that stops; "" for a link without one. Wrong passwords
// count towards sign-in protection (ADR-0057), by address.
func (s *Server) LinkPassword(ctx context.Context, code, password string) (string, time.Time, error) {
	l, err := s.linkByCode(ctx, code)
	if err != nil || len(l.Password) == 0 {
		return "", time.Time{}, err
	}
	if err := s.refuseGuessing(ctx, "", password); err != nil {
		return "", time.Time{}, err
	}
	if bcrypt.CompareHashAndPassword(l.Password, []byte(password)) != nil {
		s.wrongPassword(ctx, "", password)
		return "", time.Time{}, ErrLinkWrong
	}
	until := s.now().Add(linkCookieFor)
	return s.linkCookie(l, until), until, nil
}

// linkCookie is the cookie that opens a link with a password until a
// time: signed with a key kept in memory, and bound to the password, so a
// new password or a restart asks again.
func (s *Server) linkCookie(l systemstore.Link, until time.Time) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(until.Unix()))
	m := hmac.New(sha256.New, s.linkKey())
	fmt.Fprintf(m, "link %d %d ", l.ID, until.Unix())
	m.Write(l.Password)
	return base64.RawURLEncoding.EncodeToString(append(b[:], m.Sum(nil)[:16]...))
}

func (s *Server) linkCookieOK(l systemstore.Link, cookie string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(cookie)
	if err != nil || len(raw) != 24 {
		return false
	}
	until := time.Unix(int64(binary.BigEndian.Uint64(raw[:8])), 0)
	if now := s.now(); !now.Before(until) || until.Sub(now) > linkCookieFor+time.Minute {
		return false
	}
	return hmac.Equal([]byte(s.linkCookie(l, until)), []byte(cookie))
}

// usedLink records that a link was opened, at most once a minute, and
// counts downloads.
func (s *Server) usedLink(ctx context.Context, id, downloads int64) {
	now := s.now()
	s.links.mu.Lock()
	if s.links.used == nil {
		s.links.used = map[int64]time.Time{}
	}
	write := downloads > 0 || now.Sub(s.links.used[id]) >= linkTouch
	if write {
		s.links.used[id] = now
	}
	s.links.mu.Unlock()
	if !write {
		return
	}
	// Not s.update: a use changes nobody's access.
	err := s.sys.Update(context.WithoutCancel(ctx), func(tx systemstore.Tx) error { return tx.UseLink(id, now, downloads) })
	if err != nil && !errors.Is(err, systemstore.ErrNotFound) {
		s.log.Warn("links: recording a use", "link", id, "err", err)
	}
}

// LinkDownloaded counts a download through a link: a file, or a zip.
func (s *Server) LinkDownloaded(ctx context.Context, id int64) { s.usedLink(ctx, id, 1) }

// Links lists links: viewer's own, or with all everyone's, for
// administrators. Only their own come with their addresses.
func (s *Server) Links(ctx context.Context, viewer string, all bool) ([]Link, error) {
	on, err := s.LinksOn(ctx)
	if err != nil {
		return nil, err
	}
	var rows []systemstore.Link
	err = s.view(ctx, func(tx systemstore.Tx) error {
		var id int64
		if !all {
			u, err := tx.UserByName(viewer)
			if err != nil {
				return err
			}
			id = u.ID
		}
		rows, err = tx.Links(id)
		return err
	})
	out := []Link{}
	for _, l := range rows {
		out = append(out, s.linkOut(ctx, l, viewer, on))
	}
	return out, err
}

// linkOut is a link as viewer sees it, with its state now.
func (s *Server) linkOut(ctx context.Context, l systemstore.Link, viewer string, on bool) Link {
	j := Link{ID: l.ID, By: l.User, Share: l.Share, Name: l.Name, Dir: l.Dir, Password: len(l.Password) > 0,
		Expires: l.Expires, Created: l.Created, Downloads: l.Downloads, LastUsed: l.Used}
	if l.ShareID == 0 {
		j.Volume = l.Volume
	}
	if l.User == viewer {
		if code, err := s.unseal(ctx, l.Code); err == nil {
			j.URL = s.linkURL(string(code))
		} else {
			s.log.Warn("links: a link's code doesn't unseal", "link", l.ID, "err", err)
		}
	}
	t, err := s.linkTarget(ctx, l)
	switch {
	case err == nil:
		j.Path = t.Path
		if l.ShareID != 0 {
			j.Path = s.inShare(ctx, l, t.Path)
		}
		j.State = "open"
		if !l.Expires.IsZero() && !s.now().Before(l.Expires) {
			j.State = "expired"
		}
	case errors.Is(err, errLinkOff):
		j.State = "off"
	case errors.Is(err, ErrLinkUnavailable):
		j.State = "unavailable"
	default:
		j.State = "gone"
	}
	if !on {
		j.State = "off"
	}
	return j
}

// inShare is where p, in a link's volume, is in the link's share.
func (s *Server) inShare(ctx context.Context, l systemstore.Link, p string) string {
	gs, _ := s.Grants(ctx, l.User)
	for _, g := range gs {
		if g.ID == l.ShareID {
			return path.Join("/", strings.TrimPrefix(p, path.Clean("/"+g.Root)))
		}
	}
	return ""
}

// ChangeLink changes one of user's links: its password and expiry.
func (s *Server) ChangeLink(ctx context.Context, user string, id int64, req LinkRequest) (Link, error) {
	var l systemstore.Link
	if err := s.view(ctx, func(tx systemstore.Tx) (err error) { l, err = tx.Link(id); return err }); err != nil {
		return Link{}, err
	}
	if l.User != user {
		return Link{}, fmt.Errorf("%w: link %d", ErrNotFound, id)
	}
	expires, err := s.expiry(req, l.Expires)
	if err != nil {
		return Link{}, err
	}
	hash, changed := l.Password, false
	if req.Password != nil {
		hash, changed = nil, len(l.Password) > 0
		if *req.Password != "" {
			if hash, err = s.hash(*req.Password); err != nil {
				return Link{}, err
			}
			changed = true
		}
	}
	if err := s.update(ctx, func(tx systemstore.Tx) error { return tx.SetLink(id, hash, expires) }); err != nil {
		return Link{}, err
	}
	var c changes
	if was, now := yesNo(len(l.Password) > 0), yesNo(len(hash) > 0); was != now {
		c.add("Password", was, now)
	} else if changed {
		c.add("Password", "yes", "a new one")
	}
	c.add("Expires", expiresText(l.Expires), expiresText(expires))
	if len(c) == 0 {
		s.unchanged(ctx)
	} else {
		s.Record(ctx, Entry{Area: AreaShares, Action: "link.change", Text: "Changed the public link to " + l.Name + ".", About: user, Changes: c})
	}
	l.Password, l.Expires = hash, expires
	on, _ := s.LinksOn(ctx)
	return s.linkOut(ctx, l, user, on), nil
}

// DeleteLink removes a link, which stops working at once. With user set,
// the link must be theirs; "" removes anyone's, for administrators.
func (s *Server) DeleteLink(ctx context.Context, user string, id int64) error {
	var l systemstore.Link
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		if l, err = tx.Link(id); err != nil {
			return err
		}
		if user != "" && l.User != user {
			return fmt.Errorf("%w: link %d", systemstore.ErrNotFound, id)
		}
		return tx.DeleteLink(id)
	})
	if err == nil {
		s.Record(ctx, Entry{Area: AreaShares, Action: "link.delete", Text: "Removed the public link to " + l.Name + forUser(ctx, l.User) + ".", About: l.User})
	}
	return err
}
