package keys

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Tang (ADR-0048). A Tang server lets a secret be bound to it so that only
// a client that reaches the server can recover it, and the server learns
// nothing of it: the McCallum-Relyea exchange, as clevis uses for disks.
// The server advertises an exchange key S = sG on P-521, in a JWS signed
// by its signing keys. Binding a secret needs only the advertisement: the
// client makes a key pair c, C = cG, seals the secret under a key from
// cS, keeps C and forgets c. Recovering it needs the server: the client
// sends X = C + E for an ephemeral E = eG, the server answers Y = sX, and
// Y - eS = sC = cS. The server sees only X, which E hides.

// ErrTang is a Tang server's answer that is not one: an advertisement
// that does not verify, or a recovery that does not open the binding.
var ErrTang = errors.New("keys: tang")

// ErrTangKeyGone means a Tang server no longer has the key asked for: its
// keys changed, and the old ones were deleted.
var ErrTangKeyGone = errors.New("keys: the tang server no longer has that key")

// tangSize is a P-521 coordinate's length, in bytes.
const tangSize = 66

// TangKey is a public key of a Tang server's: one that signs its
// advertisements, or its exchange key.
type TangKey struct {
	X []byte `json:"x"`
	Y []byte `json:"y"`
}

// Thumbprint is the key's JWK thumbprint (RFC 7638) with SHA-256, as
// tang-show-keys prints it and Tang's routes name keys.
func (k TangKey) Thumbprint() string {
	raw, _ := json.Marshal(struct {
		Crv string `json:"crv"`
		Kty string `json:"kty"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}{"P-521", "EC", b64(k.X), b64(k.Y)})
	sum := sha256.Sum256(raw)
	return b64(sum[:])
}

// point is the key as an uncompressed point, checked to be on the curve.
func (k TangKey) point() (*ecdh.PublicKey, error) {
	if len(k.X) != tangSize || len(k.Y) != tangSize {
		return nil, fmt.Errorf("%w: a P-521 key's coordinates are %d bytes", ErrTang, tangSize)
	}
	p, err := ecdh.P521().NewPublicKey(slices.Concat([]byte{4}, k.X, k.Y))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTang, err)
	}
	return p, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// tangJWK is a key as Tang's messages carry it.
type tangJWK struct {
	Alg    string   `json:"alg,omitempty"`
	Crv    string   `json:"crv"`
	KeyOps []string `json:"key_ops,omitempty"`
	Kty    string   `json:"kty"`
	X      string   `json:"x"`
	Y      string   `json:"y"`
}

func (j tangJWK) key() (TangKey, error) {
	x, xerr := base64.RawURLEncoding.DecodeString(j.X)
	y, yerr := base64.RawURLEncoding.DecodeString(j.Y)
	k := TangKey{X: x, Y: y}
	if j.Kty != "EC" || j.Crv != "P-521" || xerr != nil || yerr != nil {
		return TangKey{}, fmt.Errorf("%w: not a P-521 key", ErrTang)
	}
	if _, err := k.point(); err != nil {
		return TangKey{}, err
	}
	return k, nil
}

// TangAdv is a Tang server's advertisement: its signing and exchange keys,
// with the signatures over them.
type TangAdv struct {
	Signing  []TangKey
	Exchange []TangKey
	jws      *jose.JSONWebSignature
}

// ParseTangAdv reads an advertisement, as GET /adv answers it, and checks
// that each signing key it lists signed it. Whether to trust those keys is
// the caller's: compare a thumbprint with tang-show-keys on the server.
func ParseTangAdv(raw []byte) (*TangAdv, error) {
	jws, err := jose.ParseSigned(string(raw), []jose.SignatureAlgorithm{jose.ES512})
	if err != nil {
		return nil, fmt.Errorf("%w: the advertisement: %v", ErrTang, err)
	}
	var payload struct {
		Keys []tangJWK `json:"keys"`
	}
	if err := json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &payload); err != nil {
		return nil, fmt.Errorf("%w: the advertisement's keys: %v", ErrTang, err)
	}
	a := &TangAdv{jws: jws}
	for _, j := range payload.Keys {
		switch {
		case j.Alg == "ES512" && slices.Contains(j.KeyOps, "verify"):
			k, err := j.key()
			if err != nil {
				return nil, err
			}
			a.Signing = append(a.Signing, k)
		case j.Alg == "ECMR" && slices.Contains(j.KeyOps, "deriveKey"):
			k, err := j.key()
			if err != nil {
				return nil, err
			}
			a.Exchange = append(a.Exchange, k)
		}
	}
	if len(a.Signing) == 0 || len(a.Exchange) == 0 {
		return nil, fmt.Errorf("%w: the advertisement has %d signing and %d exchange keys; want P-521 keys of each", ErrTang, len(a.Signing), len(a.Exchange))
	}
	for _, k := range a.Signing {
		if !a.SignedBy(k) {
			return nil, fmt.Errorf("%w: the advertisement is not signed by its signing key %s", ErrTang, k.Thumbprint())
		}
	}
	return a, nil
}

// SignedBy says whether k signed the advertisement: one of its own signing
// keys, or a key trusted before, which GET /adv/{thumbprint} adds a
// signature by after the server's keys change.
func (a *TangAdv) SignedBy(k TangKey) bool {
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P521(), slices.Concat([]byte{4}, k.X, k.Y))
	if err != nil {
		return false
	}
	_, _, _, err = a.jws.VerifyMulti(pub)
	return err == nil
}

// Exchanges says whether the advertisement offers the exchange key k.
func (a *TangAdv) Exchanges(k TangKey) bool {
	return slices.ContainsFunc(a.Exchange, func(e TangKey) bool { return bytes.Equal(e.X, k.X) && bytes.Equal(e.Y, k.Y) })
}

// TangBinding is a secret bound to a Tang server's exchange key: what
// recovering it needs, and nothing that opens it without the server.
type TangBinding struct {
	// Exchange is the server's exchange key, S; its thumbprint names it
	// in POST /rec/{thumbprint}.
	Exchange TangKey `json:"exchange"`
	// Client is C = cG; c was forgotten.
	Client TangKey `json:"client"`
	// Sealed is the secret under AES-256-GCM, with a key from cS.
	Sealed []byte `json:"sealed"`
}

// TangBind binds secret to the exchange key k, bound to aad as well.
func TangBind(k TangKey, secret, aad []byte) (TangBinding, error) {
	s, err := k.point()
	if err != nil {
		return TangBinding{}, err
	}
	c, err := ecdh.P521().GenerateKey(rand.Reader)
	if err != nil {
		return TangBinding{}, err
	}
	z, err := c.ECDH(s) // the x coordinate of cS
	if err != nil {
		return TangBinding{}, fmt.Errorf("%w: %v", ErrTang, err)
	}
	defer clear(z)
	aead, err := tangAEAD(z)
	if err != nil {
		return TangBinding{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	cp := c.PublicKey().Bytes()
	return TangBinding{
		Exchange: k,
		Client:   TangKey{X: cp[1 : 1+tangSize], Y: cp[1+tangSize:]},
		Sealed:   aead.Seal(nonce, nonce, secret, aad),
	}, nil
}

// tangAEAD is the binding's cipher, keyed from the x coordinate of cS.
func tangAEAD(z []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, z, nil, "TD-TANG-v1", 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// TangRecovery is one recovery of a bound secret under way: the request
// for the server, and the ephemeral key that undoes its blinding.
type TangRecovery struct {
	b TangBinding
	e *ecdh.PrivateKey
}

// Recover starts recovering the secret: send Request to the server as
// POST /rec/{b.Exchange.Thumbprint()}, then give Finish its answer.
func (b TangBinding) Recover() (*TangRecovery, error) {
	if _, err := b.Client.point(); err != nil {
		return nil, err
	}
	if _, err := b.Exchange.point(); err != nil {
		return nil, err
	}
	e, err := ecdh.P521().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &TangRecovery{b: b, e: e}, nil
}

// Request is the blinded key to send: X = C + E, as a JWK.
func (r *TangRecovery) Request() []byte {
	ep := r.e.PublicKey().Bytes()
	x, y := tangCurve().Add(coord(r.b.Client.X), coord(r.b.Client.Y), coord(ep[1:1+tangSize]), coord(ep[1+tangSize:]))
	raw, _ := json.Marshal(tangJWK{Alg: "ECMR", Crv: "P-521", KeyOps: []string{"deriveKey"}, Kty: "EC",
		X: b64(x.FillBytes(make([]byte, tangSize))), Y: b64(y.FillBytes(make([]byte, tangSize)))})
	return raw
}

// Finish takes the server's answer, Y = sX, and opens the secret bound to
// aad: Y - eS is cS.
func (r *TangRecovery) Finish(answer, aad []byte) ([]byte, error) {
	var j tangJWK
	if err := json.Unmarshal(answer, &j); err != nil {
		return nil, fmt.Errorf("%w: the server's answer: %v", ErrTang, err)
	}
	y, err := j.key()
	if err != nil {
		return nil, err
	}
	curve := tangCurve()
	es := r.e.Bytes()
	defer clear(es)
	ex, ey := curve.ScalarMult(coord(r.b.Exchange.X), coord(r.b.Exchange.Y), es)
	ey.Sub(curve.Params().P, ey) // -eS
	zx, zy := curve.Add(coord(y.X), coord(y.Y), ex, ey)
	if zx.Sign() == 0 && zy.Sign() == 0 {
		return nil, fmt.Errorf("%w: the server's answer does not open the binding", ErrTang)
	}
	z := zx.FillBytes(make([]byte, tangSize))
	defer clear(z)
	aead, err := tangAEAD(z)
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(r.b.Sealed) < ns+aead.Overhead() {
		return nil, fmt.Errorf("%w: the binding is too short", ErrTang)
	}
	secret, err := aead.Open(nil, r.b.Sealed[:ns], r.b.Sealed[ns:], aad)
	if err != nil {
		return nil, fmt.Errorf("%w: the server's answer does not open the binding: another server, or keys it no longer has", ErrTang)
	}
	return secret, nil
}

// tangCurve is P-521 for the exchange's point additions, which crypto/ecdh
// does not offer. crypto/elliptic's P-521 is constant-time, and every
// point given it is checked to be on the curve first (TangKey.point): it
// panics on one that is not.
func tangCurve() elliptic.Curve {
	return elliptic.P521() //nolint:staticcheck // point addition has no crypto/ecdh equivalent
}

func coord(b []byte) *big.Int { return new(big.Int).SetBytes(b) }

// TangClient asks Tang servers for advertisements and recoveries.
type TangClient struct {
	// HTTP is the client to use; nil means one with a 30-second timeout.
	HTTP *http.Client
}

// tangMaxAnswer bounds what a Tang server's answer is read of.
const tangMaxAnswer = 64 << 10

// Adv fetches the advertisement of the server at url, its address as
// clevis takes it. Given thp, the thumbprint of a signing key the server
// had, it asks for the advertisement signed by that key as well: how trust
// passes from a server's old keys to its new ones. ErrTangKeyGone if the
// server no longer has it.
func (c TangClient) Adv(ctx context.Context, url, thp string) (*TangAdv, error) {
	path := "/adv"
	if thp != "" {
		path += "/" + thp
	}
	raw, err := c.do(ctx, http.MethodGet, url, path, nil)
	if err != nil {
		return nil, err
	}
	return ParseTangAdv(raw)
}

// Recover recovers the secret b holds, bound to aad, from the server at
// url. ErrTangKeyGone if the server no longer has the binding's key.
func (c TangClient) Recover(ctx context.Context, url string, b TangBinding, aad []byte) ([]byte, error) {
	r, err := b.Recover()
	if err != nil {
		return nil, err
	}
	raw, err := c.do(ctx, http.MethodPost, url, "/rec/"+b.Exchange.Thumbprint(), r.Request())
	if err != nil {
		return nil, err
	}
	return r.Finish(raw, aad)
}

func (c TangClient) do(ctx context.Context, method, url, path string, body []byte) ([]byte, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(url, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/jwk+json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, tangMaxAnswer))
	switch {
	case resp.StatusCode == http.StatusNotFound && path != "/adv":
		return nil, fmt.Errorf("%w: %s %s", ErrTangKeyGone, method, path)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("tang: %s %s: %s", method, path, resp.Status)
	case err != nil:
		return nil, err
	}
	return raw, nil
}
