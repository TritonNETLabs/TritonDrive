package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server"
)

// A second sign-in step (ADR-0058). /api/login answers {next, pending}
// when the password was right and a code is still needed: the browser
// sends the code to /api/login/code, which signs it in. "setup" means an
// administrator requires a step the person has not added yet:
// /api/login/setup gives what their app scans first.

// nextStep is a sign-in's answer while a code is still needed.
type nextStep struct {
	// Next is "code", or "setup" when the step is added first.
	Next    string `json:"next"`
	Pending string `json:"pending"`
}

func stepOf(need *server.NeedSecondStep) nextStep {
	if need.Setup {
		return nextStep{Next: "setup", Pending: need.Pending}
	}
	return nextStep{Next: "code", Pending: need.Pending}
}

// signedInReply is the person signed in, with their recovery codes when
// they just added the step.
type signedInReply struct {
	User          server.User `json:"user"`
	RecoveryCodes []string    `json:"recovery_codes,omitempty"`
}

type codesReply struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

type passwordRequest struct {
	Password string `json:"password"`
}

// loginCode finishes a sign-in with a code from the app or a recovery code.
func (a *API) loginCode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pending string `json:"pending"`
		Code    string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	r, browser := a.withBrowser(r)
	tok, u, codes, err := a.S.FinishSignIn(r.Context(), body.Pending, body.Code)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond) // as for a wrong password
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, tok, 0)
	http.SetCookie(w, browser)
	reply(w, http.StatusOK, signedInReply{User: u, RecoveryCodes: codes})
}

// loginSetup gives a sign-in that must add the step what the app scans.
func (a *API) loginSetup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Pending string `json:"pending"`
	}
	if decode(w, r, &body) {
		v, err := a.S.SignInSetup(r.Context(), body.Pending)
		a.respond(w, r, http.StatusOK, v, err)
	}
}

// ---- The signed-in user's own step ----------------------------------------------------

func (a *API) mySecondStep(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName) // present: guard checked the session
	v, err := a.S.SecondStep(r.Context(), c.Value)
	a.respond(w, r, http.StatusOK, v, err)
}

// startSecondStep makes a new secret for the person's app, with their
// password. The step is on once a code from it comes back.
func (a *API) startSecondStep(w http.ResponseWriter, r *http.Request) {
	var body passwordRequest
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	v, err := a.S.StartSecondStep(r.Context(), c.Value, body.Password)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond)
	}
	a.respond(w, r, http.StatusOK, v, err)
}

// confirmSecondStep turns the step on with the app's first code, and
// gives the recovery codes. The person's other sessions end.
func (a *API) confirmSecondStep(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	codes, err := a.S.ConfirmSecondStep(r.Context(), c.Value, body.Code)
	a.respond(w, r, http.StatusOK, codesReply{RecoveryCodes: codes}, err)
}

func (a *API) turnOffSecondStep(w http.ResponseWriter, r *http.Request) {
	var body passwordRequest
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	err := a.S.TurnOffSecondStep(r.Context(), c.Value, body.Password)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond)
	}
	a.respond(w, r, http.StatusNoContent, nil, err)
}

// newRecoveryCodes replaces the person's recovery codes.
func (a *API) newRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	var body passwordRequest
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	codes, err := a.S.NewRecoveryCodes(r.Context(), c.Value, body.Password)
	if errors.Is(err, server.ErrDenied) {
		time.Sleep(200 * time.Millisecond)
	}
	a.respond(w, r, http.StatusOK, codesReply{RecoveryCodes: codes}, err)
}

// ---- App passwords ---------------------------------------------------------------------

// newAppPassword is an app password just made: shown once.
type newAppPassword struct {
	server.AppPasswordInfo
	Password string `json:"password"`
}

func (a *API) appPasswords(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie(CookieName)
	v, err := a.S.AppPasswords(r.Context(), c.Value)
	a.respond(w, r, http.StatusOK, v, err)
}

func (a *API) createAppPassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	info, pw, err := a.S.CreateAppPassword(r.Context(), c.Value, body.Name)
	a.respond(w, r, http.StatusCreated, newAppPassword{AppPasswordInfo: info, Password: pw}, err)
}

func (a *API) deleteAppPassword(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", "no such app password")
		return
	}
	c, _ := r.Cookie(CookieName)
	a.respond(w, r, 0, nil, a.S.DeleteAppPassword(r.Context(), c.Value, id))
}

// ---- For administrators ----------------------------------------------------------------

// turnOffSecondStepFor turns off a user's step, for someone who lost their
// phone and codes. It asks for the administrator's password.
func (a *API) turnOffSecondStepFor(w http.ResponseWriter, r *http.Request) {
	var body passwordRequest
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	a.respond(w, r, http.StatusNoContent, nil, a.S.TurnOffSecondStepFor(r.Context(), c.Value, body.Password, r.PathValue("name")))
}

// secondStepSetting is who must use a second step: off, admins or everyone.
type secondStepSetting struct {
	Required string `json:"required"`
}

func (a *API) secondStepSetting(w http.ResponseWriter, r *http.Request) {
	who, err := a.S.SecondStepRequired(r.Context())
	a.respond(w, r, http.StatusOK, secondStepSetting{Required: who}, err)
}

func (a *API) setSecondStepSetting(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Required string `json:"required"`
		Password string `json:"password"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, _ := r.Cookie(CookieName)
	err := a.S.SetSecondStepRequired(r.Context(), c.Value, body.Password, body.Required)
	a.respond(w, r, http.StatusOK, secondStepSetting{Required: body.Required}, err)
}
