// Package systemtest is the conformance suite every system store driver
// (package systemstore) must pass: the records and their lookups, errors,
// transactions that are all or nothing, read-only views, concurrent use,
// and exporting and merging in the portable snapshot format.
package systemtest

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// Opener opens a fresh, empty store for one test. The suite closes it.
type Opener func(t *testing.T) systemstore.Store

var (
	ctx = context.Background()
	t0  = time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
)

// Run runs the suite.
func Run(t *testing.T, open Opener) {
	store := func(t *testing.T) systemstore.Store {
		s := open(t)
		t.Cleanup(func() { s.Close() })
		return s
	}
	t.Run("Users", func(t *testing.T) { users(t, store(t)) })
	t.Run("Sessions", func(t *testing.T) { sessions(t, store(t)) })
	t.Run("SessionDetails", func(t *testing.T) { sessionDetails(t, store(t)) })
	t.Run("SignInPlaces", func(t *testing.T) { signInPlaces(t, store(t)) })
	t.Run("SecondStep", func(t *testing.T) { secondStep(t, store(t)) })
	t.Run("AppPasswords", func(t *testing.T) { appPasswords(t, store(t)) })
	t.Run("Audit", func(t *testing.T) { audit(t, store(t)) })
	t.Run("Accounts", func(t *testing.T) { accounts(t, store(t)) })
	t.Run("Traffic", func(t *testing.T) { traffic(t, store(t)) })
	t.Run("PoolAndSettings", func(t *testing.T) { poolAndSettings(t, store(t)) })
	t.Run("Shares", func(t *testing.T) { shares(t, store(t)) })
	t.Run("Buckets", func(t *testing.T) { buckets(t, store(t)) })
	t.Run("BucketVersioning", func(t *testing.T) { bucketVersioning(t, store(t)) })
	t.Run("BucketObjectLock", func(t *testing.T) { bucketObjectLock(t, store(t)) })
	t.Run("BucketLifecycle", func(t *testing.T) { bucketLifecycle(t, store(t)) })
	t.Run("BucketPolicy", func(t *testing.T) { bucketPolicy(t, store(t)) })
	t.Run("Disks", func(t *testing.T) { disks(t, store(t)) })
	t.Run("Groups", func(t *testing.T) { groups(t, store(t)) })
	t.Run("States", func(t *testing.T) { states(t, store(t)) })
	t.Run("Locks", func(t *testing.T) { locks(t, store(t)) })
	t.Run("S3Keys", func(t *testing.T) { s3Keys(t, store(t)) })
	t.Run("Links", func(t *testing.T) { links(t, store(t)) })
	t.Run("VolumeKeys", func(t *testing.T) { volumeKeys(t, store(t)) })
	t.Run("Transactions", func(t *testing.T) { transactions(t, store(t)) })
	t.Run("Concurrent", func(t *testing.T) { concurrent(t, store(t)) })
	t.Run("ExportAndMerge", func(t *testing.T) { exportAndMerge(t, store(t), store(t)) })
}

func update(t *testing.T, s systemstore.Store, fn func(systemstore.Tx) error) {
	t.Helper()
	if err := s.Update(ctx, fn); err != nil {
		t.Fatal(err)
	}
}

func view(t *testing.T, s systemstore.Store, fn func(systemstore.Tx) error) {
	t.Helper()
	if err := s.View(ctx, fn); err != nil {
		t.Fatal(err)
	}
}

func mustUser(t *testing.T, s systemstore.Store, u systemstore.User) int64 {
	t.Helper()
	var id int64
	update(t, s, func(tx systemstore.Tx) (err error) {
		id, err = tx.CreateUser(u)
		return err
	})
	return id
}

func users(t *testing.T, s systemstore.Store) {
	admin := mustUser(t, s, systemstore.User{Name: "admin", Hash: []byte("h1"), Admin: true, Created: t0})
	alice := mustUser(t, s, systemstore.User{Name: "alice", Created: t0, Issuer: "https://idp", Subject: "s-alice"})
	err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateUser(systemstore.User{Name: "admin", Created: t0})
		return err
	})
	if !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("duplicate name: %v", err)
	}
	err = s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateUser(systemstore.User{Name: "other", Created: t0, Issuer: "https://idp", Subject: "s-alice"})
		return err
	})
	if !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("duplicate identity: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		u, err := tx.UserByName("admin")
		if err != nil || u.ID != admin || string(u.Hash) != "h1" || !u.Admin || !u.Created.Equal(t0) || u.Issuer != "" {
			t.Errorf("UserByName = %+v, %v", u, err)
		}
		u, err = tx.UserByIdentity("https://idp", "s-alice")
		if err != nil || u.ID != alice || u.Name != "alice" || len(u.Hash) != 0 || u.Subject != "s-alice" {
			t.Errorf("UserByIdentity = %+v, %v", u, err)
		}
		if u, err := tx.UserByID(alice); err != nil || u.Name != "alice" {
			t.Errorf("UserByID = %+v, %v", u, err)
		}
		for name, err := range map[string]error{
			"by name":     func() error { _, err := tx.UserByName("ghost"); return err }(),
			"by id":       func() error { _, err := tx.UserByID(999); return err }(),
			"by identity": func() error { _, err := tx.UserByIdentity("https://idp", "nobody"); return err }(),
		} {
			if !errors.Is(err, systemstore.ErrNotFound) {
				t.Errorf("missing user %s: %v", name, err)
			}
		}
		all, _ := tx.Users()
		if len(all) != 2 || all[0].Name != "admin" || all[1].Name != "alice" {
			t.Errorf("Users = %+v", all)
		}
		if n, _ := tx.CountUsers(); n != 2 {
			t.Errorf("CountUsers = %d", n)
		}
		if n, _ := tx.CountAdmins(); n != 1 {
			t.Errorf("CountAdmins = %d", n)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.SetUserHash(alice, []byte("share")); err != nil {
			return err
		}
		return tx.SetUserAdmin(alice, true)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if u, _ := tx.UserByID(alice); string(u.Hash) != "share" || !u.Admin {
			t.Errorf("after updates: %+v", u)
		}
		return nil
	})
	// User ids no one else has, and SMB passwords: a sealed hash.
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.SetUserUID(alice, 100001); err != nil {
			return err
		}
		return tx.SetUserSMB(alice, []byte("sealed-nt"))
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetUserUID(admin, 100001) }); !errors.Is(err, systemstore.ErrExists) {
		t.Errorf("a second user with the same user id: %v", err)
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateUser(systemstore.User{Name: "copycat", Created: t0, UID: 100001})
		return err
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Errorf("a new user with a taken user id: %v", err)
	}
	withID := mustUser(t, s, systemstore.User{Name: "dave", Created: t0, UID: 100007})
	view(t, s, func(tx systemstore.Tx) error {
		u, err := tx.UserByUID(100001)
		if err != nil || u.ID != alice || string(u.SMB) != "sealed-nt" || u.UID != 100001 {
			t.Errorf("UserByUID = %+v, %v", u, err)
		}
		if u, _ := tx.UserByName("admin"); len(u.SMB) != 0 || u.UID != 0 {
			t.Errorf("a user without an id or an SMB password = %+v", u)
		}
		if u, err := tx.UserByUID(100007); err != nil || u.ID != withID {
			t.Errorf("a user made with an id = %+v, %v", u, err)
		}
		if _, err := tx.UserByUID(100002); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("unknown user id: %v", err)
		}
		return nil
	})
	// Removing the password keeps the id.
	update(t, s, func(tx systemstore.Tx) error { return tx.SetUserSMB(alice, nil) })
	view(t, s, func(tx systemstore.Tx) error {
		if u, err := tx.UserByUID(100001); err != nil || len(u.SMB) != 0 {
			t.Errorf("after removing the password = %+v, %v", u, err)
		}
		return nil
	})
	for name, fn := range map[string]func(systemstore.Tx) error{
		"SetUserHash":  func(tx systemstore.Tx) error { return tx.SetUserHash(999, nil) },
		"SetUserAdmin": func(tx systemstore.Tx) error { return tx.SetUserAdmin(999, true) },
		"SetUserSMB":   func(tx systemstore.Tx) error { return tx.SetUserSMB(999, nil) },
		"SetUserUID":   func(tx systemstore.Tx) error { return tx.SetUserUID(999, 5) },
		"DeleteUser":   func(tx systemstore.Tx) error { return tx.DeleteUser(999) },
	} {
		if err := s.Update(ctx, fn); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("%s on a missing user: %v", name, err)
		}
	}
	// Deleting a user takes their sessions, share access and links along.
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.CreateSession(systemstore.Session{TokenHash: []byte("tok-a"), UserID: alice, Expires: t0.Add(time.Hour), Kind: "sso"}); err != nil {
			return err
		}
		if _, err := tx.CreateShare(systemstore.Share{Name: "s", Volume: "v", Path: "/", Created: t0, Access: []systemstore.Access{{User: "alice", Writable: true}}}); err != nil {
			return err
		}
		if err := tx.PutLoginLink(systemstore.LoginLink{TokenHash: []byte("link-a"), UserID: alice, Expires: t0.Add(time.Hour)}, t0); err != nil {
			return err
		}
		return tx.DeleteUser(alice)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if _, _, err := tx.Session([]byte("tok-a")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("session outlived its user: %v", err)
		}
		if g, _ := tx.GrantsFor("alice"); len(g) != 0 {
			t.Errorf("access outlived its user: %+v", g)
		}
		sh, _ := tx.Shares()
		if len(sh) != 1 || len(sh[0].Access) != 0 {
			t.Errorf("shares = %+v", sh)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error { _, err := tx.TakeLoginLink([]byte("link-a")); return err }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("login link outlived its user: %v", err)
	}
}

func sessions(t *testing.T, s systemstore.Store) {
	a := mustUser(t, s, systemstore.User{Name: "a", Hash: []byte("h"), Admin: true, Created: t0})
	b := mustUser(t, s, systemstore.User{Name: "b", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		for _, sess := range []systemstore.Session{
			{TokenHash: []byte("a1"), UserID: a, Expires: t0.Add(time.Hour), Kind: "password", Authed: t0},
			{TokenHash: []byte("a2"), UserID: a, Expires: t0.Add(time.Minute), Kind: "sso"},
			{TokenHash: []byte("b1"), UserID: b, Expires: t0.Add(-time.Minute), Kind: "password"},
		} {
			if err := tx.CreateSession(sess); err != nil {
				return err
			}
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		return tx.CreateSession(systemstore.Session{TokenHash: []byte("a1"), UserID: a, Expires: t0, Kind: "password"})
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("duplicate token: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		sess, u, err := tx.Session([]byte("a1"))
		if err != nil || sess.UserID != a || u.Name != "a" || !u.Admin || sess.Kind != "password" ||
			!sess.Expires.Equal(t0.Add(time.Hour)) || !sess.Authed.Equal(t0) {
			t.Errorf("Session = %+v %+v, %v", sess, u, err)
		}
		if sess, _, _ := tx.Session([]byte("a2")); !sess.Authed.IsZero() {
			t.Errorf("unknown authentication time = %v; want zero", sess.Authed)
		}
		if _, _, err := tx.Session([]byte("nope")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("missing session: %v", err)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.SetSessionExpiry([]byte("a2"), t0.Add(2*time.Hour)) })
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetSessionExpiry([]byte("nope"), t0) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("extending a missing session: %v", err)
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.DeleteSessions(systemstore.SessionFilter{}) }); err == nil {
		t.Error("an empty filter deleted every session")
	}
	// Filters: expired ones; then one user's of one kind; then by kind.
	exists := func(tok string) bool {
		var ok bool
		view(t, s, func(tx systemstore.Tx) error {
			_, _, err := tx.Session([]byte(tok))
			ok = err == nil
			return nil
		})
		return ok
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteSessions(systemstore.SessionFilter{ExpiredBefore: t0}) })
	if exists("b1") || !exists("a1") || !exists("a2") {
		t.Fatal("expiry filter")
	}
	update(t, s, func(tx systemstore.Tx) error {
		return tx.DeleteSessions(systemstore.SessionFilter{UserID: a, Kind: "password"})
	})
	if exists("a1") || !exists("a2") {
		t.Fatal("user and kind filter")
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteSession([]byte("a2")) })
	if exists("a2") {
		t.Fatal("DeleteSession")
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteSession([]byte("a2")) }) // already gone: fine
}

// sessionDetails: when and where sessions were made and used (ADR-0057).
func sessionDetails(t *testing.T, s systemstore.Store) {
	a := mustUser(t, s, systemstore.User{Name: "a", Hash: []byte("h"), Created: t0})
	b := mustUser(t, s, systemstore.User{Name: "b", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		for _, sess := range []systemstore.Session{
			{TokenHash: []byte("old"), UserID: a, Expires: t0.Add(time.Hour), Kind: "password"},
			{TokenHash: []byte("a1"), UserID: a, Expires: t0.Add(time.Hour), Kind: "password", Created: t0, Used: t0,
				Address: "192.0.2.7", Agent: "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0"},
			{TokenHash: []byte("a2"), UserID: a, Expires: t0.Add(time.Hour), Kind: "sso", Created: t0.Add(time.Minute), Used: t0.Add(time.Minute)},
			{TokenHash: []byte("b1"), UserID: b, Expires: t0.Add(time.Hour), Kind: "password", Created: t0, Used: t0},
		} {
			if err := tx.CreateSession(sess); err != nil {
				return err
			}
		}
		return nil
	})
	view(t, s, func(tx systemstore.Tx) error {
		sess, _, err := tx.Session([]byte("a1"))
		if err != nil || !sess.Created.Equal(t0) || !sess.Used.Equal(t0) || sess.Address != "192.0.2.7" || sess.Agent != "Mozilla/5.0 (X11; Linux x86_64) Firefox/140.0" {
			t.Errorf("Session = %+v, %v", sess, err)
		}
		if sess, _, _ := tx.Session([]byte("old")); !sess.Created.IsZero() || !sess.Used.IsZero() || sess.Address != "" {
			t.Errorf("a session without details = %+v", sess)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.TouchSession([]byte("a1"), t0.Add(time.Hour), "198.51.100.4") })
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.TouchSession([]byte("nope"), t0, "") }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("touching a missing session: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		list, err := tx.Sessions(a)
		var got []string
		for _, x := range list {
			got = append(got, string(x.TokenHash))
		}
		if err != nil || strings.Join(got, " ") != "a1 a2 old" {
			t.Fatalf("Sessions = %q, %v; want the latest used first: a1 a2 old", got, err)
		}
		if l := list[0]; !l.Used.Equal(t0.Add(time.Hour)) || l.Address != "198.51.100.4" || !l.Created.Equal(t0) || l.Kind != "password" || l.UserID != a {
			t.Errorf("touched session = %+v", l)
		}
		if list[1].Kind != "sso" || !list[1].Expires.Equal(t0.Add(time.Hour)) {
			t.Errorf("second session = %+v", list[1])
		}
		if none, err := tx.Sessions(999); err != nil || len(none) != 0 {
			t.Errorf("an unknown user's sessions = %v, %v", none, err)
		}
		return nil
	})
}

// signInPlaces: the places users signed in from (ADR-0057).
func signInPlaces(t *testing.T, s systemstore.Store) {
	a := mustUser(t, s, systemstore.User{Name: "a", Hash: []byte("h"), Created: t0})
	b := mustUser(t, s, systemstore.User{Name: "b", Hash: []byte("h"), Created: t0})
	knows := func(user int64, since time.Time, places ...string) bool {
		var ok bool
		view(t, s, func(tx systemstore.Tx) (err error) { ok, err = tx.KnowsPlace(user, places, since); return err })
		return ok
	}
	update(t, s, func(tx systemstore.Tx) error {
		return tx.AddPlaces(a, []string{"a:192.0.2.7", "b:browser1"}, t0, t0.Add(-30*24*time.Hour))
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.AddPlaces(b, []string{"a:198.51.100.4"}, t0, time.Time{}) })
	if !knows(a, t0, "a:203.0.113.1", "b:browser1") || !knows(a, t0, "a:192.0.2.7") {
		t.Error("a doesn't know a place she signed in from")
	}
	if knows(a, t0, "a:198.51.100.4") || knows(a, t0) || knows(b, t0, "a:192.0.2.7") {
		t.Error("a place known to the wrong user, or with no places")
	}
	if knows(a, t0.Add(time.Second), "a:192.0.2.7") {
		t.Error("a place last used before since is known")
	}
	// Used again later; an older time doesn't go back.
	update(t, s, func(tx systemstore.Tx) error {
		return tx.AddPlaces(a, []string{"a:192.0.2.7"}, t0.Add(time.Hour), time.Time{})
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.AddPlaces(a, []string{"a:192.0.2.7"}, t0, time.Time{}) })
	if !knows(a, t0.Add(time.Hour), "a:192.0.2.7") {
		t.Error("a place used again isn't known from then")
	}
	// Places last used before forget go.
	update(t, s, func(tx systemstore.Tx) error { return tx.AddPlaces(a, nil, t0, t0.Add(time.Minute)) })
	if knows(a, time.Time{}, "b:browser1") || !knows(a, time.Time{}, "a:192.0.2.7") || !knows(b, time.Time{}, "a:198.51.100.4") {
		t.Error("forgetting old places took the wrong ones")
	}
	// A user's places go with them.
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteUser(a) })
	if knows(a, time.Time{}, "a:192.0.2.7") {
		t.Error("a deleted user's places are kept")
	}
}

// secondStep: a user's sealed secret, codes taken once by their time step,
// and recovery codes each used once (ADR-0058).
func secondStep(t *testing.T, s systemstore.Store) {
	a := mustUser(t, s, systemstore.User{Name: "a", Hash: []byte("h"), Created: t0})
	b := mustUser(t, s, systemstore.User{Name: "b", Hash: []byte("h"), Created: t0})
	user := func(id int64) (u systemstore.User) {
		view(t, s, func(tx systemstore.Tx) (err error) { u, err = tx.UserByID(id); return err })
		return u
	}
	if u := user(a); len(u.Second) != 0 || u.SecondStep != 0 {
		t.Fatalf("a new user has a second step: %+v", u)
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.SetUserSecond(a, []byte("sealed")) })
	use := func(id, step int64) (ok bool) {
		update(t, s, func(tx systemstore.Tx) (err error) { ok, err = tx.UseSecondStep(id, step); return err })
		return ok
	}
	if !use(a, 100) || use(a, 100) || use(a, 99) || !use(a, 101) {
		t.Error("a code's time step is not taken once, in order")
	}
	if u := user(a); string(u.Second) != "sealed" || u.SecondStep != 101 {
		t.Errorf("after codes: %+v", u)
	}
	var byName systemstore.User
	view(t, s, func(tx systemstore.Tx) (err error) { byName, err = tx.UserByName("a"); return err })
	if string(byName.Second) != "sealed" {
		t.Error("the user by name lacks the second step")
	}
	// A new secret starts the steps again; nil removes it.
	update(t, s, func(tx systemstore.Tx) error { return tx.SetUserSecond(a, []byte("again")) })
	if u := user(a); string(u.Second) != "again" || u.SecondStep != 0 || !use(a, 50) {
		t.Errorf("a new secret: %+v", u)
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.SetUserSecond(a, nil) })
	if u := user(a); len(u.Second) != 0 {
		t.Errorf("removed: %+v", u)
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetUserSecond(999, []byte("x")) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing user's second step: %v", err)
	}

	// Recovery codes.
	left := func(id int64) (n int) {
		view(t, s, func(tx systemstore.Tx) (err error) { n, err = tx.RecoveryCodesLeft(id); return err })
		return n
	}
	useCode := func(id int64, h string) (ok bool) {
		update(t, s, func(tx systemstore.Tx) (err error) { ok, err = tx.UseRecoveryCode(id, []byte(h), t0); return err })
		return ok
	}
	update(t, s, func(tx systemstore.Tx) error {
		return tx.SetRecoveryCodes(a, [][]byte{[]byte("c1"), []byte("c2"), []byte("c3")})
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.SetRecoveryCodes(b, [][]byte{[]byte("c9")}) })
	if left(a) != 3 || left(b) != 1 {
		t.Fatalf("codes left: %d, %d", left(a), left(b))
	}
	if !useCode(a, "c2") || useCode(a, "c2") || useCode(a, "c9") || useCode(a, "nope") {
		t.Error("a recovery code is not used once, by its user")
	}
	if left(a) != 2 || left(b) != 1 {
		t.Errorf("codes left after one: %d, %d", left(a), left(b))
	}
	// New codes replace the old.
	update(t, s, func(tx systemstore.Tx) error { return tx.SetRecoveryCodes(a, [][]byte{[]byte("n1")}) })
	if left(a) != 1 || useCode(a, "c1") || !useCode(a, "n1") {
		t.Error("new recovery codes did not replace the old")
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.SetRecoveryCodes(b, nil) })
	if left(b) != 0 {
		t.Error("removing recovery codes left some")
	}
	// A user's codes go with them.
	update(t, s, func(tx systemstore.Tx) error { return tx.SetRecoveryCodes(b, [][]byte{[]byte("c9")}) })
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteUser(b) })
	if left(b) != 0 {
		t.Error("a deleted user's recovery codes are kept")
	}
}

// appPasswords: each a user's, found by hash, listed newest first, used,
// and removed (ADR-0058).
func appPasswords(t *testing.T, s systemstore.Store) {
	a := mustUser(t, s, systemstore.User{Name: "a", Hash: []byte("h"), Created: t0})
	b := mustUser(t, s, systemstore.User{Name: "b", Hash: []byte("h"), Created: t0})
	var laptop, phone int64
	update(t, s, func(tx systemstore.Tx) (err error) {
		if laptop, err = tx.CreateAppPassword(systemstore.AppPassword{UserID: a, Name: "laptop", Hash: []byte("h1"), Created: t0}); err != nil {
			return err
		}
		phone, err = tx.CreateAppPassword(systemstore.AppPassword{UserID: a, Name: "phone", Hash: []byte("h2"), Created: t0.Add(time.Minute)})
		return err
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateAppPassword(systemstore.AppPassword{UserID: b, Name: "same", Hash: []byte("h1"), Created: t0})
		return err
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Errorf("a second app password with the same hash: %v", err)
	}
	var list []systemstore.AppPassword
	view(t, s, func(tx systemstore.Tx) (err error) { list, err = tx.AppPasswords(a); return err })
	if len(list) != 2 || list[0].ID != phone || list[1].Name != "laptop" || !list[1].Created.Equal(t0) || !list[1].Used.IsZero() {
		t.Fatalf("a's app passwords: %+v", list)
	}
	view(t, s, func(tx systemstore.Tx) error {
		if p, err := tx.AppPasswordByHash(a, []byte("h1")); err != nil || p.ID != laptop || p.UserID != a {
			t.Errorf("by hash: %+v, %v", p, err)
		}
		if _, err := tx.AppPasswordByHash(b, []byte("h1")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("another user's app password by hash: %v", err)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.TouchAppPassword(laptop, t0.Add(time.Hour), "192.0.2.7") })
	view(t, s, func(tx systemstore.Tx) error {
		p, err := tx.AppPasswordByHash(a, []byte("h1"))
		if err != nil || !p.Used.Equal(t0.Add(time.Hour)) || p.Address != "192.0.2.7" {
			t.Errorf("after a use: %+v, %v", p, err)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.DeleteAppPassword(b, laptop) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("deleting another user's app password: %v", err)
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteAppPassword(a, laptop) })
	view(t, s, func(tx systemstore.Tx) (err error) { list, err = tx.AppPasswords(a); return err })
	if len(list) != 1 || list[0].ID != phone {
		t.Errorf("after deleting one: %+v", list)
	}
	// A user's app passwords go with them.
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteUser(a) })
	view(t, s, func(tx systemstore.Tx) (err error) { list, err = tx.AppPasswords(a); return err })
	if len(list) != 0 {
		t.Errorf("a deleted user's app passwords are kept: %+v", list)
	}
}

// audit: entries listed newest first, picked by who, area, whom, text
// and time, a page at a time, and the old ones removed (ADR-0059).
func audit(t *testing.T, s systemstore.Store) {
	entries := []systemstore.AuditEntry{
		{Time: t0, By: "admin", Address: "192.0.2.1", Protocol: "web", Agent: "Firefox", Area: "users", Action: "user.add",
			Text: "Added user alice.", About: "alice", Changes: `[{"what":"Administrator","to":"no"}]`},
		{Time: t0.Add(time.Minute), By: "alice", Address: "192.0.2.7", Protocol: "web", Area: "sign-ins", Action: "sign-in",
			Text: "Signed in.", About: "alice"},
		{Time: t0.Add(2 * time.Minute), By: "admin", Protocol: "web", Area: "shares", Action: "share.add", Text: "Added share Photos."},
		{Time: t0.Add(3 * time.Minute), Area: "volumes", Action: "volume.renamed", Text: "Finished renaming volume family."},
	}
	ids := make([]int64, len(entries))
	update(t, s, func(tx systemstore.Tx) (err error) {
		for i, e := range entries {
			if ids[i], err = tx.AddAudit(e); err != nil {
				return err
			}
		}
		return nil
	})
	pick := func(f systemstore.AuditFilter) []int64 {
		t.Helper()
		var got []systemstore.AuditEntry
		view(t, s, func(tx systemstore.Tx) (err error) { got, err = tx.Audit(f); return err })
		out := []int64{}
		for _, e := range got {
			out = append(out, e.ID)
		}
		return out
	}
	same := func(what string, got []int64, want ...int64) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(append([]int64{}, want...)) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	var all []systemstore.AuditEntry
	view(t, s, func(tx systemstore.Tx) (err error) { all, err = tx.Audit(systemstore.AuditFilter{}); return err })
	if len(all) != 4 || all[3].ID != ids[0] {
		t.Fatalf("every entry: %+v", all)
	}
	want := entries[0]
	want.ID = ids[0]
	if got := all[3]; !got.Time.Equal(t0) || got.By != want.By || got.Address != want.Address || got.Protocol != want.Protocol ||
		got.Agent != want.Agent || got.Area != want.Area || got.Action != want.Action || got.Text != want.Text ||
		got.About != want.About || got.Changes != want.Changes {
		t.Errorf("an entry read back: %+v, want %+v", got, want)
	}
	same("by admin", pick(systemstore.AuditFilter{By: "admin"}), ids[2], ids[0])
	same("in shares", pick(systemstore.AuditFilter{Area: "shares"}), ids[2])
	same("alice's", pick(systemstore.AuditFilter{Mine: "alice"}), ids[1], ids[0])
	same("photos, in any case", pick(systemstore.AuditFilter{Search: "PHOTOS"}), ids[2])
	same("an address", pick(systemstore.AuditFilter{Search: "192.0.2.7"}), ids[1])
	same("a change", pick(systemstore.AuditFilter{Search: "administrator"}), ids[0])
	same("a time", pick(systemstore.AuditFilter{Since: t0.Add(time.Minute), Until: t0.Add(3 * time.Minute)}), ids[2], ids[1])
	same("a page", pick(systemstore.AuditFilter{Limit: 2}), ids[3], ids[2])
	same("the next page", pick(systemstore.AuditFilter{Before: ids[2], Limit: 2}), ids[1], ids[0])
	same("nothing", pick(systemstore.AuditFilter{By: "bob"}))
	var n int64
	update(t, s, func(tx systemstore.Tx) (err error) {
		n, err = tx.DeleteAuditBefore(t0.Add(2 * time.Minute))
		return err
	})
	if n != 2 {
		t.Errorf("removed %d old entries, want 2", n)
	}
	same("after removing old ones", pick(systemstore.AuditFilter{}), ids[3], ids[2])
}

func accounts(t *testing.T, s systemstore.Store) {
	mk := func(name, domain string, inPool, draining bool) systemstore.Account {
		return systemstore.Account{Name: name, Provider: "folder", Domain: domain, Settings: []byte("sealed-" + name),
			Quota: 10, InPool: inPool, Draining: draining, Created: t0, Total: 100, Used: 40}
	}
	update(t, s, func(tx systemstore.Tx) error {
		for _, a := range []systemstore.Account{mk("c", "d/c", false, false), mk("a", "d/a", true, false), mk("b", "d/b", true, true)} {
			if err := tx.CreateAccount(a); err != nil {
				return err
			}
		}
		return nil
	})
	for name, a := range map[string]systemstore.Account{"name": mk("a", "d/new", false, false), "domain": mk("new", "d/a", false, false)} {
		if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.CreateAccount(a) }); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("duplicate %s: %v", name, err)
		}
	}
	names := func(f systemstore.AccountFilter) string {
		var out string
		view(t, s, func(tx systemstore.Tx) error {
			all, err := tx.Accounts(f)
			for _, a := range all {
				out += a.Name
			}
			return err
		})
		return out
	}
	for f, want := range map[systemstore.AccountFilter]string{
		{}:                                "abc",
		{InPool: true}:                    "ab",
		{InPool: true, NotDraining: true}: "a",
		{InPool: true, Except: "a"}:       "b",
		{NotDraining: true, Except: "c"}:  "a",
	} {
		if got := names(f); got != want {
			t.Errorf("Accounts(%+v) = %q, want %q", f, got, want)
		}
	}
	view(t, s, func(tx systemstore.Tx) error {
		a, err := tx.Account("a")
		if err != nil || string(a.Settings) != "sealed-a" || a.Quota != 10 || !a.InPool || a.Total != 100 || !a.Checked.IsZero() {
			t.Errorf("Account = %+v, %v", a, err)
		}
		if _, err := tx.Account("zz"); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("missing account: %v", err)
		}
		if a, err := tx.AccountNamedOrAt("x", "d/b"); err != nil || a.Name != "b" {
			t.Errorf("by domain = %+v, %v", a, err)
		}
		if a, err := tx.AccountNamedOrAt("c", "d/b"); err != nil || a.Name != "c" {
			t.Errorf("the name wins over the domain: %+v, %v", a, err)
		}
		if _, err := tx.AccountNamedOrAt("x", "d/x"); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("neither: %v", err)
		}
		return nil
	})
	t1 := t0.Add(time.Hour)
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.RecordAccountError("a", t1, "unreachable"); err != nil {
			return err
		}
		if err := tx.RecordAccountUsage("b", t1, 500, 50); err != nil {
			return err
		}
		if err := tx.SetAccountQuota("c", 77); err != nil {
			return err
		}
		if err := tx.SetAccountSettings("c", []byte("new key")); err != nil {
			return err
		}
		if err := tx.SetAccountDailyLimits("c", 750, 10_000); err != nil {
			return err
		}
		if err := tx.SetAccountAutoRebalance("c", true); err != nil {
			return err
		}
		return tx.SetAccountPool("c", true, true)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if a, _ := tx.Account("a"); a.Error != "unreachable" || !a.Checked.Equal(t1) || a.Total != 100 {
			t.Errorf("after an error: %+v", a)
		}
		if b, _ := tx.Account("b"); b.Error != "" || b.Total != 500 || b.Used != 50 || b.DailyUpload != 0 || b.AutoRebalance {
			t.Errorf("after usage: %+v", b)
		}
		if c, _ := tx.Account("c"); c.Quota != 77 || !c.InPool || !c.Draining || c.DailyUpload != 750 || c.DailyDownload != 10_000 || !c.AutoRebalance ||
			string(c.Settings) != "new key" {
			t.Errorf("after quota, settings, limits and membership: %+v", c)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.SetAccountAutoRebalance("c", false); err != nil {
			return err
		}
		return tx.CreateAccount(systemstore.Account{Name: "d", Provider: "gdrive", Domain: "d/d", Settings: []byte("x"),
			Created: t0, DailyUpload: 5, DailyDownload: 6, AutoRebalance: true})
	})
	view(t, s, func(tx systemstore.Tx) error {
		if c, _ := tx.Account("c"); c.AutoRebalance || c.DailyUpload != 750 {
			t.Errorf("auto-rebalance off: %+v", c)
		}
		if d, _ := tx.Account("d"); d.DailyUpload != 5 || d.DailyDownload != 6 || !d.AutoRebalance {
			t.Errorf("created with limits: %+v", d)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteAccount("d") })
	update(t, s, func(tx systemstore.Tx) error { return tx.RecordAccountUsage("a", t1, 1, 1) })
	view(t, s, func(tx systemstore.Tx) error {
		if a, _ := tx.Account("a"); a.Error != "" {
			t.Errorf("a good check left the error: %+v", a)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteAccount("c") })
	for name, fn := range map[string]func(systemstore.Tx) error{
		"DeleteAccount":           func(tx systemstore.Tx) error { return tx.DeleteAccount("c") },
		"SetAccountQuota":         func(tx systemstore.Tx) error { return tx.SetAccountQuota("c", 1) },
		"SetAccountSettings":      func(tx systemstore.Tx) error { return tx.SetAccountSettings("c", []byte("x")) },
		"SetAccountPool":          func(tx systemstore.Tx) error { return tx.SetAccountPool("c", true, false) },
		"SetAccountDailyLimits":   func(tx systemstore.Tx) error { return tx.SetAccountDailyLimits("c", 1, 1) },
		"SetAccountAutoRebalance": func(tx systemstore.Tx) error { return tx.SetAccountAutoRebalance("c", true) },
		"RecordAccountUsage":      func(tx systemstore.Tx) error { return tx.RecordAccountUsage("c", t1, 1, 1) },
		"RecordAccountError":      func(tx systemstore.Tx) error { return tx.RecordAccountError("c", t1, "x") },
	} {
		if err := s.Update(ctx, fn); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("%s on a missing account: %v", name, err)
		}
	}
}

// traffic: daily counts add up per account and day, and go with their
// account.
func traffic(t *testing.T, s systemstore.Store) {
	update(t, s, func(tx systemstore.Tx) error {
		for _, name := range []string{"a", "b"} {
			if err := tx.CreateAccount(systemstore.Account{Name: name, Provider: "folder", Domain: "d/" + name, Settings: []byte("x"), Created: t0}); err != nil {
				return err
			}
		}
		one := systemstore.Traffic{BytesUp: 1, BytesDown: 2, UpkeepUp: 3, UpkeepDown: 4, DataUp: 5, DataUpNs: 6,
			DataDown: 7, DataDownNs: 8, Requests: 9, Errors: 10, Throttled: 11}
		for _, r := range []struct {
			account, day string
		}{{"a", "2026-11-29"}, {"a", "2026-11-30"}, {"a", "2026-11-30"}, {"b", "2026-11-30"}, {"a", "2026-12-01"}} {
			if err := tx.AddTraffic(r.account, r.day, one); err != nil {
				return err
			}
		}
		return nil
	})
	view(t, s, func(tx systemstore.Tx) error {
		days, err := tx.TrafficOf("a", "2026-11-30", "2026-12-01")
		if err != nil {
			return err
		}
		want := []systemstore.TrafficDay{
			{Day: "2026-11-30", Traffic: systemstore.Traffic{BytesUp: 2, BytesDown: 4, UpkeepUp: 6, UpkeepDown: 8, DataUp: 10, DataUpNs: 12,
				DataDown: 14, DataDownNs: 16, Requests: 18, Errors: 20, Throttled: 22}},
			{Day: "2026-12-01", Traffic: systemstore.Traffic{BytesUp: 1, BytesDown: 2, UpkeepUp: 3, UpkeepDown: 4, DataUp: 5, DataUpNs: 6,
				DataDown: 7, DataDownNs: 8, Requests: 9, Errors: 10, Throttled: 11}},
		}
		if !reflect.DeepEqual(days, want) {
			t.Errorf("TrafficOf = %+v, want %+v", days, want)
		}
		on, err := tx.TrafficOn("2026-11-30")
		if err != nil {
			return err
		}
		if len(on) != 2 || on["a"].BytesUp != 2 || on["b"].BytesUp != 1 {
			t.Errorf("TrafficOn = %+v", on)
		}
		if none, err := tx.TrafficOf("b", "2026-12-01", "2026-12-31"); err != nil || len(none) != 0 {
			t.Errorf("no traffic: %+v, %v", none, err)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteAccount("a") })
	view(t, s, func(tx systemstore.Tx) error {
		if days, err := tx.TrafficOf("a", "2000-01-01", "2100-01-01"); err != nil || len(days) != 0 {
			t.Errorf("a deleted account's traffic stayed: %+v, %v", days, err)
		}
		if on, _ := tx.TrafficOn("2026-11-30"); len(on) != 1 {
			t.Errorf("deleting an account took another's traffic: %+v", on)
		}
		return nil
	})
}

func poolAndSettings(t *testing.T, s systemstore.Store) {
	view(t, s, func(tx systemstore.Tx) error {
		if _, ok, err := tx.Pool(); ok || err != nil {
			t.Errorf("Pool before creation: %v, %v", ok, err)
		}
		if _, ok, err := tx.Setting("k"); ok || err != nil {
			t.Errorf("unset setting: %v, %v", ok, err)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.RenamePool("abyss") }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("RenamePool without a pool: %v", err)
	}
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.SetSetting("k", []byte("v1")); err != nil {
			return err
		}
		if err := tx.SetSetting("k", []byte("v2")); err != nil {
			return err
		}
		return tx.CreatePool(systemstore.Pool{Name: "home", PoolID: "p1", Created: t0})
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		return tx.CreatePool(systemstore.Pool{Name: "again", PoolID: "p2", Created: t0})
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("a second pool: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		if p, ok, err := tx.Pool(); !ok || err != nil || p.Name != "home" || p.PoolID != "p1" || !p.Created.Equal(t0) {
			t.Errorf("Pool = %+v %v %v", p, ok, err)
		}
		if v, ok, _ := tx.Setting("k"); !ok || string(v) != "v2" {
			t.Errorf("Setting = %q %v", v, ok)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.RenamePool("abyss") })
	view(t, s, func(tx systemstore.Tx) error {
		if p, _, _ := tx.Pool(); p.Name != "abyss" || p.PoolID != "p1" || !p.Created.Equal(t0) {
			t.Errorf("Pool after RenamePool = %+v", p)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.DeleteSetting("k"); err != nil {
			return err
		}
		if err := tx.DeleteSetting("never-set"); err != nil { // missing: fine
			return err
		}
		return tx.DeletePool()
	})
	view(t, s, func(tx systemstore.Tx) error {
		if _, ok, _ := tx.Pool(); ok {
			t.Error("pool survived DeletePool")
		}
		if _, ok, _ := tx.Setting("k"); ok {
			t.Error("setting survived DeleteSetting")
		}
		return nil
	})
}

func shares(t *testing.T, s systemstore.Store) {
	mustUser(t, s, systemstore.User{Name: "bob", Hash: []byte("h"), Created: t0})
	mustUser(t, s, systemstore.User{Name: "amy", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateShare(systemstore.Share{Name: "photos", Volume: "media", Path: "/photos", Created: t0,
			Access: []systemstore.Access{{User: "bob", Writable: false}, {User: "amy", Writable: true}},
			NFS:    []systemstore.NFSAccess{{Network: "192.168.1.0/24", Writable: true}, {Network: "10.0.0.7/32", User: "amy"}}}); err != nil {
			return err
		}
		_, err := tx.CreateShare(systemstore.Share{Name: "docs", Volume: "office", Path: "/", Created: t0, SMBNoCaching: true})
		return err
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "twice", Volume: "v", Path: "/", Created: t0,
			NFS: []systemstore.NFSAccess{{Network: "10.0.0.0/8"}, {Network: "10.0.0.0/8", Writable: true}}})
		return err
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("a network listed twice: %v", err)
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "photos", Volume: "x", Path: "/", Created: t0})
		return err
	}); !errors.Is(err, systemstore.ErrExists) {
		t.Fatalf("duplicate share: %v", err)
	}
	// An unknown user fails the whole update.
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "new", Volume: "v", Path: "/", Created: t0, Access: []systemstore.Access{{User: "ghost"}}})
		return err
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Fatalf("access for an unknown user: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		all, err := tx.Shares()
		if err != nil || len(all) != 2 || all[0].Name != "docs" || all[1].Name != "photos" || len(all[0].Access) != 0 {
			t.Fatalf("Shares = %+v, %v; the failed share must not exist", all, err)
		}
		if acc := all[1].Access; len(acc) != 2 || acc[0] != (systemstore.Access{User: "amy", Writable: true}) || acc[1].User != "bob" {
			t.Errorf("access = %+v", acc)
		}
		if p := all[1]; p.Volume != "media" || p.Path != "/photos" || !p.Created.Equal(t0) || p.ID == 0 {
			t.Errorf("share = %+v", p)
		}
		if n, _ := tx.CountSharesOn("media"); n != 1 {
			t.Errorf("CountSharesOn = %d", n)
		}
		g, _ := tx.GrantsFor("amy")
		if len(g) != 1 || g[0].ID != all[1].ID || g[0].Share != "photos" || g[0].Volume != "media" || g[0].Path != "/photos" || !g[0].Writable || !g[0].Created.Equal(t0) {
			t.Errorf("GrantsFor = %+v", g)
		}
		if n := all[1].NFS; len(n) != 2 || n[0] != (systemstore.NFSAccess{Network: "10.0.0.7/32", User: "amy"}) || n[1] != (systemstore.NFSAccess{Network: "192.168.1.0/24", Writable: true}) {
			t.Errorf("NFS access = %+v", n)
		}
		if all[0].NFS == nil || len(all[0].NFS) != 0 {
			t.Errorf("a share without NFS access = %+v", all[0].NFS)
		}
		if !all[0].SMBNoCaching || all[1].SMBNoCaching {
			t.Errorf("SMB caching off: %v, %v", all[0].SMBNoCaching, all[1].SMBNoCaching)
		}
		ng, _ := tx.NFSGrants()
		if len(ng) != 2 || ng[0] != (systemstore.NFSGrant{ID: all[1].ID, Share: "photos", Volume: "media", Path: "/photos", Network: "10.0.0.7/32", User: "amy"}) || !ng[1].Writable || ng[1].User != "" {
			t.Errorf("NFSGrants = %+v", ng)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "photos", Volume: "media2", Path: "/p", Access: []systemstore.Access{{User: "bob", Writable: true}},
			NFS: []systemstore.NFSAccess{{Network: "fd00::/8", Writable: true}}, SMBNoCaching: true, NFSWait: true, Links: true})
	})
	view(t, s, func(tx systemstore.Tx) error {
		all, _ := tx.Shares()
		if p := all[1]; p.Volume != "media2" || p.Path != "/p" || len(p.Access) != 1 || !p.Access[0].Writable || len(p.NFS) != 1 || p.NFS[0].Network != "fd00::/8" || !p.SMBNoCaching || !p.NFSWait || !p.Links {
			t.Errorf("after update: %+v", p)
		}
		if g, _ := tx.GrantsFor("amy"); len(g) != 0 {
			t.Errorf("amy kept access: %+v", g)
		}
		if ng, _ := tx.NFSGrants(); len(ng) != 1 || ng[0].Volume != "media2" || ng[0].Path != "/p" || !ng[0].Wait {
			t.Errorf("NFSGrants after update = %+v", ng)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "ghost", Volume: "v", Path: "/"})
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("updating a missing share: %v", err)
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "photos", Volume: "media2", Path: "/p", NFS: []systemstore.NFSAccess{{Network: "fd00::/8", User: "ghost"}}})
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("NFS clients acting as a missing user: %v", err)
	}
	// NFS clients acting as a deleted user act as nobody.
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.UpdateShare(systemstore.Share{Name: "photos", Volume: "media2", Path: "/p", NFS: []systemstore.NFSAccess{{Network: "fd00::/8", User: "amy"}}}); err != nil {
			return err
		}
		amy, _ := tx.UserByName("amy")
		return tx.DeleteUser(amy.ID)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if ng, _ := tx.NFSGrants(); len(ng) != 1 || ng[0].User != "" {
			t.Errorf("NFS clients acting as a deleted user = %+v", ng)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteShare("photos") })
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.DeleteShare("photos") }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("deleting a missing share: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		if g, _ := tx.GrantsFor("bob"); len(g) != 0 {
			t.Errorf("access outlived its share: %+v", g)
		}
		if g, _ := tx.NFSGrants(); len(g) != 0 {
			t.Errorf("NFS access outlived its share: %+v", g)
		}
		return nil
	})
}

// buckets: shares made over S3, with their maker, tags and CORS rules, and
// the users who may make them (ADR-0072).
func buckets(t *testing.T, s systemstore.Store) {
	amy := mustUser(t, s, systemstore.User{Name: "amy", Hash: []byte("h"), Created: t0})
	mustUser(t, s, systemstore.User{Name: "bob", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error { return tx.SetUserBuckets(amy, true) })
	view(t, s, func(tx systemstore.Tx) error {
		if a, _ := tx.UserByName("amy"); !a.Buckets {
			t.Errorf("amy may not make buckets: %+v", a)
		}
		if b, _ := tx.UserByName("bob"); b.Buckets {
			t.Errorf("bob may make buckets: %+v", b)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetUserBuckets(9999, true) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing user: %v", err)
	}
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/buckets/logs", Created: t0,
			Access: []systemstore.Access{{User: "amy", Writable: true}}, Maker: "amy", Tags: []byte(`{"team":"ops"}`), CORS: []byte("<CORSConfiguration/>")}); err != nil {
			return err
		}
		_, err := tx.CreateShare(systemstore.Share{Name: "photos", Volume: "media", Path: "/photos", Created: t0})
		return err
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "ghost", Volume: "media", Path: "/g", Created: t0, Maker: "ghost"})
		return err
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a share made by a missing user: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		all, _ := tx.Shares()
		if len(all) != 2 || all[0].Maker != "amy" || string(all[0].Tags) != `{"team":"ops"}` || string(all[0].CORS) != "<CORSConfiguration/>" {
			t.Errorf("a bucket made over S3 = %+v", all)
		}
		if len(all) == 2 && (all[1].Maker != "" || all[1].Tags != nil || all[1].CORS != nil) {
			t.Errorf("a share with no maker, tags or rules = %+v", all[1])
		}
		return nil
	})
	// Changing the share keeps them; they change on their own.
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/buckets/logs", Access: []systemstore.Access{{User: "bob"}}})
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.SetShareTags("photos", []byte(`{"a":"b"}`)); err != nil {
			return err
		}
		return tx.SetShareCORS("logs", nil)
	})
	view(t, s, func(tx systemstore.Tx) error {
		all, _ := tx.Shares()
		if all[0].Maker != "amy" || string(all[0].Tags) != `{"team":"ops"}` || all[0].CORS != nil {
			t.Errorf("after changes = %+v", all[0])
		}
		if string(all[1].Tags) != `{"a":"b"}` {
			t.Errorf("tags set = %q", all[1].Tags)
		}
		return nil
	})
	for _, set := range []func(tx systemstore.Tx) error{
		func(tx systemstore.Tx) error { return tx.SetShareTags("ghost", []byte("{}")) },
		func(tx systemstore.Tx) error { return tx.SetShareCORS("ghost", []byte("<x/>")) },
	} {
		if err := s.Update(ctx, set); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a missing share: %v", err)
		}
	}
	// A deleted maker leaves the share without one.
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteUser(amy) })
	view(t, s, func(tx systemstore.Tx) error {
		if all, _ := tx.Shares(); all[0].Maker != "" {
			t.Errorf("a deleted maker stayed: %+v", all[0])
		}
		return nil
	})
}

// bucketVersioning: a share's bucket versioning, set on its own, kept
// when the share changes and carried in its users' grants (ADR-0073).
func bucketVersioning(t *testing.T, s systemstore.Store) {
	mustUser(t, s, systemstore.User{Name: "amy", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs", Created: t0,
			Access: []systemstore.Access{{User: "amy", Writable: true}}}); err != nil {
			return err
		}
		_, err := tx.CreateShare(systemstore.Share{Name: "kept", Volume: "media", Path: "/kept", Created: t0,
			Access: []systemstore.Access{{User: "amy"}}, Versioning: "Suspended"})
		return err
	})
	versioning := func(want ...string) {
		t.Helper()
		view(t, s, func(tx systemstore.Tx) error {
			all, _ := tx.Shares()
			gs, _ := tx.GrantsFor("amy")
			if len(all) != 2 || len(gs) != 2 {
				t.Fatalf("shares %+v, grants %+v", all, gs)
			}
			for i := range all {
				if all[i].Versioning != want[i] || gs[i].Versioning != want[i] {
					t.Errorf("%s: share %q, grant %q; want %q", all[i].Name, all[i].Versioning, gs[i].Versioning, want[i])
				}
			}
			return nil
		})
	}
	versioning("Suspended", "")
	update(t, s, func(tx systemstore.Tx) error { return tx.SetShareVersioning("logs", "Enabled") })
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs2", Access: []systemstore.Access{{User: "amy"}}})
	})
	versioning("Suspended", "Enabled")
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetShareVersioning("ghost", "Enabled") }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing share: %v", err)
	}
}

// bucketObjectLock: a share's bucket Object Lock, set on its own, kept
// when the share changes and carried in its users' grants (ADR-0074).
func bucketObjectLock(t *testing.T, s systemstore.Store) {
	mustUser(t, s, systemstore.User{Name: "amy", Hash: []byte("h"), Created: t0})
	on := []byte(`{"Enabled":true}`)
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs", Created: t0,
			Access: []systemstore.Access{{User: "amy", Writable: true}}}); err != nil {
			return err
		}
		_, err := tx.CreateShare(systemstore.Share{Name: "kept", Volume: "media", Path: "/kept", Created: t0,
			Access: []systemstore.Access{{User: "amy"}}, Versioning: "Enabled", ObjectLock: on})
		return err
	})
	locks := func(want ...string) {
		t.Helper()
		view(t, s, func(tx systemstore.Tx) error {
			all, _ := tx.Shares()
			gs, _ := tx.GrantsFor("amy")
			if len(all) != 2 || len(gs) != 2 {
				t.Fatalf("shares %+v, grants %+v", all, gs)
			}
			for i := range all {
				if string(all[i].ObjectLock) != want[i] || string(gs[i].ObjectLock) != want[i] {
					t.Errorf("%s: share %q, grant %q; want %q", all[i].Name, all[i].ObjectLock, gs[i].ObjectLock, want[i])
				}
			}
			return nil
		})
	}
	locks(string(on), "")
	rule := `{"Enabled":true,"DefaultRetention":{"Days":30,"Mode":"COMPLIANCE"}}`
	update(t, s, func(tx systemstore.Tx) error { return tx.SetShareObjectLock("logs", []byte(rule)) })
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs2", Access: []systemstore.Access{{User: "amy"}}})
	})
	locks(string(on), rule)
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetShareObjectLock("ghost", on) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing share: %v", err)
	}
}

// bucketLifecycle: a share's bucket lifecycle rules, set and removed on
// their own, and kept when the share changes (ADR-0075).
func bucketLifecycle(t *testing.T, s systemstore.Store) {
	rules := []byte(`{"rules":[{"status":"Enabled"}]}`)
	update(t, s, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs", Created: t0, Lifecycle: rules})
		return err
	})
	has := func(want string) {
		t.Helper()
		view(t, s, func(tx systemstore.Tx) error {
			if all, _ := tx.Shares(); len(all) != 1 || string(all[0].Lifecycle) != want {
				t.Errorf("shares %+v; want lifecycle %q", all, want)
			}
			return nil
		})
	}
	has(string(rules))
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "logs", Volume: "media", Path: "/logs2"})
	})
	has(string(rules))
	update(t, s, func(tx systemstore.Tx) error { return tx.SetShareLifecycle("logs", nil) })
	has("")
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetShareLifecycle("ghost", rules) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing share: %v", err)
	}
}

// bucketPolicy: a share's bucket policy, set and removed on its own, and
// kept when the share changes (ADR-0076).
func bucketPolicy(t *testing.T, s systemstore.Store) {
	policy := []byte(`{"by":"alice","doc":"e30="}`)
	update(t, s, func(tx systemstore.Tx) error {
		_, err := tx.CreateShare(systemstore.Share{Name: "site", Volume: "media", Path: "/site", Created: t0, Policy: policy})
		return err
	})
	has := func(want string) {
		t.Helper()
		view(t, s, func(tx systemstore.Tx) error {
			if all, _ := tx.Shares(); len(all) != 1 || string(all[0].Policy) != want {
				t.Errorf("shares %+v; want policy %q", all, want)
			}
			return nil
		})
	}
	has(string(policy))
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateShare(systemstore.Share{Name: "site", Volume: "media", Path: "/site2"})
	})
	has(string(policy))
	update(t, s, func(tx systemstore.Tx) error { return tx.SetSharePolicy("site", nil) })
	has("")
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.SetSharePolicy("ghost", policy) }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a missing share: %v", err)
	}
}

// disks: disks served over NVMe/TCP and the machines that may use them
// (ADR-0056).
func disks(t *testing.T, s systemstore.Store) {
	const u1, u2 = "6f1c2a9e-0d4b-4c41-9b1e-1a2b3c4d5e6f", "0e7d4f1a-8b2c-4d3e-a5f6-778899aabbcc"
	hostA, hostB := "nqn.2014-08.org.nvmexpress:uuid:aaaa", "nqn.2014-08.org.nvmexpress:uuid:bbbb"
	var vmID int64
	update(t, s, func(tx systemstore.Tx) error {
		var err error
		vmID, err = tx.CreateDisk(systemstore.Disk{Name: "vm", Volume: "media", UUID: u1, Size: 64 << 30, Created: t0,
			Machines: []systemstore.DiskMachine{{Host: hostB, Network: "10.0.0.7/32"}, {Host: hostA, Network: "192.168.1.0/24"}, {Host: hostA, Network: "10.0.0.0/8"}}})
		if err != nil {
			return err
		}
		_, err = tx.CreateDisk(systemstore.Disk{Name: "db", Volume: "office", UUID: u2, Size: 1 << 30, Created: t0})
		return err
	})
	for name, d := range map[string]systemstore.Disk{
		"the same name": {Name: "vm", Volume: "x", UUID: "11111111-2222-3333-4444-555555555555", Size: 4096, Created: t0},
		"the same UUID": {Name: "other", Volume: "x", UUID: u1, Size: 4096, Created: t0},
		"a machine listed twice": {Name: "twice", Volume: "x", UUID: "22222222-2222-3333-4444-555555555555", Size: 4096, Created: t0,
			Machines: []systemstore.DiskMachine{{Host: hostA, Network: "10.0.0.0/8"}, {Host: hostA, Network: "10.0.0.0/8"}}},
	} {
		if err := s.Update(ctx, func(tx systemstore.Tx) error {
			_, err := tx.CreateDisk(d)
			return err
		}); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("a disk with %s: %v", name, err)
		}
	}
	view(t, s, func(tx systemstore.Tx) error {
		all, err := tx.Disks()
		if err != nil || len(all) != 2 || all[0].Name != "db" || all[1].Name != "vm" {
			t.Fatalf("Disks = %+v, %v; the failed disks must not exist", all, err)
		}
		if d := all[0]; d.Machines == nil || len(d.Machines) != 0 || d.Volume != "office" || d.Size != 1<<30 || d.UUID != u2 {
			t.Errorf("db = %+v", d)
		}
		vm := all[1]
		if vm.ID != vmID || vm.Volume != "media" || vm.UUID != u1 || vm.Size != 64<<30 || !vm.Created.Equal(t0) {
			t.Errorf("vm = %+v", vm)
		}
		want := []systemstore.DiskMachine{{Host: hostA, Network: "10.0.0.0/8"}, {Host: hostA, Network: "192.168.1.0/24"}, {Host: hostB, Network: "10.0.0.7/32"}}
		if !reflect.DeepEqual(vm.Machines, want) {
			t.Errorf("machines = %+v", vm.Machines)
		}
		if n, _ := tx.CountDisksOn("media"); n != 1 {
			t.Errorf("CountDisksOn = %d", n)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		return tx.UpdateDisk(systemstore.Disk{Name: "vm", Volume: "media2", UUID: "ignored", Size: 1,
			Machines: []systemstore.DiskMachine{{Network: "fd00::/8"}}})
	})
	view(t, s, func(tx systemstore.Tx) error {
		all, _ := tx.Disks()
		if vm := all[1]; vm.Volume != "media2" || vm.UUID != u1 || vm.Size != 64<<30 || len(vm.Machines) != 1 || vm.Machines[0] != (systemstore.DiskMachine{Network: "fd00::/8"}) {
			t.Errorf("after update: %+v", vm)
		}
		if n, _ := tx.CountDisksOn("media"); n != 0 {
			t.Errorf("CountDisksOn the old volume = %d", n)
		}
		return nil
	})
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		return tx.UpdateDisk(systemstore.Disk{Name: "ghost", Volume: "v"})
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("updating a missing disk: %v", err)
	}
	update(t, s, func(tx systemstore.Tx) error { return tx.DeleteDisk("vm") })
	if err := s.Update(ctx, func(tx systemstore.Tx) error { return tx.DeleteDisk("vm") }); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("deleting a missing disk: %v", err)
	}
	update(t, s, func(tx systemstore.Tx) error {
		// The name and UUID are free again, and no machines are left over.
		_, err := tx.CreateDisk(systemstore.Disk{Name: "vm", Volume: "media", UUID: u1, Size: 4096, Created: t0})
		return err
	})
	view(t, s, func(tx systemstore.Tx) error {
		if all, _ := tx.Disks(); len(all) != 2 || len(all[1].Machines) != 0 {
			t.Errorf("after deleting and adding again: %+v", all)
		}
		return nil
	})
}

func groups(t *testing.T, s systemstore.Store) {
	for _, n := range []string{"alice", "bob", "carol"} {
		mustUser(t, s, systemstore.User{Name: n, Created: t0})
	}
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateGroup(systemstore.Group{Name: "staff", GID: 200001, Members: []string{"bob", "alice"}, Created: t0}); err != nil {
			return err
		}
		_, err := tx.CreateGroup(systemstore.Group{Name: "empty", GID: 200002, Created: t0})
		return err
	})
	for name, g := range map[string]systemstore.Group{
		"same name": {Name: "staff", GID: 200009, Created: t0},
		"same id":   {Name: "other", GID: 200001, Created: t0},
	} {
		if err := s.Update(ctx, func(tx systemstore.Tx) error { _, err := tx.CreateGroup(g); return err }); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Update(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateGroup(systemstore.Group{Name: "ghosts", GID: 200003, Members: []string{"nobody"}, Created: t0})
		return err
	}); !errors.Is(err, systemstore.ErrNotFound) {
		t.Errorf("a member who is not a user: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		all, err := tx.Groups()
		if err != nil || len(all) != 2 || all[0].Name != "empty" || len(all[0].Members) != 0 || all[0].Members == nil ||
			all[1].Name != "staff" || all[1].GID != 200001 || fmt.Sprint(all[1].Members) != "[alice bob]" || !all[1].Created.Equal(t0) {
			t.Errorf("Groups = %+v, %v", all, err)
		}
		if g, err := tx.Group("staff"); err != nil || fmt.Sprint(g.Members) != "[alice bob]" {
			t.Errorf("Group = %+v, %v", g, err)
		}
		if g, err := tx.GroupByGID(200002); err != nil || g.Name != "empty" {
			t.Errorf("GroupByGID = %+v, %v", g, err)
		}
		if _, err := tx.Group("nope"); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("unknown group: %v", err)
		}
		if _, err := tx.GroupByGID(1); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("unknown group id: %v", err)
		}
		if g, err := tx.GroupsOf("alice"); err != nil || len(g) != 1 || g[0].Name != "staff" || g[0].GID != 200001 {
			t.Errorf("GroupsOf = %+v, %v", g, err)
		}
		if g, err := tx.GroupsOf("carol"); err != nil || len(g) != 0 {
			t.Errorf("GroupsOf a user in none = %+v, %v", g, err)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.SetGroupMembers("empty", []string{"carol", "alice", "carol"}) })
	view(t, s, func(tx systemstore.Tx) error {
		if g, _ := tx.GroupsOf("alice"); len(g) != 2 || g[0].Name != "empty" || g[1].Name != "staff" {
			t.Errorf("GroupsOf after SetGroupMembers = %+v", g)
		}
		return nil
	})
	// A deleted user leaves their groups; a deleted group, its members.
	update(t, s, func(tx systemstore.Tx) error {
		a, _ := tx.UserByName("alice")
		if err := tx.DeleteUser(a.ID); err != nil {
			return err
		}
		return tx.DeleteGroup("empty")
	})
	view(t, s, func(tx systemstore.Tx) error {
		if g, _ := tx.Group("staff"); fmt.Sprint(g.Members) != "[bob]" {
			t.Errorf("a deleted user is still a member: %+v", g)
		}
		if g, _ := tx.GroupsOf("carol"); len(g) != 0 {
			t.Errorf("a deleted group is still listed: %+v", g)
		}
		return nil
	})
	for name, fn := range map[string]func(systemstore.Tx) error{
		"SetGroupMembers": func(tx systemstore.Tx) error { return tx.SetGroupMembers("nope", nil) },
		"DeleteGroup":     func(tx systemstore.Tx) error { return tx.DeleteGroup("nope") },
		"a missing member": func(tx systemstore.Tx) error {
			return tx.SetGroupMembers("staff", []string{"bob", "nobody"})
		},
	} {
		if err := s.Update(ctx, fn); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.View(ctx, func(tx systemstore.Tx) error { return tx.DeleteGroup("staff") }); err == nil {
		t.Error("a view deleted a group")
	}
}

func links(t *testing.T, s systemstore.Store) {
	alice := mustUser(t, s, systemstore.User{Name: "alice", Hash: []byte("h"), Created: t0})
	bob := mustUser(t, s, systemstore.User{Name: "bob", Hash: []byte("h"), Created: t0})
	var share, a1, a2, b1 int64
	update(t, s, func(tx systemstore.Tx) (err error) {
		share, err = tx.CreateShare(systemstore.Share{Name: "docs", Volume: "media", Path: "/docs", Created: t0, Links: true,
			Access: []systemstore.Access{{User: "alice"}, {User: "bob"}}})
		if err != nil {
			return err
		}
		if a1, err = tx.CreateLink(systemstore.Link{Hash: []byte("hash-1"), Code: []byte("sealed-1"), UserID: alice, ShareID: share, Volume: "media",
			Pool: "pool", Inode: 7, Name: "report.pdf", Password: []byte("bcrypt"), Expires: t0.Add(24 * time.Hour), Created: t0}); err != nil {
			return err
		}
		if a2, err = tx.CreateLink(systemstore.Link{Hash: []byte("hash-2"), Code: []byte("sealed-2"), UserID: alice, Volume: "media",
			Pool: "pool", Inode: 8, Name: "photos", Dir: true, Created: t0.Add(time.Minute)}); err != nil {
			return err
		}
		b1, err = tx.CreateLink(systemstore.Link{Hash: []byte("hash-3"), Code: []byte("sealed-3"), UserID: bob, ShareID: share, Volume: "media",
			Pool: "pool", Inode: 7, Name: "report.pdf", Created: t0.Add(2 * time.Minute)})
		return err
	})
	update(t, s, func(tx systemstore.Tx) error {
		if _, err := tx.CreateLink(systemstore.Link{Hash: []byte("hash-1"), Code: []byte("x"), UserID: bob, Volume: "media", Pool: "p", Inode: 1, Name: "x", Created: t0}); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("a taken code: %v", err)
		}
		if _, err := tx.CreateLink(systemstore.Link{Hash: []byte("hash-9"), Code: []byte("x"), UserID: 9999, Volume: "media", Pool: "p", Inode: 1, Name: "x", Created: t0}); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a link for no user: %v", err)
		}
		if _, err := tx.CreateLink(systemstore.Link{Hash: []byte("hash-9"), Code: []byte("x"), UserID: bob, ShareID: 9999, Volume: "media", Pool: "p", Inode: 1, Name: "x", Created: t0}); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a link in no share: %v", err)
		}
		if err := tx.SetLinkCode(a2, []byte("sealed again")); err != nil {
			return err
		}
		if err := tx.SetLink(a1, nil, time.Time{}); err != nil {
			return err
		}
		if err := tx.UseLink(a2, t0.Add(time.Hour), 2); err != nil {
			return err
		}
		if err := tx.UseLink(a2, t0.Add(time.Minute), 1); err != nil { // an older use keeps the last
			return err
		}
		for _, err := range []error{tx.SetLink(9999, nil, t0), tx.UseLink(9999, t0, 1), tx.SetLinkCode(9999, []byte("x"))} {
			if !errors.Is(err, systemstore.ErrNotFound) {
				t.Errorf("a missing link: %v", err)
			}
		}
		return nil
	})
	view(t, s, func(tx systemstore.Tx) error {
		l, err := tx.LinkByHash([]byte("hash-1"))
		if err != nil || l.ID != a1 || l.User != "alice" || l.Share != "docs" || l.ShareID != share || l.Volume != "media" || l.Pool != "pool" ||
			l.Inode != 7 || l.Name != "report.pdf" || l.Dir || len(l.Password) != 0 || !l.Expires.IsZero() || !l.Created.Equal(t0) || !l.Used.IsZero() {
			t.Errorf("LinkByHash = %+v, %v", l, err)
		}
		l, err = tx.Link(a2)
		if err != nil || l.Share != "" || l.ShareID != 0 || !l.Dir || string(l.Code) != "sealed again" || l.Downloads != 3 || !l.Used.Equal(t0.Add(time.Hour)) {
			t.Errorf("Link = %+v, %v", l, err)
		}
		if _, err := tx.LinkByHash([]byte("nope")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a missing link: %v", err)
		}
		if mine, _ := tx.Links(alice); len(mine) != 2 || mine[0].ID != a1 || mine[1].ID != a2 {
			t.Errorf("alice's links = %+v", mine)
		}
		if all, _ := tx.Links(0); len(all) != 3 || all[2].ID != b1 {
			t.Errorf("everyone's links = %+v", all)
		}
		if g, _ := tx.GrantsFor("bob"); len(g) != 1 || !g[0].Links {
			t.Errorf("bob's grants = %+v", g)
		}
		return nil
	})
	// Links go with their share and their user.
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.DeleteLink(a1); err != nil {
			return err
		}
		if err := tx.DeleteLink(a1); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("deleting a deleted link: %v", err)
		}
		if err := tx.DeleteShare("docs"); err != nil {
			return err
		}
		return tx.DeleteUser(alice)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if all, _ := tx.Links(0); len(all) != 0 {
			t.Errorf("links left = %+v", all)
		}
		return nil
	})
}

func s3Keys(t *testing.T, s systemstore.Store) {
	alice := mustUser(t, s, systemstore.User{Name: "alice", Hash: []byte("h"), Created: t0})
	bob := mustUser(t, s, systemstore.User{Name: "bob", Hash: []byte("h"), Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		for i, k := range []systemstore.S3Key{
			{AccessKey: "TDKALICE1", UserID: alice, Name: "laptop", Secret: []byte("sealed-1"), Created: t0},
			{AccessKey: "TDKALICE2", UserID: alice, Name: "backups", Secret: []byte("sealed-2"), Created: t0.Add(time.Minute)},
			{AccessKey: "TDKBOB1", UserID: bob, Name: "laptop", Secret: []byte("sealed-3"), Created: t0.Add(2 * time.Minute)},
		} {
			if err := tx.CreateS3Key(k); err != nil {
				return fmt.Errorf("key %d: %w", i, err)
			}
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.CreateS3Key(systemstore.S3Key{AccessKey: "TDKALICE1", UserID: bob, Name: "other", Secret: []byte("x"), Created: t0}); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("a taken access key id: %v", err)
		}
		if err := tx.CreateS3Key(systemstore.S3Key{AccessKey: "TDKALICE3", UserID: alice, Name: "laptop", Secret: []byte("x"), Created: t0}); !errors.Is(err, systemstore.ErrExists) {
			t.Errorf("a name alice already has: %v", err)
		}
		if err := tx.CreateS3Key(systemstore.S3Key{AccessKey: "TDKNOBODY", UserID: 9999, Name: "x", Secret: []byte("x"), Created: t0}); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a key for no user: %v", err)
		}
		if err := tx.SetS3KeySecret("TDKALICE2", []byte("sealed again")); err != nil {
			return err
		}
		if err := tx.SetS3KeySecret("TDKNONE", []byte("x")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("sealing a missing key's secret: %v", err)
		}
		return tx.TouchS3Key("TDKALICE2", t0.Add(time.Hour))
	})
	view(t, s, func(tx systemstore.Tx) error {
		k, err := tx.S3Key("TDKALICE2")
		if err != nil || k.User != "alice" || k.UserID != alice || k.Name != "backups" || string(k.Secret) != "sealed again" ||
			!k.Created.Equal(t0.Add(time.Minute)) || !k.LastUsed.Equal(t0.Add(time.Hour)) {
			t.Errorf("S3Key = %+v, %v", k, err)
		}
		if _, err := tx.S3Key("TDKNONE"); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("a missing key: %v", err)
		}
		mine, _ := tx.S3Keys(alice)
		if len(mine) != 2 || mine[0].AccessKey != "TDKALICE1" || mine[1].AccessKey != "TDKALICE2" || !mine[0].LastUsed.IsZero() {
			t.Errorf("alice's keys = %+v", mine)
		}
		if all, _ := tx.S3Keys(0); len(all) != 3 || all[2].User != "bob" {
			t.Errorf("everyone's keys = %+v", all)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.DeleteS3Key("TDKALICE1"); err != nil {
			return err
		}
		if err := tx.DeleteS3Key("TDKALICE1"); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("deleting a deleted key: %v", err)
		}
		if err := tx.TouchS3Key("TDKALICE1", t0); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("touching a deleted key: %v", err)
		}
		return tx.DeleteUser(bob)
	})
	view(t, s, func(tx systemstore.Tx) error {
		if all, _ := tx.S3Keys(0); len(all) != 1 || all[0].AccessKey != "TDKALICE2" {
			t.Errorf("after deleting a key and bob, the keys = %+v", all)
		}
		return nil
	})
}

func locks(t *testing.T, s systemstore.Store) {
	update(t, s, func(tx systemstore.Tx) error {
		for _, l := range []struct{ p, k, d string }{{"webdav", "t1", "one"}, {"webdav", "t2", "two"}, {"nfs", "t1", "nfs's"}} {
			if err := tx.PutLock(l.p, l.k, []byte(l.d)); err != nil {
				return err
			}
		}
		if err := tx.PutLock("webdav", "t1", []byte("one, again")); err != nil {
			return err
		}
		return tx.PutLock("webdav", "t2", nil)
	})
	view(t, s, func(tx systemstore.Tx) error {
		dav, err := tx.Locks("webdav")
		if err != nil || len(dav) != 1 || string(dav["t1"]) != "one, again" {
			t.Errorf("webdav's locks = %q, %v", dav, err)
		}
		nfs, _ := tx.Locks("nfs")
		if len(nfs) != 1 || string(nfs["t1"]) != "nfs's" {
			t.Errorf("nfs's locks = %q", nfs)
		}
		if none, _ := tx.Locks("smb"); len(none) != 0 {
			t.Errorf("smb's locks = %q", none)
		}
		return nil
	})
	update(t, s, func(tx systemstore.Tx) error { return tx.PutLock("smb", "gone", nil) }) // deleting nothing is fine
}

func states(t *testing.T, s systemstore.Store) {
	uid := mustUser(t, s, systemstore.User{Name: "admin", Hash: []byte("h"), Admin: true, Created: t0})
	update(t, s, func(tx systemstore.Tx) error {
		if err := tx.PutOAuthState(systemstore.OAuthState{State: "old", UserID: uid, Name: "x", Expires: t0.Add(-time.Minute)}, t0.Add(-time.Hour)); err != nil {
			return err
		}
		if err := tx.PutOAuthState(systemstore.OAuthState{State: "o1", UserID: uid, Name: "drive", Quota: 5, Expires: t0.Add(time.Minute)}, t0); err != nil {
			return err
		}
		if err := tx.PutOAuthState(systemstore.OAuthState{State: "o2", UserID: uid, Name: "drive", Again: true, Provider: "onedrive", Expires: t0.Add(time.Minute)}, t0); err != nil {
			return err
		}
		if err := tx.PutSSOState(systemstore.SSOState{State: "s1", Nonce: "n", Verifier: "v", Reauth: true, ReturnTo: "settings", Created: t0, Expires: t0.Add(time.Minute)}, t0); err != nil {
			return err
		}
		return tx.PutLoginLink(systemstore.LoginLink{TokenHash: []byte("l1"), UserID: uid, Expires: t0.Add(time.Minute)}, t0)
	})
	var o, again systemstore.OAuthState
	var sso systemstore.SSOState
	var l systemstore.LoginLink
	update(t, s, func(tx systemstore.Tx) (err error) {
		if o, err = tx.TakeOAuthState("o1"); err != nil {
			return err
		}
		if again, err = tx.TakeOAuthState("o2"); err != nil {
			return err
		}
		if sso, err = tx.TakeSSOState("s1"); err != nil {
			return err
		}
		l, err = tx.TakeLoginLink([]byte("l1"))
		return err
	})
	if o.Owner != "admin" || o.UserID != uid || o.Name != "drive" || o.Quota != 5 || !o.Expires.Equal(t0.Add(time.Minute)) || o.Again || o.Provider != "gdrive" {
		t.Errorf("OAuth state = %+v", o)
	}
	if again.Name != "drive" || !again.Again || again.Provider != "onedrive" {
		t.Errorf("OAuth state signing in again = %+v", again)
	}
	if sso.Nonce != "n" || sso.Verifier != "v" || !sso.Reauth || sso.ReturnTo != "settings" || !sso.Created.Equal(t0) {
		t.Errorf("SSO state = %+v", sso)
	}
	if l.UserID != uid || !l.Expires.Equal(t0.Add(time.Minute)) {
		t.Errorf("login link = %+v", l)
	}
	// Each is taken once; the expired OAuth state was cleaned up by Put.
	for name, fn := range map[string]func(systemstore.Tx) error{
		"OAuth again":   func(tx systemstore.Tx) error { _, err := tx.TakeOAuthState("o1"); return err },
		"OAuth expired": func(tx systemstore.Tx) error { _, err := tx.TakeOAuthState("old"); return err },
		"SSO again":     func(tx systemstore.Tx) error { _, err := tx.TakeSSOState("s1"); return err },
		"link again":    func(tx systemstore.Tx) error { _, err := tx.TakeLoginLink([]byte("l1")); return err },
	} {
		if err := s.Update(ctx, fn); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func transactions(t *testing.T, s systemstore.Store) {
	// An update that fails leaves nothing behind.
	boom := errors.New("boom")
	err := s.Update(ctx, func(tx systemstore.Tx) error {
		if _, err := tx.CreateUser(systemstore.User{Name: "temp", Created: t0}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Update hid the error: %v", err)
	}
	view(t, s, func(tx systemstore.Tx) error {
		if n, _ := tx.CountUsers(); n != 0 {
			t.Errorf("a failed update was committed: %d users", n)
		}
		return nil
	})
	// A view cannot change anything.
	err = s.View(ctx, func(tx systemstore.Tx) error {
		_, err := tx.CreateUser(systemstore.User{Name: "sneaky", Created: t0})
		return err
	})
	if err == nil {
		t.Fatal("a view wrote")
	}
	// A view sees one snapshot even while an update commits.
	mustUser(t, s, systemstore.User{Name: "first", Created: t0})
	view(t, s, func(tx systemstore.Tx) error {
		before, _ := tx.CountUsers()
		mustUser(t, s, systemstore.User{Name: "second", Created: t0})
		after, _ := tx.CountUsers()
		if before != after {
			t.Errorf("the view's snapshot moved: %d then %d", before, after)
		}
		return nil
	})
	var cancelled context.Context
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Update(cancelled, func(tx systemstore.Tx) error { return tx.SetSetting("k", nil) }); err == nil {
		t.Error("an update with a cancelled context succeeded")
	}
}

// concurrent has many sessions looked up in parallel while others are
// created and users change, as a busy web application would.
func concurrent(t *testing.T, s systemstore.Store) {
	const users, perUser = 8, 20
	ids := make([]int64, users)
	for i := range users {
		ids[i] = mustUser(t, s, systemstore.User{Name: fmt.Sprintf("u%d", i), Hash: []byte("h"), Created: t0})
	}
	var wg sync.WaitGroup
	for i := range users {
		wg.Add(2)
		go func() { // a writer: new sessions
			defer wg.Done()
			for j := range perUser {
				err := s.Update(ctx, func(tx systemstore.Tx) error {
					return tx.CreateSession(systemstore.Session{TokenHash: []byte(fmt.Sprintf("t-%d-%d", i, j)), UserID: ids[i], Expires: t0.Add(time.Hour), Kind: "password"})
				})
				if err != nil {
					t.Errorf("CreateSession: %v", err)
					return
				}
			}
		}()
		go func() { // a reader: looks sessions and shares up
			defer wg.Done()
			for j := range perUser * 3 {
				err := s.View(ctx, func(tx systemstore.Tx) error {
					_, u, err := tx.Session([]byte(fmt.Sprintf("t-%d-%d", i, j%perUser)))
					if err == nil && u.ID != ids[i] {
						return fmt.Errorf("session of user %d belongs to %d", ids[i], u.ID)
					}
					if err != nil && !errors.Is(err, systemstore.ErrNotFound) {
						return err
					}
					_, err = tx.GrantsFor(u.Name)
					return err
				})
				if err != nil {
					t.Errorf("view: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	view(t, s, func(tx systemstore.Tx) error {
		for i := range users {
			for j := range perUser {
				if _, _, err := tx.Session([]byte(fmt.Sprintf("t-%d-%d", i, j))); err != nil {
					t.Errorf("session %d-%d lost: %v", i, j, err)
				}
			}
		}
		return nil
	})
}

// exportAndMerge checks the portable snapshot: one store's export merges
// into another, adding only what is missing there.
func exportAndMerge(t *testing.T, from, into systemstore.Store) {
	mustUser(t, from, systemstore.User{Name: "alice", Hash: []byte("pw"), Admin: true, Created: t0, Issuer: "https://idp", Subject: "s1"})
	bob := mustUser(t, from, systemstore.User{Name: "bob", Hash: []byte("pw"), Created: t0})
	carol := mustUser(t, from, systemstore.User{Name: "carol", Created: t0, Service: true})
	update(t, from, func(tx systemstore.Tx) error {
		if err := tx.SetSetting("google.client", []byte("sealed")); err != nil {
			return err
		}
		if err := tx.SetUserKey(carol, []byte("carol's key")); err != nil {
			return err
		}
		if err := tx.SetUserKey(bob, []byte("bob's key")); err != nil {
			return err
		}
		for _, h := range []string{"user:carol", "user:bob", "slot:0a1b2c3d"} {
			if err := tx.PutVolumeKey(systemstore.VolumeKey{Volume: "media", Key: "local-1", Holder: h, Public: []byte("pub"), Sealed: []byte("sealed " + h), Created: t0}); err != nil {
				return err
			}
		}
		if err := tx.SetUserSMB(bob, []byte("sealed-nt")); err != nil {
			return err
		}
		alice, err := tx.UserByName("alice")
		if err != nil {
			return err
		}
		if err := tx.SetUserSecond(alice.ID, []byte("sealed-secret")); err != nil {
			return err
		}
		if err := tx.SetRecoveryCodes(alice.ID, [][]byte{[]byte("code")}); err != nil {
			return err
		}
		if _, err := tx.CreateAppPassword(systemstore.AppPassword{UserID: alice.ID, Name: "laptop", Hash: []byte("app"), Created: t0}); err != nil {
			return err
		}
		if _, err := tx.AddAudit(systemstore.AuditEntry{Time: t0, By: "alice", Area: "sign-ins", Action: "sign-in", Text: "Signed in."}); err != nil {
			return err
		}
		if err := tx.CreateS3Key(systemstore.S3Key{AccessKey: "TDKBOB", UserID: bob, Name: "laptop", Secret: []byte("sealed"), Created: t0}); err != nil {
			return err
		}
		for name, uid := range map[string]int64{"alice": 100001, "bob": 100002, "carol": 100003} {
			u, _ := tx.UserByName(name)
			if err := tx.SetUserUID(u.ID, uid); err != nil {
				return err
			}
		}
		if _, err := tx.CreateGroup(systemstore.Group{Name: "staff", GID: 200001, Members: []string{"alice", "bob"}, Created: t0}); err != nil {
			return err
		}
		if _, err := tx.CreateGroup(systemstore.Group{Name: "ops", GID: 200002, Created: t0}); err != nil {
			return err
		}
		if _, err := tx.CreateDisk(systemstore.Disk{Name: "vm", Volume: "media", UUID: "6f1c2a9e-0d4b-4c41-9b1e-1a2b3c4d5e6f", Size: 1 << 30, Created: t0,
			Machines: []systemstore.DiskMachine{{Host: "nqn.2014-08.org.nvmexpress:uuid:aaaa", Network: "10.0.0.7/32"}}}); err != nil {
			return err
		}
		alice, err = tx.UserByName("alice")
		if err != nil {
			return err
		}
		if err := tx.SetUserBuckets(alice.ID, true); err != nil {
			return err
		}
		id, err := tx.CreateShare(systemstore.Share{Name: "photos", Volume: "media", Path: "/", Created: t0, Access: []systemstore.Access{{User: "bob", Writable: true}},
			NFS: []systemstore.NFSAccess{{Network: "192.168.1.0/24", Writable: true, User: "carol"}}, NFSWait: true, Links: true,
			Maker: "bob", Tags: []byte(`{"k":"v"}`), CORS: []byte("<CORSConfiguration/>"), Versioning: "Enabled",
			ObjectLock: []byte(`{"Enabled":true}`), Lifecycle: []byte(`{"rules":[]}`), Policy: []byte(`{"by":"bob"}`)})
		if err != nil {
			return err
		}
		b, err := tx.UserByName("bob")
		if err != nil {
			return err
		}
		_, err = tx.CreateLink(systemstore.Link{Hash: []byte("h"), Code: []byte("c"), UserID: b.ID, ShareID: id, Volume: "media", Pool: "p", Inode: 9, Name: "a", Created: t0})
		return err
	})
	snap := filepath.Join(t.TempDir(), "system.db")
	if err := from.Export(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := from.Export(ctx, snap); err == nil {
		t.Fatal("exported over an existing file")
	}
	mustUser(t, into, systemstore.User{Name: "bob", Hash: []byte("local"), Created: t0, UID: 100009}) // already here: kept, with the imported id
	mustUser(t, into, systemstore.User{Name: "root2", Created: t0, UID: 100001})                      // holds an imported id: loses it
	update(t, into, func(tx systemstore.Tx) error {
		if _, err := tx.CreateGroup(systemstore.Group{Name: "local", GID: 200002, Created: t0}); err != nil {
			return err
		}
		_, err := tx.CreateGroup(systemstore.Group{Name: "staff", GID: 200005, Created: t0})
		return err
	})
	users, shares, err := into.Merge(ctx, snap)
	if err != nil || users != 2 || shares != 1 {
		t.Fatalf("Merge = %d users, %d shares, %v", users, shares, err)
	}
	view(t, into, func(tx systemstore.Tx) error {
		a, err := tx.UserByIdentity("https://idp", "s1")
		if err != nil || a.Name != "alice" || !a.Admin {
			t.Errorf("merged identity link = %+v, %v", a, err)
		}
		// A second step and app passwords stay behind: sealed with the other
		// node's key (ADR-0058).
		left, _ := tx.RecoveryCodesLeft(a.ID)
		apps, _ := tx.AppPasswords(a.ID)
		if len(a.Second) != 0 || left != 0 || len(apps) != 0 {
			t.Errorf("merged a second step (%q), %d recovery codes, %d app passwords", a.Second, left, len(apps))
		}
		// So does the audit log (ADR-0059).
		if es, _ := tx.Audit(systemstore.AuditFilter{}); len(es) != 0 {
			t.Errorf("merged the audit log: %+v", es)
		}
		if b, _ := tx.UserByName("bob"); string(b.Hash) != "local" {
			t.Errorf("an existing user was overwritten: %+v", b)
		}
		if g, _ := tx.GrantsFor("bob"); len(g) != 1 || !g[0].Writable {
			t.Errorf("merged access = %+v", g)
		}
		if g, _ := tx.NFSGrants(); len(g) != 1 || g[0].Network != "192.168.1.0/24" || !g[0].Writable || !g[0].Wait {
			t.Errorf("merged NFS access = %+v", g)
		}
		// The share's switch comes along; its links stay behind (ADR-0061).
		if sh, _ := tx.Shares(); len(sh) != 1 || !sh[0].Links {
			t.Errorf("merged shares = %+v", sh)
		}
		// So do its maker, by name, its tags and CORS rules, and who may
		// make buckets (ADR-0072).
		if sh, _ := tx.Shares(); len(sh) != 1 || sh[0].Maker != "bob" || string(sh[0].Tags) != `{"k":"v"}` || string(sh[0].CORS) != "<CORSConfiguration/>" {
			t.Errorf("merged bucket = %+v", sh)
		}
		// And its versioning (ADR-0073).
		if sh, _ := tx.Shares(); len(sh) != 1 || sh[0].Versioning != "Enabled" || string(sh[0].ObjectLock) != `{"Enabled":true}` ||
			string(sh[0].Lifecycle) != `{"rules":[]}` || string(sh[0].Policy) != `{"by":"bob"}` {
			t.Errorf("merged versioning, Object Lock, lifecycle and policy = %+v", sh)
		}
		if a, _ := tx.UserByName("alice"); !a.Buckets {
			t.Errorf("merged alice may not make buckets: %+v", a)
		}
		if ls, _ := tx.Links(0); len(ls) != 0 {
			t.Errorf("merged links: %+v", ls)
		}
		if b, _ := tx.UserByName("bob"); len(b.SMB) != 0 || b.UID != 100002 {
			t.Errorf("merged bob = %+v; want the imported id and no SMB password", b)
		}
		if b, _ := tx.UserByName("bob"); len(b.Key) != 0 {
			t.Errorf("bob, kept from here, took the imported key pair %q", b.Key)
		}
		if c, _ := tx.UserByName("carol"); string(c.Key) != "carol's key" || !c.Service || len(c.Hash) != 0 {
			t.Errorf("merged carol, a service account = %+v", c)
		}
		if k, _ := tx.VolumeKeys(""); len(k) != 3 || k[2].Holder != "user:carol" || string(k[2].Sealed) != "sealed user:carol" {
			t.Errorf("merged volume keys = %+v", k)
		}
		if k, _ := tx.S3Keys(0); len(k) != 0 {
			t.Errorf("merged S3 keys = %+v; they stay behind", k)
		}
		if a, _ := tx.UserByName("alice"); a.UID != 100001 {
			t.Errorf("merged alice's id = %d", a.UID)
		}
		if r, _ := tx.UserByName("root2"); r.UID != 0 {
			t.Errorf("a user holding an imported id kept it: %d", r.UID)
		}
		if g, err := tx.Group("staff"); err != nil || g.GID != 200001 || fmt.Sprint(g.Members) != "[alice bob]" {
			t.Errorf("merged staff = %+v, %v", g, err)
		}
		if g, err := tx.Group("ops"); err != nil || g.GID != 200002 {
			t.Errorf("merged ops = %+v, %v", g, err)
		}
		if g, err := tx.Group("local"); err != nil || g.GID != -200002 {
			t.Errorf("a group holding an imported id = %+v, %v; want it marked negative", g, err)
		}
		if g, _ := tx.NFSGrants(); len(g) != 1 || g[0].User != "carol" {
			t.Errorf("merged NFS user = %+v", g)
		}
		if v, ok, _ := tx.Setting("google.client"); !ok || string(v) != "sealed" {
			t.Errorf("merged setting = %q %v", v, ok)
		}
		if d, _ := tx.Disks(); len(d) != 1 || d[0].Name != "vm" || d[0].Size != 1<<30 || d[0].UUID != "6f1c2a9e-0d4b-4c41-9b1e-1a2b3c4d5e6f" ||
			len(d[0].Machines) != 1 || d[0].Machines[0].Network != "10.0.0.7/32" {
			t.Errorf("merged disks = %+v", d)
		}
		return nil
	})
	if users, shares, err := into.Merge(ctx, snap); err != nil || users != 0 || shares != 0 {
		t.Fatalf("merging twice = %d, %d, %v; want nothing new", users, shares, err)
	}
}

// volumeKeys: private volumes' keys sealed for their holders (ADR-0045),
// and users' key pairs.
func volumeKeys(t *testing.T, s systemstore.Store) {
	alice := mustUser(t, s, systemstore.User{Name: "alice", Hash: []byte("pw"), Created: t0, Key: []byte("alice's key")})
	update(t, s, func(tx systemstore.Tx) error {
		u, err := tx.UserByID(alice)
		if err != nil || string(u.Key) != "alice's key" {
			t.Errorf("created with a key pair: %+v, %v", u, err)
		}
		if err := tx.SetUserKey(alice, []byte("another")); err != nil {
			return err
		}
		if u, _ := tx.UserByName("alice"); string(u.Key) != "another" {
			t.Errorf("key pair after SetUserKey = %q", u.Key)
		}
		if err := tx.SetUserKey(alice, nil); err != nil {
			return err
		}
		if u, _ := tx.UserByName("alice"); len(u.Key) != 0 {
			t.Errorf("key pair after clearing = %q", u.Key)
		}
		if err := tx.SetUserKey(999, []byte("x")); !errors.Is(err, systemstore.ErrNotFound) {
			t.Errorf("SetUserKey of no user: %v", err)
		}

		put := func(volume, key, holder, sealed string) {
			t.Helper()
			if err := tx.PutVolumeKey(systemstore.VolumeKey{Volume: volume, Key: key, Holder: holder, Public: []byte("pub " + holder), Sealed: []byte(sealed), Created: t0}); err != nil {
				t.Fatal(err)
			}
		}
		put("media", "k1", "user:bob", "1")
		put("media", "k1", "user:alice", "2")
		put("media", "k2", "user:alice", "3")
		put("docs", "k3", "slot:01", "4")
		put("media", "k1", "user:bob", "5") // replaces
		list := func(volume string) string {
			ks, err := tx.VolumeKeys(volume)
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, k := range ks {
				if !k.Created.Equal(t0) || string(k.Public) != "pub "+k.Holder {
					t.Errorf("read back %+v", k)
				}
				out = append(out, k.Volume+"/"+k.Key+"/"+k.Holder+"="+string(k.Sealed))
			}
			return fmt.Sprint(out)
		}
		if got := list("media"); got != "[media/k1/user:alice=2 media/k1/user:bob=5 media/k2/user:alice=3]" {
			t.Errorf("media's = %s", got)
		}
		if got := list(""); got != "[docs/k3/slot:01=4 media/k1/user:alice=2 media/k1/user:bob=5 media/k2/user:alice=3]" {
			t.Errorf("every volume's = %s", got)
		}
		if err := tx.PutVolumeKey(systemstore.VolumeKey{Volume: "media", Key: "k1", Holder: "user:carol"}); err == nil {
			t.Error("put a copy with nothing sealed")
		}
		if err := tx.DeleteVolumeKeys("media", "", "user:alice"); err != nil {
			return err
		}
		if got := list("media"); got != "[media/k1/user:bob=5]" {
			t.Errorf("after deleting alice's = %s", got)
		}
		put("media", "k2", "user:bob", "6")
		if err := tx.DeleteVolumeKeys("media", "k1", ""); err != nil {
			return err
		}
		if got := list("media"); got != "[media/k2/user:bob=6]" {
			t.Errorf("after deleting k1 = %s", got)
		}
		if err := tx.DeleteVolumeKeys("media", "", ""); err != nil {
			return err
		}
		if got := list(""); got != "[docs/k3/slot:01=4]" {
			t.Errorf("after deleting media's = %s", got)
		}
		return nil
	})
}
