package hub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"mcphub/internal/snp"
)

func sha256sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// ---- POST /node/v0/heartbeat ----

func (h *Hub) snpHeartbeat(c *snpCtx) {
	var in struct {
		Stopped      bool            `json:"stopped"`
		ManifestHash string          `json:"manifest_hash"`
		RunningJobs  []string        `json:"running_jobs"`
		Software     string          `json:"software"`
		Platform     string          `json:"platform"`
		Elevated     *bool           `json:"elevated"`
		Features     map[string]bool `json:"features"`
		Limits       *snp.NodeLimits `json:"limits"`
		Targets      []struct {
			ID     string `json:"id"`
			Online bool   `json:"online"`
		} `json:"targets"`
		Metrics struct {
			CPUPercent *float64 `json:"cpu_percent"`
			MemUsed    *int64   `json:"mem_used"`
			MemTotal   *int64   `json:"mem_total"`
		} `json:"metrics"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil {
		c.writeError(400, "TRN101", "invalid heartbeat JSON")
		return
	}
	now := c.now.Unix()
	n := c.node
	// Update node record with advertised capabilities.
	if in.Software != "" {
		n.Software = in.Software
	}
	if in.Platform != "" {
		n.Platform = in.Platform
	}
	elevated := n.Elevated
	if in.Elevated != nil {
		elevated = *in.Elevated
	}
	features := n.Features
	if in.Features != nil {
		features = in.Features
	}
	featuresJSON, _ := json.Marshal(features)
	limitsJSON := "{}"
	if in.Limits != nil {
		b, _ := json.Marshal(in.Limits)
		limitsJSON = string(b)
	}
	targetsJSON, _ := json.Marshal(n.Targets)
	var storedManifestHash string
	_ = h.db.QueryRow(`SELECT manifest_hash FROM snp_nodes WHERE node_id=?`, n.ID).Scan(&storedManifestHash)
	if _, err := h.db.Exec(`UPDATE snp_nodes SET software=?,platform=?,elevated=?,features=?,limits=?,targets=?,last_seen_at=?,stopped=? WHERE node_id=?`,
		n.Software, n.Platform, elevated, string(featuresJSON), limitsJSON, string(targetsJSON), now, in.Stopped, n.ID); err != nil {
		c.writeError(500, "SYS803", "heartbeat could not be stored")
		return
	}
	_, _ = h.db.Exec(`UPDATE principals SET last_seen_at=? WHERE id=? AND (last_seen_at IS NULL OR last_seen_at<?)`, now, n.ID, now-60)
	h.snpSyncDeviceProfile(n.ID)
	// Legacy devices list / online checks read h.agents[deviceID].
	info := map[string]any{"version": n.Software, "platform": n.Platform}
	if in.Metrics.CPUPercent != nil {
		info["cpu"] = *in.Metrics.CPUPercent
	}
	if in.Metrics.MemUsed != nil {
		info["mem_used"] = *in.Metrics.MemUsed
	}
	if in.Metrics.MemTotal != nil {
		info["mem_total"] = *in.Metrics.MemTotal
	}
	info["features"] = features
	h.mu.Lock()
	h.agents[n.ID] = &agentState{seen: c.now, stopped: in.Stopped, info: info}
	h.mu.Unlock()

	manifestRequired := storedManifestHash == "" || (in.ManifestHash != "" && in.ManifestHash != storedManifestHash)
	serverStopped := h.stopped(n.ID)
	c.json(200, map[string]any{
		"stopped": serverStopped || in.Stopped,
		// hub_stopped is the Hub-side stop decision only (stops table). The
		// stopped echo above includes the node's own reported flag, which
		// must not latch a local pause into the node's hub-stop state.
		"hub_stopped":       serverStopped,
		"manifest_required": manifestRequired,
		"server_time":       c.now.UTC().Format(time.RFC3339),
		"e2ee_recheck":      false,
		"security_reload":   false,
		"protocol_reload":   false,
		// Hub-side informational extensions (ignored by standard SNP peers).
		"hub_version":       Version,
		"min_agent_version": MinAgentVersion,
		"settings": map[string]int64{
			"heartbeat_sec":          15,
			"poll_wait_sec":          30,
			"offline_stop_sec":       h.setting("agent_offline_stop_sec"),
			"agent_offline_stop_sec": h.setting("agent_offline_stop_sec"),
			"agent_poll_sec":         h.setting("agent_poll_sec"),
			"job_output_max_bytes":   h.setting("job_output_max_bytes"),
			"screenshot_max_bytes":   h.setting("screenshot_max_bytes"),
			"device_file_max_bytes":  h.setting("device_file_max_bytes"),
			"transfer_max_bytes":     h.setting("transfer_max_bytes"),
			"transfer_timeout_sec":   h.setting("transfer_timeout_sec"),
			// ライブ配信の上限 (discovery limits.live_rate_limit_per_sec と同じ値)。
			// Node はこれを超えないようフレームを間引く。
			"live_rate_limit_per_sec": h.snpLiveRateLimitPerSec(),
		},
	})
}

// ---- GET/PUT /node/v0/manifest ----

var mountPattern = regexp.MustCompile(`^/(?:[a-zA-Z0-9._-]+(?:/[a-zA-Z0-9._-]+)*)?$`)

func (h *Hub) snpManifestGet(c *snpCtx) {
	ops, _ := h.snpManifestStatus(c.node.ID)
	docs, _ := h.snpDocStatus(c.node.ID)
	var mhash string
	_ = h.db.QueryRow(`SELECT manifest_hash FROM snp_nodes WHERE node_id=?`, c.node.ID).Scan(&mhash)
	resp := map[string]any{"manifest_hash": mhash, "operations": ops}
	if len(docs) > 0 {
		resp["docs"] = docs
	}
	c.json(200, resp)
}

func (h *Hub) snpManifestPut(c *snpCtx) {
	if len(c.plain) > 1<<20 {
		c.writeError(413, "TRN103", "manifest exceeds json_max_bytes")
		return
	}
	val, err := snp.DecodeJSON(c.plain)
	if err != nil {
		c.writeError(400, "TRN101", "invalid manifest JSON")
		return
	}
	root, ok := val.(map[string]any)
	if !ok {
		c.writeError(400, "TRN101", "manifest must be an object")
		return
	}
	opsRaw, ok := root["operations"].([]any)
	if !ok {
		c.writeError(400, "TRN101", "manifest.operations is required")
		return
	}
	seenOp := map[string]bool{}
	type opEntry struct {
		name, hash, raw string
	}
	var ops []opEntry
	for _, e := range opsRaw {
		obj, ok := e.(map[string]any)
		if !ok {
			c.writeError(400, "TRN101", "operation must be an object")
			return
		}
		name, _ := obj["name"].(string)
		if !snp.IsValidPrefixedName(name) {
			c.writeError(400, "TRN101", "invalid operation name: "+name)
			return
		}
		if seenOp[name] {
			c.writeError(400, "TRN101", "duplicate operation name: "+name)
			return
		}
		seenOp[name] = true
		if _, ok := obj["input_schema"].(map[string]any); !ok {
			c.writeError(400, "TRN101", "operation "+name+" requires input_schema object")
			return
		}
		if _, ok := obj["output_schema"].(map[string]any); !ok {
			c.writeError(400, "TRN101", "operation "+name+" requires output_schema object")
			return
		}
		rawJSON, _ := json.Marshal(obj)
		ops = append(ops, opEntry{name: name, hash: snp.OperationHash(obj), raw: string(rawJSON)})
	}
	// mounts: unique, valid; access ro|rw; path_style enum.
	mountsRaw, _ := root["mounts"].([]any)
	declaredMounts := map[string]bool{}
	var mountsJSON []byte
	if mountsRaw != nil {
		for _, m := range mountsRaw {
			mo, ok := m.(map[string]any)
			if !ok {
				c.writeError(400, "TRN101", "mount must be an object")
				return
			}
			name, _ := mo["mount"].(string)
			if !mountPattern.MatchString(name) || declaredMounts[name] {
				c.writeError(400, "TRN101", "invalid or duplicate mount: "+name)
				return
			}
			declaredMounts[name] = true
			acc, _ := mo["access"].(string)
			if acc != "ro" && acc != "rw" {
				c.writeError(400, "TRN101", "mount access must be ro or rw")
				return
			}
			ps, _ := mo["path_style"].(string)
			if ps != "windows" && ps != "posix" && ps != "virtual_root" {
				c.writeError(400, "TRN101", "mount path_style invalid")
				return
			}
		}
	}
	// targets: mounts must reference declared mounts.
	if targetsRaw, ok := root["targets"].([]any); ok {
		for _, t := range targetsRaw {
			to, ok := t.(map[string]any)
			if !ok {
				c.writeError(400, "TRN101", "target must be an object")
				return
			}
			if id, _ := to["id"].(string); id == "" {
				c.writeError(400, "TRN101", "target id is required")
				return
			}
			if ms, ok := to["mounts"].([]any); ok {
				for _, mv := range ms {
					if s, _ := mv.(string); !declaredMounts[s] {
						c.writeError(400, "TRN101", "target references undeclared mount: "+s)
						return
					}
				}
			}
		}
	}
	// docs: hash must match content (sha256 of UTF-8 bytes).
	type docEntry struct{ id, hash, title, format, content string }
	var docs []docEntry
	if docsRaw, ok := root["docs"].([]any); ok {
		for _, d := range docsRaw {
			do, ok := d.(map[string]any)
			if !ok {
				c.writeError(400, "TRN101", "doc must be an object")
				return
			}
			id, _ := do["id"].(string)
			content, _ := do["content"].(string)
			hash, _ := do["hash"].(string)
			title, _ := do["title"].(string)
			format, _ := do["format"].(string)
			if id == "" || title == "" || (format != "markdown" && format != "text") {
				c.writeError(400, "TRN101", "doc id/title/format invalid")
				return
			}
			actual := snp.SHA256Ref([]byte(content))
			if hash != "" && hash != actual {
				c.writeError(400, "TRN101", "doc hash does not match content")
				return
			}
			docs = append(docs, docEntry{id: id, hash: actual, title: title, format: format, content: content})
		}
	}

	// Compute manifest_hash over the exact manifest object as sent (JCS).
	jcsBytes, err := snp.JCS(root)
	if err != nil {
		c.writeError(400, "TRN101", "manifest cannot be canonicalized")
		return
	}
	mhash := snp.SHA256Ref(jcsBytes)
	now := c.now.Unix()

	// Top-level features / limits are also advertised in heartbeat/node info.
	if feat, ok := root["features"].(map[string]any); ok {
		fb := map[string]bool{}
		for k, v := range feat {
			if b, ok := v.(bool); ok {
				fb[k] = b
			}
		}
		fj, _ := json.Marshal(fb)
		_, _ = h.db.Exec(`UPDATE snp_nodes SET features=? WHERE node_id=?`, string(fj), c.node.ID)
	}
	if lim, ok := root["limits"].(map[string]any); ok {
		lj, _ := json.Marshal(lim)
		_, _ = h.db.Exec(`UPDATE snp_nodes SET limits=? WHERE node_id=?`, string(lj), c.node.ID)
	}
	if mountsRaw != nil {
		mountsJSON, _ = json.Marshal(mountsRaw)
	} else {
		mountsJSON = []byte("[]")
	}
	_, _ = h.db.Exec(`UPDATE snp_nodes SET manifest=?, manifest_hash=?, manifest_at=?, features=coalesce(nullif(features,''),'{}') WHERE node_id=?`,
		string(c.plain), mhash, now, c.node.ID)

	// Operations: keep approval while the exact definition hash is unchanged.
	// Standard std.* operations on an owner-approved (active) node are
	// auto-approved so fresh SNP nodes work without manual manifest approval;
	// non-std (dev.*, x.*) stay pending for manual review, and an explicit
	// admin deny (denied/rejected) is always preserved.
	autoApprove := c.node.Status == "active"
	statusFor := func(opName string) string {
		if autoApprove && isStdSNPOperation(opName) {
			return "approved"
		}
		return "pending"
	}
	tx, err := h.db.Begin()
	if err != nil {
		c.writeError(500, "SYS803", "manifest could not be stored")
		return
	}
	defer tx.Rollback()
	seen := map[string]bool{}
	for _, op := range ops {
		seen[op.name] = true
		var oldHash, oldStatus string
		err := tx.QueryRow(`SELECT hash,status FROM snp_manifest_ops WHERE node_id=? AND name=?`, c.node.ID, op.name).Scan(&oldHash, &oldStatus)
		switch {
		case err == sql.ErrNoRows:
			_, err = tx.Exec(`INSERT INTO snp_manifest_ops(node_id,name,hash,status,operation) VALUES(?,?,?,?,?)`, c.node.ID, op.name, op.hash, statusFor(op.name), op.raw)
		case err == nil && oldHash != op.hash:
			newStatus := statusFor(op.name)
			if oldStatus == "denied" || oldStatus == "rejected" {
				newStatus = oldStatus // never override an explicit admin deny
			}
			_, err = tx.Exec(`UPDATE snp_manifest_ops SET hash=?,status=?,operation=? WHERE node_id=? AND name=?`, op.hash, newStatus, op.raw, c.node.ID, op.name)
		case err == nil:
			_, err = tx.Exec(`UPDATE snp_manifest_ops SET operation=? WHERE node_id=? AND name=?`, op.raw, c.node.ID, op.name)
		}
		if err != nil {
			c.writeError(500, "SYS803", "manifest operations could not be stored")
			return
		}
	}
	// prune removed operations
	if rows, err := tx.Query(`SELECT name FROM snp_manifest_ops WHERE node_id=?`, c.node.ID); err == nil {
		var stale []string
		for rows.Next() {
			var nm string
			if rows.Scan(&nm) == nil && !seen[nm] {
				stale = append(stale, nm)
			}
		}
		rows.Close()
		for _, nm := range stale {
			_, _ = tx.Exec(`DELETE FROM snp_manifest_ops WHERE node_id=? AND name=?`, c.node.ID, nm)
		}
	}
	// docs: approval reset whenever content hash changes.
	seenDoc := map[string]bool{}
	for _, d := range docs {
		seenDoc[d.id] = true
		var oldHash string
		err := tx.QueryRow(`SELECT hash FROM snp_manifest_docs WHERE node_id=? AND doc_id=?`, c.node.ID, d.id).Scan(&oldHash)
		switch {
		case err == sql.ErrNoRows:
			_, err = tx.Exec(`INSERT INTO snp_manifest_docs(node_id,doc_id,hash,title,format,content,status,updated_at) VALUES(?,?,?,?,?,?,'pending',?)`,
				c.node.ID, d.id, d.hash, d.title, d.format, d.content, now)
		case err == nil && oldHash != d.hash:
			_, err = tx.Exec(`UPDATE snp_manifest_docs SET hash=?,title=?,format=?,content=?,status='pending',updated_at=? WHERE node_id=? AND doc_id=?`,
				d.hash, d.title, d.format, d.content, now, c.node.ID, d.id)
		}
		if err != nil {
			c.writeError(500, "SYS803", "manifest docs could not be stored")
			return
		}
	}
	if rows, err := tx.Query(`SELECT doc_id FROM snp_manifest_docs WHERE node_id=?`, c.node.ID); err == nil {
		var stale []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil && !seenDoc[id] {
				stale = append(stale, id)
			}
		}
		rows.Close()
		for _, id := range stale {
			_, _ = tx.Exec(`DELETE FROM snp_manifest_docs WHERE node_id=? AND doc_id=?`, c.node.ID, id)
		}
	}
	if err := tx.Commit(); err != nil {
		c.writeError(500, "SYS803", "manifest could not be stored")
		return
	}
	h.snpSyncDeviceProfile(c.node.ID)
	_ = mountsJSON
	opStatus, _ := h.snpManifestStatus(c.node.ID)
	docStatus, _ := h.snpDocStatus(c.node.ID)
	resp := map[string]any{"manifest_hash": mhash, "operations": opStatus}
	if len(docStatus) > 0 {
		resp["docs"] = docStatus
	}
	c.json(200, resp)
}

func (h *Hub) snpManifestStatus(nodeID string) ([]map[string]any, error) {
	rows, err := h.db.Query(`SELECT name,hash,status FROM snp_manifest_ops WHERE node_id=? ORDER BY rowid`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var name, hash, status string
		if rows.Scan(&name, &hash, &status) == nil {
			out = append(out, map[string]any{"name": name, "hash": hash, "status": status})
		}
	}
	return out, nil
}

func (h *Hub) snpDocStatus(nodeID string) ([]map[string]any, error) {
	rows, err := h.db.Query(`SELECT doc_id,hash,status FROM snp_manifest_docs WHERE node_id=? ORDER BY rowid`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, hash, status string
		if rows.Scan(&id, &hash, &status) == nil {
			out = append(out, map[string]any{"id": id, "hash": hash, "status": status})
		}
	}
	return out, nil
}

// snpApprovedOperation returns the stored manifest operation JSON and hash when
// the operation is approved for this node.
func (h *Hub) snpApprovedOperation(nodeID, op string) (operationJSON, hash string, ok bool) {
	var status string
	if h.db.QueryRow(`SELECT hash,status,operation FROM snp_manifest_ops WHERE node_id=? AND name=?`, nodeID, op).Scan(&hash, &status, &operationJSON) != nil {
		return "", "", false
	}
	return operationJSON, hash, status == "approved"
}

// isStdSNPOperation reports whether name is one of the standard SNP v0.2
// operations (std.*). Only std.* operations are auto-approved on
// owner-approved nodes; vendor extensions (dev.*, x.*) require manual approval.
func isStdSNPOperation(name string) bool {
	return strings.HasPrefix(name, "std.")
}

// ---- POST /node/v0/events (non-job notifications) ----

func (h *Hub) snpNodeEvents(c *snpCtx) {
	var in struct {
		Events []struct {
			EventID   string          `json:"event_id"`
			Type      string          `json:"type"`
			Timestamp string          `json:"timestamp"`
			TargetID  *string         `json:"target_id"`
			Data      json.RawMessage `json:"data"`
			Message   string          `json:"message"`
		} `json:"events"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil || len(in.Events) == 0 || len(in.Events) > 256 {
		c.writeError(400, "TRN101", "events must contain 1..256 entries")
		return
	}
	for _, e := range in.Events {
		if e.EventID == "" || (e.Type != "state_changed" && e.Type != "activity" && e.Type != "log") {
			c.writeError(400, "TRN101", "invalid event_id or type")
			return
		}
		if _, err := time.Parse(time.RFC3339, e.Timestamp); err != nil {
			c.writeError(400, "TRN101", "event timestamp must be RFC 3339")
			return
		}
	}
	now := c.now.Unix()
	for _, e := range in.Events {
		raw, _ := json.Marshal(e)
		_, _ = h.db.Exec(`INSERT OR IGNORE INTO snp_node_events(node_id,event_id,payload,created_at) VALUES(?,?,?,?)`, c.node.ID, e.EventID, string(raw), now)
	}
	c.empty(204)
}

// ---- node approval/input requests (§10) ----

func (h *Hub) snpRequestsCreate(c *snpCtx) {
	var in struct {
		RequestKey  string          `json:"request_key"`
		Type        string          `json:"type"`
		JobID       *string         `json:"job_id"`
		TargetID    *string         `json:"target_id"`
		Title       string          `json:"title"`
		Detail      json.RawMessage `json:"detail"`
		InputSchema json.RawMessage `json:"input_schema"`
		Options     []struct {
			ID    string `json:"id"`
			Kind  string `json:"kind"`
			Label string `json:"label"`
		} `json:"options"`
		TimeoutSec *int64 `json:"timeout_sec"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil {
		c.writeError(400, "TRN101", "invalid request JSON")
		return
	}
	if in.RequestKey == "" || len(in.RequestKey) > 128 || in.Title == "" || (in.Type != "approval" && in.Type != "input") {
		c.writeError(400, "TRN101", "request_key, title and type are required")
		return
	}
	if in.Type == "approval" {
		if len(in.Options) == 0 || len(in.InputSchema) > 0 {
			c.writeError(400, "TRN101", "approval requires options and forbids input_schema")
			return
		}
		allow, reject := false, false
		ids := map[string]bool{}
		for _, o := range in.Options {
			if o.ID == "" || o.Label == "" || ids[o.ID] {
				c.writeError(400, "TRN101", "option id/label invalid or duplicate")
				return
			}
			ids[o.ID] = true
			switch o.Kind {
			case "allow_once", "allow_session":
				allow = true
			case "reject_once", "reject_always":
				reject = true
			default:
				c.writeError(400, "TRN101", "option kind invalid")
				return
			}
		}
		if !allow || !reject {
			c.writeError(400, "TRN101", "approval needs at least one allow and one reject option")
			return
		}
	} else {
		if len(in.InputSchema) == 0 || len(in.Options) > 0 {
			c.writeError(400, "TRN101", "input requires input_schema and forbids options")
			return
		}
	}
	timeout := int64(600)
	if in.TimeoutSec != nil {
		if *in.TimeoutSec < 60 || *in.TimeoutSec > 86400 {
			c.writeError(400, "TRN101", "timeout_sec must be 60..86400")
			return
		}
		timeout = *in.TimeoutSec
	}
	payload, _ := snp.JCS(c.plainToAny())
	payloadHash := snp.SHA256Raw(payload)
	now := c.now.Unix()
	jobID := ""
	if in.JobID != nil {
		jobID = *in.JobID
	}
	var existingID, existingPayload, existingState string
	err := h.db.QueryRow(`SELECT request_id,payload,state FROM snp_requests WHERE node_id=? AND request_key=?`, c.node.ID, in.RequestKey).Scan(&existingID, &existingPayload, &existingState)
	if err == nil {
		if existingPayload != payloadHash {
			c.writeError(409, "TRN107", "request_key reused with a different payload")
			return
		}
		c.json(200, map[string]any{"request_id": existingID, "state": existingState})
		return
	}
	reqID := "r_" + randString(12)
	if _, err := h.db.Exec(`INSERT INTO snp_requests(request_id,node_id,request_key,type,job_id,payload,state,expires_at,created_at) VALUES(?,?,?,?,?,?,'pending',?,?)`,
		reqID, c.node.ID, in.RequestKey, in.Type, jobID, payloadHash, now+timeout, now); err != nil {
		c.writeError(500, "SYS803", "request could not be stored")
		return
	}
	h.audit(c.node.ID, "snp.request.create", reqID, true, in.Type)
	h.signal()
	c.json(201, map[string]any{"request_id": reqID, "state": "pending"})
}

func (c *snpCtx) plainToAny() any {
	v, err := snp.DecodeJSON(c.plain)
	if err != nil {
		return nil
	}
	return v
}

func (h *Hub) snpRequestState(reqID string) (state, response string, ok bool) {
	var expires int64
	if h.db.QueryRow(`SELECT state,response_json,expires_at FROM snp_requests WHERE request_id=?`, reqID).Scan(&state, &response, &expires) != nil {
		return "", "", false
	}
	if state == "pending" && expires <= h.snpNow().Unix() {
		_, _ = h.db.Exec(`UPDATE snp_requests SET state='expired' WHERE request_id=? AND state='pending'`, reqID)
		state = "expired"
	}
	return state, response, true
}

func (h *Hub) snpRequestGet(c *snpCtx) {
	id := c.pathID()
	wait, ok := parseWaitParam(c.r)
	if !ok {
		c.writeError(400, "TRN101", "wait must be a non-negative integer")
		return
	}
	if int64(wait) > h.snpLimits().PollWaitSec {
		wait = int(h.snpLimits().PollWaitSec)
	}
	timer := time.NewTimer(time.Duration(wait) * time.Second)
	defer timer.Stop()
	for {
		var nodeID, state, resp string
		var expires int64
		err := h.db.QueryRow(`SELECT node_id,state,response_json,expires_at FROM snp_requests WHERE request_id=?`, id).Scan(&nodeID, &state, &resp, &expires)
		if err == sql.ErrNoRows || (err == nil && nodeID != c.node.ID) {
			c.writeError(404, "TRN106", "unknown request_id")
			return
		}
		if err != nil {
			c.writeError(500, "SYS803", "request lookup failed")
			return
		}
		if state == "pending" && expires <= c.now.Unix() {
			_, _ = h.db.Exec(`UPDATE snp_requests SET state='expired' WHERE request_id=? AND state='pending'`, id)
			state = "expired"
		}
		if state != "pending" {
			out := map[string]any{"state": state}
			if state == "resolved" && resp != "" {
				var m map[string]any
				if json.Unmarshal([]byte(resp), &m) == nil {
					for k, v := range m {
						out[k] = v
					}
				}
			}
			c.json(200, out)
			return
		}
		changed := h.wait()
		select {
		case <-changed:
		case <-timer.C:
			c.json(200, map[string]any{"state": "pending"})
			return
		case <-c.r.Context().Done():
			c.json(200, map[string]any{"state": "pending"})
			return
		}
	}
}

func (h *Hub) snpRequestDelete(c *snpCtx) {
	id := c.pathID()
	var nodeID, state string
	if h.db.QueryRow(`SELECT node_id,state FROM snp_requests WHERE request_id=?`, id).Scan(&nodeID, &state) != nil || nodeID != c.node.ID {
		c.writeError(404, "TRN106", "unknown request_id")
		return
	}
	if state == "pending" {
		_, _ = h.db.Exec(`UPDATE snp_requests SET state='cancelled' WHERE request_id=? AND state='pending'`, id)
		h.signal()
	}
	c.empty(204)
}

// ---- admin: node requests ----

func (h *Hub) adminSNPRequests(_ *http.Request, _ *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT request_id,node_id,request_key,type,job_id,state,expires_at,created_at,response_json FROM snp_requests ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, node, key, typ, job, state, resp string
		var exp, created int64
		if rows.Scan(&id, &node, &key, &typ, &job, &state, &exp, &created, &resp) == nil {
			it := map[string]any{"request_id": id, "node_id": node, "request_key": key, "type": typ, "job_id": job, "state": state, "expires_at": exp, "created_at": created}
			if resp != "" {
				it["response"] = json.RawMessage(resp)
			}
			items = append(items, it)
		}
	}
	return 200, map[string]any{"items": items}, nil
}

// ---- admin: raw SNP operation jobs (std.fs.*, std.desktop.*, std.node.*) ----

// adminSNPSubmitJob queues one raw SNP operation for an approved node. This is
// the generic entry point for SNP operations that have no legacy MCPHub kind
// (std.fs.stat/mkdir/move, std.desktop.monitors, std.node.ping/info, ...).
func (h *Hub) adminSNPSubmitJob(r *http.Request, s *session) (int, any, *apiError) {
	nodeID := r.PathValue("id")
	n, err := h.snpLoadNode(nodeID)
	if err != nil || n.Status != "active" {
		return 0, nil, errNotFound
	}
	var in struct {
		Operation     string          `json:"operation"`
		Args          json.RawMessage `json:"args"`
		TimeoutSec    int64           `json:"timeout_sec"`
		ContentBase64 string          `json:"content_base64"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Operation == "" {
		return 0, nil, errBad
	}
	_, opHash, ok := h.snpApprovedOperation(nodeID, in.Operation)
	if !ok {
		return 0, nil, fail(409, "operation_not_approved", "この操作は端末のマニフェストで承認されていません: "+in.Operation)
	}
	argsJSON := "{}"
	if len(in.Args) > 0 {
		v, derr := snp.DecodeJSON(in.Args)
		if derr != nil {
			return 0, nil, errBad
		}
		if _, isObj := v.(map[string]any); !isObj {
			return 0, nil, errBad
		}
		b, _ := json.Marshal(v)
		argsJSON = string(b)
	}
	if in.TimeoutSec <= 0 {
		in.TimeoutSec = h.setting("job_timeout_default_sec")
	}
	if in.TimeoutSec > h.setting("job_timeout_max_sec") {
		return 0, nil, errBad
	}
	actorJSON, _ := json.Marshal(map[string]any{"label": "admin", "kind": "human"})
	id := randString(16)
	var content []byte
	if in.ContentBase64 != "" {
		d, derr := base64.StdEncoding.DecodeString(in.ContentBase64)
		if derr != nil {
			return 0, nil, errBad
		}
		content = d
	}
	now := h.now().Unix()
	if _, err := h.db.Exec(`INSERT INTO snp_jobs(id,node_id,operation,operation_hash,args,actor,state,timeout_sec,ack_within_sec,created_at,updated_at)
		VALUES(?,?,?,?,?,?,'queued',?,30,?,?)`, id, nodeID, in.Operation, opHash, argsJSON, string(actorJSON), in.TimeoutSec, now, now); err != nil {
		return 0, nil, errInternal
	}
	if content != nil {
		if err := os.WriteFile(h.snpContentPath(id), content, 0o600); err != nil {
			return 0, nil, errInternal
		}
		_, _ = h.db.Exec(`UPDATE snp_jobs SET download_total=?,download_offset=0 WHERE id=?`, int64(len(content)), id)
	}
	h.audit(s.ID, "snp.job.submit", nodeID+"/"+id, true, in.Operation)
	h.signal()
	return 201, map[string]any{"job_id": id, "operation": in.Operation, "state": "queued"}, nil
}

// adminSNPGetJob returns the SNP transport state and result of one job.
func (h *Hub) adminSNPGetJob(r *http.Request, _ *session) (int, any, *apiError) {
	j, err := h.snpLoadJob(r.PathValue("id"))
	if err != nil {
		return 0, nil, errNotFound
	}
	out := map[string]any{
		"job_id": j.ID, "node_id": j.NodeID, "operation": j.Operation, "state": j.State,
		"result_state": j.ResultState, "last_seq": j.LastSeq, "upload_offset": j.UploadOffset,
		"upload_total": j.UploadTotal, "live_last_seq": j.LiveLastSeq, "created_at": j.CreatedAt, "updated_at": j.UpdatedAt,
	}
	if j.ResultJSON != "" {
		out["result"] = json.RawMessage(j.ResultJSON)
	}
	if j.ErrorJSON != "" {
		out["error"] = json.RawMessage(j.ErrorJSON)
	}
	if j.OutputJSON != "" {
		out["output"] = json.RawMessage(j.OutputJSON)
	}
	return 200, out, nil
}

// adminSNPJobContent returns the raw /content buffer stored for a job
// (upload result of std.fs.read or screenshot, or the download source of
// std.fs.write/raw jobs).
func (h *Hub) adminSNPJobContent(r *http.Request, _ *session) (int, any, *apiError) {
	id := r.PathValue("id")
	if _, err := h.snpLoadJob(id); err != nil {
		return 0, nil, errNotFound
	}
	b, err := os.ReadFile(h.snpContentPath(id))
	if err != nil {
		return 0, nil, errNotFound
	}
	return 200, map[string]any{
		"size": len(b), "sha256": snp.SHA256Ref(b),
		"data_base64": base64.StdEncoding.EncodeToString(b),
	}, nil
}

func (h *Hub) adminSNPResolveRequest(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var in struct {
		OptionID string          `json:"option_id"`
		Value    json.RawMessage `json:"value"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	var typ, state string
	if h.db.QueryRow(`SELECT type,state FROM snp_requests WHERE request_id=?`, id).Scan(&typ, &state) != nil {
		return 0, nil, errNotFound
	}
	if state != "pending" {
		return 0, nil, errConflict
	}
	var resp []byte
	if typ == "approval" {
		if in.OptionID == "" {
			return 0, nil, errBad
		}
		resp, _ = json.Marshal(map[string]any{"option_id": in.OptionID})
	} else {
		resp, _ = json.Marshal(map[string]any{"value": json.RawMessage(in.Value)})
	}
	if _, err := h.db.Exec(`UPDATE snp_requests SET state='resolved', response_json=? WHERE request_id=? AND state='pending'`, string(resp), id); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "snp.request.resolve", id, true, typ)
	h.signal()
	return 204, nil, nil
}
