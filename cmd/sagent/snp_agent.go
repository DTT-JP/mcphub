// Suzume Node Protocol v0.2 runtime for sagent: pairing (TOFU server_key +
// confirmation code), E2EE negotiation, manifest publishing, heartbeat, and the
// job loop (ack → execute → events → result, /content and /live).
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"mcphub/internal/snp"
)

const snpSoftware = "sagent/" + agentVersion

// snpState is persisted next to config.json (secret file, DPAPI on Windows).
type snpState struct {
	BaseURL   string   `json:"base_url"`
	Name      string   `json:"name"`
	NodeID    string   `json:"node_id"`
	NodeKey   string   `json:"node_key"`   // PKCS#8 base64url
	E2EEKey   string   `json:"e2ee_key"`   // PKCS#8 base64url
	ServerKey *snp.JWK `json:"server_key"` // pinned after approval
}

func snpStatePath(dir string) string { return filepath.Join(dir, "snp_state.json") }

func loadSNPState(dir string) (*snpState, error) {
	b, err := os.ReadFile(snpStatePath(dir))
	if err != nil {
		return nil, err
	}
	var st snpState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, errors.New("snp_state.json が壊れています")
	}
	if st.NodeKey == "" || st.NodeID == "" || st.ServerKey == nil {
		return nil, errors.New("snp_state.json が不完全です")
	}
	return &st, nil
}

func saveSNPState(dir string, st *snpState) error {
	b, _ := json.MarshalIndent(st, "", "  ")
	return writeSecretFile(snpStatePath(dir), b)
}

func keyToPKCS8(k *snp.Key) string {
	der, _ := x509.MarshalPKCS8PrivateKey(k.Private)
	return base64.RawURLEncoding.EncodeToString(der)
}

func keyFromPKCS8(enc string) (*snp.Key, error) {
	der, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, err
	}
	sk, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, err
	}
	ec, ok := sk.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("PKCS8 key is not ECDSA")
	}
	return snp.KeyFromPrivate(ec), nil
}

// snpSession ties the SNP client to the running Agent.
type snpSession struct {
	c          *snpClient
	state      *snpState
	desktop    snpDesktop
	overlay    *actorOverlay
	manifest   []byte
	opHashes   map[string]string
	manifestAt time.Time
	heartbeat  int64
	pollWait   int64
	offlineSec int64
	liveRate   int // Hub が広告したライブ配信上限 (limits.live_rate_limit_per_sec, 0 = 不明)
	lastHB     time.Time
	mu         sync.Mutex
	log        *log.Logger
	// Injection points for tests.
	bundleFetch snp.FetchFunc
}

func newSNPSession(a *Agent, st *snpState, lg *log.Logger, dir string) (*snpSession, error) {
	nodeKey, err := keyFromPKCS8(st.NodeKey)
	if err != nil {
		return nil, err
	}
	c := newSNPClient(st.BaseURL, nodeKey)
	if err := c.pinServer(*st.ServerKey); err != nil {
		return nil, err
	}
	ek, err := keyFromPKCS8(st.E2EEKey)
	if err != nil {
		ek, err = snp.NewKey()
		if err != nil {
			return nil, err
		}
		st.E2EEKey = keyToPKCS8(ek)
		// Persist the regenerated key so the Hub and the node do not drift
		// apart across restarts.
		if dir != "" {
			if serr := saveSNPState(dir, st); serr != nil {
				return nil, fmt.Errorf("再生成した E2EE 鍵を保存できません: %w", serr)
			}
		}
	}
	c.e2eeKey = ek
	if lg == nil {
		lg = log.New(os.Stderr, "", log.LstdFlags)
	}
	s := &snpSession{c: c, state: st, desktop: newSNPDesktop(a), opHashes: map[string]string{}, log: lg,
		heartbeat: 15, pollWait: 30, offlineSec: 45}
	s.overlay = globalOverlay
	return s, nil
}

// setLiveRateLimit stores the Hub-advertised live frame rate cap
// (discovery limits.live_rate_limit_per_sec / heartbeat settings).
func (s *snpSession) setLiveRateLimit(n int64) {
	if n <= 0 || n > 1000 {
		return
	}
	s.mu.Lock()
	s.liveRate = int(n)
	s.mu.Unlock()
}

// liveRateLimit returns the Hub-advertised live frame rate cap (0 = unknown).
func (s *snpSession) liveRateLimit() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveRate
}

// snpDiscoveryLiveRate fetches the Hub's unsigned discovery document and
// returns limits.live_rate_limit_per_sec (0 when unavailable). This is only a
// pacing hint: the same value is also delivered in the signed heartbeat
// settings. Failures are ignored (the Hub still rate-limits the hard way).
func snpDiscoveryLiveRate(ctx context.Context, base string) int {
	hc := snp.NewFetchClient(10 * time.Second)
	req, err := newGetRequest(ctx, strings.TrimRight(base, "/")+"/.well-known/suzume-node")
	if err != nil {
		return 0
	}
	res, err := hc.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0
	}
	var d struct {
		Limits struct {
			LiveRateLimitPerSec int64 `json:"live_rate_limit_per_sec"`
		} `json:"limits"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&d) != nil {
		return 0
	}
	if d.Limits.LiveRateLimitPerSec <= 0 || d.Limits.LiveRateLimitPerSec > 1000 {
		return 0
	}
	return int(d.Limits.LiveRateLimitPerSec)
}

// ---- discovery & signed bundle verification (fail closed) ----

func snpDiscover(ctx context.Context, base string, fetch snp.FetchFunc) (*snp.Discovery, *snp.ProtocolBundle, error) {
	// The Hub's discovery and the signed_bundle it points to (GitHub Release
	// assets) both redirect; follow up to 5 hops and require HTTPS on each hop
	// (loopback http is allowed for tests).
	hc := snp.NewFetchClient(25 * time.Second)
	req, err := newGetRequest(ctx, strings.TrimRight(base, "/")+"/.well-known/suzume-node")
	if err != nil {
		return nil, nil, err
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, nil, fmt.Errorf("discovery HTTP %d", res.StatusCode)
	}
	var d snp.Discovery
	if err := json.NewDecoder(res.Body).Decode(&d); err != nil {
		return nil, nil, err
	}
	if fetch == nil {
		fetch = snp.HTTPFetchWithUA(hc, "sagent/"+agentVersion+" (suzume-node-protocol/0.2)")
	}
	b, err := snp.VerifyDiscoveryBundle(&d, fetch, nil, "")
	if err != nil {
		// Fail closed: without a verified bundle no pairing/production jobs.
		return &d, nil, fmt.Errorf("signed_bundle 検証失敗 (fail closed): %w", err)
	}
	return &d, b, nil
}

// Sentinel errors of the SNP pairing flow so callers (GUI) can distinguish an
// expiry or a denial from other failures.
var (
	errSNPPairExpired = errors.New("承認待ちの時間切れです")
	errSNPPairDenied  = errors.New("持ち主が登録を拒否しました")
)

// snpPairHooks receives pairing progress events. OnPairing fires once after
// POST /pair with the pairing_id and the formatted Crockford confirmation code.
type snpPairHooks struct {
	OnPairing func(pairingID, code string)
	OnStatus  func(msg string)
}

// snpPair performs POST /pair → reveal → (human approves) → poll approved,
// reporting progress through out.
func snpPair(ctx context.Context, base, name, dir string, out func(string), fetch snp.FetchFunc) (*snpState, error) {
	var hooks snpPairHooks
	if out != nil {
		hooks.OnStatus = out
		hooks.OnPairing = func(pairingID, code string) {
			out(fmt.Sprintf("確認コード: %s\npairing_id: %s\n持ち主は shubctl で承認してください: shubctl snp approve %s %s（または POST /api/admin/snp/pairings/%s/approve {\"code\":\"%s\"}）",
				code, pairingID, pairingID, code, pairingID, code))
		}
	}
	return snpPairWithHooks(ctx, base, name, dir, fetch, hooks)
}

// snpPairWithHooks is the SNP pairing flow with hooks for the GUI.
func snpPairWithHooks(ctx context.Context, base, name, dir string, fetch snp.FetchFunc, hooks snpPairHooks) (*snpState, error) {
	key, err := snp.NewKey()
	if err != nil {
		return nil, err
	}
	nonce, _ := snp.RandomB64(32)
	commitInput, _ := snp.JCS(map[string]any{
		"node_key":   map[string]any{"crv": key.JWK.Crv, "kty": key.JWK.Kty, "x": key.JWK.X, "y": key.JWK.Y},
		"node_nonce": nonce,
	})
	host, _ := os.Hostname()
	body, _ := json.Marshal(map[string]any{
		"name": name, "platform": runtime.GOOS + "/" + runtime.GOARCH, "software": snpSoftware,
		"protocol_versions": []string{snp.ProtocolVersion}, "host": host,
		"node_commit": snp.B64(sha256Bytes(commitInput)),
	})
	c := newSNPClient(base, key)
	c.nonceSource = nil
	res, err := c.do(ctx, "POST", "/node/v0/pair", body, nil, snpDoOpts{unsigned: true, setup: true})
	if err != nil {
		return nil, err
	}
	if res.Status != 201 {
		return nil, snpErrOf(res)
	}
	var pr struct {
		PairingID   string  `json:"pairing_id"`
		ServerKey   snp.JWK `json:"server_key"`
		ServerNonce string  `json:"server_nonce"`
		ExpiresIn   int64   `json:"expires_in"`
	}
	if err := json.Unmarshal(res.Body, &pr); err != nil || pr.PairingID == "" || pr.ServerNonce == "" {
		return nil, errors.New("pair 201 応答が不正です")
	}
	// TOFU: trust this verified key only until the human confirms the code.
	if err := c.pinServer(pr.ServerKey); err != nil {
		return nil, err
	}
	code := snp.ConfirmationCode(pr.PairingID, key.JWK, pr.ServerKey, nonce, pr.ServerNonce)
	formattedCode := snp.FormatConfirmationCode(code)
	if hooks.OnPairing != nil {
		hooks.OnPairing(pr.PairingID, formattedCode)
	}
	if hooks.OnStatus != nil {
		hooks.OnStatus("持ち主の承認を待っています…")
	}
	// reveal (signed with the new node key; body carries node_key + node_nonce)
	rev, _ := json.Marshal(map[string]any{"node_key": key.JWK, "node_nonce": nonce})
	if r, err := c.do(ctx, "POST", "/node/v0/pair/"+pr.PairingID+"/reveal", rev, nil, snpDoOpts{setup: true, selfKey: key}); err != nil {
		return nil, err
	} else if r.Status != 204 {
		return nil, snpErrOf(r)
	}
	deadline := time.Now().Add(time.Duration(pr.ExpiresIn) * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		r, err := c.do(ctx, "GET", "/node/v0/pair/"+pr.PairingID+"?wait=30", nil, nil, snpDoOpts{setup: true, selfKey: key})
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if r.Status != 200 {
			e := snpErrOf(r)
			if e.Obj.Code == "AUT206" || e.Obj.Code == "AUT205" {
				return nil, e
			}
			time.Sleep(2 * time.Second)
			continue
		}
		var st struct {
			Status string `json:"status"`
			NodeID string `json:"node_id"`
		}
		_ = json.Unmarshal(r.Body, &st)
		switch st.Status {
		case "approved":
			ek, _ := snp.NewKey()
			return &snpState{BaseURL: base, Name: name, NodeID: st.NodeID, NodeKey: keyToPKCS8(key),
				E2EEKey: keyToPKCS8(ek), ServerKey: &pr.ServerKey}, nil
		case "denied":
			return nil, errSNPPairDenied
		}
	}
	return nil, errSNPPairExpired
}

// ---- handshake: keys → e2ee → heartbeat → manifest ----

func (s *snpSession) e2eePut(ctx context.Context) error {
	body, _ := json.Marshal(map[string]any{"supported": true, "policy": "prefer", "e2ee_key": s.c.e2eeKey.JWK})
	res, err := s.c.do(ctx, "PUT", "/node/v0/e2ee", body, nil, snpDoOpts{setup: true})
	if err != nil {
		return err
	}
	if res.Status != 200 {
		return snpErrOf(res)
	}
	var out struct {
		Server snpPeerState     `json:"server"`
		Mode   string           `json:"mode"`
		Error  *snp.ErrorObject `json:"error"`
	}
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return err
	}
	// Verify the server's answer against our own computation (symmetric rule).
	wantMode, _ := snp.NegotiateE2EE(snp.E2EEPeer{Supported: true, Policy: "prefer"}, snp.E2EEPeer{Supported: out.Server.Supported, Policy: out.Server.Policy})
	if wantMode != out.Mode {
		return fmt.Errorf("e2ee 交渉結果がこちらの計算と一致しません (server=%s local=%s)", out.Mode, wantMode)
	}
	s.c.mu.Lock()
	s.c.mode = out.Mode
	if out.Server.E2EEKey != nil {
		j := *out.Server.E2EEKey
		s.c.peerE2EE = &j
	}
	s.c.mu.Unlock()
	if out.Mode == "blocked" {
		return errors.New("E2EE 交渉がブロックされました")
	}
	return nil
}

type snpPeerState struct {
	Supported bool     `json:"supported"`
	Policy    string   `json:"policy"`
	E2EEKey   *snp.JWK `json:"e2ee_key,omitempty"`
}

func (s *snpSession) buildManifest() ([]byte, map[string]string, error) {
	names := []string{
		"std.node.ping", "std.node.info", "std.shell.exec",
		"std.fs.list", "std.fs.stat", "std.fs.read", "std.fs.write", "std.fs.mkdir", "std.fs.move", "std.fs.delete",
		"std.desktop.monitors", "std.desktop.windows", "std.desktop.screenshot", "std.desktop.elements", "std.desktop.window",
		"std.input.send", "std.input.send_screen", "std.clipboard.get", "std.clipboard.set",
	}
	var ops []any
	hashes := map[string]string{}
	for _, n := range names {
		mo, ok := snp.ManifestOperationFor(n)
		if !ok {
			continue
		}
		ops = append(ops, mo)
		hashes[n] = snp.OperationHash(mo)
	}
	features := map[string]bool{"std.input.overlay": s.overlayAvailable()}
	manifest := map[string]any{
		"operations": ops,
		"mounts":     snpMounts(),
		"features":   features,
		"limits": map[string]any{
			"screenshot_max_bytes": 20 << 20,
			"content_max_bytes":    1 << 30,
			"chunk_max_bytes":      8 << 20,
			"frame_max_bytes":      8 << 20,
		},
	}
	b, err := json.Marshal(manifest)
	return b, hashes, err
}

func (s *snpSession) overlayAvailable() bool {
	if strings.TrimSpace(os.Getenv("SAGENT_HEADLESS")) == "1" {
		return false
	}
	if s.overlay == nil {
		return false
	}
	return s.overlay.supported()
}

func (s *snpSession) manifestPut(ctx context.Context) error {
	b, hashes, err := s.buildManifest()
	if err != nil {
		return err
	}
	res, err := s.c.do(ctx, "PUT", "/node/v0/manifest", b, nil, snpDoOpts{})
	if err != nil {
		return err
	}
	if res.Status != 200 {
		return snpErrOf(res)
	}
	v, err := snp.DecodeJSON(b)
	if err != nil {
		return err
	}
	jcs, _ := snp.JCS(v)
	mh := snp.SHA256Ref(jcs)
	var out struct {
		ManifestHash string `json:"manifest_hash"`
	}
	_ = json.Unmarshal(res.Body, &out)
	if out.ManifestHash != "" && out.ManifestHash != mh {
		return errors.New("manifest_hash が一致しません")
	}
	s.mu.Lock()
	s.manifest = b
	s.opHashes = hashes
	s.manifestAt = time.Now()
	s.mu.Unlock()
	return nil
}

// RunSNP is the sagent main loop over /node/v0.
func (a *Agent) RunSNP(ctx context.Context, s *snpSession) error {
	a.snp = s
	// ライブ配信上限を discovery から拾っておく (pacing のヒント。取れなくても続行し、
	// 心拍応答の settings.live_rate_limit_per_sec で追いつく)。
	if n := snpDiscoveryLiveRate(ctx, s.state.BaseURL); n > 0 {
		s.setLiveRateLimit(int64(n))
	}
	// Handshake: E2EE negotiation and manifest publication.
	if err := s.e2eePut(ctx); err != nil {
		s.log.Printf("e2ee: %v", err)
	}
	if err := s.manifestPut(ctx); err != nil {
		s.log.Printf("manifest: %v", err)
	}
	go s.heartbeatLoop(ctx, a)
	backoff := time.Second
	for ctx.Err() == nil {
		wait := s.pollWaitValue()
		res, err := s.c.do(ctx, "GET", "/node/v0/jobs?wait="+itoaInt64(wait), nil, nil, snpDoOpts{})
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			s.log.Printf("jobs poll: %v", err)
			sleepCtx(ctx, backoff)
			if backoff < 15*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		if res.Status == 204 {
			continue
		}
		if res.Status != 200 {
			e := snpErrOf(res)
			if e.Obj.Code == "AUT201" {
				s.log.Printf("node revoked (AUT201): re-pairing required: %s", e.Obj.Detail)
				return e
			}
			sleepCtx(ctx, backoff)
			continue
		}
		var out snp.JobsPollResponse
		if err := json.Unmarshal(res.Body, &out); err != nil {
			continue
		}
		a.Touch()
		for _, id := range out.Cancel {
			a.Cancel(id)
		}
		for _, job := range out.Jobs {
			go a.snpRunJob(ctx, s, job)
		}
	}
	a.CancelAll()
	return ctx.Err()
}

func (s *snpSession) pollWaitValue() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pollWait <= 0 {
		return 30
	}
	return s.pollWait
}

func (s *snpSession) heartbeatLoop(ctx context.Context, a *Agent) {
	for {
		s.heartbeatOnce(ctx, a)
		iv := time.Duration(s.pollWaitValue()) * time.Second
		if s.heartbeat > 0 && s.heartbeat < 30 {
			iv = time.Duration(s.heartbeat) * time.Second
		}
		if iv > 15*time.Second {
			iv = 15 * time.Second
		}
		sleepCtx(ctx, iv)
		if ctx.Err() != nil {
			return
		}
	}
}

// snpHeartbeatResponse is the Hub's POST /node/v0/heartbeat answer.
type snpHeartbeatResponse struct {
	Stopped          bool   `json:"stopped"`
	HubStopped       *bool  `json:"hub_stopped"` // nil from Hubs before hub_stopped existed
	HubVersion       string `json:"hub_version"`
	MinAgentVersion  string `json:"min_agent_version"`
	ManifestRequired bool   `json:"manifest_required"`
	E2EERecheck      bool   `json:"e2ee_recheck"`
	SecurityReload   bool   `json:"security_reload"`
	Settings         struct {
		HeartbeatSec        int64 `json:"heartbeat_sec"`
		PollWaitSec         int64 `json:"poll_wait_sec"`
		OfflineStop         int64 `json:"offline_stop_sec"`
		AgentOfflineStop    int64 `json:"agent_offline_stop_sec"`
		JobOutputMaxBytes   int64 `json:"job_output_max_bytes"`
		ScreenshotMaxBytes  int64 `json:"screenshot_max_bytes"`
		DeviceFileMaxBytes  int64 `json:"device_file_max_bytes"`
		TransferMaxBytes    int64 `json:"transfer_max_bytes"`
		LiveRateLimitPerSec int64 `json:"live_rate_limit_per_sec"`
	} `json:"settings"`
}

// applyHeartbeatStopAndVersions applies the stop state and Hub version info of
// a heartbeat response. New Hubs report hub_stopped separately from the echo of
// our own stopped flag so a local pause never latches into hubStop; with older
// Hubs (hub_stopped absent) the echo is ignored while a local pause is active.
func (a *Agent) applyHeartbeatStopAndVersions(out *snpHeartbeatResponse) {
	if out.HubStopped != nil {
		a.setHubStopOnly(*out.HubStopped)
	} else {
		a.setHubStopOnly(out.Stopped && !a.localStopActive())
	}
	a.setHubVersions(out.HubVersion, out.MinAgentVersion)
}

func (s *snpSession) heartbeatOnce(ctx context.Context, a *Agent) {
	cpu, used, total := a.sysInfo()
	s.mu.Lock()
	mh := ""
	if len(s.manifest) > 0 {
		v, _ := snp.DecodeJSON(s.manifest)
		jcs, _ := snp.JCS(v)
		mh = snp.SHA256Ref(jcs)
	}
	feats := map[string]bool{"std.input.overlay": s.overlayAvailable()}
	s.mu.Unlock()
	body, _ := json.Marshal(map[string]any{
		"stopped": a.isStopped(), "manifest_hash": mh,
		"software": snpSoftware, "platform": runtime.GOOS + "/" + runtime.GOARCH,
		"elevated": isElevatedForManifest(), "features": feats,
		"metrics": map[string]any{"cpu_percent": cpu, "mem_used": used, "mem_total": total},
	})
	res, err := s.c.do(ctx, "POST", "/node/v0/heartbeat", body, nil, snpDoOpts{})
	if err != nil {
		s.log.Printf("heartbeat: %v", err)
		return
	}
	if res.Status != 200 {
		return
	}
	var out snpHeartbeatResponse
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return
	}
	a.Touch()
	a.applyHeartbeatStopAndVersions(&out)
	s.mu.Lock()
	if out.Settings.HeartbeatSec > 0 {
		s.heartbeat = out.Settings.HeartbeatSec
	}
	if out.Settings.PollWaitSec > 0 {
		s.pollWait = out.Settings.PollWaitSec
	}
	if out.Settings.OfflineStop > 0 {
		s.offlineSec = out.Settings.OfflineStop
	}
	if out.Settings.LiveRateLimitPerSec > 0 {
		s.liveRate = int(out.Settings.LiveRateLimitPerSec)
	}
	s.lastHB = time.Now()
	s.mu.Unlock()
	// Hub が配るアプリ設定 (旧 heartbeat と同様に数値上限を反映する)。
	if out.Settings.ScreenshotMaxBytes > 0 || out.Settings.DeviceFileMaxBytes > 0 || out.Settings.TransferMaxBytes > 0 || out.Settings.AgentOfflineStop > 0 {
		a.mu.Lock()
		if out.Settings.ScreenshotMaxBytes > 0 {
			a.settings.ScreenshotMaxBytes = out.Settings.ScreenshotMaxBytes
		}
		if out.Settings.DeviceFileMaxBytes > 0 {
			a.settings.DeviceFileMaxBytes = out.Settings.DeviceFileMaxBytes
		}
		if out.Settings.TransferMaxBytes > 0 {
			a.settings.TransferMaxBytes = out.Settings.TransferMaxBytes
		}
		if out.Settings.AgentOfflineStop > 0 {
			a.settings.OfflineStopSec = out.Settings.AgentOfflineStop
		}
		a.mu.Unlock()
	}
	if out.ManifestRequired {
		_ = s.manifestPut(ctx)
	}
	if out.E2EERecheck {
		_ = s.e2eePut(ctx)
	}
}

func isElevatedForManifest() bool {
	return snpIsElevated()
}

func itoaInt64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// ---- job execution over SNP ----

type snpEmitter struct {
	s      *snpSession
	jobID  string
	mu     sync.Mutex
	seq    int64
	buf    []snp.JobEvent
	cancel bool
}

func (e *snpEmitter) nextSeq() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	return e.seq
}

func (e *snpEmitter) add(ev snp.JobEvent) {
	e.mu.Lock()
	e.seq++
	ev.Seq = e.seq
	e.buf = append(e.buf, ev)
	flush := len(e.buf) >= 64
	e.mu.Unlock()
	if flush {
		_ = e.Flush(context.Background())
	}
}

func (e *snpEmitter) output(stream string, data []byte) {
	if len(data) == 0 {
		return
	}
	charset := "utf-8"
	if runtime.GOOS == "windows" {
		charset = "windows-31j"
	}
	e.add(snp.JobEvent{Type: "output", Stream: stream, Encoding: "base64", Data: base64.StdEncoding.EncodeToString(data), Charset: charset, CharsetSource: "os_default"})
}

func (e *snpEmitter) Flush(ctx context.Context) error {
	e.mu.Lock()
	if len(e.buf) == 0 {
		e.mu.Unlock()
		return nil
	}
	batch := e.buf
	e.buf = nil
	jobID := e.jobID
	e.mu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if len(batch) == 0 {
			return nil
		}
		body, _ := json.Marshal(map[string]any{"events": batch})
		res, err := e.s.c.do(ctx, "POST", "/node/v0/jobs/"+jobID+"/events", body, nil, snpDoOpts{})
		if err != nil {
			return err
		}
		if res.Status == 200 {
			var out struct {
				LastSeq int64 `json:"last_seq"`
				Cancel  bool  `json:"cancel"`
			}
			_ = json.Unmarshal(res.Body, &out)
			e.mu.Lock()
			if out.Cancel {
				e.cancel = true
			}
			e.mu.Unlock()
			return nil
		}
		lastErr = snpErrOf(res)
		if res.Status == 409 {
			// Sequence gap (JOB501): resend only events above the Server's last_seq.
			var env snp.ErrorEnvelope
			if json.Unmarshal(res.Body, &env) == nil && env.Error.LastSeq != nil {
				last := *env.Error.LastSeq
				var rest []snp.JobEvent
				for _, ev := range batch {
					if ev.Seq > last {
						rest = append(rest, ev)
					}
				}
				batch = rest
				continue
			}
		}
		return lastErr
	}
	return lastErr
}

func (a *Agent) snpRunJob(parent context.Context, s *snpSession, j snp.Job) {
	em := &snpEmitter{s: s, jobID: j.ID}
	// Reject unknown operations or hash mismatches before ack (JOB502).
	s.mu.Lock()
	wantHash := s.opHashes[j.Operation]
	s.mu.Unlock()
	if wantHash == "" || wantHash != j.OperationHash {
		a.snpAck(parent, s, j.ID, false, "JOB502")
		return
	}
	if a.isStopped() {
		a.snpAck(parent, s, j.ID, false, "AUT207")
		return
	}
	if !a.snpAck(parent, s, j.ID, true, "") {
		return
	}
	if a.takeCancelled(j.ID) {
		a.snpResult(parent, s, j.ID, "cancelled", 0, nil, &snp.ErrorObject{Code: "JOB505", Name: "JOB_CANCELLED", Retryable: false})
		return
	}
	timeout := time.Duration(j.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 12 * time.Hour
	}
	jctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	a.mu.Lock()
	a.running[j.ID] = cancel
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.running, j.ID)
		a.mu.Unlock()
		cancel()
	}()

	output, engErr := a.snpExecute(jctx, s, j, em)
	timedOut := jctx.Err() == context.DeadlineExceeded
	cancelled := parent.Err() != nil || errors.Is(jctx.Err(), context.Canceled)
	_ = em.Flush(context.Background())

	switch {
	case cancelled:
		a.snpResult(parent, s, j.ID, "cancelled", em.seq, output, &snp.ErrorObject{Code: "JOB505", Name: "JOB_CANCELLED", Retryable: false})
	case timedOut:
		if output == nil {
			output = map[string]any{}
		}
		output["timed_out"] = true
		if j.Operation == "std.shell.exec" {
			if _, ok := output["exit_code"]; !ok {
				output["exit_code"] = -1
			}
		}
		a.snpResult(parent, s, j.ID, "failed", em.seq, output, &snp.ErrorObject{Code: "JOB504", Name: "JOB_TIMEOUT", Retryable: true})
	case engErr != nil:
		obj := engErr.Object()
		a.snpResult(parent, s, j.ID, "failed", em.seq, output, &obj)
	default:
		a.snpResult(parent, s, j.ID, "succeeded", em.seq, output, nil)
	}
}

func (a *Agent) snpAck(ctx context.Context, s *snpSession, jobID string, accepted bool, code string) bool {
	body := map[string]any{"accepted": accepted}
	if !accepted {
		obj := snp.ErrorObjectFromCode(code, "")
		body["error"] = obj
	}
	b, _ := json.Marshal(body)
	res, err := s.c.do(ctx, "POST", "/node/v0/jobs/"+jobID+"/ack", b, nil, snpDoOpts{})
	if err != nil {
		return false
	}
	return res.Status == 204
}

func (a *Agent) snpResult(ctx context.Context, s *snpSession, jobID, state string, lastSeq int64, output map[string]any, errObj *snp.ErrorObject) {
	body := map[string]any{"state": state, "last_seq": lastSeq}
	if output != nil {
		body["output"] = output
	}
	if errObj != nil {
		body["error"] = errObj
	}
	b, _ := json.Marshal(body)
	_, _ = s.c.do(ctx, "POST", "/node/v0/jobs/"+jobID+"/result", b, nil, snpDoOpts{})
}

// snpEngineError converts engine errors to SNP error objects.
func snpErr(code, detail string) *snp.ErrorObject {
	obj := snp.ErrorObjectFromCode(code, detail)
	return &obj
}

func sha256Bytes(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}
