package snp

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
)

// B64 is unpadded base64url (RFC 4648 §5) as used throughout SNP.
func B64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// B64Decode decodes unpadded (or padded) base64url.
func B64Decode(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// JWK is the 4-member EC P-256 JSON Web Key used on the wire.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// PublicKey converts a JWK into an *ecdsa.PublicKey.
func (j JWK) PublicKey() (*ecdsa.PublicKey, error) {
	if j.Kty != "EC" || j.Crv != "P-256" {
		return nil, errors.New("snp: jwk must be EC P-256")
	}
	xb, err := B64Decode(j.X)
	if err != nil || len(xb) != 32 {
		return nil, errors.New("snp: jwk x invalid")
	}
	yb, err := B64Decode(j.Y)
	if err != nil || len(yb) != 32 {
		return nil, errors.New("snp: jwk y invalid")
	}
	curve := elliptic.P256()
	pk := &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}
	if !curve.IsOnCurve(pk.X, pk.Y) {
		return nil, errors.New("snp: jwk point not on P-256")
	}
	return pk, nil
}

// JWKFromPublic builds the JWK for a P-256 public key.
func JWKFromPublic(pk *ecdsa.PublicKey) JWK {
	size := (pk.Curve.Params().BitSize + 7) / 8
	xb := pk.X.FillBytes(make([]byte, size))
	yb := pk.Y.FillBytes(make([]byte, size))
	return JWK{Kty: "EC", Crv: "P-256", X: B64(xb), Y: B64(yb)}
}

// Key is a P-256 keypair with cached JWK and RFC 7638 thumbprint.
type Key struct {
	Private *ecdsa.PrivateKey
	JWK     JWK
	KeyID   string
}

// NewKey generates a fresh P-256 signing key.
func NewKey() (*Key, error) {
	sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return KeyFromPrivate(sk), nil
}

// KeyFromPrivate wraps an existing private key.
func KeyFromPrivate(sk *ecdsa.PrivateKey) *Key {
	j := JWKFromPublic(&sk.PublicKey)
	return &Key{Private: sk, JWK: j, KeyID: Thumbprint(j)}
}

// Thumbprint returns the RFC 7638 SHA-256 thumbprint (unpadded base64url) of a
// P-256 JWK over the exact sorted 4-member JSON object.
func Thumbprint(j JWK) string {
	canon := fmt.Sprintf(`{"crv":%q,"kty":%q,"x":%q,"y":%q}`, j.Crv, j.Kty, j.X, j.Y)
	sum := sha256.Sum256([]byte(canon))
	return B64(sum[:])
}

// Thumbprint returns this key's RFC 7638 thumbprint.
func (k *Key) Thumbprint() string { return k.KeyID }

// SignRaw signs msg with ECDSA P-256 SHA-256 and returns the raw 64-byte r||s
// encoding required by SNP (ASN.1 DER is never produced).
func (k *Key) SignRaw(msg []byte) ([]byte, error) {
	return SignRaw(k.Private, msg)
}

// SignRaw signs with sk and returns raw r||s.
func SignRaw(sk *ecdsa.PrivateKey, msg []byte) ([]byte, error) {
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, sk, digest[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out, nil
}

// VerifyRaw verifies a raw 64-byte r||s ECDSA P-256 SHA-256 signature.
func VerifyRaw(pk *ecdsa.PublicKey, msg, sig []byte) bool {
	if pk == nil || len(sig) != 64 {
		return false
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if r.Sign() <= 0 || s.Sign() <= 0 {
		return false
	}
	digest := sha256.Sum256(msg)
	return ecdsa.Verify(pk, digest[:], r, s)
}
