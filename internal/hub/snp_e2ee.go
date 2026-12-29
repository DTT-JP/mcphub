package hub

import (
	"database/sql"
	"encoding/json"
	"strings"

	"mcphub/internal/snp"
)

// snpPeerE2EE is the persisted {supported, policy, e2ee_key} of a node.
type snpPeerE2EE struct {
	Supported bool     `json:"supported"`
	Policy    string   `json:"policy"`
	E2EEKey   *snp.JWK `json:"e2ee_key,omitempty"`
}

// NegotiateE2EE implements the symmetric 4×4 negotiation matrix of SPEC §5.
// It returns mode ("e2ee" | "plaintext" | "blocked") and, when blocked, the
// code (CRP301 / CRP302) describing why.
func NegotiateE2EE(node snpPeerE2EE, server snpPeerE2EE) (mode, code string) {
	if node.Policy == "require" || server.Policy == "require" {
		other := server
		req := node.Policy == "require"
		if !req {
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

func (h *Hub) snpServerE2EEState() snpPeerE2EE {
	j := h.snpE2EEKey.JWK
	return snpPeerE2EE{Supported: true, Policy: h.snpE2EEPolicy(), E2EEKey: &j}
}

// snpNodeE2EEState loads the node's latest e2ee state.
func (h *Hub) snpNodeE2EEState(nodeID string) snpPeerE2EE {
	var raw string
	if err := h.db.QueryRow(`SELECT e2ee FROM snp_nodes WHERE node_id=?`, nodeID).Scan(&raw); err != nil || raw == "" || raw == "{}" {
		return snpPeerE2EE{Supported: false, Policy: "off"}
	}
	var st snpPeerE2EE
	if json.Unmarshal([]byte(raw), &st) != nil {
		return snpPeerE2EE{Supported: false, Policy: "off"}
	}
	if !st.Supported {
		st.Policy = "off"
	}
	return st
}

// snpNegotiatedMode returns the current negotiated mode for a node.
func (h *Hub) snpNegotiatedMode(nodeID string) (string, string) {
	return NegotiateE2EE(h.snpNodeE2EEState(nodeID), h.snpServerE2EEState())
}

// snpE2EEPlaintextViolation checks whether a plaintext request on a production
// endpoint must be refused given the negotiated mode.
func (h *Hub) snpE2EEPlaintextViolation(node *snpNode) (int, string, string) {
	mode, code := h.snpNegotiatedMode(node.ID)
	switch mode {
	case "blocked":
		if code == "CRP302" {
			return 501, "CRP302", "E2EE negotiation is blocked: one side requires E2EE and the peer does not support it"
		}
		return 403, "CRP301", "E2EE negotiation is blocked: one side requires E2EE and the peer has policy off"
	case "e2ee":
		return 403, "CRP301", "plaintext refused: E2EE is negotiated for this node"
	}
	return 0, "", ""
}

// nodeCurrentE2EE returns the node's current e2ee_key JWK (for responses).
func (c *snpCtx) nodeCurrentE2EE() (snp.JWK, snp.JWK, error) {
	var raw, prev string
	var updated int64
	if err := c.h.db.QueryRow(`SELECT e2ee, e2ee_prev, e2ee_updated_at FROM snp_nodes WHERE node_id=?`, c.node.ID).Scan(&raw, &prev, &updated); err != nil {
		return snp.JWK{}, snp.JWK{}, err
	}
	var st snpPeerE2EE
	if err := json.Unmarshal([]byte(raw), &st); err != nil || st.E2EEKey == nil {
		return snp.JWK{}, snp.JWK{}, sql.ErrNoRows
	}
	var pj snp.JWK
	if prev != "" {
		_ = json.Unmarshal([]byte(prev), &pj)
	}
	return *st.E2EEKey, pj, nil
}

// decryptRequest decrypts an application/suzume-node-e2ee request body.
func (c *snpCtx) decryptRequest(body []byte) ([]byte, *snpFail) {
	kid, innerType := parseNodeE2EEHeader(c.header("Node-E2EE"))
	if kid == "" {
		return nil, &snpFail{400, "TRN104", "Node-E2EE header with kid is required"}
	}
	cur, prev, err := c.nodeCurrentE2EE()
	if err != nil {
		return nil, &snpFail{409, "CRP304", "node has no e2ee_key published"}
	}
	var keyJWK *snp.JWK
	if snp.Thumbprint(cur) == kid {
		keyJWK = &cur
	} else if prev.Kty != "" && snp.Thumbprint(prev) == kid {
		// Previous key is usable only within the 300 s rotation grace period.
		var updated int64
		_ = c.h.db.QueryRow(`SELECT e2ee_updated_at FROM snp_nodes WHERE node_id=?`, c.node.ID).Scan(&updated)
		if c.now.Unix()-updated > 300 {
			return nil, &snpFail{409, "CRP304", "stale e2ee kid outside the 300s grace period"}
		}
		keyJWK = &prev
	} else {
		return nil, &snpFail{409, "CRP304", "unknown e2ee kid"}
	}
	pk, perr := keyJWK.PublicKey()
	if perr != nil {
		return nil, &snpFail{400, "CRP303", "e2ee key invalid"}
	}
	_ = innerType
	pkID := snp.Thumbprint(*keyJWK)
	aad := snp.E2EEAADRequest(c.r.Method, strings.ToLower(c.r.Host), c.r.URL.RequestURI(),
		c.signKeyID, c.nonce, strings.TrimSpace(c.header("Node-E2EE")),
		strings.TrimSpace(c.header("Node-Range")), strings.TrimSpace(c.header("Content-Range")))
	pt, oerr := snp.HPKEOpen(c.h.snpE2EEKey.Private, body, aad)
	if oerr != nil {
		// Try the previous key only to distinguish a wrong kid from a bad body.
		if pkID != snp.Thumbprint(cur) {
			return nil, &snpFail{400, "CRP303", "e2ee decrypt failed"}
		}
		return nil, &snpFail{400, "CRP303", "e2ee decrypt failed"}
	}
	_ = pk
	return pt, nil
}

// parseNodeE2EEHeader parses `kid="...", type="..."` (RFC 9651 dictionary-ish).
func parseNodeE2EEHeader(v string) (kid, typ string) {
	for _, part := range strings.Split(v, ",") {
		part = strings.TrimSpace(part)
		k, val, ok := strings.Cut(part, "=")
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
