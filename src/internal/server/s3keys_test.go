package server

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// TestS3Keys: users make named keys whose secrets are shown once and
// sealed at rest; the S3 adapter looks them up; a deleted key, or a
// deleted user's, stops working at once.
func TestS3Keys(t *testing.T) {
	x := newFixture(t, func(c *Config) { c.S3URL = "https://nas.example.com:9000" })
	x.admin()
	x.s.CreateUser(ctx, "bob", "bob password", false)
	x.s.CreateUser(ctx, "amy", "amy password", false)

	k, err := x.s.CreateS3Key(ctx, "bob", "  laptop ")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^TD[A-Z2-7]{18}$`).MatchString(k.AccessKey) || !regexp.MustCompile(`^[A-Za-z0-9]{40}$`).MatchString(k.Secret) ||
		k.Name != "laptop" || k.User != "bob" || !k.LastUsed.IsZero() {
		t.Fatalf("CreateS3Key = %+v", k)
	}
	var stored []byte
	x.s.view(ctx, func(tx systemstore.Tx) error {
		sk, err := tx.S3Key(k.AccessKey)
		stored = sk.Secret
		return err
	})
	if len(stored) == 0 || bytes.Contains(stored, []byte(k.Secret)) {
		t.Fatalf("the stored secret %x is not sealed", stored)
	}
	if _, err := x.s.CreateS3Key(ctx, "bob", "laptop"); !errors.Is(err, ErrConflict) {
		t.Errorf("a second key named laptop: %v", err)
	}
	for _, bad := range []string{"", "   ", "tab\there", strings.Repeat("a", 65)} {
		if _, err := x.s.CreateS3Key(ctx, "bob", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("key name %q: %v", bad, err)
		}
	}
	if _, err := x.s.CreateS3Key(ctx, "ghost", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a key for nobody: %v", err)
	}
	x.clock.advance(time.Second) // keys list in the order they were made
	k2, _ := x.s.CreateS3Key(ctx, "bob", "backups")
	ka, _ := x.s.CreateS3Key(ctx, "amy", "phone")

	// The adapter's lookup, which records use once a minute at most.
	user, secret, err := x.s.S3Key(ctx, k.AccessKey)
	if err != nil || user != "bob" || secret != k.Secret {
		t.Fatalf("S3Key = %q, %q, %v", user, secret, err)
	}
	if _, _, err := x.s.S3Key(ctx, "TDNOSUCHKEY"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("an unknown key: %v", err)
	}
	used := x.clock.now()
	x.clock.advance(30 * time.Second)
	x.s.S3Key(ctx, k.AccessKey)
	list, err := x.s.S3Keys(ctx, "bob")
	if err != nil || len(list) != 2 || list[0].AccessKey != k.AccessKey || !list[0].LastUsed.Equal(used) || !list[1].LastUsed.IsZero() {
		t.Fatalf("bob's keys = %+v, %v", list, err)
	}
	x.clock.advance(time.Minute)
	x.s.S3Key(ctx, k.AccessKey)
	if list, _ := x.s.S3Keys(ctx, "bob"); !list[0].LastUsed.Equal(x.clock.now()) {
		t.Errorf("last used, a minute on = %v", list[0].LastUsed)
	}
	if all, _ := x.s.S3Keys(ctx, ""); len(all) != 3 {
		t.Errorf("everyone's keys = %+v", all)
	}
	// A restart forgets the cache, not the keys.
	x.reopen()
	if user, _, err := x.s.S3Key(ctx, k2.AccessKey); err != nil || user != "bob" {
		t.Errorf("after a restart: %q, %v", user, err)
	}

	// Amy can't delete bob's key; deleting stops it at once.
	if err := x.s.DeleteS3Key(ctx, "amy", k.AccessKey); !errors.Is(err, ErrNotFound) {
		t.Errorf("amy deletes bob's key: %v", err)
	}
	if err := x.s.DeleteS3Key(ctx, "bob", k.AccessKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.S3Key(ctx, k.AccessKey); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("a deleted key still works: %v", err)
	}
	if err := x.s.DeleteS3Key(ctx, "", ka.AccessKey); err != nil {
		t.Errorf("an administrator deletes amy's key: %v", err)
	}
	// A deleted user's keys go with them.
	x.s.S3Key(ctx, k2.AccessKey)
	if err := x.s.DeleteUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.s.S3Key(ctx, k2.AccessKey); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("a deleted user's key still works: %v", err)
	}

	// Shares show the endpoint; a node without S3 makes no keys.
	off := newFixture(t)
	off.admin()
	if _, err := off.s.CreateS3Key(ctx, "admin", "x"); !errors.Is(err, ErrConflict) {
		t.Errorf("a key with S3 off: %v", err)
	}
}
