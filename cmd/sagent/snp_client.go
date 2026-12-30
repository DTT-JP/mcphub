// Suzume Node Protocol v0.2 client (sagent transport).
// Every request is signed with the node's P-256 key (RFC 9421), every response
// is verified against the pinned server_key; production bodies are HPKE
// encrypted when E2EE is negotiated.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mcphub/internal/snp"
)

type snpAPIError struct {
	Status int
	Obj    snp.ErrorObject
}

func (e *snpAPIError) Error() string {
	return fmt.Sprintf("SNP HTTP %d %s %s", e.Status, e.Obj.Code, e.Obj.Detail)
}

type snpClient struct {
	baseURL string // e.g. https://hub.example.com (without /node/v0)
	hc      *http.Client

	mu            sync.Mutex
	key           *snp.Key // node signing key
	serverKeyID   string   // pinned server_key thumbprint
	serverPub     *ecdsa.PublicKey
	nextServerKey *snp.Key      // during rotation (unused in v0.3.0)
	e2eeKey       *snp.Key      // our e2ee key
	peerE2EE      *snp.JWK      // server e2ee key
	mode          string        // e2ee | plaintext | blocked
	clockOffset   time.Duration // learned from AUT204
	replay        *snp.ReplayCache
	nonceSource   func(n int) (string, error)
}

func newSNPClient(base string, key *snp.Key) *snpClient {
	return &snpClient{
		baseURL: strings.TrimRight(base, "/"),
		// ライブ配信の並行 in-flight 送信 (60 fps 目標) を HTTP/2 の多重化で捌く。
		// ForceAttemptHTTP2 を明示して、カスタム Transport でも h2 を使えるようにする。
		hc: &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 45 * time.Second,
		}},
		key:    key,
		replay: snp.NewReplayCache(180 * time.Second),
	}
}

func (c *snpClient) now() time.Time {
	c.mu.Lock()
	off := c.clockOffset
	c.mu.Unlock()
	return time.Now().Add(off)
}

func (c *snpClient) authority() string {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func (c *snpClient) pinServer(jwk snp.JWK) error {
	pk, err := jwk.PublicKey()
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.serverPub = pk
	c.serverKeyID = snp.Thumbprint(jwk)
	c.mu.Unlock()
	return nil
}

type snpDoOpts struct {
	setup     bool // setup endpoint: plaintext allowed even in e2ee mode
	unsigned  bool // POST /pair: no request signature
	selfKey   *snp.Key
	noBind    bool // do not expect "signature";req binding (responses to unsigned requests)
	noVerify  bool // for tests only
	extraSign map[string]string
	e2eeType  string // overrides the Node-E2EE type= media type when E2EE is applied
}

type snpResp struct {
	Status int
	Header http.Header
	Body   []byte
}

// do performs one signed SNP request and verifies the signed response.
func (c *snpClient) do(ctx context.Context, method, pathWithQuery string, body []byte, hdr map[string]string, opts snpDoOpts) (*snpResp, error) {
	retried := false
	for {
		resp, err := c.doOnce(ctx, method, pathWithQuery, body, hdr, opts)
		if err != nil {
			return nil, err
		}
		if resp.Status == 401 {
			if obj, perr := snp.ParseErrorEnvelope(resp.Body); perr == nil && obj.Code == "AUT204" && !retried {
				if t, terr := time.Parse(time.RFC3339, obj.ServerTime); terr == nil {
					c.mu.Lock()
					c.clockOffset = time.Until(t)
					c.mu.Unlock()
					retried = true
					continue
				}
			}
		}
		return resp, nil
	}
}

func (c *snpClient) doOnce(ctx context.Context, method, pathWithQuery string, body []byte, hdr map[string]string, opts snpDoOpts) (*snpResp, error) {
	signKey := opts.selfKey
	if signKey == nil {
		signKey = c.key
	}
	if signKey == nil && !opts.unsigned {
		return nil, errors.New("snp: node key missing")
	}
	// Split path & query.
	pathPart, queryPart, _ := strings.Cut(pathWithQuery, "?")
	headers := map[string]string{}
	if len(body) > 0 {
		headers["content-type"] = "application/json"
	}
	for k, v := range hdr {
		headers[strings.ToLower(k)] = v
	}
	headers["node-protocol"] = snp.ProtocolVersion
	wireBody := body
	e2eeHdr := ""
	encrypted := false
	if !opts.setup {
		c.mu.Lock()
		mode, peer := c.mode, c.peerE2EE
		c.mu.Unlock()
		if mode == "e2ee" && peer != nil {
			encrypted = true
		}
	}
	nonce, _ := snp.RandomB64(24)
	created := c.now().Unix()

	// The Node-E2EE header is part of the signature and the AAD, so compute it
	// before signing. It needs the request nonce and keyid.
	var comps []snp.Component
	var sigRaw []byte
	var sigInput, sigHeader string
	if opts.unsigned {
		headers["content-digest"] = snp.ContentDigest(body)
	} else {
		// Build headers map for signing. When E2EE applies, encrypt first.
		if encrypted {
			c.mu.Lock()
			peer := c.peerE2EE
			ek := c.e2eeKey
			c.mu.Unlock()
			innerType := headers["content-type"]
			if opts.e2eeType != "" {
				innerType = opts.e2eeType
			}
			if innerType == "" {
				innerType = "application/json"
			}
			// Node-E2EE kid names this Node's own e2ee key (the sender key).
			e2eeHdr = `kid="` + snp.Thumbprint(ek.JWK) + `", type="` + innerType + `"`
			aad := snp.E2EEAADRequest(method, c.authority(), pathWithQuery, signKey.KeyID, nonce, e2eeHdr, headers["node-range"], headers["content-range"])
			pk, err := peer.PublicKey()
			if err != nil {
				return nil, err
			}
			ct, err := snp.HPKESeal(pk, body, aad)
			if err != nil {
				return nil, err
			}
			wireBody = ct
			headers["node-e2ee"] = e2eeHdr
			headers["content-type"] = "application/suzume-node-e2ee"
		}
		headers["content-digest"] = snp.ContentDigest(wireBody)
		rl := &snp.RequestLike{Method: method, Authority: c.authority(), Path: pathPart, Query: queryPart, Headers: headers}
		if strings.HasPrefix(pathPart, "/node/v0/") {
			// The catch-all signing helpers read the canonical header order.
			comps = snp.RequestComponents(rl, wireBody)
		} else {
			comps = snp.RequestComponents(rl, wireBody)
		}
		var err error
		sigInput, sigHeader, sigRaw, err = snp.SignComponents(signKey, "sig1", comps, created, nonce)
		if err != nil {
			return nil, err
		}
		headers["signature-input"] = sigInput
		headers["signature"] = sigHeader
	}
	u, err := url.Parse(c.baseURL + pathWithQuery)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(wireBody))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(wireBody))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", "sagent/"+agentVersion+" (suzume-node-protocol/0.2)")
	req.Header.Set("Cache-Control", "no-transform")
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	limit := int64(64 << 20)
	if strings.HasSuffix(pathPart, "/content") {
		limit = 1 << 30
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("snp: response body exceeds %d bytes", limit)
	}
	if !opts.noVerify {
		if verr := c.verifyResponse(res, raw, method, pathWithQuery, sigRaw, opts); verr != nil {
			// Before the server key is pinned (unsigned POST /pair), a non-201
			// response cannot be verified against a pinned key. Keep the real
			// error envelope so the caller sees the Hub's error code instead of
			// a misleading "unpinned keyid" failure; nothing from it is trusted.
			if !(opts.unsigned && res.StatusCode != 201 && strings.HasSuffix(pathPart, "/pair")) {
				return nil, verr
			}
		}
	}
	if strings.HasPrefix(strings.ToLower(res.Header.Get("Content-Type")), "application/suzume-node-e2ee") && res.StatusCode != 204 {
		c.mu.Lock()
		skid := c.serverKeyID
		c.mu.Unlock()
		pt, derr := c.openResponse(&snpResp{Status: res.StatusCode, Header: res.Header, Body: raw},
			e2eeRespCtx{method: method, pathWithQuery: pathWithQuery, serverKeyID: skid, reqNonce: nonce})
		if derr != nil {
			return nil, fmt.Errorf("snp: e2ee response decrypt failed: %w", derr)
		}
		raw = pt
	}
	return &snpResp{Status: res.StatusCode, Header: res.Header, Body: raw}, nil
}

// verifyResponse checks the response signature, freshness, replay and binding.
func (c *snpClient) verifyResponse(res *http.Response, raw []byte, method, pathWithQuery string, reqSig []byte, opts snpDoOpts) error {
	inputs := res.Header.Values("Signature-Input")
	sigs := res.Header.Values("Signature")
	if len(inputs) == 0 || len(sigs) == 0 {
		return errors.New("snp: unsigned response rejected")
	}
	parsed, err := snp.ParseSignatureHeaders(inputs, sigs)
	if err != nil {
		return fmt.Errorf("snp: response signature invalid: %w", err)
	}
	ps := parsed[0]
	// keyid selection: pinned server key, next key, or (pair 201) self-signed.
	var pk *ecdsa.PublicKey
	c.mu.Lock()
	pinnedID, pinnedPub, next := c.serverKeyID, c.serverPub, c.nextServerKey
	c.mu.Unlock()
	switch {
	case pinnedPub != nil && ps.KeyID == pinnedID:
		pk = pinnedPub
		// promote next_server_key if this response was signed with it
	case next != nil && ps.KeyID == next.KeyID:
		pk = &next.Private.PublicKey
		c.mu.Lock()
		c.serverKeyID, c.serverPub, c.nextServerKey = next.KeyID, pk, nil
		c.mu.Unlock()
	case opts.unsigned && res.StatusCode == 201 && strings.HasSuffix(pathWithQuery, "/pair"):
		var pr struct {
			ServerKey *snp.JWK `json:"server_key"`
		}
		if json.Unmarshal(raw, &pr) != nil || pr.ServerKey == nil || snp.Thumbprint(*pr.ServerKey) != ps.KeyID {
			return errors.New("snp: pair response self-signature keyid mismatch")
		}
		spk, perr := pr.ServerKey.PublicKey()
		if perr != nil {
			return perr
		}
		pk = spk
	default:
		return fmt.Errorf("snp: response signed by unpinned keyid %q", ps.KeyID)
	}
	// Freshness (AUT204 responses are accepted for their server_time).
	obj, _ := snp.ParseErrorEnvelope(raw)
	allowStale := res.StatusCode == 401 && obj != nil && obj.Code == "AUT204"
	if !snp.CheckFreshness(ps, c.now(), time.Minute) && !allowStale {
		return errors.New("snp: response created outside ±60s")
	}
	if cd := res.Header.Get("Content-Digest"); cd != "" && !snp.CheckContentDigest(cd, raw) {
		if !(res.StatusCode == 204 && len(raw) == 0) {
			return errors.New("snp: response content-digest mismatch")
		}
	}
	hd := map[string]string{}
	for _, name := range []string{"content-digest", "content-type", "content-range", "retry-after", "location", "node-protocol", "node-e2ee", "node-range", "node-offset"} {
		if v := res.Header.Get(name); v != "" {
			hd[name] = strings.TrimSpace(v)
		}
	}
	var comps []snp.Component
	if opts.noBind || opts.unsigned {
		comps = snp.ResponseComponents(res.StatusCode, hd, nil, "")
	} else {
		comps = snp.ResponseComponents(res.StatusCode, hd, reqSig, "sig1")
	}
	if err := snp.VerifySignature(comps, ps, pk); err != nil {
		return fmt.Errorf("snp: response signature verification failed: %w", err)
	}
	if c.replay.SeenOrAdd("resp:"+ps.KeyID, ps.Nonce, c.now()) {
		return errors.New("snp: replayed response nonce")
	}
	return nil
}

// decodeJSON decodes a response body (decrypting E2EE bodies when needed).
func (c *snpClient) decodeBody(res *snpResp, reqCtx e2eeRespCtx) ([]byte, bool, error) {
	if strings.HasPrefix(strings.ToLower(res.Header.Get("Content-Type")), "application/suzume-node-e2ee") {
		pt, err := c.openResponse(res, reqCtx)
		if err != nil {
			return nil, true, err
		}
		return pt, true, nil
	}
	return res.Body, false, nil
}

type e2eeRespCtx struct {
	method, pathWithQuery, serverKeyID, reqNonce string
}

func (c *snpClient) openResponse(res *snpResp, ctx e2eeRespCtx) ([]byte, error) {
	c.mu.Lock()
	ek := c.e2eeKey
	c.mu.Unlock()
	if ek == nil {
		return nil, errors.New("snp: e2ee response but no e2ee key")
	}
	kid, _ := parseE2EEHeader(res.Header.Get("Node-E2EE"))
	// kid must be our e2ee key thumbprint
	if kid != "" && kid != snp.Thumbprint(ek.JWK) {
		return nil, errors.New("snp: response e2ee kid mismatch")
	}
	aad := snp.E2EEAADResponse(strconv.Itoa(res.Status), ctx.method, ctx.pathWithQuery, ctx.serverKeyID, ctx.reqNonce, strings.TrimSpace(res.Header.Get("Node-E2EE")), strings.TrimSpace(res.Header.Get("Node-Range")))
	return snp.HPKEOpen(ek.Private, res.Body, aad)
}

func parseE2EEHeader(v string) (kid, typ string) {
	for _, part := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"`)
		switch strings.TrimSpace(k) {
		case "kid":
			kid = val
		case "type":
			typ = val
		}
	}
	return kid, typ
}

func snpErrOf(res *snpResp) *snpAPIError {
	obj, err := snp.ParseErrorEnvelope(res.Body)
	if err != nil {
		return &snpAPIError{Status: res.Status, Obj: snp.ErrorObjectFromCode("SYS803", string(res.Body))}
	}
	return &snpAPIError{Status: res.Status, Obj: *obj}
}

// b64 is a tiny helper for callers building frame metadata.
func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
