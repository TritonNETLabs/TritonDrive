package server

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys/tangtest"
)

// waitOpen waits for a private volume to be open.
func (x *fixture) waitOpen(volume string) {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, open := x.keyOf(volume); open {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.t.Fatalf("volume %s did not open", volume)
}

// tangServer is what Settings shows of the one Tang server, once it was
// asked since the start.
func (x *fixture) tangServer() TangServer {
	x.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		ts, err := x.s.TangServers(ctx)
		if err != nil || len(ts) != 1 {
			x.t.Fatalf("TangServers = %+v, %v", ts, err)
		}
		if ts[0].Checked != nil {
			return ts[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	x.t.Fatal("the Tang server was not asked")
	return TangServer{}
}

// TestTangServers: an administrator adds a Tang server, checking its
// thumbprint, and opts a private volume in; after a restart, the server's
// answer opens it, and while the server is down it stays locked until the
// server is back. A rotation of the server's keys is followed, and once
// its old keys are deleted the volume still opens. Opted out, the server
// loses its copy and the volume gets a new key.
func TestTangServers(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateVolume(ctx, "plain", "", 0); err != nil {
		t.Fatal(err)
	}
	x.write("secret", "a.txt", []byte("hello"))
	srv := tangtest.New(t)

	// Checked: its signing key's thumbprint, as tang-show-keys prints it.
	thp := srv.Signing().Thumbprint()
	if c, err := x.s.CheckTang(ctx, srv.URL+"/"); err != nil || c.URL != srv.URL || !slices.Equal(c.Thumbprints, []string{thp}) {
		t.Fatalf("CheckTang = %+v, %v", c, err)
	}
	for _, bad := range []string{"ftp://tang", "tang.example.com", "http://user:pw@tang", "http://tang/?a=b"} {
		if _, err := x.s.CheckTang(ctx, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("CheckTang(%q): %v", bad, err)
		}
	}
	srv.SetDown(true)
	if _, err := x.s.CheckTang(ctx, srv.URL); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("CheckTang, the server down: %v", err)
	}
	srv.SetDown(false)

	// Added with the right thumbprint and the administrator's password; the
	// binding is checked with the server at once.
	if _, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL, tangtest.New(t).Signing().Thumbprint()); !errors.Is(err, ErrInvalid) {
		t.Fatalf("another server's thumbprint: %v", err)
	}
	if _, err := x.s.AddTang(ctx, tok, "wrong", srv.URL, thp); !errors.Is(err, ErrDenied) {
		t.Fatalf("a wrong password: %v", err)
	}
	ts, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL, thp)
	if err != nil || ts.URL != srv.URL || !slices.Equal(ts.Thumbprints, []string{thp}) || len(ts.Volumes) != 0 || ts.Answered == nil {
		t.Fatalf("AddTang = %+v, %v", ts, err)
	}
	if srv.Recoveries() != 1 {
		t.Fatalf("%d recoveries at adding; want 1, the check", srv.Recoveries())
	}
	if _, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL+"/", thp); !errors.Is(err, ErrConflict) {
		t.Fatalf("added twice: %v", err)
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders before opting in = %s", got)
	}

	// Opted in, the volume open: the server holds a copy.
	if err := x.s.SetVolumeTang(ctx, tok, "correct horse", "plain", []string{ts.ID}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a volume that is not private: %v", err)
	}
	if err := x.s.SetVolumeTang(ctx, tok, "correct horse", "secret", []string{"nonesuch"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a server that is not there: %v", err)
	}
	if err := x.s.SetVolumeTang(ctx, tok, "correct horse", "secret", []string{ts.ID}); err != nil {
		t.Fatal(err)
	}
	if got, want := x.holders("secret"), "[tang:"+ts.ID+" user:admin]"; got != want {
		t.Fatalf("holders = %s; want %s", got, want)
	}
	if err := x.s.RemoveTang(ctx, tok, "correct horse", ts.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("removed while it opens a volume: %v", err)
	}

	// A restart: the server's answer opens it, with no one signing in.
	x.reopen()
	x.waitOpen("secret")
	if b, err := x.read("secret", "a.txt"); err != nil || string(b) != "hello" {
		t.Fatalf("read once open: %q, %v", b, err)
	}
	if got := x.tangServer(); got.Error != "" || !slices.Equal(got.Volumes, []TangVolume{{Volume: "secret", Bound: true}}) {
		t.Fatalf("TangServers = %+v", got)
	}

	// The server down: the volume stays locked, and Settings says why,
	// until the server answers again.
	srv.SetDown(true)
	x.reopen()
	if got := x.tangServer(); got.Error == "" || got.Answered != nil || !got.Volumes[0].Locked {
		t.Fatalf("TangServers, the server down = %+v", got)
	}
	if _, open := x.keyOf("secret"); open {
		t.Fatal("opened with the server down")
	}
	srv.SetDown(false)
	x.s.tangTick(ctx)
	if _, open := x.keyOf("secret"); !open {
		t.Fatal("not opened once the server answered")
	}
	if got := x.tangServer(); got.Error != "" || got.Answered == nil {
		t.Fatalf("TangServers, the server back = %+v", got)
	}

	// Its keys rotated: the new ones are trusted, signed by the old, and the
	// holder's key is bound to the new exchange key. With the old keys
	// deleted, a restart still opens the volume.
	srv.Rotate()
	x.s.tangTick(ctx)
	if got := x.tangServer(); got.Error != "" || !slices.Equal(got.Thumbprints, []string{srv.Signing().Thumbprint()}) {
		t.Fatalf("TangServers after a rotation = %+v", got)
	}
	srv.Forget()
	x.reopen()
	x.waitOpen("secret")

	// Rotated, and the old keys deleted before TritonDrive saw the new: it
	// trusts them only once an administrator checks them; then it binds a
	// new key pair, sealed for as the volume is open.
	srv.Rotate()
	srv.Forget()
	x.s.tangTick(ctx)
	if got := x.tangServer(); !got.Untrusted {
		t.Fatalf("TangServers, keys changed unsigned = %+v", got)
	}
	if _, err := x.s.TrustTang(ctx, tok, "correct horse", ts.ID, thp); !errors.Is(err, ErrInvalid) {
		t.Fatalf("trusting the old thumbprint again: %v", err)
	}
	got, err := x.s.TrustTang(ctx, tok, "correct horse", ts.ID, srv.Signing().Thumbprint())
	if err != nil || got.Untrusted || got.Error != "" || !slices.Equal(got.Volumes, []TangVolume{{Volume: "secret", Bound: true}}) {
		t.Fatalf("TrustTang = %+v, %v", got, err)
	}
	x.reopen()
	x.waitOpen("secret")

	// Opted out: the server's copy goes, and the volume changes key.
	k1, _ := x.keyOf("secret")
	if err := x.s.SetVolumeTang(ctx, tok, "correct horse", "secret", nil); err != nil {
		t.Fatal(err)
	}
	x.waitKeyChange("secret")
	if k2, _ := x.keyOf("secret"); k2 == k1 {
		t.Fatal("the volume's key did not change")
	}
	if got := x.holders("secret"); got != "[user:admin]" {
		t.Fatalf("holders after opting out = %s", got)
	}
	if err := x.s.RemoveTang(ctx, tok, "correct horse", ts.ID); err != nil {
		t.Fatal(err)
	}
	if ts, err := x.s.TangServers(ctx); err != nil || len(ts) != 0 {
		t.Fatalf("TangServers after removing = %+v, %v", ts, err)
	}
}

// TestTangOptInWhileLocked: a volume opted in while locked is not bound
// until someone opens it; a deleted volume is no longer the server's.
func TestTangOptInWhileLocked(t *testing.T) {
	x := newFixture(t, withKeeper(t))
	tok := x.admin()
	x.pool(1)
	if _, err := x.s.CreatePrivateVolume(ctx, "secret", "", 0); err != nil {
		t.Fatal(err)
	}
	srv := tangtest.New(t)
	ts, err := x.s.AddTang(ctx, tok, "correct horse", srv.URL, srv.Signing().Thumbprint())
	if err != nil {
		t.Fatal(err)
	}
	x.reopen()
	if err := x.s.SetVolumeTang(ctx, tok, "correct horse", "secret", []string{ts.ID}); err != nil {
		t.Fatal(err)
	}
	x.s.tangTick(ctx)
	if got := x.tangServer(); !slices.Equal(got.Volumes, []TangVolume{{Volume: "secret", Locked: true}}) {
		t.Fatalf("TangServers, opted in while locked = %+v", got)
	}
	if _, err := x.s.OpenVolume(ctx, tok, "secret", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if got := x.tangServer(); !slices.Equal(got.Volumes, []TangVolume{{Volume: "secret", Bound: true}}) {
		t.Fatalf("TangServers, once opened = %+v", got)
	}
	x.reopen()
	x.waitOpen("secret")

	if err := x.s.DeleteVolume(ctx, "secret"); err != nil {
		t.Fatal(err)
	}
	if got := x.tangServer(); len(got.Volumes) != 0 {
		t.Fatalf("TangServers after deleting the volume = %+v", got)
	}
	if err := x.s.RemoveTang(ctx, tok, "correct horse", ts.ID); err != nil {
		t.Fatal(err)
	}
}
