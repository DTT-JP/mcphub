package hub

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mcphub/internal/snp"
)

// snpCtx carries one /node/v0 request through verification, handling and the
// signed (optionally E2EE) response.
type snpCtx struct {
	h *Hub
	w http.ResponseWriter
	r *http.Request

	node      *snpNode         // authenticated node (may be nil on setup endpoints)
	signKeyID string           // keyid of the verified request signature (sig1)
	signKey   *ecdsa.PublicKey // verified request key (sig1)
	sigRaw    []byte           // sig1 raw signature bytes
	nonce     string
	parsed    []snp.ParsedSig
	body      []byte // wire body
	plain     []byte // decrypted/handled body
	e2ee      bool
	e2eeHdr   string
	now       time.Time
	status    int
	responded bool
}

type snpEndpointFunc func(c *snpCtx)

type snpPolicy struct {
	unsigned bool // no request signature expected (discovery, POST /pair)
	setup    bool // setup endpoint: signed plaintext allowed even when E2EE is required
	// resolve maps a keyid to the signing public key (and node, when known).
	resolve func(h *Hub, keyid string) (*ecdsa.PublicKey, *snpNode, bool)
}

func nodeKeyResolver(h *Hub, keyid string) (*ecdsa.PublicKey, *snpNode, bool) {
	n, err := h.snpLoadNodeByKeyID(keyid)
	if err != nil {
		return nil, nil, false
	}
	_, pk, err := n.key()
	if err != nil {
		return nil, nil, false
	}
	return pk, n, true
}

func (h *Hub) snpEndpoint(pol snpPolicy, fn snpEndpointFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := &snpCtx{h: h, w: w, r: r, now: h.snpNow()}
		c.serve(pol, fn)
	}
}

func (c *snpCtx) header(k string) string { return c.r.Header.Get(k) }

func (c *snpCtx) requestLike() *snp.RequestLike {
	hd := map[string]string{}
	for _, name := range []string{"content-digest", "content-type", "content-range", "node-range", "range", "node-protocol", "node-e2ee", "node-frame-seq", "node-frame-meta"} {
		if v := c.r.Header.Get(name); v != "" {
			hd[name] = v
		}
	}
	query := c.r.URL.RawQuery
	return &snp.RequestLike{
		Method:    c.r.Method,
		Authority: strings.ToLower(c.r.Host),
		Path:      c.r.URL.EscapedPath(),
		Query:     query,
		Headers:   hd,
	}
}

func (c *snpCtx) serve(pol snpPolicy, fn snpEndpointFunc) {
	h := c.h
	// Read body with a generous cap (chunk/frame limits are enforced later).
	maxBody := h.setting("transfer_max_bytes") + 1<<20
	if maxBody < 8<<20 {
		maxBody = 8 << 20
	}
	body, err := io.ReadAll(io.LimitReader(c.r.Body, maxBody+1))
	if err != nil {
		c.writeError(400, "TRN101", "request body could not be read")
		return
	}
	if int64(len(body)) > maxBody {
		c.writeError(413, "TRN103", "request body too large")
		return
	}
	c.body = body
	c.plain = body

	// Protocol version header check (every /node/v0 endpoint).
	if v := strings.TrimSpace(c.header("Node-Protocol")); v != "" && v != snp.ProtocolVersion {
		c.writeErrorVersions(426, "TRN105", "unsupported Node-Protocol "+v)
		return
	}

	var sigErrs int
	if !pol.unsigned {
		inputs := c.r.Header.Values("Signature-Input")
		sigs := c.r.Header.Values("Signature")
		if len(inputs) == 0 || len(sigs) == 0 {
			c.writeError(401, "AUT201", "signature required")
			return
		}
		if strings.TrimSpace(c.header("Node-Protocol")) == "" {
			c.writeErrorVersions(426, "TRN105", "Node-Protocol header required")
			return
		}
		parsed, err := snp.ParseSignatureHeaders(inputs, sigs)
		if err != nil {
			c.writeError(401, "AUT202", err.Error())
			return
		}
		c.parsed = parsed
		ps := parsed[0]
		c.signKeyID = ps.KeyID
		c.nonce = ps.Nonce
		c.sigRaw = ps.Raw

		pk, node, ok := pol.resolve(h, ps.KeyID)
		if !ok {
			c.writeError(401, "AUT201", "unknown or revoked node key")
			return
		}
		c.signKey = pk
		c.node = node

		// Freshness (±60 s) before cryptographic verification.
		if !snp.CheckFreshness(ps, c.now, time.Minute) {
			if ps.Alg != snp.SigAlg || ps.Tag != snp.SigTag || ps.KeyID == "" || ps.Nonce == "" {
				c.writeError(401, "AUT202", "signature parameters invalid")
				return
			}
			c.writeErrorClock(401, "AUT204", "created outside the ±60s window")
			return
		}
		// Content-Digest must match the exact wire body when present.
		if cd := c.header("Content-Digest"); cd != "" && !snp.CheckContentDigest(cd, body) {
			c.writeError(401, "AUT202", "content-digest mismatch")
			return
		}
		// @authority must match this Hub's authority.
		rl := c.requestLike()
		if rl.Authority != strings.ToLower(c.r.Host) || !h.snpAuthorityAllowed(rl.Authority) {
			c.writeError(401, "AUT202", "authority mismatch")
			return
		}
		comps := snp.RequestComponents(rl, body)
		if err := snp.VerifySignature(comps, ps, pk); err != nil {
			c.writeError(401, "AUT202", err.Error())
			return
		}
		if h.snpReplay.SeenOrAdd(ps.KeyID, ps.Nonce, c.now) {
			c.writeError(401, "AUT203", "nonce replay")
			return
		}
		if node != nil && node.Status != "active" {
			c.writeError(401, "AUT201", "node revoked")
			return
		}
	}

	// E2EE content: decrypt when the request body is HPKE-encrypted.
	if len(body) > 0 && strings.HasPrefix(strings.ToLower(c.header("Content-Type")), "application/suzume-node-e2ee") {
		if c.node == nil {
			c.writeError(400, "CRP303", "e2ee requires an authenticated node")
			return
		}
		pt, e := c.decryptRequest(body)
		if e != nil {
			c.writeSnpError(e.status, e.code, e.detail)
			return
		}
		c.plain = pt
		c.e2ee = true
		c.e2eeHdr = strings.TrimSpace(c.header("Node-E2EE"))
	} else if !pol.setup && c.node != nil {
		// Production endpoints under E2EE negotiation: refuse plaintext when required.
		st, code, detail := h.snpE2EEPlaintextViolation(c.node)
		if code != "" {
			c.writeSnpError(st, code, detail)
			return
		}
	}

	fn(c)
	_ = sigErrs
}

type snpFail struct {
	status int
	code   string
	detail string
}

func (h *Hub) snpAuthorityAllowed(authority string) bool {
	if h.PublicURL != "" {
		if u := parseHost(h.PublicURL); u != "" && !strings.EqualFold(u, authority) {
			return false
		}
	}
	return true
}

func parseHost(raw string) string {
	// PublicURL like https://hub.example.com[/path]
	s := raw
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

// ---- response writing ----

func (c *snpCtx) respond(status int, contentType string, body []byte, extra map[string]string) {
	if c.responded {
		return
	}
	c.responded = true
	c.status = status
	h := c.h
	hd := c.w.Header()
	hd.Set("Cache-Control", "no-transform")
	hd.Set(snp.WireHeader, snp.ProtocolVersion)
	for k, v := range extra {
		hd.Set(k, v)
	}

	var wire []byte
	var innerType = contentType
	e2ee := false
	if c.e2ee && len(body) > 0 && status != 204 {
		// Encrypt the response to the node's current e2ee_key.
		if nodeJWK, _, err := c.nodeCurrentE2EE(); err == nil {
			plainType := contentType
			if plainType == "" {
				plainType = "application/json"
			}
			// Compute AAD before the Node-E2EE header is set (it is part of AAD).
			e2eeHeader := `kid="` + snp.Thumbprint(nodeJWK) + `", type="` + plainType + `"`
			pk, pkErr := nodeJWK.PublicKey()
			if pkErr == nil {
				aad := snp.E2EEAADResponse(strconv.Itoa(status), c.r.Method, c.r.URL.RequestURI(),
					h.snpServerKey.KeyID, c.nonce, e2eeHeader, hd.Get("Node-Range"))
				if ct, err := snp.HPKESeal(pk, body, aad); err == nil {
					wire = ct
					e2ee = true
					hd.Set("Node-E2EE", e2eeHeader)
					hd.Set("Content-Type", "application/suzume-node-e2ee")
				}
			}
		}
	}
	if !e2ee {
		wire = body
		if contentType != "" && status != 204 {
			hd.Set("Content-Type", contentType)
		}
	}
	if status != 204 {
		hd.Set("Content-Digest", snp.ContentDigest(wire))
		hd.Set("Content-Length", strconv.Itoa(len(wire)))
	}
	_ = innerType

	respHeaders := map[string]string{}
	for _, name := range []string{"content-digest", "content-type", "content-range", "retry-after", "location", "node-protocol", "node-e2ee", "node-range", "node-offset"} {
		if v := hd.Get(name); v != "" {
			respHeaders[name] = v
		}
	}
	// Sign the response with the active server key, bound to the request sig1.
	reqSig := c.sigRaw
	if len(reqSig) == 0 && len(c.parsed) > 0 {
		reqSig = c.parsed[0].Raw
	}
	comps := snp.ResponseComponents(status, respHeaders, reqSig, "sig1")
	created := h.snpNow().Unix()
	in, sg, _, err := snp.SignComponents(h.snpServerKey, "sig1", comps, created, "")
	if err == nil {
		hd.Set("Signature-Input", in)
		hd.Set("Signature", sg)
	}
	c.w.WriteHeader(status)
	if status != 204 && len(wire) > 0 {
		_, _ = c.w.Write(wire)
	}
}

func (c *snpCtx) json(status int, v any) {
	b, _ := json.Marshal(v)
	c.respond(status, "application/json", b, nil)
}

func (c *snpCtx) empty(status int) { c.respond(status, "", nil, nil) }

func (c *snpCtx) errorObject(obj snp.ErrorObject) {
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respond(c.statusOf(obj.Code), "application/json", b, nil)
}

func (c *snpCtx) statusOf(code string) int {
	if c.status != 0 {
		return c.status
	}
	return snp.HTTPStatus(code)
}

func (c *snpCtx) writeError(status int, code, detail string) {
	obj := snp.ErrorObjectFromCode(code, detail)
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respondWithStatus(status, "application/json", b)
}

func (c *snpCtx) writeSnpError(status int, code, detail string) {
	c.writeError(status, code, detail)
}

func (c *snpCtx) writeErrorVersions(status int, code, detail string) {
	obj := snp.ErrorObjectFromCode(code, detail)
	obj.SupportedVersions = []string{snp.ProtocolVersion}
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respondWithStatus(status, "application/json", b)
}

func (c *snpCtx) writeErrorClock(status int, code, detail string) {
	obj := snp.ErrorObjectFromCode(code, detail)
	obj.ServerTime = c.now.UTC().Format(time.RFC3339)
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respondWithStatus(status, "application/json", b)
}

// respondWithStatus signs/writes with an explicit HTTP status even though the
// catalog status may differ.
func (c *snpCtx) respondWithStatus(status int, contentType string, body []byte) {
	// respond derives the status from its argument; keep the code path single.
	c.respond(status, contentType, body, nil)
}

// decodePlain decodes the (decrypted) request body with json.Number preserved
// and unknown fields ignored.
func (c *snpCtx) decodePlain(v any) error {
	dec := json.NewDecoder(bytes.NewReader(c.plain))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	return nil
}

func (c *snpCtx) pathID() string { return c.r.PathValue("id") }

// snpUnknownEndpoint answers 404 TRN106 (signed) for unknown /node/v0 paths.
func (h *Hub) snpUnknownEndpoint(w http.ResponseWriter, r *http.Request) {
	c := &snpCtx{h: h, w: w, r: r, now: h.snpNow()}
	c.writeError(404, "TRN106", "unknown endpoint")
}

// snpUnsupportedVersion answers 426 TRN105 for /node/vN with N != 0.
func (h *Hub) snpUnsupportedVersion(w http.ResponseWriter, r *http.Request) {
	c := &snpCtx{h: h, w: w, r: r, now: h.snpNow()}
	c.writeErrorVersions(426, "TRN105", "only /node/v0 (protocol 0.2) is served")
}

// snpLegacyAgentGone answers the removed legacy /agent/v1 transport.
func (h *Hub) snpLegacyAgentGone(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusGone)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": "gone", "message": "/agent/v1 は廃止されました。Suzume Node Protocol v0.2 (/node/v0) を使ってください",
	})
}
