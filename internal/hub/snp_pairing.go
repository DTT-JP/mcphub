package hub

import (
	"crypto/ecdsa"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mcphub/internal/snp"
)

// ---- discovery ----

func (h *Hub) snpDiscovery(w http.ResponseWriter, r *http.Request) {
	sb := snp.EmbeddedSignedBundle()
	disc := snp.Discovery{
		ProtocolVersions:     []string{snp.ProtocolVersion},
		BaseURL:              h.snpBaseURL(r.Host),
		Pairing:              "approval",
		Transports:           []string{"http/1.1"},
		SigAlgs:              []string{snp.SigAlg},
		E2EESuites:           []string{"hpke-base-p256-hkdf-sha256-aes-256-gcm"},
		ExperimentalFeatures: map[string]bool{},
		Disabled:             []snp.DisabledEntry{},
		SecurityAdvisories:   []json.RawMessage{},
		SignedBundle:         &sb,
		Limits:               h.snpLimits(),
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(disc)
}

// ---- POST /node/v0/pair (unsigned request, self-signed 201) ----

func (h *Hub) snpPairCreate(c *snpCtx) {
	if n := len(c.body); n > 4096 {
		c.writeError(413, "TRN103", "pre-signature body exceeds 4096 bytes")
		return
	}
	if !h.allowRate("snppair:" + clientIP(c.r)) {
		c.respondWithRetry(429, "SYS801", "pairing rate limit", 2)
		return
	}
	var in struct {
		Name             string   `json:"name"`
		Platform         string   `json:"platform"`
		Software         string   `json:"software"`
		ProtocolVersions []string `json:"protocol_versions"`
		Host             string   `json:"host"`
		Tags             []string `json:"tags"`
		NodeCommit       string   `json:"node_commit"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil {
		c.writeError(400, "TRN101", "invalid JSON body")
		return
	}
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 64 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 ||
		in.Platform == "" || in.Software == "" || in.NodeCommit == "" {
		c.writeError(400, "TRN101", "name/platform/software/node_commit are required")
		return
	}
	commit, err := snp.B64Decode(in.NodeCommit)
	if err != nil || len(commit) != 32 {
		c.writeError(400, "TRN101", "node_commit must be unpadded base64url SHA-256")
		return
	}
	supported := false
	for _, v := range in.ProtocolVersions {
		if v == snp.ProtocolVersion {
			supported = true
		}
	}
	if !supported {
		c.writeErrorVersions(426, "TRN105", "protocol_versions has no overlap with 0.2")
		return
	}
	now := c.now.Unix()
	// Purge expired pairings and enforce the pending queue cap.
	_, _ = h.db.Exec(`UPDATE snp_pairings SET state='expired' WHERE state IN('committed','revealed') AND expires_at<=?`, now)
	var pending, minExp int64
	if err := h.db.QueryRow(`SELECT count(*), coalesce(min(expires_at),0) FROM snp_pairings WHERE state IN('committed','revealed')`).Scan(&pending, &minExp); err != nil {
		c.writeError(500, "SYS803", "pairing queue unavailable")
		return
	}
	if pending >= h.snpLimits().PendingPairingMax {
		retry := int(minExp - now)
		if retry < 1 {
			retry = 1
		}
		c.respondWithRetry(429, "SYS801", "pending pairing queue full", retry)
		return
	}
	id, _ := snp.RandomB64(12)
	pairingID := "p_" + id
	serverNonce, err := snp.RandomB64(32)
	if err != nil {
		c.writeError(500, "SYS803", "random failed")
		return
	}
	versions, _ := json.Marshal(in.ProtocolVersions)
	tags, _ := json.Marshal(in.Tags)
	srvKeyJSON, _ := json.Marshal(h.snpServerKey.JWK)
	expires := int64(600)
	if _, err := h.db.Exec(`INSERT INTO snp_pairings(pairing_id,name,platform,software,protocol_versions,host,tags,node_commit,server_key,server_nonce,state,expires_at,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,'committed',?,?)`,
		pairingID, in.Name, in.Platform, in.Software, string(versions), in.Host, string(tags), in.NodeCommit,
		string(srvKeyJSON), serverNonce, now+expires, now); err != nil {
		c.writeError(500, "SYS803", "could not store pairing")
		return
	}
	h.publishDomainEvent("pairing", pairingID, "pending")
	h.publishBadges()
	c.json(201, map[string]any{
		"pairing_id":   pairingID,
		"server_key":   h.snpServerKey.JWK,
		"server_nonce": serverNonce,
		"expires_in":   expires,
	})
}

// respondWithRetry writes a signed error response with Retry-After.
func (c *snpCtx) respondWithRetry(status int, code, detail string, retry int) {
	obj := snp.ErrorObjectFromCode(code, detail)
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respond(status, "application/json", b, map[string]string{"Retry-After": strconv.Itoa(retry)})
}

// ---- signature verification for endpoints whose key comes from the body/record ----

// manualVerify verifies the request signature with pk (used by /pair/{id}* and
// PUT /keys sig2), setting c.signKeyID/nonce/sigRaw on success.
func (c *snpCtx) manualVerify(pk *ecdsa.PublicKey, keyid string, ps snp.ParsedSig) (int, string, string) {
	if !snp.CheckFreshness(ps, c.now, time.Minute) {
		if ps.Alg != snp.SigAlg || ps.Tag != snp.SigTag || ps.KeyID == "" || ps.Nonce == "" {
			return 401, "AUT202", "signature parameters invalid"
		}
		return 401, "AUT204", "created outside the ±60s window"
	}
	if ps.KeyID != keyid {
		return 401, "AUT202", "keyid does not match the signing key"
	}
	if cd := c.header("Content-Digest"); cd != "" && !snp.CheckContentDigest(cd, c.body) {
		return 401, "AUT202", "content-digest mismatch"
	}
	rl := c.requestLike()
	if !c.h.snpAuthorityAllowed(rl.Authority) {
		return 401, "AUT202", "authority mismatch"
	}
	comps := snp.RequestComponents(rl, c.body)
	if err := snp.VerifySignature(comps, ps, pk); err != nil {
		return 401, "AUT202", err.Error()
	}
	if c.h.snpReplay.SeenOrAdd(ps.KeyID, ps.Nonce, c.now) {
		return 401, "AUT203", "nonce replay"
	}
	c.signKeyID = ps.KeyID
	c.signKey = pk
	c.nonce = ps.Nonce
	c.sigRaw = ps.Raw
	c.parsed = []snp.ParsedSig{ps}
	return 0, "", ""
}

func (c *snpCtx) parseSig() ([]snp.ParsedSig, string) {
	inputs := c.r.Header.Values("Signature-Input")
	sigs := c.r.Header.Values("Signature")
	if len(inputs) == 0 || len(sigs) == 0 {
		return nil, "signature required"
	}
	parsed, err := snp.ParseSignatureHeaders(inputs, sigs)
	if err != nil {
		return nil, err.Error()
	}
	return parsed, ""
}

// ---- POST /node/v0/pair/{id}/reveal ----

func (h *Hub) snpPairReveal(c *snpCtx) {
	id := c.pathID()
	var nodeCommit, state string
	var expires int64
	err := h.db.QueryRow(`SELECT node_commit,state,expires_at FROM snp_pairings WHERE pairing_id=?`, id).Scan(&nodeCommit, &state, &expires)
	if err == sql.ErrNoRows {
		c.writeError(404, "TRN106", "unknown pairing_id")
		return
	}
	if err != nil {
		c.writeError(500, "SYS803", "pairing lookup failed")
		return
	}
	if state == "discarded" || state == "expired" || state == "approved" || state == "denied" {
		c.writeError(410, "AUT206", "pairing is no longer usable")
		return
	}
	if expires <= c.now.Unix() {
		_, _ = h.db.Exec(`UPDATE snp_pairings SET state='expired' WHERE pairing_id=?`, id)
		c.writeError(410, "AUT206", "pairing expired")
		return
	}
	var in struct {
		NodeKey   *snp.JWK `json:"node_key"`
		NodeNonce string   `json:"node_nonce"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil || in.NodeKey == nil || in.NodeNonce == "" {
		c.writeError(400, "TRN101", "node_key and node_nonce are required")
		return
	}
	pk, err := in.NodeKey.PublicKey()
	if err != nil {
		c.writeError(400, "TRN101", "node_key is not a valid P-256 JWK")
		return
	}
	// Verify the commitment: SHA-256(JCS({"node_key":..., "node_nonce":...})).
	commitInput, _ := snp.JCS(map[string]any{
		"node_key":   map[string]any{"crv": in.NodeKey.Crv, "kty": in.NodeKey.Kty, "x": in.NodeKey.X, "y": in.NodeKey.Y},
		"node_nonce": in.NodeNonce,
	})
	if snp.B64(sha256sum(commitInput)) != nodeCommit {
		_, _ = h.db.Exec(`UPDATE snp_pairings SET state='discarded' WHERE pairing_id=?`, id)
		c.writeError(410, "AUT206", "reveal does not match node_commit")
		return
	}
	parsed, msg := c.parseSig()
	if parsed == nil {
		c.writeError(401, "AUT201", msg)
		return
	}
	st, code, detail := c.manualVerify(pk, snp.Thumbprint(*in.NodeKey), parsed[0])
	if st != 0 {
		if code == "AUT204" {
			c.writeErrorClock(st, code, detail)
		} else {
			c.writeError(st, code, detail)
		}
		return
	}
	keyJSON, _ := json.Marshal(in.NodeKey)
	if state == "revealed" {
		var storedKey, storedNonce string
		_ = h.db.QueryRow(`SELECT node_key,node_nonce FROM snp_pairings WHERE pairing_id=?`, id).Scan(&storedKey, &storedNonce)
		if storedKey == string(keyJSON) && storedNonce == in.NodeNonce {
			c.empty(204) // idempotent replay
			return
		}
		_, _ = h.db.Exec(`UPDATE snp_pairings SET state='discarded' WHERE pairing_id=?`, id)
		c.writeError(410, "AUT206", "conflicting reveal discards the pairing")
		return
	}
	// A key already bound to any node (including revoked) must not be reused.
	var bound int
	_ = h.db.QueryRow(`SELECT count(*) FROM snp_nodes WHERE keyid=?`, snp.Thumbprint(*in.NodeKey)).Scan(&bound)
	if bound > 0 {
		c.writeError(409, "TRN107", "node_key is already bound to a node")
		return
	}
	if _, err := h.db.Exec(`UPDATE snp_pairings SET node_key=?, node_nonce=?, state='revealed' WHERE pairing_id=? AND state='committed'`,
		string(keyJSON), in.NodeNonce, id); err != nil {
		c.writeError(500, "SYS803", "reveal could not be stored")
		return
	}
	h.publishDomainEvent("pairing", id, "revealed")
	h.publishBadges()
	c.empty(204)
}

// ---- GET /node/v0/pair/{id}?wait=30 ----

func (h *Hub) snpPairStatus(c *snpCtx) {
	id := c.pathID()
	wait, ok := parseWaitParam(c.r)
	if !ok {
		c.writeError(400, "TRN101", "wait must be a non-negative integer")
		return
	}
	if int64(wait) > h.snpLimits().PollWaitSec {
		wait = int(h.snpLimits().PollWaitSec)
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	verified := false
	for {
		var state, nodeKey, nodeID string
		var expires int64
		err := h.db.QueryRow(`SELECT state,node_key,node_id,expires_at FROM snp_pairings WHERE pairing_id=?`, id).Scan(&state, &nodeKey, &nodeID, &expires)
		if err == sql.ErrNoRows {
			c.writeError(404, "TRN106", "unknown pairing_id")
			return
		}
		if err != nil {
			c.writeError(500, "SYS803", "pairing lookup failed")
			return
		}
		if state == "committed" {
			c.writeError(401, "AUT201", "pairing not revealed yet")
			return
		}
		if state == "discarded" || state == "expired" || (state == "revealed" && expires <= c.now.Unix()) {
			if state == "revealed" {
				_, _ = h.db.Exec(`UPDATE snp_pairings SET state='expired' WHERE pairing_id=?`, id)
			}
			c.writeError(410, "AUT206", "pairing expired or discarded")
			return
		}
		if !verified {
			var jwk snp.JWK
			if err := json.Unmarshal([]byte(nodeKey), &jwk); err != nil {
				c.writeError(500, "SYS803", "stored node_key invalid")
				return
			}
			pk, err := jwk.PublicKey()
			if err != nil {
				c.writeError(500, "SYS803", "stored node_key invalid")
				return
			}
			parsed, msg := c.parseSig()
			if parsed == nil {
				c.writeError(401, "AUT201", msg)
				return
			}
			st, code, detail := c.manualVerify(pk, snp.Thumbprint(jwk), parsed[0])
			if st != 0 {
				if code == "AUT204" {
					c.writeErrorClock(st, code, detail)
				} else {
					c.writeError(st, code, detail)
				}
				return
			}
			verified = true
		}
		switch state {
		case "approved":
			c.json(200, map[string]any{"status": "approved", "node_id": nodeID})
			return
		case "denied":
			c.json(200, map[string]any{"status": "denied"})
			return
		}
		// revealed → still pending; long-poll until the state changes or wait ends.
		changed := h.wait()
		select {
		case <-changed:
			continue
		case <-deadline.C:
			c.json(200, map[string]any{"status": "pending"})
			return
		case <-c.r.Context().Done():
			c.json(200, map[string]any{"status": "pending"})
			return
		}
	}
}

func parseWaitParam(r *http.Request) (int, bool) {
	vals, ok := r.URL.Query()["wait"]
	if !ok || len(vals) == 0 {
		return 0, true
	}
	n, err := strconv.Atoi(vals[0])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// ---- GET/PUT /node/v0/keys ----

func (h *Hub) snpKeysGet(c *snpCtx) {
	c.json(200, map[string]any{"server_key": h.snpServerKey.JWK, "next_server_key": nil})
}

func (h *Hub) snpKeysPut(c *snpCtx) {
	var in struct {
		NodeKey *snp.JWK `json:"node_key"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil || in.NodeKey == nil {
		c.writeError(400, "TRN101", "node_key is required")
		return
	}
	newPK, err := in.NodeKey.PublicKey()
	if err != nil {
		c.writeError(400, "TRN101", "node_key is not a valid P-256 JWK")
		return
	}
	newKeyID := snp.Thumbprint(*in.NodeKey)
	if newKeyID == c.node.KeyID {
		c.writeError(409, "TRN107", "new node_key must differ from the current key")
		return
	}
	var bound int
	_ = h.db.QueryRow(`SELECT count(*) FROM snp_nodes WHERE keyid=? AND node_id<>?`, newKeyID, c.node.ID).Scan(&bound)
	if bound > 0 {
		c.writeError(409, "TRN107", "node_key is already bound to another node")
		return
	}
	// sig2 (the new key) must also be valid; sig1 was verified by the pipeline.
	var sig2 *snp.ParsedSig
	for i := range c.parsed {
		if c.parsed[i].Label == "sig2" {
			sig2 = &c.parsed[i]
		}
	}
	if sig2 == nil {
		c.writeError(401, "AUT202", "PUT /keys requires dual signatures sig1 and sig2")
		return
	}
	st, code, detail := c.manualVerify(newPK, newKeyID, *sig2)
	if st != 0 {
		// manualVerify overwrote the request binding with sig2; restore sig1 binding.
		c.signKeyID, c.signKey, c.nonce, c.sigRaw = "", nil, "", nil
		// re-verify sig1 binding so the error response stays bound to sig1
		for i := range c.parsed {
			if c.parsed[i].Label == "sig1" {
				c.signKeyID, c.nonce, c.sigRaw = c.parsed[i].KeyID, c.parsed[i].Nonce, c.parsed[i].Raw
			}
		}
		if code == "AUT204" {
			c.writeErrorClock(st, code, detail)
		} else {
			c.writeError(st, code, detail)
		}
		return
	}
	// Restore sig1 as the response binding signature.
	for i := range c.parsed {
		if c.parsed[i].Label == "sig1" {
			c.signKeyID, c.nonce, c.sigRaw = c.parsed[i].KeyID, c.parsed[i].Nonce, c.parsed[i].Raw
		}
	}
	keyJSON, _ := json.Marshal(in.NodeKey)
	if _, err := h.db.Exec(`UPDATE snp_nodes SET node_key=?, keyid=? WHERE node_id=?`, string(keyJSON), newKeyID, c.node.ID); err != nil {
		c.writeError(500, "SYS803", "key rotation failed")
		return
	}
	h.audit(c.node.ID, "snp.key.rotate", c.node.ID, true, "")
	c.empty(204)
}

// ---- GET/PUT /node/v0/e2ee ----

func (h *Hub) snpE2EEGet(c *snpCtx) {
	nodeState := h.snpNodeE2EEState(c.node.ID)
	serverState := h.snpServerE2EEState()
	mode, code := NegotiateE2EE(nodeState, serverState)
	resp := map[string]any{"server": serverState, "mode": mode, "error": nil}
	if mode == "blocked" {
		obj := snp.ErrorObjectFromCode(code, "E2EE negotiation blocked")
		resp["error"] = obj
	}
	c.json(200, resp)
}

func (h *Hub) snpE2EEPut(c *snpCtx) {
	var in snpPeerE2EE
	if err := json.Unmarshal(c.plain, &in); err != nil {
		c.writeError(400, "TRN101", "invalid e2ee body")
		return
	}
	if !in.Supported && in.Policy != "off" {
		c.writeError(400, "TRN101", "policy must be off when supported is false")
		return
	}
	if in.Policy != "off" && in.Policy != "prefer" && in.Policy != "require" {
		c.writeError(400, "TRN101", "policy must be off, prefer or require")
		return
	}
	if in.Supported {
		if in.E2EEKey == nil {
			c.writeError(400, "TRN101", "e2ee_key is required when supported is true")
			return
		}
		if _, err := in.E2EEKey.PublicKey(); err != nil {
			c.writeError(400, "TRN101", "e2ee_key is not a valid P-256 JWK")
			return
		}
	} else {
		in.E2EEKey = nil
	}
	// Remember the previous e2ee_key for the 300 s decryption grace period.
	var prevRaw, prev string
	_ = h.db.QueryRow(`SELECT e2ee, e2ee_prev FROM snp_nodes WHERE node_id=?`, c.node.ID).Scan(&prevRaw, &prev)
	var oldState snpPeerE2EE
	_ = json.Unmarshal([]byte(prevRaw), &oldState)
	newKeyJSON, _ := json.Marshal(in.E2EEKey)
	prevKey := ""
	if in.E2EEKey != nil && oldState.E2EEKey != nil {
		if oldJSON, _ := json.Marshal(oldState.E2EEKey); string(oldJSON) != string(newKeyJSON) {
			prevKey = string(oldJSON)
		} else {
			prevKey = prev
		}
	}
	now := c.now.Unix()
	stored, _ := json.Marshal(in)
	if _, err := h.db.Exec(`UPDATE snp_nodes SET e2ee=?, e2ee_prev=?, e2ee_updated_at=? WHERE node_id=?`,
		string(stored), prevKey, now, c.node.ID); err != nil {
		c.writeError(500, "SYS803", "e2ee state could not be stored")
		return
	}
	serverState := h.snpServerE2EEState()
	mode, code := NegotiateE2EE(in, serverState)
	resp := map[string]any{"server": serverState, "mode": mode, "error": nil}
	if mode == "blocked" {
		resp["error"] = snp.ErrorObjectFromCode(code, "E2EE negotiation blocked")
	}
	c.json(200, resp)
}

// ---- POST /node/v0/ping ----

func (h *Hub) snpPing(c *snpCtx) {
	var in struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil || in.Nonce == "" || len(in.Nonce) > 128 {
		c.writeError(400, "TRN101", "nonce is required")
		return
	}
	c.json(200, map[string]any{"nonce": in.Nonce, "server_time": c.now.UTC().Format(time.RFC3339)})
}

// ---- admin: SNP pairings & nodes ----

func (h *Hub) snpPairingCode(p *snpPairing) string {
	if p.NodeKey == "" || p.NodeNonce == "" {
		return ""
	}
	var nk, sk snp.JWK
	if json.Unmarshal([]byte(p.NodeKey), &nk) != nil || json.Unmarshal([]byte(p.ServerKey), &sk) != nil {
		return ""
	}
	return snp.ConfirmationCode(p.ID, nk, sk, p.NodeNonce, p.ServerNonce)
}

func (h *Hub) adminSNPPairings(_ *http.Request, _ *session) (int, any, *apiError) {
	now := h.now().Unix()
	rows, err := h.db.Query(`SELECT pairing_id,name,platform,software,host,tags,node_key,node_nonce,server_key,server_nonce,state,attempts,expires_at,created_at,node_id
		FROM snp_pairings WHERE state IN('committed','revealed') ORDER BY created_at DESC`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var p snpPairing
		var tags string
		if rows.Scan(&p.ID, &p.Name, &p.Platform, &p.Software, &p.Host, &tags, &p.NodeKey, &p.NodeNonce, &p.ServerKey, &p.ServerNonce, &p.Status, &p.Attempts, &p.ExpiresAt, &p.CreatedAt, &p.NodeID) != nil {
			continue
		}
		state := "pending"
		if p.Status == "committed" {
			state = "awaiting_reveal"
		}
		code := h.snpPairingCode(&p)
		item := map[string]any{
			"pairing_id": p.ID, "name": p.Name, "platform": p.Platform, "software": p.Software,
			"host": p.Host, "state": state, "attempts": p.Attempts, "expires_at": p.ExpiresAt,
			"expires_in": p.ExpiresAt - now, "confirmation_code": snp.FormatConfirmationCode(code),
		}
		if tags != "" {
			var t []string
			if json.Unmarshal([]byte(tags), &t) == nil {
				item["tags"] = t
			}
		}
		items = append(items, item)
	}
	return 200, map[string]any{"items": items}, nil
}

// ApproveSNPPairing approves (pairing_id, code) after human verification.
func (h *Hub) ApproveSNPPairing(pairingID, rawCode, actorID string) (string, *apiError) {
	var p snpPairing
	var tags string
	err := h.db.QueryRow(`SELECT pairing_id,name,platform,software,host,tags,node_key,node_nonce,server_key,server_nonce,state,attempts,expires_at,created_at
		FROM snp_pairings WHERE pairing_id=?`, pairingID).
		Scan(&p.ID, &p.Name, &p.Platform, &p.Software, &p.Host, &tags, &p.NodeKey, &p.NodeNonce, &p.ServerKey, &p.ServerNonce, &p.Status, &p.Attempts, &p.ExpiresAt, &p.CreatedAt)
	if err == sql.ErrNoRows {
		return "", fail(404, "not_found", "ペアリングが見つかりません")
	}
	if err != nil {
		return "", errInternal
	}
	now := h.now().Unix()
	if p.Status == "discarded" || p.Status == "expired" || p.ExpiresAt <= now {
		if p.Status == "revealed" || p.Status == "committed" {
			_, _ = h.db.Exec(`UPDATE snp_pairings SET state='expired' WHERE pairing_id=?`, pairingID)
		}
		return "", fail(410, "pairing_expired", "このペアリングは期限切れまたは破棄済みです")
	}
	if p.Status != "revealed" {
		return "", fail(409, "pairing_not_revealed", "端末の鍵公開より前は承認できません")
	}
	code := h.snpPairingCode(&p)
	got := snp.NormalizeConfirmationCode(rawCode)
	if subtle.ConstantTimeCompare([]byte(got), []byte(code)) != 1 {
		attempts := p.Attempts + 1
		if attempts >= 3 {
			_, _ = h.db.Exec(`UPDATE snp_pairings SET state='discarded', attempts=? WHERE pairing_id=?`, attempts, pairingID)
			h.publishDomainEvent("pairing", pairingID, "discarded")
			return "", fail(410, "pairing_discarded", "確認コードを3回間違えたため破棄しました")
		}
		_, _ = h.db.Exec(`UPDATE snp_pairings SET attempts=? WHERE pairing_id=?`, attempts, pairingID)
		return "", fail(400, "pairing_code_mismatch", "確認コードが一致しません (残り "+strconv.Itoa(3-attempts)+" 回)")
	}
	var nodeKey snp.JWK
	if err := json.Unmarshal([]byte(p.NodeKey), &nodeKey); err != nil {
		return "", errInternal
	}
	keyid := snp.Thumbprint(nodeKey)
	// Ensure an owner principal exists (same rule as legacy client pairing).
	var ownerID string
	if err := h.db.QueryRow(`SELECT id FROM principals WHERE kind='admin' ORDER BY created_at, rowid LIMIT 1`).Scan(&ownerID); err != nil {
		return "", fail(409, "owner_missing", "持ち主 (owner) がまだ居ません")
	}
	nodeID := "n_" + randString(12)
	name := p.Name
	for i := 0; i < 20; i++ {
		var taken int
		_ = h.db.QueryRow(`SELECT count(*) FROM principals WHERE name=?`, name).Scan(&taken)
		if taken == 0 {
			break
		}
		name = p.Name + "-" + strconv.Itoa(i+2)
	}
	if _, err := h.db.Exec(`INSERT INTO principals(id,name,kind,created_at) VALUES(?,?,?,?)`, nodeID, name, "device", now); err != nil {
		return "", fail(409, "conflict", "同じ名前の端末が既にあります")
	}
	versionsJSON, _ := json.Marshal([]string{snp.ProtocolVersion})
	_ = versionsJSON
	if _, err := h.db.Exec(`INSERT INTO snp_nodes(node_id,name,platform,software,host,tags,node_key,keyid,status,created_at) VALUES(?,?,?,?,?,?,?,?,'active',?)`,
		nodeID, name, p.Platform, p.Software, p.Host, tags, p.NodeKey, keyid, now); err != nil {
		_, _ = h.db.Exec(`DELETE FROM principals WHERE id=?`, nodeID)
		return "", fail(409, "conflict", "鍵が既に別の端末に紐づいています")
	}
	if _, err := h.db.Exec(`UPDATE snp_pairings SET state='approved', node_id=?, decided_at=? WHERE pairing_id=?`, nodeID, now, pairingID); err != nil {
		return "", errInternal
	}
	approver := actorID
	if approver == "" {
		approver = ownerID
	}
	h.audit(approver, "snp.pairing.approve", nodeID, true, p.Platform)
	h.publishDomainEvent("pairing", pairingID, "approved")
	h.publishDomainEvent("principal", nodeID, "created")
	h.publishBadges()
	h.signal()
	return nodeID, nil
}

func (h *Hub) adminSNPApprove(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Code string `json:"code"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if _, e := h.ApproveSNPPairing(r.PathValue("id"), in.Code, s.ID); e != nil {
		return 0, nil, e
	}
	return 204, nil, nil
}

func (h *Hub) adminSNPDeny(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	res, err := h.db.Exec(`UPDATE snp_pairings SET state='denied', decided_at=? WHERE pairing_id=? AND state IN('committed','revealed')`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(404, "not_found", "未決のペアリングが見つかりません")
	}
	h.audit(s.ID, "snp.pairing.deny", id, true, "")
	h.publishDomainEvent("pairing", id, "denied")
	h.signal()
	return 204, nil, nil
}

func (h *Hub) adminSNPNodes(_ *http.Request, _ *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT node_id,name,platform,software,host,keyid,status,created_at,revoked_at,last_seen_at,stopped,elevated,features,manifest_hash FROM snp_nodes ORDER BY created_at DESC`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, platform, software, host, keyid, status, features, mhash string
		var created, revoked, seen int64
		var stopped, elevated bool
		if rows.Scan(&id, &name, &platform, &software, &host, &keyid, &status, &created, &revoked, &seen, &stopped, &elevated, &features, &mhash) != nil {
			continue
		}
		feat := map[string]bool{}
		_ = json.Unmarshal([]byte(features), &feat)
		items = append(items, map[string]any{
			"node_id": id, "name": name, "platform": platform, "software": software, "host": host,
			"keyid": keyid, "status": status, "created_at": created, "revoked_at": revoked,
			"last_seen_at": seen, "stopped": stopped, "elevated": elevated, "features": feat,
			"manifest_hash": mhash,
		})
	}
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminSNPRevoke(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	n, err := h.snpLoadNode(id)
	if err != nil {
		return 0, nil, errNotFound
	}
	now := h.now().Unix()
	if _, err := h.db.Exec(`UPDATE snp_nodes SET status='revoked', revoked_at=? WHERE node_id=?`, now, id); err != nil {
		return 0, nil, errInternal
	}
	_, _ = h.db.Exec(`UPDATE principals SET disabled=1 WHERE id=?`, id)
	// Cancel queued SNP jobs for the revoked node.
	_, _ = h.db.Exec(`UPDATE snp_jobs SET state='cancelled', updated_at=? WHERE node_id=? AND state IN('queued','leased','running')`, now, id)
	_, _ = h.db.Exec(`UPDATE jobs SET state='cancelled', updated_at=? WHERE device_id=? AND state IN('queued','awaiting_approval','running')`, now, id)
	h.audit(s.ID, "snp.node.revoke", id, true, n.Name)
	h.publishDomainEvent("principal", id, "revoked")
	h.signal()
	return 204, nil, nil
}

func (h *Hub) adminSNPManifest(r *http.Request, _ *session) (int, any, *apiError) {
	id := r.PathValue("id")
	n, err := h.snpLoadNode(id)
	if err != nil {
		return 0, nil, errNotFound
	}
	ops, _ := h.snpManifestStatus(id)
	docs, _ := h.snpDocStatus(id)
	var mhash string
	_ = h.db.QueryRow(`SELECT manifest_hash FROM snp_nodes WHERE node_id=?`, id).Scan(&mhash)
	return 200, map[string]any{"node_id": id, "name": n.Name, "manifest_hash": mhash, "operations": ops, "docs": docs}, nil
}

func (h *Hub) adminSNPManifestOp(r *http.Request, s *session) (int, any, *apiError) {
	id, op := r.PathValue("id"), r.PathValue("op")
	var in struct {
		Status string `json:"status"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Status != "approved" && in.Status != "rejected" && in.Status != "denied" && in.Status != "pending" {
		return 0, nil, errBad
	}
	res, err := h.db.Exec(`UPDATE snp_manifest_ops SET status=? WHERE node_id=? AND name=?`, in.Status, id, op)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	h.snpSyncDeviceProfile(id)
	h.audit(s.ID, "snp.manifest.operation", id+"/"+op, true, in.Status)
	return 204, nil, nil
}

func (h *Hub) adminSNPManifestDoc(r *http.Request, s *session) (int, any, *apiError) {
	id, doc := r.PathValue("id"), r.PathValue("doc")
	var in struct {
		Status string `json:"status"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Status != "approved" && in.Status != "rejected" && in.Status != "pending" {
		return 0, nil, errBad
	}
	res, err := h.db.Exec(`UPDATE snp_manifest_docs SET status=? WHERE node_id=? AND doc_id=?`, in.Status, id, doc)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "snp.manifest.doc", id+"/"+doc, true, in.Status)
	return 204, nil, nil
}
