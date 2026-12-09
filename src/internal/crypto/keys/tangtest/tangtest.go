// Package tangtest is a Tang server for tests (ADR-0048): it answers as
// tangd does, with keys made at start, rotated as tangd-rotate-keys
// rotates them, and a switch that stops it answering.
package tangtest

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-jose/go-jose/v4"

	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
)

// Server is a Tang server. URL is its address.
type Server struct {
	*httptest.Server

	mu sync.Mutex
	// sign and exc are the advertised keys; hiddenSign and hiddenExc the
	// keys a rotation hid, which it still uses and signs with when asked.
	sign, hiddenSign []*ecdsa.PrivateKey
	exc, hiddenExc   []*ecdh.PrivateKey
	down             bool
	recoveries       int
}

// New starts a Tang server with a signing key and an exchange key, closed
// when the test ends.
func New(t testing.TB) *Server {
	s := &Server{}
	s.makeKeys()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /adv", s.adv)
	mux.HandleFunc("GET /adv/{$}", s.adv)
	mux.HandleFunc("GET /adv/{thp}", s.adv)
	mux.HandleFunc("POST /rec/{thp}", s.rec)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func (s *Server) makeKeys() {
	sk, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	if err != nil {
		panic(err)
	}
	ek, err := ecdh.P521().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	s.sign, s.exc = append(s.sign, sk), append(s.exc, ek)
}

// Signing is the server's signing key, as an administrator compares it.
func (s *Server) Signing() keys.TangKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return signingKey(s.sign[0])
}

// Exchange is the server's advertised exchange key.
func (s *Server) Exchange() keys.TangKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return tangKey(s.exc[0].PublicKey().Bytes())
}

// Rotate makes new keys and hides the old, as tangd-rotate-keys does: the
// server advertises only the new, and still answers with the old.
func (s *Server) Rotate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hiddenSign, s.hiddenExc = append(s.hiddenSign, s.sign...), append(s.hiddenExc, s.exc...)
	s.sign, s.exc = nil, nil
	s.makeKeys()
}

// Forget deletes the keys a rotation hid, as an administrator does once
// clients have moved to the new.
func (s *Server) Forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hiddenSign, s.hiddenExc = nil, nil
}

// SetDown stops the server answering, or starts it again: while down, it
// drops every connection without an answer.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// Recoveries is how many recoveries the server has answered.
func (s *Server) Recoveries() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recoveries
}

type jwk struct {
	Alg    string   `json:"alg"`
	Crv    string   `json:"crv"`
	KeyOps []string `json:"key_ops"`
	Kty    string   `json:"kty"`
	X      string   `json:"x"`
	Y      string   `json:"y"`
}

func newJWK(alg, op string, k keys.TangKey) jwk {
	return jwk{alg, "P-521", []string{op}, "EC", b64(k.X), b64(k.Y)}
}

func (s *Server) adv(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		panic(http.ErrAbortHandler)
	}
	signers := s.sign
	if thp := r.PathValue("thp"); thp != "" {
		var k *ecdsa.PrivateKey
		for _, c := range append(append([]*ecdsa.PrivateKey{}, s.sign...), s.hiddenSign...) {
			if signingKey(c).Thumbprint() == thp {
				k = c
			}
		}
		if k == nil {
			http.NotFound(w, r)
			return
		}
		signers = append(append([]*ecdsa.PrivateKey{}, s.sign...), k)
	}
	var payload struct {
		Keys []jwk `json:"keys"`
	}
	for _, k := range s.sign {
		payload.Keys = append(payload.Keys, newJWK("ES512", "verify", signingKey(k)))
	}
	for _, k := range s.exc {
		payload.Keys = append(payload.Keys, newJWK("ECMR", "deriveKey", tangKey(k.PublicKey().Bytes())))
	}
	raw, _ := json.Marshal(payload)
	var sks []jose.SigningKey
	seen := map[*ecdsa.PrivateKey]bool{}
	for _, k := range signers {
		if !seen[k] {
			seen[k] = true
			sks = append(sks, jose.SigningKey{Algorithm: jose.ES512, Key: k})
		}
	}
	signer, err := jose.NewMultiSigner(sks, (&jose.SignerOptions{}).WithContentType("jwk-set+json"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	jws, err := signer.Sign(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/jose+json")
	io.WriteString(w, jws.FullSerialize())
}

func (s *Server) rec(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		panic(http.ErrAbortHandler)
	}
	var k *ecdh.PrivateKey
	for _, c := range append(append([]*ecdh.PrivateKey{}, s.exc...), s.hiddenExc...) {
		if tangKey(c.PublicKey().Bytes()).Thumbprint() == r.PathValue("thp") {
			k = c
		}
	}
	if k == nil {
		http.NotFound(w, r)
		return
	}
	var req jwk
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || req.Kty != "EC" || req.Crv != "P-521" {
		http.Error(w, "a P-521 key, please", http.StatusBadRequest)
		return
	}
	x, xerr := base64.RawURLEncoding.DecodeString(req.X)
	y, yerr := base64.RawURLEncoding.DecodeString(req.Y)
	if xerr != nil || yerr != nil || len(x) != 66 || len(y) != 66 {
		http.Error(w, "a P-521 key, please", http.StatusBadRequest)
		return
	}
	pt := append(append([]byte{4}, x...), y...)
	if _, err := ecdh.P521().NewPublicKey(pt); err != nil {
		http.Error(w, "not on the curve", http.StatusBadRequest)
		return
	}
	curve := elliptic.P521() //nolint:staticcheck // the exchange answers a point, not ECDH's x coordinate
	ax, ay := curve.ScalarMult(new(big.Int).SetBytes(x), new(big.Int).SetBytes(y), k.Bytes())
	s.recoveries++
	w.Header().Set("Content-Type", "application/jwk+json")
	json.NewEncoder(w).Encode(newJWK("ECMR", "deriveKey", keys.TangKey{X: ax.FillBytes(make([]byte, 66)), Y: ay.FillBytes(make([]byte, 66))}))
}

func signingKey(k *ecdsa.PrivateKey) keys.TangKey {
	raw, err := k.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	return tangKey(raw)
}

// tangKey is an uncompressed point's coordinates.
func tangKey(raw []byte) keys.TangKey {
	return keys.TangKey{X: raw[1:67], Y: raw[67:]}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
