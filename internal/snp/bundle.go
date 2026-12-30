package snp

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ReleasePinnedKeyID is the SHA-256 (lowercase hex) of the exact PEM bytes of
// keys/Suzume-Node-Protocol.pub.pem at v0.2.0 (PUBLIC_KEY_SHA256.txt).
const ReleasePinnedKeyID = "sha256:f28b7330d1238dd16c29fae5c8c4ffab02dc41a3b3d4b2f49adca8dc466ec3b6"

// ReleaseTag is the protocol release this build embeds.
const ReleaseTag = "v0.2.0"

// ReleaseAssetBase is the GitHub Release download base of the protocol repo.
const ReleaseAssetBase = "https://github.com/SuzumeMCP/suzume-node-protocol/releases/download/" + ReleaseTag

// SignedBundle references the official signed release bundle (SPEC §3, §13).
type SignedBundle struct {
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	SigURL       string `json:"sig_url"`
	KeyID        string `json:"key_id"`
	PublicKeyURL string `json:"public_key_url,omitempty"`
}

// DisabledEntry is a pinpoint kill-switch entry.
type DisabledEntry struct {
	Kind       string `json:"kind"`
	Target     string `json:"target"`
	Reason     string `json:"reason,omitempty"`
	AdvisoryID string `json:"advisory_id,omitempty"`
	Since      string `json:"since,omitempty"`
}

// Limits is the discovery limits object (SPEC §3 / protocol.json default_limits).
type Limits struct {
	JSONMaxBytes             int64 `json:"json_max_bytes"`
	ContentMaxBytes          int64 `json:"content_max_bytes"`
	ChunkMaxBytes            int64 `json:"chunk_max_bytes"`
	FrameMaxBytes            int64 `json:"frame_max_bytes"`
	PreSignatureBodyMaxBytes int64 `json:"pre_signature_body_max_bytes,omitempty"`
	PendingPairingMax        int64 `json:"pending_pairing_max,omitempty"`
	HeartbeatSec             int64 `json:"heartbeat_sec,omitempty"`
	PollWaitSec              int64 `json:"poll_wait_sec,omitempty"`
	OfflineStopSec           int64 `json:"offline_stop_sec,omitempty"`
	LiveRateLimitPerSec      int64 `json:"live_rate_limit_per_sec,omitempty"`
	StorageMaxBytes          int64 `json:"storage_max_bytes,omitempty"`
}

// Discovery is the unsigned GET /.well-known/suzume-node response.
type Discovery struct {
	ProtocolVersions     []string          `json:"protocol_versions"`
	BaseURL              string            `json:"base_url"`
	Pairing              string            `json:"pairing"`
	Transports           []string          `json:"transports"`
	SigAlgs              []string          `json:"sig_algs"`
	E2EESuites           []string          `json:"e2ee_suites"`
	ExperimentalFeatures map[string]bool   `json:"experimental_features"`
	Disabled             []DisabledEntry   `json:"disabled"`
	SecurityAdvisories   []json.RawMessage `json:"security_advisories"`
	SignedBundle         *SignedBundle     `json:"signed_bundle,omitempty"`
	Limits               Limits            `json:"limits"`
}

// ProtocolBundle is the parsed, verified release protocol.json.
type ProtocolBundle struct {
	SchemaVersion      string            `json:"schema_version"`
	Protocol           string            `json:"protocol"`
	ProtocolMajor      int               `json:"protocol_major"`
	ProtocolMinor      int               `json:"protocol_minor"`
	SpecPatch          int               `json:"spec_patch"`
	ReleaseStatus      string            `json:"release_status"`
	SpecRelease        string            `json:"spec_release"`
	BasePathTemplate   string            `json:"base_path_template"`
	WireHeader         string            `json:"wire_header"`
	Transports         []string          `json:"transports"`
	SigAlgs            []string          `json:"sig_algs"`
	E2EESuites         []string          `json:"e2ee_suites"`
	DefaultLimits      Limits            `json:"default_limits"`
	Disabled           []DisabledEntry   `json:"disabled"`
	SecurityAdvisories []json.RawMessage `json:"security_advisories"`
}

// EmbeddedProtocolJSON returns the exact bytes of the embedded v0.2.0 protocol.json.
func EmbeddedProtocolJSON() []byte {
	b, err := bundleFS.ReadFile("bundle/protocol.json")
	if err != nil {
		panic("snp: embedded protocol.json missing")
	}
	return b
}

// EmbeddedOperationsJSON returns operations.json.
func EmbeddedOperationsJSON() []byte { b, _ := bundleFS.ReadFile("bundle/operations.json"); return b }

// EmbeddedErrorsJSON returns errors.json (the v0.2.0 release asset bytes).
func EmbeddedErrorsJSON() []byte { b, _ := bundleFS.ReadFile("bundle/errors.json"); return b }

// EmbeddedBundleSignature returns the detached Ed25519 signature (protocol.json.sig)
// of the v0.2.0 release protocol.json asset.
func EmbeddedBundleSignature() []byte {
	b, _ := bundleFS.ReadFile("bundle/protocol.json.sig")
	return b
}

// PinnedPublicKeyPEM returns the exact PEM bytes of the release public key.
func PinnedPublicKeyPEM() []byte {
	b, err := bundleFS.ReadFile("bundle/keys/Suzume-Node-Protocol.pub.pem")
	if err != nil {
		panic("snp: embedded pinned public key missing")
	}
	return b
}

// PinnedKeyID returns "sha256:" + hex(SHA-256(PEM bytes)) of the pinned key.
func PinnedKeyID() string { return "sha256:" + SHA256Hex(PinnedPublicKeyPEM()) }

// EmbeddedBundle parses the embedded protocol.json.
func EmbeddedBundle() (*ProtocolBundle, error) {
	var b ProtocolBundle
	if err := json.Unmarshal(EmbeddedProtocolJSON(), &b); err != nil {
		return nil, err
	}
	return &b, nil
}

// EmbeddedSignedBundle returns the signed_bundle pointer for the embedded release.
func EmbeddedSignedBundle() SignedBundle {
	return SignedBundle{
		URL:          ReleaseAssetBase + "/protocol.json",
		SHA256:       SHA256Ref(EmbeddedProtocolJSON()),
		SigURL:       ReleaseAssetBase + "/protocol.json.sig",
		KeyID:        PinnedKeyID(),
		PublicKeyURL: "https://github.com/SuzumeMCP/suzume-node-protocol/blob/" + ReleaseTag + "/keys/Suzume-Node-Protocol.pub.pem",
	}
}

// parseEd25519PEM parses a PEM-encoded PKIX Ed25519 public key.
func parseEd25519PEM(pemBytes []byte) (ed25519.PublicKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("snp: public key PEM invalid")
	}
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ed, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("snp: public key is not Ed25519")
	}
	return ed, nil
}

// VerifyBundleBytes checks the SHA-256, key_id and Ed25519 detached signature
// of bundle bytes against the pinned key.
func VerifyBundleBytes(bundleBytes, sig []byte, pinnedPEM []byte, pinnedKeyID, wantSHA string) (*ProtocolBundle, error) {
	if pinnedKeyID == "" {
		pinnedKeyID = "sha256:" + SHA256Hex(pinnedPEM)
	}
	if wantSHA == "" || "sha256:"+SHA256Hex(bundleBytes) != wantSHA {
		return nil, errors.New("snp: signed bundle sha256 mismatch")
	}
	pub, err := parseEd25519PEM(pinnedPEM)
	if err != nil {
		return nil, err
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, bundleBytes, sig) {
		return nil, errors.New("snp: signed bundle Ed25519 signature invalid")
	}
	var b ProtocolBundle
	if err := json.Unmarshal(bundleBytes, &b); err != nil {
		return nil, fmt.Errorf("snp: signed bundle JSON invalid: %w", err)
	}
	if b.ProtocolMajor != 0 || b.ProtocolMinor != 2 {
		return nil, fmt.Errorf("snp: signed bundle protocol version %d.%d incompatible", b.ProtocolMajor, b.ProtocolMinor)
	}
	return &b, nil
}

// ValidateFetchURL enforces HTTPS for non-loopback hosts; plain http is allowed
// only for same-host loopback (localhost / 127.0.0.1 / [::1]).
func ValidateFetchURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("snp: URL invalid")
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" && IsLoopbackHost(u.Hostname()) {
		return nil
	}
	return errors.New("snp: HTTPS required for non-loopback URL")
}

// IsLoopbackHost reports whether host is localhost, 127.0.0.1 or ::1.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// FetchFunc fetches a URL and returns the body bytes.
type FetchFunc func(rawurl string) ([]byte, error)

// DefaultFetchUserAgent is sent by HTTPFetch when the caller does not supply a
// specific User-Agent. Cloudflare Bot Fight Mode rejects Go's default
// "Go-http-client/1.1" user agent.
const DefaultFetchUserAgent = "snp-fetch/0.2 (suzume-node-protocol/0.2)"

// maxFetchRedirects caps redirects followed when fetching signed bundles.
const maxFetchRedirects = 5

// NewFetchClient returns an http.Client that follows up to 5 redirects and
// validates every hop is HTTPS (plain http only for loopback hosts). GitHub
// Release assets answer 302 to release-assets.githubusercontent.com, so
// redirects must be followed; a redirect to plain HTTP on a non-loopback host
// is rejected (fail closed).
func NewFetchClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxFetchRedirects {
				return errors.New("snp: too many redirects")
			}
			return ValidateFetchURL(req.URL.String())
		},
	}
}

// HTTPFetchWithUA returns a FetchFunc backed by client that sends an explicit
// User-Agent header on every request. A nil client uses NewFetchClient.
func HTTPFetchWithUA(client *http.Client, userAgent string) FetchFunc {
	if client == nil {
		client = NewFetchClient(20 * time.Second)
	}
	ua := strings.TrimSpace(userAgent)
	if ua == "" {
		ua = DefaultFetchUserAgent
	}
	return func(rawurl string) ([]byte, error) {
		if err := ValidateFetchURL(rawurl); err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodGet, rawurl, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ua)
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return nil, fmt.Errorf("snp: GET %s -> HTTP %d", rawurl, res.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20+1))
		if err != nil {
			return nil, err
		}
		if len(body) > 8<<20 {
			return nil, fmt.Errorf("snp: GET %s -> response exceeds %d bytes", rawurl, 8<<20)
		}
		return body, nil
	}
}

// HTTPFetch returns a FetchFunc backed by an http.Client with sane limits and
// the default User-Agent.
func HTTPFetch(client *http.Client) FetchFunc {
	return HTTPFetchWithUA(client, DefaultFetchUserAgent)
}

// VerifyDiscoveryBundle fetches and verifies the signed bundle referenced by
// discovery using the pinned release key. Any failure is fail-closed: the
// caller must keep the last verified kill-switch and must not pair.
func VerifyDiscoveryBundle(d *Discovery, fetch FetchFunc, pinnedPEM []byte, pinnedKeyID string) (*ProtocolBundle, error) {
	if d == nil || d.SignedBundle == nil {
		return nil, errors.New("snp: discovery has no signed_bundle")
	}
	if pinnedPEM == nil {
		pinnedPEM = PinnedPublicKeyPEM()
	}
	if pinnedKeyID == "" {
		pinnedKeyID = PinnedKeyID()
	}
	sb := d.SignedBundle
	if sb.KeyID != pinnedKeyID {
		return nil, errors.New("snp: signed_bundle key_id does not match the pinned release key")
	}
	if err := ValidateFetchURL(sb.URL); err != nil {
		return nil, err
	}
	if err := ValidateFetchURL(sb.SigURL); err != nil {
		return nil, err
	}
	if fetch == nil {
		fetch = HTTPFetch(nil)
	}
	bundleBytes, err := fetch(sb.URL)
	if err != nil {
		return nil, fmt.Errorf("snp: fetch bundle: %w", err)
	}
	sig, err := fetch(sb.SigURL)
	if err != nil {
		return nil, fmt.Errorf("snp: fetch bundle signature: %w", err)
	}
	b, err := VerifyBundleBytes(bundleBytes, sig, pinnedPEM, pinnedKeyID, sb.SHA256)
	if err != nil {
		return nil, err
	}
	// Discovery mirrors the verified bundle; disagreements mean the unsigned
	// copy is stale or tampered. Callers use the verified bundle values.
	return b, nil
}

// MatchDisabled reports whether target matches a disabled glob (exact or trailing-*).
func MatchDisabled(pattern, target string) bool {
	if pattern == target {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(target, strings.TrimSuffix(pattern, "*"))
	}
	return false
}

// OperationDisabled returns true when op is disabled by the verified disabled[].
func OperationDisabled(disabled []DisabledEntry, op string) bool {
	for _, d := range disabled {
		if d.Kind == "operation" && MatchDisabled(d.Target, op) {
			return true
		}
	}
	return false
}

// FingerprintHex is a short helper for tests and logs.
func FingerprintHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}
