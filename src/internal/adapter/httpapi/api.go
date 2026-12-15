package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/alert"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// CookieName is the session cookie.
const CookieName = "td_session"

// API serves /api/.
type API struct {
	S *server.Server
	// SecureCookies marks the session cookie Secure (HTTPS only).
	SecureCookies bool
	// Version is reported by /api/state.
	Version string
	// SFTPPort and NFSPort are reported by /api/state; 0 when the protocol
	// is off. SMB reports whether SMB shares are on.
	SFTPPort, NFSPort int
	SMB               bool
	// NFSLocks reports that NFS clients can lock: the port mapper is
	// served (ADR-0030).
	NFSLocks bool
	// NVMePort is the port disks are served on over NVMe/TCP, reported by
	// /api/state; 0 when NVMe/TCP is off (ADR-0056).
	NVMePort int
	// S3 is the S3 endpoint, reported by /api/state; "" when S3 is off
	// (ADR-0032).
	S3  string
	Log *slog.Logger
	// Proxies, if set, works out who requests are from; Settings shows the
	// proxies it trusts, and one it doesn't (ADR-0057).
	Proxies *Proxies
	// Unrecorded, if set, hears of a change route that worked but wrote
	// nothing to the audit log (ADR-0059); by default it's logged.
	Unrecorded func(pattern string)
}

type ctxKey struct{}

func userOf(r *http.Request) server.User {
	u, _ := r.Context().Value(ctxKey{}).(server.User)
	return u
}

// Handler returns the API's routes.
func (a *API) Handler() http.Handler {
	if a.Log == nil {
		a.Log = slog.Default()
	}
	m := http.NewServeMux()
	open := func(pattern string, h http.HandlerFunc) { m.Handle(pattern, a.guard(pattern, h, levelOpen)) }
	user := func(pattern string, h http.HandlerFunc) { m.Handle(pattern, a.guard(pattern, h, levelUser)) }
	auth := func(pattern string, h http.HandlerFunc) { m.Handle(pattern, a.guard(pattern, h, levelAdmin)) }
	service := func(pattern string, h func(w http.ResponseWriter, r *http.Request, token string)) {
		m.Handle(pattern, a.service(pattern, h))
	}

	open("GET /api/state", a.state)
	open("POST /api/setup", a.setup)
	open("POST /api/login", a.login)
	// A second sign-in step (ADR-0058).
	open("POST /api/login/code", a.loginCode)
	open("POST /api/login/setup", a.loginSetup)
	open("POST /api/logout", a.logout)
	open("POST /api/unlock", a.unlock)
	open("GET /api/auth/oidc/start", a.startSSO)
	open("GET "+server.CallbackPath, a.finishSSO)
	open("GET /api/auth/link", a.loginLink)

	user("GET /api/me", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, userOf(r)) })
	user("GET /api/me/shares", a.myShares)
	user("POST /api/me/share-password", a.sharePassword)
	user("POST /api/me/smb-password", a.mySMBPassword)
	user("DELETE /api/me/smb-password", a.clearMySMBPassword)
	user("GET /api/me/s3-keys", a.myS3Keys)
	user("POST /api/me/s3-keys", a.createMyS3Key)
	user("DELETE /api/me/s3-keys/{key}", a.deleteMyS3Key)
	user("POST /api/me/password", a.changePassword)
	// Where they're signed in (ADR-0057).
	user("GET /api/me/sessions", a.mySessions)
	user("DELETE /api/me/sessions/{id}", a.signOutSession)
	user("POST /api/me/sessions/sign-out-others", a.signOutElsewhere)
	// A second sign-in step, and app passwords (ADR-0058).
	user("GET /api/me/second-step", a.mySecondStep)
	user("POST /api/me/second-step/start", a.startSecondStep)
	user("POST /api/me/second-step/confirm", a.confirmSecondStep)
	user("POST /api/me/second-step/off", a.turnOffSecondStep)
	user("POST /api/me/second-step/recovery-codes", a.newRecoveryCodes)
	user("GET /api/me/app-passwords", a.appPasswords)
	user("POST /api/me/app-passwords", a.createAppPassword)
	user("DELETE /api/me/app-passwords/{id}", a.deleteAppPassword)
	// What was done by or to their account lately (ADR-0059).
	user("GET /api/me/activity", a.myActivity)
	// A share's files, as its user sees them (ADR-0051).
	user("GET /api/me/files/{share}", a.inShare(a.list))
	user("DELETE /api/me/files/{share}", a.inShare(a.remove))
	user("GET /api/me/files/{share}/content", a.inShare(a.download))
	user("PUT /api/me/files/{share}/content", a.inShare(a.upload))
	user("POST /api/me/files/{share}/mkdir", a.inShare(a.mkdir))
	user("POST /api/me/files/{share}/move", a.inShare(a.move))
	user("POST /api/me/files/{share}/copy", a.inShare(a.copyTo))
	user("POST /api/me/files/{share}/open", a.inShare(a.openShare))
	// The trash, uploads in pieces, search and zips (ADR-0060).
	user("GET /api/me/files/{share}/trash", a.inShare(a.trash))
	user("DELETE /api/me/files/{share}/trash", a.inShare(a.emptyTrash))
	user("POST /api/me/files/{share}/trash/{id}/restore", a.inShare(a.untrash))
	user("DELETE /api/me/files/{share}/trash/{id}", a.inShare(a.deleteTrashed))
	user("POST /api/me/files/{share}/uploads", a.inShare(a.startUpload))
	user("GET /api/me/files/{share}/uploads/{id}", a.inShare(a.uploadStatus))
	user("PUT /api/me/files/{share}/uploads/{id}", a.inShare(a.uploadPiece))
	user("POST /api/me/files/{share}/uploads/{id}/finish", a.inShare(a.finishUpload))
	user("DELETE /api/me/files/{share}/uploads/{id}", a.inShare(a.cancelUpload))
	user("GET /api/me/files/{share}/search", a.inShare(a.search))
	user("GET /api/me/files/{share}/zip", a.inShare(a.zipDownload))
	user("GET /api/me/files/{share}/thumbnail", a.inShare(a.thumbnail))
	// Public links (ADR-0061): one's own; everyone's for administrators;
	// and opening one, for anyone with its address.
	user("GET /api/me/links", a.myLinks)
	user("POST /api/me/links", a.createLink)
	user("PATCH /api/me/links/{id}", a.changeLink)
	user("DELETE /api/me/links/{id}", a.deleteMyLink)
	auth("GET /api/links", a.allLinks)
	auth("DELETE /api/links/{id}", a.deleteLink)
	auth("GET /api/settings/links", a.linksSetting)
	auth("PUT /api/settings/links", a.setLinksSetting)
	auth("GET /api/settings/buckets", a.bucketsSetting)
	auth("PUT /api/settings/buckets", a.setBucketsSetting)
	auth("GET /api/settings/public-buckets", a.publicBucketsSetting)
	auth("PUT /api/settings/public-buckets", a.setPublicBucketsSetting)
	open("GET /api/l/{code}", a.linkInfo)
	open("POST /api/l/{code}/password", a.linkPassword)
	open("GET /api/l/{code}/files", a.inLink(a.list, true, false))
	open("GET /api/l/{code}/content", a.inLink(a.download, false, true))
	open("GET /api/l/{code}/zip", a.inLink(a.zipDownload, true, true))
	open("GET /api/l/{code}/thumbnail", a.inLink(a.thumbnail, false, false))

	auth("GET /api/providers", func(w http.ResponseWriter, r *http.Request) { reply(w, http.StatusOK, a.S.Providers()) })
	auth("GET /api/accounts", a.accounts)
	auth("POST /api/accounts", a.addAccount)
	auth("POST /api/accounts/test", a.testAccount)
	auth("POST /api/accounts/google", a.startGoogle)
	auth("POST /api/accounts/microsoft", a.startMicrosoft)
	auth("POST /api/accounts/{name}/refresh", a.refreshAccount)
	auth("POST /api/accounts/{name}/google", a.startGoogleAgain)
	auth("POST /api/accounts/{name}/microsoft", a.startMicrosoftAgain)
	auth("PUT /api/accounts/{name}/credentials", a.changeCredentials)
	auth("POST /api/accounts/{name}/speedtest", a.speedTest)
	auth("GET /api/performance", a.performance)
	auth("PATCH /api/accounts/{name}", a.patchAccount)
	auth("GET /api/accounts/{name}/traffic", a.traffic)
	auth("DELETE /api/accounts/{name}", a.deleteAccount)
	auth("GET /api/oauth/google/callback", a.googleCallback)
	auth("GET /api/oauth/microsoft/callback", a.microsoftCallback)
	auth("GET /api/settings/google", a.google)
	auth("PUT /api/settings/google", a.setGoogle)
	auth("GET /api/settings/microsoft", a.microsoft)
	auth("PUT /api/settings/microsoft", a.setMicrosoft)

	auth("GET /api/pool", a.pool)
	auth("POST /api/pool", a.createPool)
	auth("PATCH /api/pool", a.patchPool)
	auth("POST /api/pool/accounts", a.addToPool)
	auth("POST /api/pool/accounts/{name}/drain", a.drain)
	auth("DELETE /api/pool/accounts/{name}", a.removeFromPool)
	auth("POST /api/pool/scan", a.scanPools)
	auth("POST /api/pool/import", a.importPool)
	auth("POST /api/pool/scrub", a.scrub)
	auth("GET /api/pool/lost", a.lostFiles)
	auth("POST /api/pool/rebalance", a.rebalance)
	auth("DELETE /api/pool/rebalance", a.stopRebalance)
	auth("POST /api/pool/snapshot", a.snapshot)
	auth("GET /api/profiles", a.profiles)

	auth("GET /api/volumes", a.volumes)
	auth("POST /api/volumes", a.createVolume)
	auth("PATCH /api/volumes/{name}", a.patchVolume)
	auth("DELETE /api/volumes/{name}", a.deleteVolume)
	auth("GET /api/volumes/{name}/snapshots", a.snapshots)
	auth("POST /api/volumes/{name}/snapshots", a.takeSnapshot)
	auth("DELETE /api/volumes/{name}/snapshots/{id}", a.deleteSnapshot)
	// A private volume's members open and lock it too (ADR-0045).
	user("POST /api/volumes/{name}/open", a.openVolume)
	user("POST /api/volumes/{name}/lock", a.lockVolume)
	auth("POST /api/volumes/{name}/private", a.makePrivate)

	auth("GET /api/users", a.users)
	auth("POST /api/users", a.createUser)
	auth("POST /api/service-accounts", a.createServiceAccount)
	auth("POST /api/service-accounts/{name}/token", a.newServiceToken)
	// A service account's client: its token, not a session (ADR-0046).
	service("GET /api/service/shares", a.serviceShares)
	service("POST /api/service/open", a.serviceOpen)
	auth("PATCH /api/users/{name}", a.patchUser)
	auth("DELETE /api/users/{name}", a.deleteUser)
	auth("POST /api/users/{name}/sign-out", a.signOutUser)
	auth("POST /api/users/{name}/second-step/off", a.turnOffSecondStepFor)
	auth("POST /api/users/{name}/smb-password", a.userSMBPassword)
	auth("DELETE /api/users/{name}/smb-password", a.clearUserSMBPassword)
	auth("GET /api/users/{name}/s3-keys", a.userS3Keys)
	auth("POST /api/users/{name}/s3-keys", a.createUserS3Key)
	auth("DELETE /api/users/{name}/s3-keys/{key}", a.deleteUserS3Key)

	auth("GET /api/shares", a.shares)
	auth("POST /api/shares", a.createShare)
	auth("PUT /api/shares/{name}", a.updateShare)
	auth("DELETE /api/shares/{name}", a.deleteShare)
	auth("POST /api/shares/{name}/lift-governance", a.liftGovernance)

	auth("GET /api/disks", a.disks)
	auth("POST /api/disks", a.createDisk)
	auth("PUT /api/disks/{name}", a.updateDisk)
	auth("DELETE /api/disks/{name}", a.deleteDisk)

	auth("GET /api/files/{volume}", a.inVolume(a.list))
	auth("DELETE /api/files/{volume}", a.inVolume(a.remove))
	auth("GET /api/files/{volume}/content", a.inVolume(a.download))
	auth("PUT /api/files/{volume}/content", a.inVolume(a.upload))
	auth("POST /api/files/{volume}/mkdir", a.inVolume(a.mkdir))
	auth("POST /api/files/{volume}/move", a.inVolume(a.move))
	auth("POST /api/files/{volume}/copy", a.inVolume(a.copyTo))
	auth("GET /api/copies", a.copyJobs)
	auth("POST /api/copies/{id}/cancel", a.cancelCopy)
	auth("POST /api/files/{volume}/restore", a.restore)
	// The trash, uploads in pieces, search and zips (ADR-0060).
	auth("GET /api/files/{volume}/trash", a.inVolume(a.trash))
	auth("DELETE /api/files/{volume}/trash", a.inVolume(a.emptyTrash))
	auth("POST /api/files/{volume}/trash/{id}/restore", a.inVolume(a.untrash))
	auth("DELETE /api/files/{volume}/trash/{id}", a.inVolume(a.deleteTrashed))
	auth("POST /api/files/{volume}/uploads", a.inVolume(a.startUpload))
	auth("GET /api/files/{volume}/uploads/{id}", a.inVolume(a.uploadStatus))
	auth("PUT /api/files/{volume}/uploads/{id}", a.inVolume(a.uploadPiece))
	auth("POST /api/files/{volume}/uploads/{id}/finish", a.inVolume(a.finishUpload))
	auth("DELETE /api/files/{volume}/uploads/{id}", a.inVolume(a.cancelUpload))
	auth("GET /api/files/{volume}/search", a.inVolume(a.search))
	auth("GET /api/files/{volume}/zip", a.inVolume(a.zipDownload))
	auth("GET /api/files/{volume}/thumbnail", a.inVolume(a.thumbnail))
	auth("GET /api/files/{volume}/permissions", a.permissions)
	auth("PUT /api/files/{volume}/permissions", a.setPermissions)
	auth("GET /api/groups", a.groups)
	auth("POST /api/groups", a.createGroup)
	auth("PUT /api/groups/{name}", a.setGroup)
	auth("DELETE /api/groups/{name}", a.deleteGroup)

	auth("GET /api/keys", a.keys)
	auth("POST /api/keys/recovery", a.addRecoveryKey)
	auth("POST /api/keys/passphrase", a.addPassphrase)
	auth("DELETE /api/keys/slots/{id}", a.removeKeySlot)
	auth("POST /api/keys/rotate", a.rotateKeys)
	auth("GET /api/security", a.security)
	auth("PUT /api/security", a.setSecurity)
	auth("DELETE /api/security/imported", a.keepSecurity)
	auth("GET /api/tang", a.tangServers)
	auth("POST /api/tang/check", a.checkTang)
	auth("POST /api/tang", a.addTang)
	auth("POST /api/tang/{id}/trust", a.trustTang)
	auth("DELETE /api/tang/{id}", a.removeTang)
	auth("PUT /api/volumes/{name}/tang", a.setVolumeTang)
	auth("GET /api/alerts", a.alerts)
	auth("POST /api/alerts", a.addAlertChannel)
	auth("POST /api/alerts/test", a.testAlertChannel)
	auth("PUT /api/alerts/{id}", a.changeAlertChannel)
	auth("DELETE /api/alerts/{id}", a.removeAlertChannel)

	auth("GET /api/sign-in-protection", a.signInProtection)
	auth("POST /api/sign-in-protection/unblock", a.unblock)
	auth("GET /api/settings/second-step", a.secondStepSetting)
	auth("PUT /api/settings/second-step", a.setSecondStepSetting)

	auth("GET /api/locks", a.locks)
	auth("POST /api/locks/release", a.releaseLock)

	// The audit log (ADR-0059).
	auth("GET /api/audit", a.audit)
	auth("GET /api/audit.csv", a.auditCSV)
	m.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "no such endpoint")
	}))
	return m
}

// Access levels for routes.
const (
	levelOpen  = iota // anyone
	levelUser         // anyone signed in
	levelAdmin        // administrators
)

// guard applies the CSRF header check and the route's access level. While
// the node is locked (ADR-0049) only the open routes answer: the rest need
// what the master keys open. The changes a request makes are recorded as
// its user's (ADR-0059).
func (a *API) guard(pattern string, h http.HandlerFunc, level int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-TritonDrive") != "1" {
			fail(w, http.StatusForbidden, "csrf", "missing the X-TritonDrive request header")
			return
		}
		if level > levelOpen && a.S.Locked() {
			a.fail(w, r, server.ErrLocked)
			return
		}
		if level > levelOpen {
			c, err := r.Cookie(CookieName)
			if err != nil {
				fail(w, http.StatusUnauthorized, "signed_out", "sign in first")
				return
			}
			u, err := a.S.Session(r.Context(), c.Value)
			if err != nil {
				fail(w, http.StatusUnauthorized, "signed_out", "your session has ended; sign in again")
				return
			}
			if level == levelAdmin && !u.Admin {
				fail(w, http.StatusForbidden, "admin_only", "only administrators may do this")
				return
			}
			ctx := server.Acting(context.WithValue(r.Context(), ctxKey{}, u), u.Name)
			if level == levelAdmin {
				// The file browser acts as the server, which no ACL keeps
				// out; what an administrator makes is theirs (ADR-0026).
				// Other protocols' locks bind it (ADR-0028).
				ctx = vfs.WithActor(ctx, vfs.Actor{User: u.UID, System: true, Protocol: "web"})
			}
			r = r.WithContext(ctx)
		} else {
			r = r.WithContext(server.Acting(r.Context(), ""))
		}
		a.recorded(pattern, h, w, r)
	})
}

// service guards a service account's routes (ADR-0046): the token comes
// in the Authorization header as a bearer token. Browsers never send that
// header by themselves, so no CSRF header is asked for.
func (a *API) service(pattern string, h func(w http.ResponseWriter, r *http.Request, token string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token = strings.TrimSpace(token); !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="TritonDrive"`)
			fail(w, http.StatusUnauthorized, "signed_out", "send a service account's token: Authorization: Bearer TDSA1-...")
			return
		}
		r = r.WithContext(server.Acting(r.Context(), ""))
		a.recorded(pattern, func(w http.ResponseWriter, r *http.Request) { h(w, r, token) }, w, r)
	})
}

// ---- Plumbing ---------------------------------------------------------------------

type problem struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if v != nil {
		json.NewEncoder(w).Encode(v)
	}
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	reply(w, status, problem{Error: msg, Code: code})
}

// status maps an error to an HTTP status and a code for the client.
func status(err error) (int, string) {
	var tooMany *adapter.TooManyError
	switch {
	case errors.As(err, &tooMany):
		return http.StatusTooManyRequests, "too_many"
	case errors.Is(err, server.ErrStartAgain):
		return http.StatusUnauthorized, "start_again"
	case errors.Is(err, server.ErrLocked):
		return http.StatusServiceUnavailable, "node_locked"
	case errors.Is(err, server.ErrNoPool):
		return http.StatusConflict, "no_pool"
	case errors.Is(err, vfs.ErrNoSpace):
		return http.StatusInsufficientStorage, "no_space"
	case errors.Is(err, vfs.ErrLocked):
		return http.StatusConflict, "locked"
	case errors.Is(err, server.ErrReauth):
		return http.StatusForbidden, "reauth"
	case errors.Is(err, vfs.ErrLockConflict):
		return http.StatusLocked, "in_use"
	case errors.Is(err, vfs.ErrVolumeLocked):
		return http.StatusForbidden, "volume_locked"
	case errors.Is(err, server.ErrInvalid), errors.Is(err, fs.ErrInvalid), errors.Is(err, vfs.ErrNotDir), errors.Is(err, vfs.ErrIsDir),
		errors.Is(err, vfs.ErrSymlink), errors.Is(err, vfs.ErrLoop):
		return http.StatusBadRequest, "invalid"
	case errors.Is(err, vfs.ErrRetained):
		return http.StatusForbidden, "retained"
	case errors.Is(err, server.ErrDenied), errors.Is(err, fs.ErrPermission):
		return http.StatusForbidden, "denied"
	case errors.Is(err, server.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, server.ErrConflict), errors.Is(err, fs.ErrExist), errors.Is(err, vfs.ErrNotEmpty):
		return http.StatusConflict, "conflict"
	case errors.Is(err, server.ErrUnavailable):
		return http.StatusBadGateway, "unavailable"
	case errors.Is(err, vfs.ErrNotSaved):
		return http.StatusServiceUnavailable, "not_saved"
	}
	return http.StatusInternalServerError, "internal"
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	st, code := status(err)
	var tooMany *adapter.TooManyError
	if errors.As(err, &tooMany) {
		w.Header().Set("Retry-After", strconv.Itoa(int((tooMany.Wait+time.Second-1)/time.Second)))
	}
	if st == http.StatusInternalServerError {
		a.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	msg := err.Error()
	if code == "in_use" {
		// Another protocol's lock (ADR-0028): say so plainly.
		msg = "in use: someone has it open and locked over another protocol"
		var pe *fs.PathError
		if errors.As(err, &pe) {
			msg = pe.Path + " is " + msg
		}
	}
	if code == "retained" {
		// S3 Object Lock (ADR-0074).
		msg = "locked: a retention or a legal hold set over S3 keeps it from being changed or deleted"
		var pe *fs.PathError
		if errors.As(err, &pe) {
			msg = pe.Path + " is " + msg
		}
	}
	fail(w, st, code, msg)
}

// decode reads a JSON body into v, refusing unknown fields.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "invalid", "bad request body: "+err.Error())
		return false
	}
	return true
}

// respond replies with v, or with the error.
func (a *API) respond(w http.ResponseWriter, r *http.Request, okStatus int, v any, err error) {
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if v == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	reply(w, okStatus, v)
}

// ---- Session ------------------------------------------------------------------------

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *API) setCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: CookieName, Value: token, Path: "/", HttpOnly: true, Secure: a.SecureCookies,
		SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

type stateReply struct {
	SetupNeeded bool          `json:"setup_needed"`
	User        *server.User  `json:"user"`
	Pool        bool          `json:"pool"`
	Version     string        `json:"version"`
	SFTPPort    int           `json:"sftp_port"`
	NFSPort     int           `json:"nfs_port"`
	NFSLocks    bool          `json:"nfs_locks"`
	NVMePort    int           `json:"nvme_port"`
	SMB         bool          `json:"smb"`
	S3          string        `json:"s3,omitempty"`
	SignIn      server.SignIn `json:"sign_in"`
	// Locked is set while the node waits to be unlocked, at Level
	// (ADR-0049); UnlockError says why the pool did not open once it was.
	Locked      bool   `json:"locked"`
	Level       string `json:"level,omitempty"`
	UnlockError string `json:"unlock_error,omitempty"`
}

func (a *API) state(w http.ResponseWriter, r *http.Request) {
	need, err := a.S.SetupNeeded(r.Context())
	if err != nil {
		a.fail(w, r, err)
		return
	}
	st := stateReply{SetupNeeded: need, Version: a.Version, SFTPPort: a.SFTPPort, NFSPort: a.NFSPort, NFSLocks: a.NFSLocks, NVMePort: a.NVMePort,
		SMB: a.SMB, S3: a.S3, SignIn: a.S.SignIn()}
	if c, err := r.Cookie(CookieName); err == nil {
		if u, err := a.S.Session(r.Context(), c.Value); err == nil {
			st.User = &u
		}
	}
	_, err = a.S.FS()
	st.Pool = err == nil
	st.Locked, st.Level, st.UnlockError = a.S.Locked(), a.S.Level(), a.S.UnlockError()
	reply(w, http.StatusOK, st)
}

func (a *API) setup(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !decode(w, r, &c) {
		return
	}
	tok, u, err := a.S.Setup(r.Context(), c.Username, c.Password)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, tok, 0)
	reply(w, http.StatusCreated, u)
}

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	var c credentials
	if !decode(w, r, &c) {
		return
	}
	if si := a.S.SignIn(); !si.Password {
		fail(w, http.StatusForbidden, "sso_only", "password sign-in is off; sign in with "+si.SSO)
		return
	}
	r, browser := a.withBrowser(r)
	tok, u, err := a.S.Login(r.Context(), c.Username, c.Password)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond) // slow down guessing a little more
		fail(w, http.StatusUnauthorized, "denied", "wrong user name or password")
		return
	}
	// The password was right; a code is still needed (ADR-0058). No
	// cookies yet: /api/login/code sets them.
	var need *server.NeedSecondStep
	if errors.As(err, &need) {
		reply(w, http.StatusOK, stepOf(need))
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, tok, 0)
	http.SetCookie(w, browser)
	reply(w, http.StatusOK, u)
}

// unlockRequest unlocks the node: with a user's password, or with a
// recovery key or passphrase, Secret.
type unlockRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Secret   string `json:"secret"`
}

type unlockReply struct {
	Locked bool         `json:"locked"`
	Error  string       `json:"error,omitempty"`
	User   *server.User `json:"user,omitempty"`
	// Next and Pending are set when the password unlocked the node and a
	// second step's code is still needed to sign in (ADR-0058): as for
	// /api/login.
	Next    string `json:"next,omitempty"`
	Pending string `json:"pending,omitempty"`
}

// unlock unlocks the node (ADR-0049). An administrator's password signs
// them in too: after their code, with a second step (ADR-0058).
func (a *API) unlock(w http.ResponseWriter, r *http.Request) {
	var body unlockRequest
	if !decode(w, r, &body) {
		return
	}
	var err error
	var out unlockReply
	if strings.TrimSpace(body.Secret) != "" {
		err = a.S.UnlockWithSecret(r.Context(), body.Secret)
	} else {
		var tok string
		var browser *http.Cookie
		r, browser = a.withBrowser(r)
		tok, out.User, err = a.S.UnlockWithPassword(r.Context(), body.Username, body.Password)
		var need *server.NeedSecondStep
		if errors.As(err, &need) {
			step := stepOf(need)
			out.Next, out.Pending, err = step.Next, step.Pending, nil
		}
		if tok != "" {
			a.setCookie(w, tok, 0)
			http.SetCookie(w, browser)
		}
	}
	switch {
	case err == server.ErrDenied:
		time.Sleep(200 * time.Millisecond) // as for signing in
		fail(w, http.StatusUnauthorized, "denied", "wrong user name or password")
		return
	case errors.Is(err, server.ErrDenied):
		time.Sleep(200 * time.Millisecond)
	}
	out.Locked, out.Error = a.S.Locked(), a.S.UnlockError()
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *API) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(CookieName); err == nil {
		a.S.Logout(r.Context(), c.Value)
	} else {
		server.Unchanged(r.Context()) // no one was signed in
	}
	a.setCookie(w, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

// ---- Security level (ADR-0049) -------------------------------------------------------

func (a *API) security(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.SecurityStatus(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

// securityRequest changes the level, with the proof key slot changes ask
// for.
type securityRequest struct {
	Password string   `json:"password"`
	Level    string   `json:"level"`
	Also     []string `json:"also"`
}

func (a *API) setSecurity(w http.ResponseWriter, r *http.Request) {
	var body securityRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		v, err := a.S.SetSecurity(r.Context(), c.Value, body.Password, server.SecurityChoice{Level: body.Level, Also: body.Also})
		a.respond(w, r, http.StatusOK, v, err)
	}
}

// keepSecurity keeps this node's level, not the one the machine the pool
// came from had (ADR-0049).
func (a *API) keepSecurity(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, http.StatusNoContent, nil, a.S.KeepSecurity(r.Context()))
}

// ---- Key slots (ADR-0044) ---------------------------------------------------------------

func (a *API) keys(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Keys(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

// keySlotRequest carries the proof a key slot change asks for -- the
// password, or with an identity provider a fresh sign-in there -- and what
// to add.
type keySlotRequest struct {
	Password   string `json:"password"`
	Label      string `json:"label"`
	Passphrase string `json:"passphrase"`
}

func (a *API) addRecoveryKey(w http.ResponseWriter, r *http.Request) {
	var body keySlotRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		v, err := a.S.AddRecoveryKey(r.Context(), c.Value, body.Password, body.Label)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) addPassphrase(w http.ResponseWriter, r *http.Request) {
	var body keySlotRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		v, err := a.S.AddPassphrase(r.Context(), c.Value, body.Password, body.Label, body.Passphrase)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) rotateKeys(w http.ResponseWriter, r *http.Request) {
	var body keySlotRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		v, err := a.S.RotateKeys(r.Context(), c.Value, body.Password)
		a.respond(w, r, http.StatusAccepted, v, err)
	}
}

func (a *API) removeKeySlot(w http.ResponseWriter, r *http.Request) {
	var body keySlotRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		a.respond(w, r, 0, nil, a.S.RemoveKeySlot(r.Context(), c.Value, body.Password, r.PathValue("id")))
	}
}

// ---- Tang servers (ADR-0048) -----------------------------------------------------------

// tangRequest carries a Tang server's address and signing key's
// thumbprint, and the proof a change asks for, as keySlotRequest does.
type tangRequest struct {
	Password   string   `json:"password"`
	URL        string   `json:"url"`
	Thumbprint string   `json:"thumbprint"`
	Servers    []string `json:"servers"`
}

func (a *API) tangServers(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.TangServers(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) checkTang(w http.ResponseWriter, r *http.Request) {
	var body tangRequest
	if decode(w, r, &body) {
		v, err := a.S.CheckTang(r.Context(), body.URL)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) addTang(w http.ResponseWriter, r *http.Request) {
	var body tangRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		v, err := a.S.AddTang(r.Context(), c.Value, body.Password, body.URL, body.Thumbprint)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) trustTang(w http.ResponseWriter, r *http.Request) {
	var body tangRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		v, err := a.S.TrustTang(r.Context(), c.Value, body.Password, r.PathValue("id"), body.Thumbprint)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) removeTang(w http.ResponseWriter, r *http.Request) {
	var body tangRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		a.respond(w, r, 0, nil, a.S.RemoveTang(r.Context(), c.Value, body.Password, r.PathValue("id")))
	}
}

// setVolumeTang chooses the Tang servers that open a private volume.
func (a *API) setVolumeTang(w http.ResponseWriter, r *http.Request) {
	var body tangRequest
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName)
		a.respond(w, r, 0, nil, a.S.SetVolumeTang(r.Context(), c.Value, body.Password, r.PathValue("name"), body.Servers))
	}
}

// ---- Alerts (ADR-0050) -------------------------------------------------------------------

func (a *API) alerts(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Alerts(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) addAlertChannel(w http.ResponseWriter, r *http.Request) {
	var body alert.Channel
	if decode(w, r, &body) {
		v, err := a.S.AddAlertChannel(r.Context(), body)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

// testAlertChannel sends a test message to a channel, saved (with its id)
// or not.
func (a *API) testAlertChannel(w http.ResponseWriter, r *http.Request) {
	var body alert.Channel
	if decode(w, r, &body) {
		a.respond(w, r, http.StatusNoContent, nil, a.S.TestAlertChannel(r.Context(), body))
	}
}

func (a *API) changeAlertChannel(w http.ResponseWriter, r *http.Request) {
	var body alert.Channel
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		v, err := a.S.ChangeAlertChannel(r.Context(), c.Value, r.PathValue("id"), body)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) removeAlertChannel(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName)
	a.respond(w, r, http.StatusNoContent, nil, a.S.RemoveAlertChannel(r.Context(), c.Value, r.PathValue("id")))
}

// ---- Sign-in through an identity provider -------------------------------------------

// ssoCookie binds a sign-in at the identity provider to the browser that
// started it, so a sign-in cannot be finished in another browser (login
// CSRF).
const ssoCookie = "td_sso"

// page limits where the browser returns to: a page of the web application.
var page = regexp.MustCompile(`^[a-z]{0,20}$`)

func (a *API) setSSOCookie(w http.ResponseWriter, state string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: ssoCookie, Value: state, Path: "/api/auth/oidc/", HttpOnly: true, Secure: a.SecureCookies,
		SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

// back sends the browser to a page of the web application, with an error
// or a flag in the page's query.
func back(w http.ResponseWriter, r *http.Request, pg, query string) {
	if !page.MatchString(pg) {
		pg = ""
	}
	dest := "/#/" + pg
	if query != "" {
		dest += "?" + query
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// errorQuery is ?error= for a page that shows what went wrong: one line,
// at most 300 characters. What a provider sends back can be a whole page,
// which belongs neither in an address nor on the sign-in page.
func errorQuery(msg string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(msg), "\n")
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > 300 {
		line = string(r[:300]) + "…"
	}
	return "error=" + url.QueryEscape(line)
}

// logSSO logs a sign-in that failed on this node's side or the
// provider's; a person's own mistakes are not logged.
func logSSO(log *slog.Logger, what string, err error) {
	switch st, _ := status(err); st {
	case http.StatusInternalServerError:
		log.Error(what, "err", err)
	case http.StatusBadGateway:
		log.Warn(what, "err", err)
	}
}

// startSSO sends the browser to the identity provider. reauth=1 asks the
// person to sign in again; return names the page to come back to.
func (a *API) startSSO(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	u, state, err := a.S.StartSSO(r.Context(), q.Get("reauth") == "1", q.Get("return"))
	if err != nil {
		logSSO(a.Log, "starting a sign-in failed", err)
		back(w, r, q.Get("return"), errorQuery(err.Error()))
		return
	}
	a.setSSOCookie(w, state, 600)
	http.Redirect(w, r, u, http.StatusSeeOther)
}

// finishSSO is where the identity provider sends the browser back. It
// always redirects to the web application, with any error in the page's
// query.
func (a *API) finishSSO(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(ssoCookie)
	a.setSSOCookie(w, "", -1)
	if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) != 1 {
		back(w, r, "", errorQuery("This sign-in was started in another browser, or took too long. Start again."))
		return
	}
	if e := q.Get("error"); e != "" {
		// The provider said no, or the person cancelled. Use up the
		// attempt and go back where it started.
		res, _ := a.S.FinishSSO(r.Context(), state, "")
		msg := "Sign-in was not completed: " + e
		if d := q.Get("error_description"); d != "" {
			msg += " (" + d + ")"
		}
		back(w, r, res.Return, errorQuery(msg))
		return
	}
	res, err := a.S.FinishSSO(r.Context(), state, q.Get("code"))
	if err != nil {
		logSSO(a.Log, "finishing a sign-in failed", err)
		back(w, r, res.Return, errorQuery(err.Error()))
		return
	}
	a.setCookie(w, res.Token, 0)
	if res.Reauth {
		back(w, r, res.Return, "confirmed=1")
		return
	}
	back(w, r, res.Return, "")
}

// loginLink signs in with a link printed by `tritond login-link`.
func (a *API) loginLink(w http.ResponseWriter, r *http.Request) {
	tok, _, err := a.S.UseLoginLink(r.Context(), r.URL.Query().Get("token"))
	if err != nil {
		back(w, r, "", errorQuery(err.Error()))
		return
	}
	a.setCookie(w, tok, 0)
	back(w, r, "", "")
}

// ---- The signed-in user's own shares ------------------------------------------------

// changePassword changes the signed-in user's own password (ADR-0051).
// This browser stays signed in, with a new session; others the old
// password signed in are signed out.
func (a *API) changePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName) // present: guard checked the session
	tok, u, err := a.S.ChangePassword(r.Context(), c.Value, body.Current, body.Password)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond) // as for signing in
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, tok, 0)
	reply(w, http.StatusOK, u)
}

// mySessions lists where the signed-in user is signed in (ADR-0057).
func (a *API) mySessions(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName) // present: guard checked the session
	list, err := a.S.Sessions(r.Context(), c.Value)
	a.respond(w, r, http.StatusOK, list, err)
}

// signOutSession ends one of the signed-in user's sessions; this one too,
// which signs this browser out.
func (a *API) signOutSession(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName)
	current, err := a.S.SignOut(r.Context(), c.Value, r.PathValue("id"))
	if err == nil && current {
		a.setCookie(w, "", -1)
	}
	a.respond(w, r, http.StatusNoContent, nil, err)
}

// signOutElsewhere ends the signed-in user's other sessions.
func (a *API) signOutElsewhere(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName)
	n, err := a.S.SignOutElsewhere(r.Context(), c.Value)
	a.respond(w, r, http.StatusOK, map[string]int{"signed_out": n}, err)
}

// signOutUser ends every session of a user, for an administrator.
func (a *API) signOutUser(w http.ResponseWriter, r *http.Request) {
	n, err := a.S.SignOutEverywhere(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]int{"signed_out": n}, err)
}

// protectionReply is what sign-in protection refuses, with the proxies
// trusted to say who requests are from.
type protectionReply struct {
	server.SignInProtection
	Proxies proxiesReply `json:"proxies"`
}

type proxiesReply struct {
	Trusted []string `json:"trusted"`
	// Untrusted is the latest proxy seen that isn't trusted: TritonDrive
	// sees its address instead of people's.
	Untrusted     string     `json:"untrusted,omitempty"`
	UntrustedSeen *time.Time `json:"untrusted_seen,omitempty"`
}

func (a *API) signInProtection(w http.ResponseWriter, r *http.Request) {
	out := protectionReply{SignInProtection: a.S.SignInProtection(), Proxies: proxiesReply{Trusted: []string{}}}
	if p := a.Proxies; p != nil {
		for _, t := range p.Trusted {
			out.Proxies.Trusted = append(out.Proxies.Trusted, t.String())
		}
		if addr, at := p.Untrusted(); addr.IsValid() {
			out.Proxies.Untrusted, out.Proxies.UntrustedSeen = addr.String(), &at
		}
	}
	reply(w, http.StatusOK, out)
}

// unblock lets an address sign in again, or an account take sign-ins
// from anywhere again.
func (a *API) unblock(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Address string `json:"address"`
		Name    string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	var err error
	switch {
	case body.Address != "" && body.Name == "":
		err = a.S.Unblock(r.Context(), body.Address, userOf(r).Name)
	case body.Name != "" && body.Address == "":
		err = a.S.LiftProtection(r.Context(), body.Name, userOf(r).Name)
	default:
		fail(w, http.StatusBadRequest, "invalid", "give an address or a name")
		return
	}
	a.respond(w, r, http.StatusNoContent, nil, err)
}

func (a *API) myShares(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.SharesFor(r.Context(), userOf(r).Name)
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) sharePassword(w http.ResponseWriter, r *http.Request) {
	pw, err := a.S.SetSharePassword(r.Context(), userOf(r).Name)
	a.respond(w, r, http.StatusOK, map[string]string{"password": pw}, err)
}

// SMB passwords are made by the person, or by an administrator for a user
// who does not sign in here; either way they are shown once.
func (a *API) mySMBPassword(w http.ResponseWriter, r *http.Request) {
	pw, err := a.S.SetSMBPassword(r.Context(), userOf(r).Name)
	a.respond(w, r, http.StatusOK, map[string]string{"password": pw}, err)
}

func (a *API) clearMySMBPassword(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.ClearSMBPassword(r.Context(), userOf(r).Name))
}

func (a *API) userSMBPassword(w http.ResponseWriter, r *http.Request) {
	pw, err := a.S.SetSMBPassword(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]string{"password": pw}, err)
}

func (a *API) clearUserSMBPassword(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.ClearSMBPassword(r.Context(), r.PathValue("name")))
}

// S3 access keys (ADR-0032) are made by the person, or by an administrator
// for a user who does not sign in here; a key's secret is shown once.
type s3KeyRequest struct {
	Name string `json:"name"`
}

func (a *API) myS3Keys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.S.S3Keys(r.Context(), userOf(r).Name)
	a.respond(w, r, http.StatusOK, keys, err)
}

func (a *API) createMyS3Key(w http.ResponseWriter, r *http.Request) {
	var req s3KeyRequest
	if !decode(w, r, &req) {
		return
	}
	k, err := a.S.CreateS3Key(r.Context(), userOf(r).Name, req.Name)
	a.respond(w, r, http.StatusCreated, k, err)
}

func (a *API) deleteMyS3Key(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteS3Key(r.Context(), userOf(r).Name, r.PathValue("key")))
}

func (a *API) userS3Keys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.S.S3Keys(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, keys, err)
}

func (a *API) createUserS3Key(w http.ResponseWriter, r *http.Request) {
	var req s3KeyRequest
	if !decode(w, r, &req) {
		return
	}
	k, err := a.S.CreateS3Key(r.Context(), r.PathValue("name"), req.Name)
	a.respond(w, r, http.StatusCreated, k, err)
}

func (a *API) deleteUserS3Key(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteS3Key(r.Context(), r.PathValue("name"), r.PathValue("key")))
}

// Where buckets made over S3 go (ADR-0072).
func (a *API) bucketsSetting(w http.ResponseWriter, r *http.Request) {
	p, err := a.S.BucketPlace(r.Context())
	a.respond(w, r, http.StatusOK, p, err)
}

func (a *API) setBucketsSetting(w http.ResponseWriter, r *http.Request) {
	var p server.BucketPlace
	if decode(w, r, &p) {
		p, err := a.S.SetBucketPlace(r.Context(), p)
		a.respond(w, r, http.StatusOK, p, err)
	}
}

// Whether bucket policies may let anyone read without a key (ADR-0076).
func (a *API) publicBucketsSetting(w http.ResponseWriter, r *http.Request) {
	on, err := a.S.PublicBucketsOn(r.Context())
	a.respond(w, r, http.StatusOK, map[string]bool{"on": on}, err)
}

func (a *API) setPublicBucketsSetting(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, http.StatusOK, map[string]bool{"on": body.On}, a.S.SetPublicBucketsOn(r.Context(), body.On))
	}
}

// ---- Accounts ---------------------------------------------------------------------

func (a *API) accounts(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Accounts(r.Context())
	a.respond(w, r, http.StatusOK, nonNil(v), err)
}

func (a *API) addAccount(w http.ResponseWriter, r *http.Request) {
	var req server.AccountRequest
	if decode(w, r, &req) {
		v, err := a.S.AddAccount(r.Context(), req)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) testAccount(w http.ResponseWriter, r *http.Request) {
	var req server.AccountRequest
	if decode(w, r, &req) {
		v, err := a.S.TestAccount(r.Context(), req)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) refreshAccount(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.RefreshAccount(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, v, err)
}

// changeCredentials gives an account new credentials for the same storage
// (ADR-0042): {"settings": {...}}, settings left out keeping their values.
func (a *API) changeCredentials(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Settings map[string]string `json:"settings"`
	}
	if decode(w, r, &body) {
		v, err := a.S.ChangeCredentials(r.Context(), r.PathValue("name"), body.Settings)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

// speedTest measures an account now; it takes seconds to minutes. A test
// that ran but failed is still a result (its error says why).
func (a *API) speedTest(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.SpeedTest(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) performance(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Performance(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

// patchAccount changes an account's pool settings: the fields given.
func (a *API) patchAccount(w http.ResponseWriter, r *http.Request) {
	var body server.AccountChange
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.UpdateAccount(r.Context(), r.PathValue("name"), body))
	}
}

// traffic is an account's traffic by UTC day: ?days=N, 30 by default.
func (a *API) traffic(w http.ResponseWriter, r *http.Request) {
	days := 30
	if q := r.URL.Query().Get("days"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil {
			a.fail(w, r, fmt.Errorf("%w: days must be a number", server.ErrInvalid))
			return
		}
		days = n
	}
	v, err := a.S.Traffic(r.Context(), r.PathValue("name"), days)
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) deleteAccount(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteAccount(r.Context(), r.PathValue("name")))
}

// startGoogleAgain begins signing a Drive account in again (ADR-0042).
func (a *API) startGoogleAgain(w http.ResponseWriter, r *http.Request) {
	u, err := a.S.StartGoogleAgain(r.Context(), userOf(r).Name, r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]string{"url": u}, err)
}

func (a *API) startGoogle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string `json:"name"`
		Quota int64  `json:"quota"`
	}
	if decode(w, r, &body) {
		u, err := a.S.StartGoogle(r.Context(), userOf(r).Name, body.Name, body.Quota)
		a.respond(w, r, http.StatusOK, map[string]string{"url": u}, err)
	}
}

// googleCallback is where Google sends the browser back. It always
// redirects to the web application, with the outcome in the fragment.
func (a *API) googleCallback(w http.ResponseWriter, r *http.Request) {
	signInCallback(w, r, "Google", func(state, code string) (server.Account, bool, error) {
		return a.S.FinishGoogle(r.Context(), userOf(r).Name, state, code)
	})
}

// microsoftCallback is where Microsoft sends the browser back, the same
// way (ADR-0053).
func (a *API) microsoftCallback(w http.ResponseWriter, r *http.Request) {
	signInCallback(w, r, "Microsoft", func(state, code string) (server.Account, bool, error) {
		return a.S.FinishMicrosoft(r.Context(), userOf(r).Name, state, code)
	})
}

func signInCallback(w http.ResponseWriter, r *http.Request, who string, finish func(state, code string) (server.Account, bool, error)) {
	q := r.URL.Query()
	dest := "/#/accounts?"
	if e := q.Get("error"); e != "" {
		why := e
		if d := q.Get("error_description"); d != "" && who == "Microsoft" {
			why += ": " + d
		}
		dest += errorQuery(who + " sign-in was not completed: " + why)
	} else if acct, again, err := finish(q.Get("state"), q.Get("code")); err != nil {
		dest += errorQuery(err.Error())
	} else if again {
		dest += "signed_in=" + url.QueryEscape(acct.Name)
	} else {
		dest += "added=" + url.QueryEscape(acct.Name)
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (a *API) startMicrosoft(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name  string `json:"name"`
		Quota int64  `json:"quota"`
	}
	if decode(w, r, &body) {
		u, err := a.S.StartMicrosoft(r.Context(), userOf(r).Name, body.Name, body.Quota)
		a.respond(w, r, http.StatusOK, map[string]string{"url": u}, err)
	}
}

// startMicrosoftAgain begins signing a OneDrive account in again
// (ADR-0042).
func (a *API) startMicrosoftAgain(w http.ResponseWriter, r *http.Request) {
	u, err := a.S.StartMicrosoftAgain(r.Context(), userOf(r).Name, r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]string{"url": u}, err)
}

func (a *API) microsoft(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Microsoft(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) setMicrosoft(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID     string    `json:"client_id"`
		ClientSecret string    `json:"client_secret"`
		Expires      time.Time `json:"expires"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.SetMicrosoft(r.Context(), body.ClientID, body.ClientSecret, body.Expires))
	}
}

func (a *API) google(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Google(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) setGoogle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.SetGoogle(r.Context(), body.ClientID, body.ClientSecret))
	}
}

// ---- Pool ---------------------------------------------------------------------------

func (a *API) pool(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.PoolStatus(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

// patchPool changes the pool's name; a field left out stays as it is.
func (a *API) patchPool(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name *string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	var err error
	if body.Name != nil {
		err = a.S.RenamePool(r.Context(), *body.Name)
	} else {
		server.Unchanged(r.Context())
	}
	a.respond(w, r, 0, nil, err)
}

type accountList struct {
	Name     string   `json:"name"`
	PoolID   string   `json:"pool_id"`
	Accounts []string `json:"accounts"`
	// Secret opens an imported pool's key slots: a recovery key or a
	// passphrase (ADR-0044).
	Secret string `json:"secret"`
}

func (a *API) createPool(w http.ResponseWriter, r *http.Request) {
	var body accountList
	if !decode(w, r, &body) {
		return
	}
	if err := a.S.CreatePool(r.Context(), body.Name, body.Accounts); err != nil {
		a.fail(w, r, err)
		return
	}
	a.pool(w, r)
}

func (a *API) addToPool(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Account string `json:"account"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.AddToPool(r.Context(), body.Account))
	}
}

func (a *API) drain(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Draining bool `json:"draining"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.SetDraining(r.Context(), r.PathValue("name"), body.Draining))
	}
}

func (a *API) removeFromPool(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.RemoveFromPool(r.Context(), r.PathValue("name")))
}

func (a *API) scanPools(w http.ResponseWriter, r *http.Request) {
	var body accountList
	if decode(w, r, &body) {
		v, err := a.S.ScanPools(r.Context(), body.Accounts)
		a.respond(w, r, http.StatusOK, nonNil(v), err)
	}
}

func (a *API) importPool(w http.ResponseWriter, r *http.Request) {
	var body accountList
	if decode(w, r, &body) {
		v, err := a.S.ImportPool(r.Context(), body.PoolID, body.Accounts, body.Secret)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) rebalance(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.Rebalance(r.Context()))
}

func (a *API) stopRebalance(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.StopRebalance(r.Context()))
}

func (a *API) scrub(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Deep bool `json:"deep"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.Scrub(r.Context(), body.Deep))
	}
}

// lostFiles lists the files lost blocks leave unreadable (ADR-0040).
func (a *API) lostFiles(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.LostFiles(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) snapshot(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.Snapshot(r.Context()))
}

func (a *API) profiles(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Profiles(r.Context())
	a.respond(w, r, http.StatusOK, v, err)
}

// ---- Volumes ------------------------------------------------------------------------

type volumeJSON struct {
	Name      string     `json:"name"`
	Profile   string     `json:"profile"`
	Quota     int64      `json:"quota"`
	Used      int64      `json:"used"`
	Free      int64      `json:"free"`
	Created   time.Time  `json:"created"`
	Snapshots policyJSON `json:"snapshots"`
	// Private: the volume has its own key (ADR-0045); Locked: nobody has
	// opened it since the node started, or it was locked.
	Private bool `json:"private"`
	Locked  bool `json:"locked"`
	// Moving is its blocks moving to its profile, after a change of
	// protection (ADR-0052); left out when none is under way.
	Moving *server.Moving `json:"moving,omitempty"`
	// Description is a note for administrators; "" for none.
	Description string `json:"description"`
	// FastSaves: saves return once on the node's disk, before they are in
	// the accounts (ADR-0067). Saves is how long saves waited for the
	// accounts; left out until one has since the node started.
	FastSaves bool           `json:"fast_saves"`
	Saves     *saveWaitsJSON `json:"saves,omitempty"`
}

// saveWaitsJSON is how long a volume's saves waited for the accounts:
// since the node started, how many did and how many gave up; and of the
// last hundred, the average and the longest wait.
type saveWaitsJSON struct {
	Count          uint64  `json:"count"`
	Failed         uint64  `json:"failed"`
	AverageSeconds float64 `json:"average_seconds"`
	LongestSeconds float64 `json:"longest_seconds"`
}

// policyJSON is a volume's snapshot schedule.
type policyJSON struct {
	Hourly   int `json:"hourly"`
	Daily    int `json:"daily"`
	Weekly   int `json:"weekly"`
	Monthly  int `json:"monthly"`
	LockDays int `json:"lock_days"`
}

func volumeOut(v vfs.VolumeInfo) volumeJSON {
	p := v.Policy
	out := volumeJSON{Name: v.Name, Profile: v.Profile, Quota: v.Quota, Used: v.Used, Free: v.Free, Created: v.Created,
		Snapshots: policyJSON{Hourly: p.Hourly, Daily: p.Daily, Weekly: p.Weekly, Monthly: p.Monthly, LockDays: p.LockDays},
		Private:   v.Private, Locked: v.Locked, Description: v.Description, FastSaves: v.FastSaves}
	if s := v.Saves; s.Saves > 0 {
		out.Saves = &saveWaitsJSON{Count: s.Saves, Failed: s.Failed, AverageSeconds: s.Average.Seconds(), LongestSeconds: s.Longest.Seconds()}
	}
	return out
}

func (a *API) volumes(w http.ResponseWriter, r *http.Request) {
	vs, err := a.S.Volumes(r.Context())
	if errors.Is(err, server.ErrNoPool) {
		reply(w, http.StatusOK, []volumeJSON{})
		return
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	ms, err := a.S.Moves(r.Context())
	out := []volumeJSON{}
	for _, v := range vs {
		vj := volumeOut(v)
		if m, ok := ms[v.Name]; ok {
			vj.Moving = &m
		}
		out = append(out, vj)
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *API) createVolume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string `json:"name"`
		Profile string `json:"profile"`
		Quota   int64  `json:"quota"`
		Private bool   `json:"private"`
		// Description is optional; it is checked before the volume is made.
		Description string `json:"description"`
	}
	if decode(w, r, &body) {
		desc, err := server.VolumeDescription(body.Description)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		create := a.S.CreateVolume
		if body.Private {
			create = a.S.CreatePrivateVolume
		}
		v, err := create(r.Context(), body.Name, body.Profile, body.Quota)
		if err == nil && desc != "" {
			if err = a.S.SetVolumeDescription(r.Context(), v.Name, desc); err == nil {
				v.Description = desc
			}
		}
		a.respond(w, r, http.StatusCreated, volumeOut(v), err)
	}
}

// openVolume opens a private volume with the password of whoever asks, or
// for an administrator one of the node's recovery keys or passphrases.
func (a *API) openVolume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password string `json:"password"`
	}
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		v, err := a.S.OpenVolume(r.Context(), c.Value, r.PathValue("name"), body.Password)
		a.respond(w, r, http.StatusOK, volumeOut(v), err)
	}
}

// openShare opens the locked private volume a share of the user's is on,
// with their password (ADR-0045). Its users needn't know which volume
// that is, so the answer is empty and errors give the share's name
// (ADR-0051).
func (a *API) openShare(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		Password string `json:"password"`
	}
	if decode(w, r, &body) {
		c, _ := r.Cookie(CookieName) // present: guard checked the session
		_, err := a.S.OpenVolume(r.Context(), c.Value, pl.v.Name(), body.Password)
		a.respond(w, r, http.StatusNoContent, nil, pl.unnamed(err))
	}
}

func (a *API) lockVolume(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName)
	v, err := a.S.LockVolume(r.Context(), c.Value, r.PathValue("name"))
	a.respond(w, r, http.StatusOK, volumeOut(v), err)
}

// patchVolume changes the quota, the snapshot schedule, the protection,
// the description, faster saves and the name; a field left out stays as
// it is. The name changes last.
func (a *API) patchVolume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Quota     *int64      `json:"quota"`
		Snapshots *policyJSON `json:"snapshots"`
		Profile   *string     `json:"profile"`
		Name      *string     `json:"name"`
		// Description is set before a new name, which it then goes with.
		Description *string `json:"description"`
		// FastSaves turns faster saves on or off (ADR-0067).
		FastSaves *bool `json:"fast_saves"`
	}
	if !decode(w, r, &body) {
		return
	}
	name := r.PathValue("name")
	if p := body.Snapshots; p != nil {
		err := a.S.SetSnapshotPolicy(r.Context(), name, vfs.Policy{Hourly: p.Hourly, Daily: p.Daily, Weekly: p.Weekly, Monthly: p.Monthly, LockDays: p.LockDays})
		if err != nil {
			a.fail(w, r, err)
			return
		}
	}
	var err error
	if body.Quota != nil {
		err = a.S.SetVolumeQuota(r.Context(), name, *body.Quota)
	}
	if err == nil && body.Profile != nil {
		err = a.S.SetVolumeProfile(r.Context(), name, *body.Profile)
	}
	if err == nil && body.Description != nil {
		err = a.S.SetVolumeDescription(r.Context(), name, *body.Description)
	}
	if err == nil && body.FastSaves != nil {
		err = a.S.SetVolumeFastSaves(r.Context(), name, *body.FastSaves)
	}
	if err == nil && body.Name != nil {
		err = a.S.RenameVolume(r.Context(), name, *body.Name)
	}
	a.respond(w, r, 0, nil, err)
}

// makePrivate makes a volume private (ADR-0052).
func (a *API) makePrivate(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.MakeVolumePrivate(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, volumeOut(v), err)
}

func (a *API) deleteVolume(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteVolume(r.Context(), r.PathValue("name")))
}

// ---- Snapshots -----------------------------------------------------------------------

type snapshotJSON struct {
	ID          int64      `json:"id"`
	Name        string     `json:"name"`
	Auto        bool       `json:"auto"`
	Created     time.Time  `json:"created"`
	LockedUntil *time.Time `json:"locked_until,omitempty"`
}

func snapshotOut(s vfs.Snapshot) snapshotJSON {
	out := snapshotJSON{ID: s.ID, Name: s.Name, Auto: s.Auto, Created: s.Created}
	if !s.LockedUntil.IsZero() {
		out.LockedUntil = &s.LockedUntil
	}
	return out
}

// snapshots lists a volume's snapshots; with ?held=true, also the bytes
// only they hold, which reads every file record of the volume.
func (a *API) snapshots(w http.ResponseWriter, r *http.Request) {
	list, err := a.S.Snapshots(r.Context(), r.PathValue("name"), r.URL.Query().Get("held") == "true")
	out := struct {
		Snapshots []snapshotJSON `json:"snapshots"`
		Held      *int64         `json:"held,omitempty"`
	}{Snapshots: []snapshotJSON{}, Held: list.Held}
	for _, s := range list.Snapshots {
		out.Snapshots = append(out.Snapshots, snapshotOut(s))
	}
	a.respond(w, r, http.StatusOK, out, err)
}

func (a *API) takeSnapshot(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if decode(w, r, &body) {
		s, err := a.S.TakeSnapshot(r.Context(), r.PathValue("name"), body.Name)
		a.respond(w, r, http.StatusCreated, snapshotOut(s), err)
	}
}

func (a *API) deleteSnapshot(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid", "snapshot ids are numbers")
		return
	}
	a.respond(w, r, 0, nil, a.S.DeleteSnapshot(r.Context(), r.PathValue("name"), id))
}

// ---- Files in use ----------------------------------------------------------------------

// locks lists the locks every protocol holds on files (ADR-0030).
func (a *API) locks(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Locks(r.Context())
	a.respond(w, r, http.StatusOK, nonNil(v), err)
}

// releaseLock releases a client's lock, through the protocol it holds it
// by: WebDAV's and NFS's, not SMB's.
func (a *API) releaseLock(w http.ResponseWriter, r *http.Request) {
	var body struct {
		File     int64  `json:"file"`
		Protocol string `json:"protocol"`
		Owner    uint64 `json:"owner,string"`
	}
	if decode(w, r, &body) {
		a.respond(w, r, 0, nil, a.S.ReleaseLock(r.Context(), body.File, body.Protocol, body.Owner))
	}
}

// ---- Users and shares ----------------------------------------------------------------

func (a *API) users(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Users(r.Context())
	a.respond(w, r, http.StatusOK, nonNil(v), err)
}

func (a *API) createUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Password string `json:"password"`
		Admin    bool   `json:"admin"`
	}
	if decode(w, r, &body) {
		v, err := a.S.CreateUser(r.Context(), body.Name, body.Password, body.Admin)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

// createServiceAccount makes a service account; its token is shown once.
func (a *API) createServiceAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if decode(w, r, &body) {
		v, err := a.S.CreateServiceAccount(r.Context(), body.Name)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

// newServiceToken replaces a service account's token.
func (a *API) newServiceToken(w http.ResponseWriter, r *http.Request) {
	token, err := a.S.NewServiceToken(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]string{"token": token}, err)
}

// serviceShares lists the shares of the token's service account, or one
// with ?share=.
func (a *API) serviceShares(w http.ResponseWriter, r *http.Request, token string) {
	v, err := a.S.ServiceShares(r.Context(), token, false, r.URL.Query().Get("share"))
	a.serviceRespond(w, r, v, err)
}

// serviceOpen opens the private volumes of the token's service account's
// shares, or of the one named by {"share": ...}; a share whose volume
// stays locked is 403 volume_locked.
func (a *API) serviceOpen(w http.ResponseWriter, r *http.Request, token string) {
	var body struct {
		Share string `json:"share"`
	}
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}
	v, err := a.S.ServiceShares(r.Context(), token, true, body.Share)
	a.serviceRespond(w, r, v, err)
}

func (a *API) serviceRespond(w http.ResponseWriter, r *http.Request, v []server.ServiceShare, err error) {
	if errors.Is(err, server.ErrDenied) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="TritonDrive", error="invalid_token"`)
		fail(w, http.StatusUnauthorized, "bad_token", "not a service account's token, or one since replaced")
		return
	}
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) patchUser(w http.ResponseWriter, r *http.Request) {
	var u server.UserUpdate
	if decode(w, r, &u) {
		a.respond(w, r, 0, nil, a.S.UpdateUser(r.Context(), r.PathValue("name"), u))
	}
}

func (a *API) deleteUser(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteUser(r.Context(), r.PathValue("name")))
}

func (a *API) shares(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Shares(r.Context())
	a.respond(w, r, http.StatusOK, nonNil(v), err)
}

func (a *API) createShare(w http.ResponseWriter, r *http.Request) {
	var req server.ShareRequest
	if decode(w, r, &req) {
		v, err := a.S.CreateShare(r.Context(), req)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) updateShare(w http.ResponseWriter, r *http.Request) {
	var req server.ShareRequest
	if decode(w, r, &req) {
		v, err := a.S.UpdateShare(r.Context(), r.PathValue("name"), req)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) deleteShare(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteShare(r.Context(), r.PathValue("name")))
}

// liftGovernance ends the governance-mode retentions of a bucket's files
// (ADR-0074).
func (a *API) liftGovernance(w http.ResponseWriter, r *http.Request) {
	n, err := a.S.LiftGovernance(r.Context(), r.PathValue("name"))
	a.respond(w, r, http.StatusOK, map[string]int{"lifted": n}, err)
}

// ---- Disks (ADR-0056) -------------------------------------------------------------

func (a *API) disks(w http.ResponseWriter, r *http.Request) {
	v, err := a.S.Disks(r.Context())
	a.respond(w, r, http.StatusOK, nonNil(v), err)
}

func (a *API) createDisk(w http.ResponseWriter, r *http.Request) {
	var req server.DiskRequest
	if decode(w, r, &req) {
		v, err := a.S.CreateDisk(r.Context(), req)
		a.respond(w, r, http.StatusCreated, v, err)
	}
}

func (a *API) updateDisk(w http.ResponseWriter, r *http.Request) {
	var req server.DiskRequest
	if decode(w, r, &req) {
		v, err := a.S.UpdateDisk(r.Context(), r.PathValue("name"), req)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

func (a *API) deleteDisk(w http.ResponseWriter, r *http.Request) {
	a.respond(w, r, 0, nil, a.S.DeleteDisk(r.Context(), r.PathValue("name")))
}

// ---- Files ----------------------------------------------------------------------------

type entryJSON struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Dir      bool      `json:"dir"`
	Mode     string    `json:"mode"`
	Modified time.Time `json:"modified"`
	// Link is a symbolic link's target (ADR-0024). LinkDir says it leads
	// to a folder, which lists through the link; LinkBroken that it leads
	// nowhere in the volume.
	Link       string `json:"link,omitempty"`
	LinkDir    bool   `json:"link_dir,omitempty"`
	LinkBroken bool   `json:"link_broken,omitempty"`
	// Names is how many names a file with hard links has (ADR-0025);
	// omitted for one.
	Names int `json:"names,omitempty"`
	// Owner and Group are the owner's and group's names, or #id for ones
	// that no longer exist; omitted for none. ACL marks an entry with
	// permissions of its own (ADR-0026).
	Owner string `json:"owner,omitempty"`
	Group string `json:"group,omitempty"`
	ACL   bool   `json:"acl,omitempty"`
}

func entryOut(e vfs.Entry, names server.IDNames) entryJSON {
	j := entryJSON{Name: e.Name, Size: e.Size, Dir: e.IsDir, Mode: e.Mode.String(), Modified: e.ModTime, Link: e.Target,
		Owner: nameOf(e.Owner, names.Users), Group: nameOf(e.Group, names.Groups), ACL: e.HasACL}
	if e.Links > 1 {
		j.Names = e.Links
	}
	return j
}

func nameOf(id int64, names map[int64]string) string {
	if id == 0 {
		return ""
	}
	if n, ok := names[id]; ok {
		return n
	}
	return "#" + strconv.FormatInt(id, 10)
}

// at resolves p in v, following symbolic links inside the volume -- the
// last element only if follow -- as a file browser should (ADR-0024).
func at(r *http.Request, v *vfs.Volume, p string, follow bool) (string, error) {
	return v.Resolve(r.Context(), "/", p, follow)
}

// place is where the file routes work (ADR-0051): a volume as an
// administrator sees it -- the whole of it, past every ACL -- or a share
// as one of its users does: inside its folder, as themselves, and only
// reading if their access is read-only.
type place struct {
	v        *vfs.Volume
	root     string // "/" for a volume
	writable bool
	share    string // the share's name; "" for a volume
}

// inVolume runs a file route on the volume it names -- or, with
// ?snapshot=id, that snapshot's read-only view of it -- for an
// administrator.
func (a *API) inVolume(h func(http.ResponseWriter, *http.Request, place)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if v, ok := a.volume(w, r); ok {
			h(w, r, place{v: v, root: "/", writable: true})
		}
	}
}

// inShare runs a file route on one of the signed-in user's shares, as
// them: their ACLs apply, and other protocols' locks bind them.
func (a *API) inShare(h func(http.ResponseWriter, *http.Request, place)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("share")
		gs, err := a.S.Grants(r.Context(), userOf(r).Name)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		for _, g := range adapter.Through(gs, "web") {
			if g.Share == name {
				h(w, r.WithContext(g.Context(r.Context())), place{v: g.Volume, root: g.Root, writable: g.Writable, share: name})
				return
			}
		}
		fail(w, http.StatusNotFound, "not_found", "You have no share named "+strconv.Quote(name)+".")
	}
}

// at returns where p is in the place's volume, following symbolic links
// inside the place -- the last element's only if follow -- as a file
// browser should (ADR-0024).
func (pl place) at(r *http.Request, p string, follow bool) (string, error) {
	return pl.v.Resolve(r.Context(), pl.root, p, follow)
}

// atNew resolves where something is to be made. Missing folders, which
// MkdirAll makes, cannot be resolved: such a path is used as it is, below
// the place's folder, and the plain path operations never follow links in
// it.
func (pl place) atNew(r *http.Request, p string) string {
	if q, err := pl.at(r, p, false); err == nil {
		return q
	}
	return path.Join("/", pl.root, path.Clean("/"+p))
}

// readOnly refuses a change where the user may only read.
func (pl place) readOnly(w http.ResponseWriter) bool {
	if pl.writable {
		return false
	}
	fail(w, http.StatusForbidden, "denied", "You can only read this share.")
	return true
}

// said gives err the path as the share's user asked for it, not where
// the share's folder is in its volume.
func (pl place) said(err error, asked string) error {
	var pe *fs.PathError
	if err == nil || pl.share == "" || !errors.As(err, &pe) {
		return err
	}
	return &fs.PathError{Op: pe.Op, Path: path.Clean("/" + asked), Err: pe.Err}
}

// unnamed gives the share's name where err names the share's volume.
func (pl place) unnamed(err error) error {
	if err == nil || pl.share == "" {
		return err
	}
	return reworded{err, strings.ReplaceAll(err.Error(), "volume "+pl.v.Name(), "share "+pl.share)}
}

// reworded is an error in other words. What it is stays the same.
type reworded struct {
	error
	msg string
}

func (e reworded) Error() string { return e.msg }
func (e reworded) Unwrap() error { return e.error }

// names are the owners' and groups' names, for administrators only.
func (a *API) names(r *http.Request, pl place) (server.IDNames, error) {
	if pl.share != "" {
		return server.IDNames{}, nil
	}
	return a.S.Names(r.Context())
}

func (pl place) entry(e vfs.Entry, names server.IDNames) entryJSON {
	j := entryOut(e, names)
	if pl.share != "" {
		j.Owner, j.Group = "", ""
	}
	return j
}

// volume opens the request's volume -- or, with ?snapshot=id, that
// snapshot's read-only view of it.
func (a *API) volume(w http.ResponseWriter, r *http.Request) (*vfs.Volume, bool) {
	v, err := a.S.Volume(r.Context(), r.PathValue("volume"))
	if err == nil {
		if q := r.URL.Query().Get("snapshot"); q != "" {
			id, perr := strconv.ParseInt(q, 10, 64)
			if perr != nil {
				fail(w, http.StatusBadRequest, "invalid", "snapshot ids are numbers")
				return nil, false
			}
			v, err = v.Snapshot(r.Context(), id)
		}
	}
	if err != nil {
		a.fail(w, r, err)
		return nil, false
	}
	return v, true
}

// restore brings a file or folder back from a snapshot: in place
// (replace), or as a copy beside it.
func (a *API) restore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Snapshot int64  `json:"snapshot"`
		Path     string `json:"path"`
		Replace  bool   `json:"replace"`
	}
	v, err := a.S.Volume(r.Context(), r.PathValue("volume"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if decode(w, r, &body) {
		p, err := v.Restore(r.Context(), body.Snapshot, body.Path, body.Replace)
		if err == nil {
			a.S.RecordRestore(r.Context(), v.Name(), body.Snapshot, path.Join("/", body.Path), p, body.Replace)
		}
		a.respond(w, r, http.StatusOK, map[string]string{"path": p}, err)
	}
}

func (a *API) list(w http.ResponseWriter, r *http.Request, pl place) {
	asked := r.URL.Query().Get("path")
	dir, err := pl.at(r, asked, true)
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	entries, err := pl.v.List(r.Context(), dir)
	var names server.IDNames
	if err == nil {
		names, err = a.names(r, pl)
	}
	out := []entryJSON{}
	for _, e := range entries {
		j := pl.entry(e, names)
		if e.IsLink() {
			to, err := pl.at(r, path.Join("/", asked, e.Name), true)
			if err == nil {
				var te vfs.Entry
				te, err = pl.v.Stat(r.Context(), to)
				j.LinkDir = err == nil && te.IsDir
			}
			j.LinkBroken = err != nil
		}
		out = append(out, j)
	}
	a.respond(w, r, http.StatusOK, out, pl.said(err, asked))
}

func (a *API) remove(w http.ResponseWriter, r *http.Request, pl place) {
	asked := r.URL.Query().Get("path")
	if path.Clean("/"+asked) == "/" {
		fail(w, http.StatusBadRequest, "invalid", "name a file or folder to delete")
		return
	}
	if pl.readOnly(w) {
		return
	}
	p, err := pl.at(r, asked, false) // a link goes, not what it leads to
	if err == nil {
		_, err = pl.v.Stat(r.Context(), p)
	}
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	// The web app's deletes go to the trash (ADR-0060).
	_, err = pl.v.Trash(r.Context(), p, userOf(r).Name)
	a.respond(w, r, 0, nil, pl.said(err, asked))
}

func (a *API) download(w http.ResponseWriter, r *http.Request, pl place) {
	v := pl.v
	asked := r.URL.Query().Get("path")
	p, err := pl.at(r, asked, true)
	var f *vfs.File
	if err == nil {
		// A download cannot fail once its status is sent: another
		// protocol's lock refuses it before (ADR-0028).
		var e vfs.Entry
		if e, err = v.Stat(r.Context(), p); err == nil && !e.IsDir && e.Size > 0 {
			err = v.CheckLocks(r.Context(), e.ID, 0, e.Size-1, false)
			if err != nil {
				err = &fs.PathError{Op: "read", Path: p, Err: err}
			}
		}
	}
	if err == nil {
		f, err = v.Open(r.Context(), p)
	}
	if err != nil {
		a.fail(w, r, pl.said(err, asked))
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	name := path.Base(path.Clean("/" + asked))
	if r.URL.Query().Get("inline") == "1" {
		previewHeaders(w, name) // a preview (ADR-0060)
	} else {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

func (a *API) mkdir(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		Path string `json:"path"`
	}
	if !pl.readOnly(w) && decode(w, r, &body) {
		a.respond(w, r, 0, nil, pl.said(pl.v.MkdirAll(r.Context(), pl.atNew(r, body.Path), 0o755), body.Path))
	}
}

func (a *API) move(w http.ResponseWriter, r *http.Request, pl place) {
	var body struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if pl.readOnly(w) || !decode(w, r, &body) {
		return
	}
	if path.Clean("/"+body.From) == "/" || path.Clean("/"+body.To) == "/" {
		fail(w, http.StatusBadRequest, "invalid", "name a file or folder to move, and where to")
		return
	}
	from, err := pl.at(r, body.From, false) // a link moves, not what it leads to
	if err != nil {
		a.fail(w, r, pl.said(err, body.From))
		return
	}
	to := pl.atNew(r, body.To)
	if _, err := pl.v.Stat(r.Context(), to); err == nil {
		fail(w, http.StatusConflict, "conflict", "something named "+strconv.Quote(path.Base(body.To))+" already exists")
		return
	}
	a.respond(w, r, 0, nil, pl.said(pl.v.Rename(r.Context(), from, to), body.From))
}

// nonNil keeps empty lists as [] rather than null in JSON.
func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}
