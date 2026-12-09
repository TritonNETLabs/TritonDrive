package keys_test

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/go-jose/go-jose/v4"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys/tangtest"
)

func TestTangAdv(t *testing.T) {
	srv, other := tangtest.New(t), tangtest.New(t)
	c := keys.TangClient{}
	a, err := c.Adv(t.Context(), srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Signing) != 1 || len(a.Exchange) != 1 {
		t.Fatalf("%d signing and %d exchange keys; want one of each", len(a.Signing), len(a.Exchange))
	}
	if got, want := a.Signing[0].Thumbprint(), srv.Signing().Thumbprint(); got != want {
		t.Fatalf("signing key %s; want %s", got, want)
	}
	if !a.Exchanges(srv.Exchange()) {
		t.Fatal("the exchange key is not advertised")
	}

	// The thumbprint is RFC 7638's, as go-jose makes it.
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P521(), slices.Concat([]byte{4}, a.Signing[0].X, a.Signing[0].Y))
	if err != nil {
		t.Fatal(err)
	}
	sum, err := (&jose.JSONWebKey{Key: pub}).Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if want := base64.RawURLEncoding.EncodeToString(sum); a.Signing[0].Thumbprint() != want {
		t.Fatalf("thumbprint %s; go-jose's %s", a.Signing[0].Thumbprint(), want)
	}

	if !a.SignedBy(srv.Signing()) {
		t.Fatal("not signed by its signing key")
	}
	if a.SignedBy(other.Signing()) || a.SignedBy(srv.Exchange()) {
		t.Fatal("signed by a key that did not sign it")
	}
	if a.SignedBy(keys.TangKey{X: make([]byte, 66), Y: make([]byte, 66)}) {
		t.Fatal("signed by a point not on the curve")
	}
}

func TestTangAdvRefused(t *testing.T) {
	srv := tangtest.New(t)
	raw := get(t, srv.URL+"/adv")
	var flat map[string]any
	if err := json.Unmarshal(raw, &flat); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(flat["payload"].(string))
	if err != nil {
		t.Fatal(err)
	}

	// The payload changed under its signature.
	var p struct {
		Keys []map[string]any `json:"keys"`
	}
	json.Unmarshal(payload, &p)
	changed, _ := json.Marshal(struct {
		Keys []map[string]any `json:"keys"`
	}{p.Keys[:1]})
	flat["payload"] = base64.RawURLEncoding.EncodeToString(changed)
	tampered, _ := json.Marshal(flat)
	if _, err := keys.ParseTangAdv(tampered); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("a changed payload: %v", err)
	}

	// The keys signed by a key the payload does not list.
	k, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES512, Key: k}, nil)
	jws, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keys.ParseTangAdv([]byte(jws.FullSerialize())); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("signed by another key: %v", err)
	}

	// No exchange key; not a JWS at all.
	only, _ := json.Marshal(map[string]any{"keys": p.Keys[:1]})
	jws, _ = signer.Sign(only)
	if _, err := keys.ParseTangAdv([]byte(jws.FullSerialize())); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("no exchange key: %v", err)
	}
	if _, err := keys.ParseTangAdv([]byte("<html>")); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("not a JWS: %v", err)
	}
}

func TestTangRecover(t *testing.T) {
	srv, other := tangtest.New(t), tangtest.New(t)
	c := keys.TangClient{}
	ctx := t.Context()
	secret := keys.GenerateKey()
	b, err := keys.TangBind(srv.Exchange(), secret, []byte("volume a"))
	if err != nil {
		t.Fatal(err)
	}
	if srv.Recoveries() != 0 {
		t.Fatal("binding asked the server")
	}
	if bytes.Contains(b.Sealed, secret) {
		t.Fatal("the secret is in the binding")
	}

	got, err := c.Recover(ctx, srv.URL, b, []byte("volume a"))
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("recover: %x, %v", got, err)
	}
	if srv.Recoveries() != 1 {
		t.Fatalf("%d recoveries; want 1", srv.Recoveries())
	}

	// Each request is blinded afresh: the server never sees the same key,
	// nor the binding's.
	r1, _ := b.Recover()
	r2, _ := b.Recover()
	if bytes.Equal(r1.Request(), r2.Request()) {
		t.Fatal("two requests are the same")
	}
	var req struct{ X string }
	json.Unmarshal(r1.Request(), &req)
	if req.X == base64.RawURLEncoding.EncodeToString(b.Client.X) {
		t.Fatal("the request is the binding's own key")
	}

	if _, err := c.Recover(ctx, srv.URL, b, []byte("volume b")); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("other aad: %v", err)
	}
	bad := b
	bad.Sealed = bytes.Clone(b.Sealed)
	bad.Sealed[len(bad.Sealed)-1] ^= 1
	if _, err := c.Recover(ctx, srv.URL, bad, []byte("volume a")); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("changed binding: %v", err)
	}
	if _, err := c.Recover(ctx, other.URL, b, []byte("volume a")); !errors.Is(err, keys.ErrTangKeyGone) {
		t.Fatalf("another server: %v", err)
	}
	if _, err := r1.Finish([]byte(`{"kty":"EC","crv":"P-521","x":"AQ","y":"AQ"}`), []byte("volume a")); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("an answer not on the curve: %v", err)
	}
	if _, err := keys.TangBind(keys.TangKey{X: make([]byte, 66), Y: make([]byte, 66)}, secret, nil); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("bound to a point not on the curve: %v", err)
	}

	srv.SetDown(true)
	if _, err := c.Recover(ctx, srv.URL, b, []byte("volume a")); err == nil || errors.Is(err, keys.ErrTang) || errors.Is(err, keys.ErrTangKeyGone) {
		t.Fatalf("the server down: %v", err)
	}
	srv.SetDown(false)
	if got, err := c.Recover(ctx, srv.URL, b, []byte("volume a")); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("the server back: %x, %v", got, err)
	}
}

func TestTangRotation(t *testing.T) {
	srv := tangtest.New(t)
	c := keys.TangClient{}
	ctx := t.Context()
	oldSign, oldExc := srv.Signing(), srv.Exchange()
	secret := keys.GenerateKey()
	b, err := keys.TangBind(oldExc, secret, nil)
	if err != nil {
		t.Fatal(err)
	}

	srv.Rotate()
	a, err := c.Adv(ctx, srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	if a.Exchanges(oldExc) || a.SignedBy(oldSign) {
		t.Fatal("the old keys are still advertised")
	}
	if got, err := c.Recover(ctx, srv.URL, b, nil); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("recover with a hidden key: %x, %v", got, err)
	}

	// Asked with the old signing key's thumbprint, the server signs its new
	// keys with it too.
	a, err = c.Adv(ctx, srv.URL, oldSign.Thumbprint())
	if err != nil {
		t.Fatal(err)
	}
	if !a.SignedBy(oldSign) || !a.Exchanges(srv.Exchange()) || a.Signing[0].Thumbprint() != srv.Signing().Thumbprint() {
		t.Fatal("the new keys are not signed by the old")
	}

	srv.Forget()
	if _, err := c.Recover(ctx, srv.URL, b, nil); !errors.Is(err, keys.ErrTangKeyGone) {
		t.Fatalf("recover with a deleted key: %v", err)
	}
	if _, err := c.Adv(ctx, srv.URL, oldSign.Thumbprint()); !errors.Is(err, keys.ErrTangKeyGone) {
		t.Fatalf("signed by a deleted key: %v", err)
	}
}

// TestTangInterop binds and recovers with a real Tang server, at
// TD_TANG_URL; TD_TANG_THP, if set, is its signing key's thumbprint, as
// tang-show-keys prints it.
func TestTangInterop(t *testing.T) {
	url := os.Getenv("TD_TANG_URL")
	if url == "" {
		t.Skip("TD_TANG_URL is not set")
	}
	c := keys.TangClient{}
	ctx := t.Context()
	a, err := c.Adv(ctx, url, "")
	if err != nil {
		t.Fatal(err)
	}
	var thps []string
	for _, k := range a.Signing {
		thps = append(thps, k.Thumbprint())
	}
	t.Logf("signing keys %v, %d exchange keys", thps, len(a.Exchange))
	if want := os.Getenv("TD_TANG_THP"); want != "" && !slices.Contains(thps, want) {
		t.Fatalf("signing keys %v; tang-show-keys says %s", thps, want)
	}
	again, err := c.Adv(ctx, url, thps[0])
	if err != nil || !again.SignedBy(a.Signing[0]) {
		t.Fatalf("the advertisement asked for by thumbprint: %v", err)
	}

	secret := keys.GenerateKey()
	b, err := keys.TangBind(a.Exchange[0], secret, []byte("interop"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := c.Recover(ctx, url, b, []byte("interop"))
		if err != nil || !bytes.Equal(got, secret) {
			t.Fatalf("recover: %x, %v", got, err)
		}
	}
	if _, err := c.Recover(ctx, url, b, []byte("other")); !errors.Is(err, keys.ErrTang) {
		t.Fatalf("other aad: %v", err)
	}
	gone := b
	gone.Exchange = a.Signing[0] // a key it has, but not for exchanges
	if _, err := c.Recover(ctx, url, gone, []byte("interop")); err == nil {
		t.Fatal("recovered with a signing key")
	}
	k, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	raw, _ := k.PublicKey.Bytes()
	gone.Exchange = keys.TangKey{X: raw[1:67], Y: raw[67:]}
	if _, err := c.Recover(ctx, url, gone, []byte("interop")); !errors.Is(err, keys.ErrTangKeyGone) {
		t.Fatalf("a key it never had: %v", err)
	}
}

func get(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
