package httpapi

import (
	"net/http"
	"testing"

	"github.com/TritonNET/TritonDrive/src/internal/server"
)

// TestSMBAndNFS covers the API of SMB and NFS shares (ADR-0020): what the
// web application is told, NFS networks on shares, and SMB passwords made
// by administrators and by people for themselves.
func TestSMBAndNFS(t *testing.T) {
	e := newEnv(t, func(c *server.Config) { c.SMB = true; c.NFSPort = 2049 })
	var st struct {
		SMB     bool `json:"smb"`
		NFSPort int  `json:"nfs_port"`
	}
	e.call("GET", "/api/state", nil, http.StatusOK, &st)
	if !st.SMB || st.NFSPort != 2049 {
		t.Fatalf("state = %+v", st)
	}
	e.signIn()
	e.folder("disk1")
	e.folder("disk2")
	e.call("POST", "/api/pool", map[string]any{"name": "home", "accounts": []string{"disk1", "disk2"}}, http.StatusOK, nil)
	e.call("POST", "/api/volumes", map[string]any{"name": "v", "profile": "mirror"}, http.StatusCreated, nil)
	e.call("POST", "/api/users", map[string]any{"name": "bob", "password": "bob password"}, http.StatusCreated, nil)

	var sh server.Share
	e.call("POST", "/api/shares", map[string]any{"name": "media", "volume": "v", "path": "/media",
		"access": []map[string]any{{"user": "bob", "writable": true}}, "nfs_clients": []map[string]any{{"network": "192.168.1.0/24", "writable": true}}},
		http.StatusCreated, &sh)
	if len(sh.NFSClients) != 1 || sh.NFSClients[0].Network != "192.168.1.0/24" || sh.SMB != "smb://nas.example.com/media" || sh.NFS != "nfs://nas.example.com:2049/media" {
		t.Fatalf("share = %+v", sh)
	}
	e.call("PUT", "/api/shares/media", map[string]any{"volume": "v", "path": "/media", "nfs_clients": []map[string]any{{"network": "0.0.0.0/0"}}},
		http.StatusBadRequest, nil)

	// An administrator makes bob's SMB password; it is shown once.
	var pw struct{ Password string }
	e.call("POST", "/api/users/bob/smb-password", nil, http.StatusOK, &pw)
	if len(pw.Password) < 20 {
		t.Fatalf("password %q", pw.Password)
	}
	var users []server.User
	e.call("GET", "/api/users", nil, http.StatusOK, &users)
	if len(users) != 2 || users[1].Name != "bob" || !users[1].SMBPassword || users[0].SMBPassword {
		t.Fatalf("users = %+v", users)
	}
	e.call("DELETE", "/api/users/bob/smb-password", nil, http.StatusNoContent, nil)
	e.call("POST", "/api/users/ghost/smb-password", nil, http.StatusNotFound, nil)
	// The administrator makes their own.
	e.call("POST", "/api/me/smb-password", nil, http.StatusOK, &pw)
	var me server.User
	e.call("GET", "/api/me", nil, http.StatusOK, &me)
	if !me.SMBPassword {
		t.Fatalf("me = %+v", me)
	}
	e.call("DELETE", "/api/me/smb-password", nil, http.StatusNoContent, nil)

	// Without SMB there are no SMB passwords.
	off := newEnv(t)
	off.signIn()
	off.call("POST", "/api/me/smb-password", nil, http.StatusConflict, nil)
	off.call("GET", "/api/state", nil, http.StatusOK, &st)
	if st.SMB || st.NFSPort != 0 {
		t.Fatalf("state with SMB and NFS off = %+v", st)
	}
}
