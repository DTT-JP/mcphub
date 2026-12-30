// Suzume Node Protocol v0.2 (wire 0.2, /node/v0) の Hub 側実装。
// 旧 /agent/v1 (Bearer 端末トークン + JSON ジョブ) はこのブランチで廃止し、
// すべての Node ⇄ Server 通信を /node/v0 の署名付きリクエストで行う。
package hub

import (
	"crypto/ecdsa"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"time"

	"mcphub/internal/snp"
)

// snpTestHooks はテスト用の差し替え (通常は nil)。
type snpTestHooks struct {
	// BundleFetch overrides the HTTP fetch used if the Hub ever verifies bundles.
	Now func() time.Time
}

// snpNode is one approved Node (keypair identity = node_id = device principal).
type snpNode struct {
	ID         string
	Name       string
	Platform   string
	Software   string
	KeyJSON    string
	KeyID      string
	Status     string
	CreatedAt  int64
	RevokedAt  int64
	LastSeenAt int64
	Stopped    bool
	Elevated   bool
	Features   map[string]bool
	Limits     *snp.NodeLimits
	Targets    []snp.ManifestTarget
	Manifest   string // raw manifest JSON as sent
	ManifestAt int64
}

func (n *snpNode) key() (snp.JWK, *ecdsa.PublicKey, error) {
	var jwk snp.JWK
	if err := json.Unmarshal([]byte(n.KeyJSON), &jwk); err != nil {
		return jwk, nil, err
	}
	pk, err := jwk.PublicKey()
	return jwk, pk, err
}

// snpPairing is one pairing state machine record.
type snpPairing struct {
	ID          string
	Name        string
	Platform    string
	Software    string
	Versions    []string
	Host        string
	Tags        []string
	NodeCommit  string
	NodeKey     string
	NodeNonce   string
	ServerKey   string
	ServerNonce string
	Status      string // committed | revealed | pending(approved) | approved | denied | expired | discarded
	Attempts    int
	ExpiresAt   int64
	CreatedAt   int64
	NodeID      string
}

func (h *Hub) snpNow() time.Time {
	if h.snpTests.Now != nil {
		return h.snpTests.Now()
	}
	return h.now()
}

const snpSchema = `
CREATE TABLE IF NOT EXISTS snp_pairings(
  pairing_id TEXT PRIMARY KEY, name TEXT NOT NULL, platform TEXT NOT NULL DEFAULT '', software TEXT NOT NULL DEFAULT '',
  protocol_versions TEXT NOT NULL DEFAULT '[]', host TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '[]',
  node_commit TEXT NOT NULL DEFAULT '', node_key TEXT NOT NULL DEFAULT '', node_nonce TEXT NOT NULL DEFAULT '',
  server_key TEXT NOT NULL, server_nonce TEXT NOT NULL, state TEXT NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL, node_id TEXT NOT NULL DEFAULT '', decided_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS snp_nodes(
  node_id TEXT PRIMARY KEY, name TEXT NOT NULL, platform TEXT NOT NULL DEFAULT '', software TEXT NOT NULL DEFAULT '',
  host TEXT NOT NULL DEFAULT '', tags TEXT NOT NULL DEFAULT '[]', node_key TEXT NOT NULL, keyid TEXT NOT NULL UNIQUE,
  status TEXT NOT NULL DEFAULT 'active', created_at INTEGER NOT NULL, revoked_at INTEGER NOT NULL DEFAULT 0,
  last_seen_at INTEGER NOT NULL DEFAULT 0, stopped INTEGER NOT NULL DEFAULT 0, elevated INTEGER NOT NULL DEFAULT 0,
  features TEXT NOT NULL DEFAULT '{}', limits TEXT NOT NULL DEFAULT '{}', targets TEXT NOT NULL DEFAULT '[]',
  manifest TEXT NOT NULL DEFAULT '', manifest_hash TEXT NOT NULL DEFAULT '', manifest_at INTEGER NOT NULL DEFAULT 0,
  e2ee TEXT NOT NULL DEFAULT '{}', e2ee_prev TEXT NOT NULL DEFAULT '', e2ee_updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS snp_manifest_ops(
  node_id TEXT NOT NULL, name TEXT NOT NULL, hash TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending',
  operation TEXT NOT NULL DEFAULT '', PRIMARY KEY(node_id, name)
);
CREATE TABLE IF NOT EXISTS snp_manifest_docs(
  node_id TEXT NOT NULL, doc_id TEXT NOT NULL, hash TEXT NOT NULL, title TEXT NOT NULL DEFAULT '',
  format TEXT NOT NULL DEFAULT '', content TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending',
  updated_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(node_id, doc_id)
);
CREATE TABLE IF NOT EXISTS snp_jobs(
  id TEXT PRIMARY KEY, node_id TEXT NOT NULL, target_id TEXT, operation TEXT NOT NULL, operation_hash TEXT NOT NULL DEFAULT '',
  args TEXT NOT NULL DEFAULT '{}', actor TEXT NOT NULL DEFAULT '', timeout_sec INTEGER NOT NULL DEFAULT 60,
  ack_within_sec INTEGER NOT NULL DEFAULT 30, state TEXT NOT NULL DEFAULT 'queued',
  delivered_at INTEGER NOT NULL DEFAULT 0, ack_deadline INTEGER NOT NULL DEFAULT 0, acked_at INTEGER NOT NULL DEFAULT 0,
  last_seq INTEGER NOT NULL DEFAULT 0, cancel INTEGER NOT NULL DEFAULT 0, server_truncated INTEGER NOT NULL DEFAULT 0,
  result_state TEXT NOT NULL DEFAULT '', result_json TEXT NOT NULL DEFAULT '', error_json TEXT NOT NULL DEFAULT '',
  output_json TEXT NOT NULL DEFAULT '', replay_sha TEXT NOT NULL DEFAULT '', lease_at INTEGER NOT NULL DEFAULT 0,
  content_dir TEXT NOT NULL DEFAULT '', upload_offset INTEGER NOT NULL DEFAULT 0, upload_total INTEGER NOT NULL DEFAULT -1,
  upload_sha TEXT NOT NULL DEFAULT '', download_sha TEXT NOT NULL DEFAULT '', download_total INTEGER NOT NULL DEFAULT 0,
  download_offset INTEGER NOT NULL DEFAULT 0, live_last_seq INTEGER NOT NULL DEFAULT 0, live_last_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS snp_jobs_node ON snp_jobs(node_id,state);
CREATE TABLE IF NOT EXISTS snp_job_events(
  job_id TEXT NOT NULL, seq INTEGER NOT NULL, type TEXT NOT NULL, stream TEXT NOT NULL DEFAULT '',
  payload TEXT NOT NULL, PRIMARY KEY(job_id, seq)
);
CREATE TABLE IF NOT EXISTS snp_requests(
  request_id TEXT PRIMARY KEY, node_id TEXT NOT NULL, request_key TEXT NOT NULL, type TEXT NOT NULL,
  job_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '', payload TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending', response_json TEXT NOT NULL DEFAULT '', expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL, UNIQUE(node_id, request_key)
);
CREATE TABLE IF NOT EXISTS snp_node_events(
  node_id TEXT NOT NULL, event_id TEXT NOT NULL, payload TEXT NOT NULL, created_at INTEGER NOT NULL,
  PRIMARY KEY(node_id, event_id)
);
`

func (h *Hub) snpInit() error {
	if _, err := h.db.Exec(snpSchema); err != nil {
		return err
	}
	// One-shot backfill: standard std.* manifest operations that are still
	// 'pending' on owner-approved (active) nodes are auto-approved so jobs
	// queued on existing nodes (e.g. NotePC-i5) start executing as soon as the
	// Hub runs this version. Explicit admin denies (denied/rejected) and
	// non-std (dev.*, x.*) operations are never touched.
	if _, err := h.db.Exec(`UPDATE snp_manifest_ops SET status='approved'
		WHERE status='pending' AND name LIKE 'std.%'
		  AND node_id IN (SELECT node_id FROM snp_nodes WHERE status='active')`); err != nil {
		return err
	}
	h.snpReplay = snp.NewReplayCache(180 * time.Second)
	if err := h.snpLoadServerKeys(); err != nil {
		return err
	}
	return nil
}

// snpLoadServerKeys loads (or creates) the Hub's persistent P-256 server_key
// and e2ee_key. They are stored in hub_meta as PKCS#8 base64url strings.
func (h *Hub) snpLoadServerKeys() error {
	load := func(metaKey string) (*snp.Key, error) {
		var val string
		err := h.db.QueryRow(`SELECT value FROM hub_meta WHERE key=?`, metaKey).Scan(&val)
		if err == nil && val != "" {
			der, derr := base64.RawURLEncoding.DecodeString(val)
			if derr == nil {
				if sk, perr := x509.ParsePKCS8PrivateKey(der); perr == nil {
					if ec, ok := sk.(*ecdsa.PrivateKey); ok {
						return snp.KeyFromPrivate(ec), nil
					}
				}
			}
		}
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		k, gerr := snp.NewKey()
		if gerr != nil {
			return nil, gerr
		}
		der, merr := x509.MarshalPKCS8PrivateKey(k.Private)
		if merr != nil {
			return nil, merr
		}
		if _, werr := h.db.Exec(`INSERT INTO hub_meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			metaKey, base64.RawURLEncoding.EncodeToString(der)); werr != nil {
			return nil, werr
		}
		return k, nil
	}
	sk, err := load("snp_server_key")
	if err != nil {
		return err
	}
	ek, err := load("snp_e2ee_key")
	if err != nil {
		return err
	}
	h.snpServerKey = sk
	h.snpE2EEKey = ek
	return nil
}

// snpLoadNode looks up an active (or revoked) node by node_id.
func (h *Hub) snpLoadNode(id string) (*snpNode, error) {
	row := h.db.QueryRow(`SELECT node_id,name,platform,software,node_key,keyid,status,created_at,revoked_at,last_seen_at,
		stopped,elevated,features,limits,targets,manifest FROM snp_nodes WHERE node_id=?`, id)
	var n snpNode
	var features, limits, targets string
	if err := row.Scan(&n.ID, &n.Name, &n.Platform, &n.Software, &n.KeyJSON, &n.KeyID, &n.Status, &n.CreatedAt,
		&n.RevokedAt, &n.LastSeenAt, &n.Stopped, &n.Elevated, &features, &limits, &targets, &n.Manifest); err != nil {
		return nil, err
	}
	n.Features = map[string]bool{}
	_ = json.Unmarshal([]byte(features), &n.Features)
	if limits != "" && limits != "{}" {
		var l snp.NodeLimits
		if json.Unmarshal([]byte(limits), &l) == nil {
			n.Limits = &l
		}
	}
	_ = json.Unmarshal([]byte(targets), &n.Targets)
	return &n, nil
}

// snpLoadNodeByKeyID looks up a node by its signing key thumbprint in one
// query (the Node request path resolves the signer on every request, so live
// streaming at 60 fps would otherwise pay two SELECTs per frame).
func (h *Hub) snpLoadNodeByKeyID(keyid string) (*snpNode, error) {
	row := h.db.QueryRow(`SELECT node_id,name,platform,software,node_key,keyid,status,created_at,revoked_at,last_seen_at,
		stopped,elevated,features,limits,targets,manifest FROM snp_nodes WHERE keyid=?`, keyid)
	var n snpNode
	var features, limits, targets string
	if err := row.Scan(&n.ID, &n.Name, &n.Platform, &n.Software, &n.KeyJSON, &n.KeyID, &n.Status, &n.CreatedAt,
		&n.RevokedAt, &n.LastSeenAt, &n.Stopped, &n.Elevated, &features, &limits, &targets, &n.Manifest); err != nil {
		return nil, err
	}
	n.Features = map[string]bool{}
	_ = json.Unmarshal([]byte(features), &n.Features)
	if limits != "" && limits != "{}" {
		var l snp.NodeLimits
		if json.Unmarshal([]byte(limits), &l) == nil {
			n.Limits = &l
		}
	}
	_ = json.Unmarshal([]byte(targets), &n.Targets)
	return &n, nil
}

// snpBaseURL builds the advertised base_url (…/node/v0) for discovery.
func (h *Hub) snpBaseURL(host string) string {
	authority := strings.ToLower(host)
	scheme := "https"
	if snp.IsLoopbackHost(stripPort(authority)) {
		scheme = "http"
	}
	if h.PublicURL != "" {
		if u, err := url.Parse(h.PublicURL); err == nil && u.Host != "" {
			return strings.TrimRight(u.Scheme+"://"+u.Host, "/") + snp.BasePath
		}
	}
	return scheme + "://" + authority + snp.BasePath
}

func stripPort(authority string) string {
	if strings.HasPrefix(authority, "[") {
		if i := strings.Index(authority, "]"); i > 0 {
			return authority[:i+1]
		}
		return authority
	}
	if i := strings.LastIndex(authority, ":"); i > 0 {
		return authority[:i]
	}
	return authority
}

// snpLiveRateLimitPerSec is the live frame rate advertised to Nodes
// (discovery limits.live_rate_limit_per_sec / heartbeat settings) and
// enforced on POST /node/v0/jobs/{id}/live. It follows the
// live_screenshot_rate_per_sec setting (default 70, max 120) so the 60 fps
// ceiling is always covered with headroom by default.
func (h *Hub) snpLiveRateLimitPerSec() int64 {
	v := h.setting("live_screenshot_rate_per_sec")
	if v < liveMinFPS {
		v = liveMinFPS
	}
	if v > 120 {
		v = 120
	}
	return v
}

// snpLimits are the limits advertised by this Hub.
func (h *Hub) snpLimits() snp.Limits {
	return snp.Limits{
		JSONMaxBytes:             1 << 20,
		ContentMaxBytes:          1 << 30,
		ChunkMaxBytes:            h.setting("transfer_max_bytes"),
		FrameMaxBytes:            h.setting("screenshot_max_bytes"),
		PreSignatureBodyMaxBytes: 4096,
		PendingPairingMax:        h.setting("pairing_pending_max"),
		HeartbeatSec:             15,
		PollWaitSec:              30,
		OfflineStopSec:           h.setting("agent_offline_stop_sec"),
		LiveRateLimitPerSec:      h.snpLiveRateLimitPerSec(),
	}
}

// snpClampChunk caps chunk size by the discovery default of 8 MiB.
func (h *Hub) snpChunkMax() int64 {
	c := h.setting("transfer_max_bytes")
	if c > 8<<20 || c <= 0 {
		c = 8 << 20
	}
	return c
}

func (h *Hub) snpE2EEPolicy() string {
	// v0.3.0-Suzume.0: the Hub supports E2EE (prefer); administrators may
	// require or disable it via the snp_e2ee_policy setting (0=prefer,1=require,2=off).
	switch h.setting("snp_e2ee_policy") {
	case 1:
		return "require"
	case 2:
		return "off"
	}
	return "prefer"
}
