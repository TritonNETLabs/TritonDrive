package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
)

// S3Key is one of a user's S3 access keys (ADR-0032), as people see it:
// never its secret, which is shown once, when the key is made.
type S3Key struct {
	AccessKey string    `json:"access_key"`
	User      string    `json:"user"`
	Name      string    `json:"name"`
	Created   time.Time `json:"created"`
	LastUsed  time.Time `json:"last_used,omitzero"`
}

// NewS3Key is a key just made, with its secret.
type NewS3Key struct {
	S3Key
	Secret string `json:"secret"`
}

// s3Touch is how often a key's last use is recorded.
const s3Touch = time.Minute

// s3Keys remembers keys' secrets, unsealed, for the S3 adapter, which asks
// on every request. Deleting a key or a user forgets them all, so a key
// stops working at once.
type s3Keys struct {
	mu   sync.Mutex
	gen  uint64 // moves on every forget, so a lookup racing one is not kept
	keys map[string]s3Entry
}

type s3Entry struct {
	user, secret string
	touched      time.Time
}

func (c *s3Keys) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.keys = nil
}

func toS3Key(k systemstore.S3Key) S3Key {
	return S3Key{AccessKey: k.AccessKey, User: k.User, Name: k.Name, Created: k.Created, LastUsed: k.LastUsed}
}

// randomString is n characters from alphabet, uniformly.
func randomString(alphabet string, n int) string {
	out := make([]byte, n)
	max := 256 - 256%len(alphabet)
	var b [1]byte
	for i := 0; i < n; {
		rand.Read(b[:])
		if int(b[0]) >= max {
			continue
		}
		out[i] = alphabet[int(b[0])%len(alphabet)]
		i++
	}
	return string(out)
}

// newAccessKey is an access key id shaped like AWS's: 20 capitals and
// digits, starting "TD".
func newAccessKey() string { return "TD" + randomString("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 18) }

// newS3Secret is 40 letters and digits, about 238 bits. AWS's secrets also
// hold "+" and "/", which some tools mishandle.
func newS3Secret() string {
	return randomString("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 40)
}

// CreateS3Key makes an S3 access key for a user, named for the tool or
// machine that will use it, and returns it with its secret, shown once.
// The secret is random and sealed at rest like every secret.
func (s *Server) CreateS3Key(ctx context.Context, user, name string) (NewS3Key, error) {
	if s.cfg.S3URL == "" {
		return NewS3Key{}, fmt.Errorf("%w: S3 is off on this node", ErrConflict)
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return NewS3Key{}, fmt.Errorf("%w: name the key: up to 64 characters", ErrInvalid)
	}
	secret := newS3Secret()
	sealed, err := s.seal(ctx, []byte(secret))
	if err != nil {
		return NewS3Key{}, err
	}
	k := systemstore.S3Key{AccessKey: newAccessKey(), Name: name, Secret: sealed, Created: s.now(), User: user}
	err = s.update(ctx, func(tx systemstore.Tx) error {
		u, err := tx.UserByName(user)
		if err != nil {
			return err
		}
		if err := notService(u); err != nil {
			return err
		}
		k.UserID = u.ID
		return tx.CreateS3Key(k)
	})
	if errors.Is(err, systemstore.ErrExists) {
		return NewS3Key{}, fmt.Errorf("%w: %s already has a key named %q", ErrConflict, user, name)
	}
	if err != nil {
		return NewS3Key{}, err
	}
	s.Record(ctx, Entry{Area: AreaUsers, Action: "s3-key.add", Text: "Made S3 key " + name + forUser(ctx, user) + ": " + k.AccessKey + ".", About: user})
	return NewS3Key{S3Key: toS3Key(k), Secret: secret}, nil
}

// S3Keys lists a user's S3 keys, oldest first; "" lists everyone's.
func (s *Server) S3Keys(ctx context.Context, user string) ([]S3Key, error) {
	out := []S3Key{}
	err := s.view(ctx, func(tx systemstore.Tx) error {
		var id int64
		if user != "" {
			u, err := tx.UserByName(user)
			if err != nil {
				return err
			}
			id = u.ID
		}
		all, err := tx.S3Keys(id)
		for _, k := range all {
			out = append(out, toS3Key(k))
		}
		return err
	})
	return out, err
}

// DeleteS3Key deletes an S3 key, which stops working at once. With user
// set, the key must be theirs; "" deletes anyone's, for administrators.
func (s *Server) DeleteS3Key(ctx context.Context, user, accessKey string) error {
	var k systemstore.S3Key
	err := s.update(ctx, func(tx systemstore.Tx) (err error) {
		k, err = tx.S3Key(accessKey)
		if err != nil {
			return err
		}
		if user != "" && k.User != user {
			return fmt.Errorf("%w: S3 key %s", systemstore.ErrNotFound, accessKey)
		}
		return tx.DeleteS3Key(accessKey)
	})
	s.s3.forget()
	if err == nil {
		s.Record(ctx, Entry{Area: AreaUsers, Action: "s3-key.delete", Text: "Deleted S3 key " + k.Name + forUser(ctx, k.User) + ": " + accessKey + ".", About: k.User})
	}
	return err
}

// S3Key implements adapter.S3Directory: a key's user and secret, for
// checking a request's signature; adapter.ErrDenied if there is no such
// key. Secrets are kept unsealed in memory until a key or a user is
// deleted, and a key's last use is recorded once a minute at most.
func (s *Server) S3Key(ctx context.Context, accessKey string) (user, secret string, err error) {
	s.s3.mu.Lock()
	e, ok := s.s3.keys[accessKey]
	gen := s.s3.gen
	s.s3.mu.Unlock()
	if !ok {
		var k systemstore.S3Key
		err := s.view(ctx, func(tx systemstore.Tx) (err error) {
			k, err = tx.S3Key(accessKey)
			return err
		})
		if errors.Is(err, systemstore.ErrNotFound) {
			return "", "", adapter.ErrDenied
		}
		if err != nil {
			return "", "", err
		}
		plain, err := s.unseal(ctx, k.Secret)
		if err != nil {
			return "", "", err
		}
		e = s3Entry{user: k.User, secret: string(plain), touched: k.LastUsed}
	}
	if now := s.now(); now.Sub(e.touched) >= s3Touch {
		e.touched = now
		err := s.update(ctx, func(tx systemstore.Tx) error { return tx.TouchS3Key(accessKey, now) })
		if errors.Is(err, systemstore.ErrNotFound) {
			s.s3.forget()
			return "", "", adapter.ErrDenied
		}
		if err != nil {
			s.log.Warn("S3: recording a key's use", "err", err)
		}
	}
	s.s3.mu.Lock()
	if s.s3.gen == gen {
		if s.s3.keys == nil {
			s.s3.keys = map[string]s3Entry{}
		}
		s.s3.keys[accessKey] = e
	}
	s.s3.mu.Unlock()
	return e.user, e.secret, nil
}
