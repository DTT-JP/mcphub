package snp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// HPKE constants for suite hpke-base-p256-hkdf-sha256-aes-256-gcm (RFC 9180).
var (
	hpkeSuiteID = []byte{'H', 'P', 'K', 'E', 0x00, 0x10, 0x00, 0x01, 0x00, 0x02}
	hpkeVersion = []byte("HPKE-v1")
)

const (
	hpkeKemID    = 0x0010 // DHKEM(P-256, HKDF-SHA256)
	hpkeKDFID    = 0x0001 // HKDF-SHA256
	hpkeAEADID   = 0x0002 // AES-256-GCM
	hpkeNsecret  = 32
	hpkeNk       = 32
	hpkeNn       = 12
	hpkeEncSize  = 65
	hpkeTagSize  = 16
	hpkeOverhead = hpkeEncSize + hpkeTagSize
	// E2EEInfo is the fixed HPKE info string for SNP E2EE.
	E2EEInfo = "suzume-node-e2ee-v1"
)

// E2EEOverhead is the wire expansion of an HPKE base-mode body (enc || tag).
const E2EEOverhead = hpkeOverhead

func hkdfExtract(salt, ikm []byte) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	mac := hmac.New(sha256.New, salt)
	mac.Write(ikm)
	return mac.Sum(nil)
}

func hkdfExpand(prk, info []byte, length int) []byte {
	var out []byte
	var prev []byte
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(prev)
		mac.Write(info)
		mac.Write([]byte{counter})
		prev = mac.Sum(nil)
		out = append(out, prev...)
	}
	return out[:length]
}

func labeledExtract(salt []byte, label string, ikm []byte) []byte {
	labeled := make([]byte, 0, len(hpkeVersion)+len(hpkeSuiteID)+len(label)+len(ikm))
	labeled = append(labeled, hpkeVersion...)
	labeled = append(labeled, hpkeSuiteID...)
	labeled = append(labeled, label...)
	labeled = append(labeled, ikm...)
	return hkdfExtract(salt, labeled)
}

func labeledExpand(prk []byte, label string, info []byte, length int) []byte {
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(length))
	labeled := make([]byte, 0, 2+len(hpkeVersion)+len(hpkeSuiteID)+len(label)+len(info))
	labeled = append(labeled, lb[:]...)
	labeled = append(labeled, hpkeVersion...)
	labeled = append(labeled, hpkeSuiteID...)
	labeled = append(labeled, label...)
	labeled = append(labeled, info...)
	return hkdfExpand(prk, labeled, length)
}

func dhkemExtractAndExpand(dh, enc, pkR, pkE []byte) []byte {
	eae := labeledExtract(nil, "eae_prk", dh)
	ctx := make([]byte, 0, len(enc)+len(pkR)+len(pkE))
	ctx = append(ctx, enc...)
	ctx = append(ctx, pkR...)
	ctx = append(ctx, pkE...)
	return labeledExpand(eae, "shared_secret", ctx, hpkeNsecret)
}

func ecdsaPubToECDH(pub *ecdsa.PublicKey) (*ecdh.PublicKey, error) {
	uncompressed := elliptic.Marshal(pub.Curve, pub.X, pub.Y) // 0x04 || X || Y
	return ecdh.P256().NewPublicKey(uncompressed)
}

func ecdsaPrivToECDH(priv *ecdsa.PrivateKey) (*ecdh.PrivateKey, error) {
	b := priv.D.FillBytes(make([]byte, 32))
	return ecdh.P256().NewPrivateKey(b)
}

func hpkeKeySchedule(sharedSecret, info []byte) (key, baseNonce []byte) {
	pskIDHash := labeledExtract(nil, "psk_id_hash", nil)
	infoHash := labeledExtract(nil, "info_hash", info)
	ctx := make([]byte, 0, 1+len(pskIDHash)+len(infoHash))
	ctx = append(ctx, 0x00) // mode_base
	ctx = append(ctx, pskIDHash...)
	ctx = append(ctx, infoHash...)
	secret := labeledExtract(sharedSecret, "secret", nil)
	key = labeledExpand(secret, "key", ctx, hpkeNk)
	baseNonce = labeledExpand(secret, "base_nonce", ctx, hpkeNn)
	return key, baseNonce
}

func xorNonce(base []byte, seq uint64) []byte {
	out := make([]byte, len(base))
	copy(out, base)
	var sb [8]byte
	binary.BigEndian.PutUint64(sb[:], seq)
	for i := 0; i < 8; i++ {
		out[len(out)-8+i] ^= sb[i]
	}
	return out
}

// HPKESeal encrypts plaintext to a P-256 public key in base mode. The returned
// bytes are enc (65) || ciphertext (len(pt)+16).
func HPKESeal(recipient *ecdsa.PublicKey, plaintext, aad []byte) ([]byte, error) {
	pkR, err := ecdsaPubToECDH(recipient)
	if err != nil {
		return nil, err
	}
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	enc := eph.PublicKey().Bytes()
	dh, err := eph.ECDH(pkR)
	if err != nil {
		return nil, err
	}
	shared := dhkemExtractAndExpand(dh, enc, pkR.Bytes(), enc)
	key, baseNonce := hpkeKeySchedule(shared, []byte(E2EEInfo))
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ct := gcm.Seal(nil, xorNonce(baseNonce, 0), plaintext, aad)
	out := make([]byte, 0, len(enc)+len(ct))
	out = append(out, enc...)
	out = append(out, ct...)
	return out, nil
}

// HPKEOpen decrypts a base-mode body (enc || ciphertext) with the recipient key.
func HPKEOpen(recipient *ecdsa.PrivateKey, body, aad []byte) ([]byte, error) {
	if len(body) < hpkeOverhead {
		return nil, errors.New("snp: e2ee body shorter than 81 bytes")
	}
	enc := body[:hpkeEncSize]
	ct := body[hpkeEncSize:]
	pkE, err := ecdh.P256().NewPublicKey(enc)
	if err != nil {
		return nil, fmt.Errorf("snp: e2ee enc invalid: %w", err)
	}
	skR, err := ecdsaPrivToECDH(recipient)
	if err != nil {
		return nil, err
	}
	dh, err := skR.ECDH(pkE)
	if err != nil {
		return nil, err
	}
	pkR, err := ecdsaPubToECDH(&recipient.PublicKey)
	if err != nil {
		return nil, err
	}
	shared := dhkemExtractAndExpand(dh, enc, pkR.Bytes(), enc)
	key, baseNonce := hpkeKeySchedule(shared, []byte(E2EEInfo))
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, xorNonce(baseNonce, 0), ct, aad)
	if err != nil {
		return nil, errors.New("snp: e2ee decrypt failed")
	}
	return pt, nil
}

// E2EEAAD builds the AAD for a request body per SPEC §5 (LF-delimited, no
// trailing LF). Empty absent values are passed as "".
func E2EEAADRequest(method, authority, pathQuery, sigKeyID, nonce, nodeE2EE, nodeRange, contentRange string) []byte {
	lines := []string{method, authority, pathQuery, sigKeyID, nonce, nodeE2EE, nodeRange, contentRange}
	return []byte(joinLF(lines))
}

// E2EEAADResponse builds the AAD for a response body per SPEC §5.
func E2EEAADResponse(status, method, pathQuery, serverKeyID, reqNonce, nodeE2EE, nodeRange string) []byte {
	return []byte(joinLF([]string{status, method, pathQuery, serverKeyID, reqNonce, nodeE2EE, nodeRange}))
}

func joinLF(lines []string) string {
	out := ""
	for i, l := range lines {
		if i > 0 {
			out += "\n"
		}
		out += l
	}
	return out
}

// E2EEPeer is one side's E2EE capability for negotiation.
type E2EEPeer struct {
	Supported bool   `json:"supported"`
	Policy    string `json:"policy"`
}

// NegotiateE2EE computes the symmetric E2EE mode from node and server
// capabilities (SNP v0.2 §E2EE negotiation, CRP301/CRP302).
func NegotiateE2EE(node, server E2EEPeer) (mode, code string) {
	if node.Policy == "require" || server.Policy == "require" {
		other := server
		if node.Policy != "require" {
			other = node
		}
		if !other.Supported {
			return "blocked", "CRP302"
		}
		if other.Policy == "off" {
			return "blocked", "CRP301"
		}
		return "e2ee", ""
	}
	if node.Supported && server.Supported && (node.Policy == "prefer" || server.Policy == "prefer") {
		return "e2ee", ""
	}
	return "plaintext", ""
}
