package snp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// RandomB64 returns n random bytes as unpadded base64url.
func RandomB64(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return B64(b), nil
}

// SHA256Ref returns "sha256:<lowercase hex>" of data.
func SHA256Ref(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SHA256Hex returns the lowercase hex SHA-256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256Raw is the lowercase hex SHA-256 of data (used for JCS payload hashes).
func SHA256Raw(data []byte) string { return SHA256Hex(data) }

// Crockford is the Crockford Base32 alphabet used for confirmation codes
// (excludes I, L, O, U; 0 and 1 are allowed).
const Crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// ConfirmationCode computes the 8-character confirmation code from the pairing
// tuple: SHA-256 of RFC 8785 JCS {pairing_id, node_key, node_nonce, server_key,
// server_nonce}, leading 40 bits MSB-first, 8 Crockford Base32 characters.
func ConfirmationCode(pairingID string, nodeKey, serverKey JWK, nodeNonce, serverNonce string) string {
	obj := map[string]any{
		"pairing_id":   pairingID,
		"node_key":     jwkObject(nodeKey),
		"node_nonce":   nodeNonce,
		"server_key":   jwkObject(serverKey),
		"server_nonce": serverNonce,
	}
	b, _ := JCS(obj)
	sum := sha256.Sum256(b)
	v := uint64(sum[0])<<32 | uint64(sum[1])<<24 | uint64(sum[2])<<16 | uint64(sum[3])<<8 | uint64(sum[4])
	out := make([]byte, 8)
	for i := 0; i < 8; i++ {
		out[i] = Crockford[(v>>(35-5*i))&0x1F]
	}
	return string(out)
}

// jwkObject is the 4-member JWK object in the exact member set used by JCS.
func jwkObject(j JWK) map[string]any {
	return map[string]any{"crv": j.Crv, "kty": j.Kty, "x": j.X, "y": j.Y}
}

// FormatConfirmationCode displays XXXX-XXXX.
func FormatConfirmationCode(code string) string {
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// NormalizeConfirmationCode upper-cases a human-entered code and applies the
// Crockford normalization: I/L -> 1, O -> 0, hyphens and spaces ignored.
func NormalizeConfirmationCode(in string) string {
	var sb strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(in)) {
		switch r {
		case '-', ' ', '\t':
			continue
		case 'I', 'L':
			sb.WriteByte('1')
		case 'O':
			sb.WriteByte('0')
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// ReplayCache remembers nonces per keyid for a retention window (>= 180 s).
type ReplayCache struct {
	mu      sync.Mutex
	window  time.Duration
	entries map[string]map[string]time.Time // keyid -> nonce -> expiry
	maxKeys int
}

// NewReplayCache creates a cache retaining nonces for window per keyid.
func NewReplayCache(window time.Duration) *ReplayCache {
	if window < 180*time.Second {
		window = 180 * time.Second
	}
	return &ReplayCache{window: window, entries: map[string]map[string]time.Time{}, maxKeys: 4096}
}

// SeenOrAdd returns true if the (keyid, nonce) pair was already recorded inside
// the replay window; otherwise it records it and returns false.
func (c *ReplayCache) SeenOrAdd(keyid, nonce string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.entries[keyid]
	if m == nil {
		if len(c.entries) >= c.maxKeys {
			// bounded eviction: drop the oldest keyid bucket
			var oldest string
			var oldestT time.Time
			for k, v := range c.entries {
				for _, t := range v {
					if oldest == "" || t.Before(oldestT) {
						oldest, oldestT = k, t
					}
				}
			}
			if oldest != "" {
				delete(c.entries, oldest)
			}
		}
		m = map[string]time.Time{}
		c.entries[keyid] = m
	}
	for n, exp := range m {
		if now.After(exp) {
			delete(m, n)
		}
	}
	if _, ok := m[nonce]; ok {
		return true
	}
	m[nonce] = now.Add(c.window)
	return false
}

// Forgot removes a nonce (used when a request is rejected after recording).
func (c *ReplayCache) Forgot(keyid, nonce string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.entries[keyid]; m != nil {
		delete(m, nonce)
	}
}
