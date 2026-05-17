package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/adapter"
)

var shareName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Access is one user's access to a share.
type Access struct {
	User     string `json:"user"`
	Writable bool   `json:"writable"`
}

// Share exposes a folder of a volume to users over WebDAV and SFTP.
type Share struct {
	Name    string    `json:"name"`
	Volume  string    `json:"volume"`
	Path    string    `json:"path"`
	Access  []Access  `json:"access"`
	Created time.Time `json:"created"`
	// WebDAV is the address to map as a network drive; SFTP the address
	// for SFTP clients (user@ goes before the host). Empty when the
	// public URL is unknown.
	WebDAV string `json:"webdav"`
	SFTP   string `json:"sftp,omitempty"`
}

// ShareRequest creates or changes a share.
type ShareRequest struct {
	Name   string   `json:"name"`
	Volume string   `json:"volume"`
	Path   string   `json:"path"`
	Access []Access `json:"access"`
}

func (s *Server) addresses(sh *Share) {
	sh.WebDAV = "/dav/" + sh.Name + "/"
	if s.cfg.PublicURL != "" {
		sh.WebDAV = strings.TrimRight(s.cfg.PublicURL, "/") + sh.WebDAV
	}
	if s.cfg.SFTPPort > 0 {
		host := "localhost"
		if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		}
		sh.SFTP = fmt.Sprintf("sftp://%s:%d/%s", host, s.cfg.SFTPPort, sh.Name)
	}
}

// Shares lists every share.
func (s *Server) Shares(ctx context.Context) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, volume, path, created FROM shares ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []Share
	var ids []int64
	for rows.Next() {
		var sh Share
		var id, created int64
		if err := rows.Scan(&id, &sh.Name, &sh.Volume, &sh.Path, &created); err != nil {
			rows.Close()
			return nil, err
		}
		sh.Created = time.Unix(0, created).UTC()
		sh.Access = []Access{}
		s.addresses(&sh)
		out = append(out, sh)
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, id := range ids {
		acc, err := s.db.QueryContext(ctx, `SELECT u.name, a.writable FROM share_access a JOIN users u ON u.id = a.user_id WHERE a.share_id = ? ORDER BY u.name`, id)
		if err != nil {
			return nil, err
		}
		for acc.Next() {
			var a Access
			if err := acc.Scan(&a.User, &a.Writable); err != nil {
				acc.Close()
				return nil, err
			}
			out[i].Access = append(out[i].Access, a)
		}
		acc.Close()
	}
	return out, nil
}

// Share returns one share.
func (s *Server) Share(ctx context.Context, name string) (Share, error) {
	all, err := s.Shares(ctx)
	if err != nil {
		return Share{}, err
	}
	for _, sh := range all {
		if sh.Name == name {
			return sh, nil
		}
	}
	return Share{}, fmt.Errorf("%w: share %s", ErrNotFound, name)
}

// prepare validates a share request and creates its folder.
func (s *Server) prepare(ctx context.Context, req *ShareRequest) error {
	if !shareName.MatchString(req.Name) {
		return invalid("share names are 1-64 letters, digits, dots, hyphens and underscores")
	}
	req.Path = path.Clean("/" + req.Path)
	if strings.IndexByte(req.Path, 0) >= 0 {
		return invalid("invalid folder")
	}
	seen := map[string]bool{}
	for _, a := range req.Access {
		if seen[a.User] {
			return invalid("user %s is listed twice", a.User)
		}
		seen[a.User] = true
	}
	vol, err := s.Volume(ctx, req.Volume)
	if err != nil {
		return err
	}
	return vol.MkdirAll(ctx, req.Path, 0o755)
}

func (s *Server) setAccess(ctx context.Context, tx *sql.Tx, shareID int64, access []Access) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM share_access WHERE share_id = ?`, shareID); err != nil {
		return err
	}
	for _, a := range access {
		res, err := tx.ExecContext(ctx, `INSERT INTO share_access (share_id, user_id, writable) SELECT ?, id, ? FROM users WHERE name = ?`,
			shareID, a.Writable, a.User)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: user %s", ErrNotFound, a.User)
		}
	}
	return nil
}

// CreateShare creates a share, creating its folder if needed.
func (s *Server) CreateShare(ctx context.Context, req ShareRequest) (Share, error) {
	if err := s.prepare(ctx, &req); err != nil {
		return Share{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Share{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO shares (name, volume, path, created) VALUES (?, ?, ?, ?)`,
		req.Name, req.Volume, req.Path, s.now().UnixNano())
	if isUnique(err) {
		return Share{}, fmt.Errorf("%w: share %s exists", ErrConflict, req.Name)
	}
	if err != nil {
		return Share{}, err
	}
	id, _ := res.LastInsertId()
	if err := s.setAccess(ctx, tx, id, req.Access); err != nil {
		return Share{}, err
	}
	if err := tx.Commit(); err != nil {
		return Share{}, err
	}
	return s.Share(ctx, req.Name)
}

// UpdateShare changes a share's volume, folder and access list.
func (s *Server) UpdateShare(ctx context.Context, name string, req ShareRequest) (Share, error) {
	req.Name = name
	if err := s.prepare(ctx, &req); err != nil {
		return Share{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Share{}, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, `SELECT id FROM shares WHERE name = ?`, name).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		return Share{}, fmt.Errorf("%w: share %s", ErrNotFound, name)
	} else if err != nil {
		return Share{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE shares SET volume = ?, path = ? WHERE id = ?`, req.Volume, req.Path, id); err != nil {
		return Share{}, err
	}
	if err := s.setAccess(ctx, tx, id, req.Access); err != nil {
		return Share{}, err
	}
	if err := tx.Commit(); err != nil {
		return Share{}, err
	}
	return s.Share(ctx, name)
}

// DeleteShare removes a share. Its folder and files stay in the volume.
func (s *Server) DeleteShare(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM shares WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: share %s", ErrNotFound, name)
	}
	return nil
}

// Grants implements adapter.Directory: the shares a user may access, with
// their volumes opened. Shares whose volume is gone are left out.
func (s *Server) Grants(ctx context.Context, user string) ([]adapter.Grant, error) {
	f, err := s.FS()
	if err != nil {
		return nil, nil // no pool: nothing to share
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.name, s.volume, s.path, a.writable FROM shares s
		JOIN share_access a ON a.share_id = s.id JOIN users u ON u.id = a.user_id WHERE u.name = ? ORDER BY s.name`, user)
	if err != nil {
		return nil, err
	}
	type row struct {
		share, volume, path string
		writable            bool
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.share, &r.volume, &r.path, &r.writable); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	rows.Close()
	var out []adapter.Grant
	for _, r := range list {
		v, err := f.Volume(ctx, r.volume)
		if err != nil {
			continue
		}
		out = append(out, adapter.Grant{Share: r.share, Volume: v, Root: r.path, Writable: r.writable})
	}
	return out, rows.Err()
}

// SharesFor lists the shares a user may use, as they see them: the
// addresses and their own access, but not the volume and folder behind
// each or who else has access.
func (s *Server) SharesFor(ctx context.Context, user string) ([]Share, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.name, s.created, a.writable FROM shares s
		JOIN share_access a ON a.share_id = s.id JOIN users u ON u.id = a.user_id WHERE u.name = ? ORDER BY s.name`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		var sh Share
		var created int64
		var writable bool
		if err := rows.Scan(&sh.Name, &created, &writable); err != nil {
			return nil, err
		}
		sh.Created = time.Unix(0, created).UTC()
		sh.Access = []Access{{User: user, Writable: writable}}
		s.addresses(&sh)
		out = append(out, sh)
	}
	return out, rows.Err()
}
