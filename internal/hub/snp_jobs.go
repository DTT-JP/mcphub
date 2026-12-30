package hub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mcphub/internal/snp"
)

// snpJob is one row of snp_jobs: the SNP transport record of a job. Legacy
// Hub jobs (jobs table, public API / MCP tools) are mirrored here by ID.
type snpJob struct {
	ID             string
	NodeID         string
	TargetID       sql.NullString
	Operation      string
	OperationHash  string
	ArgsJSON       string
	ActorJSON      string
	State          string
	TimeoutSec     int64
	AckWithinSec   int64
	DeliveredAt    int64
	AckDeadline    int64
	AckedAt        int64
	LastSeq        int64
	Cancel         int64
	ServerTrunc    bool
	ResultState    string
	ResultJSON     string
	ErrorJSON      string
	OutputJSON     string
	ReplaySHA      string
	LeaseAt        int64
	UploadOffset   int64
	UploadTotal    int64
	UploadSHA      string
	DownloadSHA    string
	DownloadTotal  int64
	DownloadOffset int64
	LiveLastSeq    int64
	LiveLastAt     int64
	CreatedAt      int64
	UpdatedAt      int64
}

const snpJobCols = `id,node_id,target_id,operation,operation_hash,args,actor,state,timeout_sec,ack_within_sec,
	delivered_at,ack_deadline,acked_at,last_seq,cancel,server_truncated,result_state,result_json,error_json,output_json,
	replay_sha,lease_at,upload_offset,upload_total,upload_sha,download_sha,download_total,download_offset,live_last_seq,live_last_at,created_at,updated_at`

func scanSnpJob(sc interface{ Scan(...any) error }) (*snpJob, error) {
	var j snpJob
	var trunc int
	err := sc.Scan(&j.ID, &j.NodeID, &j.TargetID, &j.Operation, &j.OperationHash, &j.ArgsJSON, &j.ActorJSON, &j.State,
		&j.TimeoutSec, &j.AckWithinSec, &j.DeliveredAt, &j.AckDeadline, &j.AckedAt, &j.LastSeq, &j.Cancel, &trunc,
		&j.ResultState, &j.ResultJSON, &j.ErrorJSON, &j.OutputJSON, &j.ReplaySHA, &j.LeaseAt, &j.UploadOffset,
		&j.UploadTotal, &j.UploadSHA, &j.DownloadSHA, &j.DownloadTotal, &j.DownloadOffset, &j.LiveLastSeq, &j.LiveLastAt,
		&j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return nil, err
	}
	j.ServerTrunc = trunc != 0
	return &j, nil
}

func (h *Hub) snpLoadJob(id string) (*snpJob, error) {
	return scanSnpJob(h.db.QueryRow(`SELECT `+snpJobCols+` FROM snp_jobs WHERE id=?`, id))
}

func (h *Hub) snpContentPath(jobID string) string {
	return filepath.Join(h.filesDir, "snp-"+jobID+".bin")
}

// ---- legacy kind → SNP operation/args conversion ----

var snpLegacyKindOp = map[string]string{
	"command":         "std.shell.exec",
	"windows":         "std.desktop.windows",
	"screenshot":      "std.desktop.screenshot",
	"window_elements": "std.desktop.elements",
	"input":           "std.input.send_screen",
	"window_state":    "std.desktop.window",
	"clipboard_get":   "std.clipboard.get",
	"clipboard_set":   "std.clipboard.set",
	"file_read":       "std.fs.read",
	"file_write":      "std.fs.write",
	"file_delete":     "std.fs.delete",
	"file_push":       "std.fs.read",
	"file_pull":       "std.fs.write",
}

func isSpecialScreen(winID string) bool {
	return winID == "screen" || winID == "screen:all" || strings.HasPrefix(winID, "monitor:")
}

// snpLegacyToSNP translates a legacy Hub job (kind + args) to a SNP operation
// and SNP-shaped arguments.
func snpLegacyToSNP(kind string, args map[string]any) (string, map[string]any, bool) {
	str := func(k string) string { s, _ := args[k].(string); return s }
	num := func(k string) (float64, bool) { f, ok := args[k].(float64); return f, ok }
	out := map[string]any{}
	switch kind {
	case "command":
		out["command"] = str("command")
		out["output_encoding"] = "raw"
		if cwd := str("cwd"); cwd != "" {
			out["cwd"] = cwd
		}
		if e, _ := args["elevated"].(bool); e {
			out["elevated"] = true
		}
		return "std.shell.exec", out, true
	case "windows":
		return "std.desktop.windows", out, true
	case "screenshot":
		winID := str("window_id")
		if isSpecialScreen(winID) {
			out["screen"] = winID
		} else if winID != "" {
			out["window_id"] = winID
		} else {
			out["screen"] = "screen"
		}
		switch strings.ToLower(str("format")) {
		case "png", "jpeg", "jpg", "webp":
			f := strings.ToLower(str("format"))
			if f == "jpg" {
				f = "jpeg"
			}
			out["format"] = f
		default:
			// legacy: PNG first, JPEG when over the size limit → SNP "auto".
			out["format"] = "auto"
		}
		if q, ok := num("quality"); ok && q > 0 {
			out["quality"] = int(q)
		}
		if mw, ok := num("max_width"); ok && mw > 0 {
			out["max_width"] = int(mw)
		}
		if live, _ := args["live"].(bool); live {
			// 連続ライブ: 1 ジョブで fps 枚/秒を連続配信する (旧実装は 1 ジョブ 1 枚で
			// フル往復のオーバーヘッドに頭打ちされ 2 fps しか出なかった)。
			// ジョブの寿命は liveJobStreamSec 秒ぶんのフレーム数で区切り、視聴が
			// 続く限り Hub が次の連続ジョブへ透明に張り直す。
			out["live"] = true
			fps := liveDefaultFPS
			if v, ok := num("fps"); ok && v > 0 {
				fps = int(v)
			}
			fps = clampLiveFPS(fps)
			maxFrames := fps * liveJobStreamSec
			if v, ok := num("max_frames"); ok && v >= 1 {
				maxFrames = int(v)
			}
			out["live_options"] = map[string]any{"fps": fps, "max_frames": maxFrames}
		}
		return "std.desktop.screenshot", out, true
	case "window_elements":
		out["window_id"] = str("window_id")
		return "std.desktop.elements", out, true
	case "clipboard_get":
		return "std.clipboard.get", out, true
	case "clipboard_set":
		out["text"] = str("text")
		return "std.clipboard.set", out, true
	case "window_state":
		out["window_id"] = str("window_id")
		out["action"] = str("action")
		for _, k := range []string{"x", "y", "width", "height"} {
			if v, ok := num(k); ok {
				out[k] = int(v)
			}
		}
		if f, ok := args["force"].(bool); ok && f {
			out["force"] = true
		}
		return "std.desktop.window", out, true
	case "file_read":
		// Legacy file_read serves both files and directory listings; probe with
		// std.fs.stat first and switch to std.fs.read or std.fs.list on result.
		out["path"] = str("path")
		out["path_mode"] = "native"
		if v, ok := num("max_bytes"); ok && v > 0 {
			out["max_bytes"] = int64(v)
		}
		return "std.fs.stat", out, true
	case "file_delete":
		out["path"] = str("path")
		out["path_mode"] = "native"
		return "std.fs.delete", out, true
	case "file_push":
		out["path"] = str("path")
		out["path_mode"] = "native"
		out["content"] = map[string]any{"direction": "download"}
		if v, ok := num("max_bytes"); ok && v > 0 {
			out["max_bytes"] = int64(v)
		}
		return "std.fs.read", out, true
	case "file_write":
		data, _ := base64.StdEncoding.DecodeString(str("data"))
		out["path"] = str("path")
		out["path_mode"] = "native"
		out["content"] = map[string]any{
			"direction": "upload", "size": len(data), "sha256": snp.SHA256Ref(data), "mime_type": "application/octet-stream",
		}
		ifMatch := strings.ToLower(strings.TrimSpace(str("if_match")))
		if ifMatch == "" {
			out["if_mode"] = "create_only"
		} else {
			out["if_mode"] = "if_match"
			out["if_match"] = "sha256:" + ifMatch
		}
		return "std.fs.write", out, true
	case "file_pull":
		size, _ := num("size")
		sha := strings.ToLower(strings.TrimPrefix(str("sha256"), "sha256:"))
		out["path"] = str("path")
		out["path_mode"] = "native"
		out["content"] = map[string]any{
			"direction": "upload", "size": int64(size), "sha256": "sha256:" + sha, "mime_type": "application/octet-stream",
		}
		ifMatch := strings.ToLower(strings.TrimSpace(str("if_match")))
		if ifMatch != "" {
			out["if_mode"] = "if_match"
			out["if_match"] = "sha256:" + ifMatch
		} else {
			out["if_mode"] = "create_only"
		}
		return "std.fs.write", out, true
	case "input":
		winID := str("window_id")
		op := "std.input.send"
		if isSpecialScreen(winID) {
			op = "std.input.send_screen"
			out["screen"] = winID
		} else {
			out["window_id"] = winID
		}
		if c := str("capture_id"); c != "" {
			out["capture_id"] = c
		}
		if el := str("element_id"); el != "" {
			out["element_id"] = el
		}
		if cm := str("coord_mode"); cm != "" {
			out["coord_mode"] = cm
		}
		var actions []any
		if list, ok := args["actions"].([]any); ok {
			for _, it := range list {
				if m, ok := it.(map[string]any); ok {
					if conv, ok := snpInputAction(m); ok {
						actions = append(actions, conv)
					}
				}
			}
		} else if conv, ok := snpInputAction(args); ok {
			actions = append(actions, conv)
		}
		if len(actions) == 0 {
			return "", nil, false
		}
		out["actions"] = actions
		return op, out, true
	}
	return "", nil, false
}

// splitChordParts splits legacy key strings/arrays into individual key parts
// (e.g. "ctrl+c" or ["ctrl","shift","c"] -> ["ctrl","shift","c"]).
func splitChordParts(keys []string) []string {
	var parts []string
	for _, k := range keys {
		for _, p := range strings.Split(strings.ToLower(k), "+") {
			p = strings.TrimSpace(p)
			if p != "" {
				parts = append(parts, p)
			}
		}
	}
	return parts
}

// snpInputAction converts one legacy action object to the SNP input_action shape.
func snpInputAction(a map[string]any) (map[string]any, bool) {
	s := func(k string) string { v, _ := a[k].(string); return v }
	n := func(k string) (float64, bool) { v, ok := a[k].(float64); return v, ok }
	kind := strings.ToLower(s("action"))
	if kind == "" {
		kind = strings.ToLower(s("type"))
	}
	alias := map[string]string{
		"mouse_move": "move", "tap": "click", "double_tap": "double_click",
		"key_press": "key", "keys": "key", "text": "type_text",
	}
	if k, ok := alias[kind]; ok {
		kind = k
	}
	out := map[string]any{"kind": kind}
	// coordinates: legacy "at"/"to" or x/y/x1/y1/x2/y2
	if at, ok := a["at"].(map[string]any); ok {
		if x, ok1 := at["x"].(float64); ok1 {
			out["x"] = x
		}
		if y, ok1 := at["y"].(float64); ok1 {
			out["y"] = y
		}
	}
	if to, ok := a["to"].(map[string]any); ok {
		if x, ok1 := to["x"].(float64); ok1 {
			if kind == "drag" || kind == "swipe" {
				out["x2"] = x
			} else {
				out["x"] = x
			}
		}
		if y, ok1 := to["y"].(float64); ok1 {
			if kind == "drag" || kind == "swipe" {
				out["y2"] = y
			} else {
				out["y"] = y
			}
		}
	}
	for _, k := range []string{"x", "y", "x1", "y1", "x2", "y2"} {
		if v, ok := n(k); ok {
			out[k] = v
		}
	}
	if kind == "drag" || kind == "swipe" {
		if _, ok := out["x1"]; !ok {
			if x, ok := out["x"]; ok {
				out["x1"] = x
			}
			if y, ok := out["y"]; ok {
				out["y1"] = y
			}
			delete(out, "x")
			delete(out, "y")
		}
	}
	if b := strings.ToLower(s("button")); b != "" {
		out["button"] = b
	}
	switch kind {
	case "key":
		var raw []string
		if k := s("key"); k != "" {
			raw = []string{k}
		} else if ks, ok := a["keys"].([]any); ok && len(ks) > 0 {
			for _, kv := range ks {
				if str, ok := kv.(string); ok {
					raw = append(raw, str)
				}
			}
		} else if ks := s("keys"); ks != "" {
			raw = []string{ks}
		}
		parts := splitChordParts(raw)
		if len(parts) == 1 {
			out["key"] = parts[0]
		} else if len(parts) > 1 {
			// SNP key is single-key only: expand chords into key_down/key/ key_up.
			out["_chord_parts"] = parts
		} else {
			out["key"] = ""
		}
	case "key_down", "key_up":
		var raw []string
		if k := s("key"); k != "" {
			raw = []string{k}
		} else if ks, ok := a["keys"].([]any); ok {
			for _, kv := range ks {
				if str, ok := kv.(string); ok {
					raw = append(raw, str)
				}
			}
		} else if ks := s("keys"); ks != "" {
			raw = []string{ks}
		}
		parts := splitChordParts(raw)
		out["keys"] = parts
	case "type_keys":
		ks := s("keys")
		if ks == "" {
			ks = s("text")
		}
		out["keys"] = ks
		if d, ok := n("delay_ms"); ok {
			out["delay_ms"] = int(d)
		}
	case "type_text":
		out["text"] = s("text")
	case "paste":
		if t := s("text"); t != "" {
			out["text"] = t
		}
		if d := s("data_base64"); d != "" {
			out["data_base64"] = d
		}
		if c := s("charset"); c != "" && s("data_base64") != "" {
			out["charset"] = c
		}
		if rb, ok := a["restore_clipboard"].(bool); ok {
			out["restore_clipboard"] = rb
		}
	case "long_press":
		if d, ok := n("duration_ms"); ok {
			out["duration_ms"] = int(d)
		} else if d, ok := n("ms"); ok {
			out["duration_ms"] = int(d)
		}
	case "wait":
		if ms, ok := n("ms"); ok {
			out["ms"] = int(ms)
		} else if d, ok := n("duration_ms"); ok {
			out["ms"] = int(d)
		}
	case "drag", "swipe":
		if d, ok := n("duration_ms"); ok {
			out["duration_ms"] = int(d)
		}
	case "pinch":
		if v, ok := n("scale"); ok {
			out["scale"] = v
		}
		if d, ok := n("duration_ms"); ok {
			out["duration_ms"] = int(d)
		}
	case "mouse_move_rel":
		if v, ok := n("dx"); ok {
			out["dx"] = int(v)
		}
		if v, ok := n("dy"); ok {
			out["dy"] = int(v)
		}
	case "scroll":
		// Legacy positive delta_y = wheel up; SNP positive delta_y = down.
		if v, ok := n("delta_y"); ok {
			out["delta_y"] = int(-v)
		} else if v, ok := n("dy"); ok {
			out["delta_y"] = int(-v)
		}
		if v, ok := n("delta_x"); ok {
			out["delta_x"] = int(v)
		} else if v, ok := n("dx"); ok {
			out["delta_x"] = int(v)
		}
	case "system_action":
		act := s("action")
		if act == "" || act == "system_action" {
			act = s("name")
		}
		if act == "" {
			act = s("key")
		}
		out["action"] = act
	}
	return out, true
}

// snpExpandChords turns "_chord_parts" placeholders into SNP key_down/key_up
// pairs around the action (and drops unknown helper fields).
func snpExpandChords(actions []any) []any {
	var out []any
	for _, it := range actions {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		parts, hasChord := m["_chord_parts"].([]string)
		delete(m, "_chord_parts")
		if !hasChord || len(parts) == 0 {
			delete(m, "_chord_mods")
			out = append(out, m)
			continue
		}
		last := parts[len(parts)-1]
		if len(parts) == 1 {
			m["kind"] = "key"
			m["key"] = last
			delete(m, "keys")
			out = append(out, m)
			continue
		}
		mods := make([]any, 0, len(parts)-1)
		for _, p := range parts[:len(parts)-1] {
			mods = append(mods, p)
		}
		m["kind"] = "key"
		m["key"] = last
		delete(m, "keys")
		out = append(out, map[string]any{"kind": "key_down", "keys": mods})
		out = append(out, m)
		out = append(out, map[string]any{"kind": "key_up", "keys": mods})
	}
	return out
}

// ---- SNPeng legacy job creation & poll ----

// snpBuildActor derives the SNP actor from the requester principal.
func (h *Hub) snpBuildActor(requesterID string, node *snpNode) *snp.Actor {
	var name, kind string
	if h.db.QueryRow(`SELECT name,kind FROM principals WHERE id=?`, requesterID).Scan(&name, &kind) != nil {
		return &snp.Actor{Label: "unknown", Kind: "system"}
	}
	a := &snp.Actor{Label: name, Kind: "human"}
	switch kind {
	case "ai":
		a.Kind = "ai"
		a.Label = "AI: " + name
		if node != nil && node.Features["std.input.overlay"] {
			a.Overlay = true
		}
	case "device":
		a.Kind = "automation"
	}
	if len(a.Label) > 64 {
		a.Label = a.Label[:64]
	}
	return a
}

// snpEnsureJob creates the snp_jobs transport row for a queued legacy job when
// its operation is approved for the node's manifest. Returns nil when the job
// cannot be delivered yet (no mapping / operation not approved).
func (h *Hub) snpEnsureJob(node *snpNode, jobID, kind, rawArgs, requesterID string, timeout int64, now int64) *snpJob {
	if j, err := h.snpLoadJob(jobID); err == nil {
		return j
	}
	var a jobArgs
	if json.Unmarshal([]byte(rawArgs), &a) != nil {
		return nil
	}
	op, snpArgs, ok := snpLegacyToSNP(kind, a.Args)
	if !ok {
		return nil
	}
	if op == "std.input.send" || op == "std.input.send_screen" {
		if acts, ok := snpArgs["actions"].([]any); ok {
			snpArgs["actions"] = snpExpandChords(acts)
		}
	}
	_, opHash, approved := h.snpApprovedOperation(node.ID, op)
	if !approved {
		return nil
	}
	argsJSON, _ := json.Marshal(snpArgs)
	actorJSON, _ := json.Marshal(h.snpBuildActor(requesterID, node))
	if timeout <= 0 {
		timeout = h.setting("job_timeout_default_sec")
	}
	res, err := h.db.Exec(`INSERT OR IGNORE INTO snp_jobs(id,node_id,operation,operation_hash,args,actor,state,timeout_sec,ack_within_sec,created_at,updated_at)
		VALUES(?,?,?,?,?,?,'queued',?,30,?,?)`, jobID, node.ID, op, opHash, string(argsJSON), string(actorJSON), timeout, now, now)
	if err != nil {
		return nil
	}
	if n, _ := res.RowsAffected(); n == 1 && kind == "file_write" {
		// std.fs.write downloads its content from GET /content before ack strips
		// jobs.args: persist the base64 payload now as the job's content source.
		if b64s, _ := a.Args["data"].(string); b64s != "" {
			if data, derr := base64.StdEncoding.DecodeString(b64s); derr == nil {
				if werr := os.WriteFile(h.snpContentPath(jobID), data, 0o600); werr == nil {
					_, _ = h.db.Exec(`UPDATE snp_jobs SET download_total=?,download_offset=0 WHERE id=?`, int64(len(data)), jobID)
				}
			}
		}
	}
	j, _ := h.snpLoadJob(jobID)
	return j
}

// snpQueuedHint explains why a queued job is not being dispatched to an SNP
// node: the mapped manifest operation is not approved (or not declared).
// Returns "" when the job is not an SNP job, is already deliverable, or the
// node is not an SNP node.
func (h *Hub) snpQueuedHint(device, jobID string) string {
	if device == "" || jobID == "" {
		return ""
	}
	var nodeID string
	if h.db.QueryRow(`SELECT node_id FROM snp_nodes WHERE node_id=? AND status='active'`, device).Scan(&nodeID) != nil {
		return ""
	}
	var kind, rawArgs string
	if h.db.QueryRow(`SELECT kind,args FROM jobs WHERE id=?`, jobID).Scan(&kind, &rawArgs) != nil {
		return ""
	}
	var a jobArgs
	if json.Unmarshal([]byte(rawArgs), &a) != nil {
		return ""
	}
	op, _, ok := snpLegacyToSNP(kind, a.Args)
	if !ok {
		return ""
	}
	var status string
	err := h.db.QueryRow(`SELECT status FROM snp_manifest_ops WHERE node_id=? AND name=?`, nodeID, op).Scan(&status)
	switch {
	case err == sql.ErrNoRows:
		return fmt.Sprintf("端末 %s はこの操作 (%s) をマニフェストに宣言していないため実行できません。", nodeID, op)
	case err != nil:
		return ""
	case status == "approved":
		return ""
	case status == "denied" || status == "rejected":
		return fmt.Sprintf("この操作 (%s) は持ち主が拒否しています (status=%s)。承認し直すには: `shubctl snp approve-ops %s %s`", op, status, nodeID, op)
	default:
		return fmt.Sprintf("この操作 (%s) は端末のマニフェストで未承認 (status=%s) のため実行されていません。持ち主が承認すると実行されます: `shubctl snp approve-ops %s %s`", op, status, nodeID, op)
	}
}

// snpExclusiveHeld reports whether the exclusive lock group of job j is held
// by another leased/running job on the same node.
func (h *Hub) snpExclusiveHeld(j *snpJob) bool {
	opJSON, _, ok := h.snpApprovedOperation(j.NodeID, j.Operation)
	if !ok {
		return false
	}
	var op struct {
		Exclusive *string `json:"exclusive"`
	}
	if json.Unmarshal([]byte(opJSON), &op) != nil || op.Exclusive == nil || *op.Exclusive == "" {
		return false
	}
	group := *op.Exclusive
	rows, err := h.db.Query(`SELECT operation,target_id FROM snp_jobs WHERE node_id=? AND state IN('leased','running') AND id<>?`, j.NodeID, j.ID)
	if err != nil {
		return false
	}
	type other struct {
		op     string
		target sql.NullString
	}
	var others []other
	for rows.Next() {
		var o other
		if rows.Scan(&o.op, &o.target) == nil {
			others = append(others, o)
		}
	}
	rows.Close()
	for _, o := range others {
		if (o.target.Valid != j.TargetID.Valid) || (o.target.Valid && o.target.String != j.TargetID.String) {
			continue // different lock key scope
		}
		opj, _, ok := h.snpApprovedOperation(j.NodeID, o.op)
		if !ok {
			continue
		}
		var oo struct {
			Exclusive *string `json:"exclusive"`
		}
		if json.Unmarshal([]byte(opj), &oo) == nil && oo.Exclusive != nil && *oo.Exclusive == group {
			return true
		}
	}
	return false
}

// snpCollectDeliverable syncs queued legacy jobs into snp_jobs, expires stale
// leases and collects cancellations.
func (h *Hub) snpCollectDeliverable(node *snpNode, now int64) (jobs []snp.Job, cancel []string) {
	// 1. legacy jobs cancelled while still queued → close snp_jobs rows too.
	_, _ = h.db.Exec(`UPDATE snp_jobs SET state='cancelled',updated_at=? WHERE node_id=? AND state='queued' AND id IN (SELECT id FROM jobs WHERE device_id=? AND state='cancelled')`, now, node.ID, node.ID)
	// 2. queued legacy jobs → snp_jobs rows
	rows, err := h.db.Query(`SELECT j.id,j.kind,j.args,j.requester_id,coalesce(json_extract(j.args,'$.timeout_sec'),0)
		FROM jobs j LEFT JOIN snp_jobs s ON s.id=j.id
		WHERE j.device_id=? AND j.state='queued' AND s.id IS NULL ORDER BY j.rowid`, node.ID)
	if err == nil {
		type cand struct {
			id, kind, args, requester string
			timeout                   int64
		}
		var list []cand
		for rows.Next() {
			var c cand
			if rows.Scan(&c.id, &c.kind, &c.args, &c.requester, &c.timeout) == nil {
				list = append(list, c)
			}
		}
		rows.Close()
		for _, c := range list {
			h.snpEnsureJob(node, c.id, c.kind, c.args, c.requester, c.timeout, now)
		}
	}
	// 3. leases whose ack deadline passed go back to queued (eligible redispatch)
	_, _ = h.db.Exec(`UPDATE snp_jobs SET state='queued',delivered_at=0,ack_deadline=0,updated_at=? WHERE node_id=? AND state='leased' AND ack_deadline>0 AND ack_deadline<=?`, now, node.ID, now)
	// 4. cancellations: legacy jobs.running with cancel=1, or snp_jobs.cancel=1 not yet delivered
	crows, err := h.db.Query(`SELECT s.id FROM snp_jobs s JOIN jobs j ON j.id=s.id
		WHERE s.node_id=? AND s.cancel<>2 AND ((s.cancel=1) OR (j.cancel=1 AND j.state IN('queued','running')))`, node.ID)
	if err == nil {
		var ids []string
		for crows.Next() {
			var id string
			if crows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		crows.Close()
		for _, id := range ids {
			cancel = append(cancel, id)
			_, _ = h.db.Exec(`UPDATE snp_jobs SET cancel=2,updated_at=? WHERE id=?`, now, id)
			_, _ = h.db.Exec(`UPDATE jobs SET cancel=2 WHERE id=?`, id)
		}
	}
	// 5. deliverable queued snp_jobs (respecting exclusive locks)
	srows, err := h.db.Query(`SELECT `+snpJobCols+` FROM snp_jobs WHERE node_id=? AND state='queued' ORDER BY created_at, rowid`, node.ID)
	if err == nil {
		var cands []*snpJob
		for srows.Next() {
			if j, err := scanSnpJob(srows); err == nil {
				cands = append(cands, j)
			}
		}
		srows.Close()
		deliveredGroups := map[string]bool{}
		for _, j := range cands {
			if h.snpExclusiveHeld(j) {
				continue
			}
			opJSON, _, ok := h.snpApprovedOperation(node.ID, j.Operation)
			if !ok {
				continue
			}
			var ex struct {
				Exclusive *string `json:"exclusive"`
			}
			if json.Unmarshal([]byte(opJSON), &ex) == nil && ex.Exclusive != nil && *ex.Exclusive != "" {
				key := *ex.Exclusive
				if deliveredGroups[key] {
					continue
				}
				deliveredGroups[key] = true
			}
			ackWithin := j.AckWithinSec
			if ackWithin <= 0 {
				ackWithin = 30
			}
			res, err := h.db.Exec(`UPDATE snp_jobs SET state='leased',delivered_at=?,ack_deadline=?,updated_at=? WHERE id=? AND state='queued'`,
				now, now+ackWithin, now, j.ID)
			if err != nil {
				continue
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			var args map[string]any
			_ = json.Unmarshal([]byte(j.ArgsJSON), &args)
			var actor *snp.Actor
			if j.ActorJSON != "" {
				var a snp.Actor
				if json.Unmarshal([]byte(j.ActorJSON), &a) == nil {
					actor = &a
				}
			}
			job := snp.Job{
				ID: j.ID, Operation: j.Operation, OperationHash: j.OperationHash,
				Args: args, TimeoutSec: j.TimeoutSec, AckWithinSec: ackWithin, Actor: actor,
			}
			if j.TargetID.Valid {
				s := j.TargetID.String
				job.TargetID = &s
			}
			jobs = append(jobs, job)
		}
	}
	return jobs, cancel
}

// snpCancelQueuedWhenStopped cancels queued jobs while the node (or the Hub)
// is stopped so nothing is delivered during a stop.
func (h *Hub) snpCancelQueuedWhenStopped(node *snpNode, now int64) {
	// Sync first so queued legacy jobs exist in snp_jobs.
	rows, err := h.db.Query(`SELECT j.id,j.kind,j.args,j.requester_id,coalesce(json_extract(j.args,'$.timeout_sec'),0)
		FROM jobs j LEFT JOIN snp_jobs s ON s.id=j.id WHERE j.device_id=? AND j.state='queued' AND s.id IS NULL`, node.ID)
	if err == nil {
		type cand struct {
			id, kind, args, requester string
			timeout                   int64
		}
		var list []cand
		for rows.Next() {
			var c cand
			if rows.Scan(&c.id, &c.kind, &c.args, &c.requester, &c.timeout) == nil {
				list = append(list, c)
			}
		}
		rows.Close()
		for _, c := range list {
			h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE id=? AND state='queued'`, now, c.id)
			h.onTerminalTransfer(c.id)
			h.emit(resJobsPfx+c.id, c.requester)
			h.publishJobEvent(c.id)
		}
	}
	_, _ = h.db.Exec(`UPDATE snp_jobs SET state='cancelled',updated_at=? WHERE node_id=? AND state='queued'`, now, node.ID)
	_, _ = h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE device_id=? AND state='queued'`, now, node.ID)
}

// snpJobsPoll is GET /node/v0/jobs.
func (h *Hub) snpJobsPoll(c *snpCtx) {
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
		h.sweepJobs()
		now := c.now.Unix()
		node, err := h.snpLoadNode(c.node.ID)
		if err != nil {
			c.writeError(401, "AUT201", "node no longer exists")
			return
		}
		// While stopped no job may be delivered; queued jobs are cancelled
		// (matching the legacy dispatch semantics the tests rely on).
		if h.stopped(node.ID) || node.Stopped {
			h.snpCancelQueuedWhenStopped(node, now)
		} else {
			jobs, cancel := h.snpCollectDeliverable(node, now)
			if len(jobs) > 0 || len(cancel) > 0 {
				if jobs == nil {
					jobs = []snp.Job{}
				}
				if cancel == nil {
					cancel = []string{}
				}
				c.json(200, snp.JobsPollResponse{Jobs: jobs, Cancel: cancel})
				return
			}
		}
		changed := h.wait()
		select {
		case <-changed:
		case <-timer.C:
			c.empty(204)
			return
		case <-c.r.Context().Done():
			c.empty(204)
			return
		case <-time.After(250 * time.Millisecond):
			// Re-check even without a wake signal (e.g. legacy job creation).
		}
	}
}

// snpLoadNodeJob loads a snp job owned by the authenticated node.
func (c *snpCtx) loadJob() *snpJob {
	j, err := c.h.snpLoadJob(c.pathID())
	if err != nil || j.NodeID != c.node.ID {
		c.writeError(404, "TRN106", "unknown job_id")
		return nil
	}
	return j
}

func (h *Hub) snpCancelRequested(j *snpJob) bool {
	if j.Cancel == 1 || j.Cancel == 2 {
		return true
	}
	var cancel int
	if h.db.QueryRow(`SELECT cancel FROM jobs WHERE id=?`, j.ID).Scan(&cancel) == nil && cancel == 1 {
		return true
	}
	return false
}

// ---- POST /node/v0/jobs/{id}/ack ----

func (h *Hub) snpJobAck(c *snpCtx) {
	j := c.loadJob()
	if j == nil {
		return
	}
	var in struct {
		Accepted bool             `json:"accepted"`
		Error    *snp.ErrorObject `json:"error"`
	}
	if err := json.Unmarshal(c.plain, &in); err != nil {
		c.writeError(400, "TRN101", "invalid ack JSON")
		return
	}
	now := c.now.Unix()
	// Cancel wins over ack.
	if h.snpCancelRequested(j) && j.State != "succeeded" && j.State != "failed" && j.State != "unknown" {
		c.writeError(409, "JOB505", "job was cancelled before ack")
		return
	}
	if j.State == "leased" && j.AckDeadline > 0 && j.AckDeadline < now {
		_, _ = h.db.Exec(`UPDATE snp_jobs SET state='queued',delivered_at=0,ack_deadline=0,updated_at=? WHERE id=? AND state='leased'`, now, j.ID)
		c.writeError(409, "JOB506", "ack deadline passed")
		return
	}
	if j.State != "leased" {
		c.writeError(409, "TRN107", "job is not awaiting ack")
		return
	}
	if !in.Accepted {
		obj := snp.ErrorObjectFromCode("OPS709", "ack rejected")
		if in.Error != nil && in.Error.Code != "" {
			obj = snp.ErrorObjectFromCode(in.Error.Code, in.Error.Detail)
		}
		_, _ = h.db.Exec(`UPDATE snp_jobs SET state='failed',result_state='failed',error_json=?,updated_at=? WHERE id=?`, mustJSON(obj), now, j.ID)
		h.flushLiveProgress(j.ID)
		h.snpFinishLegacyFailure(j, &obj)
		c.empty(204)
		return
	}
	deadline := now + j.TimeoutSec + h.setting("agent_offline_stop_sec")
	res, err := h.db.Exec(`UPDATE snp_jobs SET state='running',acked_at=?,lease_at=?,updated_at=? WHERE id=? AND state='leased'`, now, now, now, j.ID)
	if err != nil {
		c.writeError(500, "SYS803", "ack could not be stored")
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		c.writeError(409, "JOB505", "job state changed")
		return
	}
	// Mirror the legacy dispatch state transition (strip args, set deadline).
	var kind, rawArgs string
	var requester string
	if h.db.QueryRow(`SELECT kind,args,requester_id FROM jobs WHERE id=?`, j.ID).Scan(&kind, &rawArgs, &requester) == nil {
		var a jobArgs
		_ = json.Unmarshal([]byte(rawArgs), &a)
		var keptArgs map[string]any
		if kind == "screenshot" {
			if live, _ := a.Args["live"].(bool); live {
				keptArgs = map[string]any{"live": true}
			}
		}
		kept, _ := json.Marshal(jobArgs{Access: a.Access, Args: keptArgs, Timeout: a.Timeout})
		_, _ = h.db.Exec(`UPDATE jobs SET state='running',args=?,deadline=?,updated_at=? WHERE id=? AND state='queued'`, string(kept), deadline, now, j.ID)
	}
	c.empty(204)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ---- POST /node/v0/jobs/{id}/events ----

func (h *Hub) snpJobEvents(c *snpCtx) {
	j := c.loadJob()
	if j == nil {
		return
	}
	var in struct {
		Events []snp.JobEvent `json:"events"`
	}
	dec := json.NewDecoder(strings.NewReader(string(c.plain)))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil || len(in.Events) == 0 || len(in.Events) > 256 {
		c.writeError(400, "TRN101", "events must contain 1..256 entries")
		return
	}
	now := c.now.Unix()
	if j.State == "leased" {
		// events before ack are a protocol violation
		c.writeError(409, "TRN107", "job has not been acked")
		return
	}
	if j.State == "succeeded" || j.State == "failed" || j.State == "cancelled" || j.State == "unknown" {
		// After a result is accepted, only duplicates up to the accepted last_seq are tolerated.
		for _, e := range in.Events {
			if e.Seq > j.LastSeq {
				c.writeErrorLastSeq(409, "JOB501", "events beyond accepted result last_seq", j.LastSeq)
				return
			}
		}
		c.json(200, map[string]any{"last_seq": j.LastSeq, "cancel": h.snpCancelRequested(j)})
		return
	}
	// Validate event shape.
	for _, e := range in.Events {
		if e.Seq < 1 || e.Type == "" {
			c.writeError(400, "TRN101", "event seq/type invalid")
			return
		}
		switch e.Type {
		case "output":
			if e.Stream != "stdout" && e.Stream != "stderr" {
				c.writeError(400, "TRN101", "output event requires stream stdout|stderr")
				return
			}
			if e.Encoding == "" {
				e.Encoding = "utf8"
			}
			if e.Encoding != "utf8" && e.Encoding != "base64" {
				c.writeError(400, "TRN101", "encoding must be utf8 or base64")
				return
			}
		case "progress", "log", "model_delta":
		default:
			c.writeError(400, "TRN101", "unknown event type")
			return
		}
	}
	// Gap check (atomic): process in order; duplicates ignored; a seq beyond
	// last_seq+1 rejects the whole batch.
	last := j.LastSeq
	type accepted struct {
		ev  snp.JobEvent
		raw string
	}
	var batch []accepted
	for _, e := range in.Events {
		if e.Seq <= last {
			continue // duplicate (idempotent)
		}
		if e.Seq != last+1 {
			c.writeErrorLastSeq(409, "JOB501", "sequence gap", j.LastSeq)
			return
		}
		last = e.Seq
		batch = append(batch, accepted{e, mustJSON(e)})
	}
	tx, err := h.db.Begin()
	if err != nil {
		c.writeError(500, "SYS803", "events could not be stored")
		return
	}
	defer tx.Rollback()
	for _, b := range batch {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO snp_job_events(job_id,seq,type,stream,payload) VALUES(?,?,?,?,?)`,
			j.ID, b.ev.Seq, b.ev.Type, b.ev.Stream, b.raw); err != nil {
			c.writeError(500, "SYS803", "events could not be stored")
			return
		}
		if b.ev.Type == "output" {
			data := []byte(b.ev.Data)
			if b.ev.Encoding == "base64" {
				if dec, derr := base64.StdEncoding.DecodeString(b.ev.Data); derr == nil {
					data = dec
				}
			}
			if len(data) > 0 {
				if _, err := tx.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,?,?,?)`,
					j.ID, b.ev.Seq, b.ev.Stream, data); err != nil {
					c.writeError(500, "SYS803", "output could not be stored")
					return
				}
			}
		}
	}
	if _, err := tx.Exec(`UPDATE snp_jobs SET last_seq=?,lease_at=?,updated_at=? WHERE id=?`, last, now, now, j.ID); err != nil {
		c.writeError(500, "SYS803", "events could not be stored")
		return
	}
	if err := tx.Commit(); err != nil {
		c.writeError(500, "SYS803", "events could not be stored")
		return
	}
	// Server-side head-drop for commands beyond job_output_max_bytes.
	h.snpTrimJobOutput(j.ID)
	c.json(200, map[string]any{"last_seq": last, "cancel": h.snpCancelRequested(j)})
}

func (c *snpCtx) writeErrorLastSeq(status int, code, detail string, lastSeq int64) {
	obj := snp.ErrorObjectFromCode(code, detail)
	obj.LastSeq = &lastSeq
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respond(status, "application/json", b, nil)
}

func (h *Hub) snpTrimJobOutput(jobID string) {
	var kind string
	if h.db.QueryRow(`SELECT kind FROM jobs WHERE id=?`, jobID).Scan(&kind) != nil {
		return
	}
	limit := h.setting("job_output_max_bytes")
	if kind != "command" {
		limit = max(h.setting("screenshot_max_bytes"), h.setting("device_file_max_bytes"))*4/3 + 4096
	}
	for {
		var total, first int64
		if h.db.QueryRow(`SELECT coalesce(sum(length(data)),0),coalesce(min(seq),0) FROM job_output WHERE job_id=?`, jobID).Scan(&total, &first) != nil {
			return
		}
		if total <= limit {
			return
		}
		if kind != "command" {
			return
		}
		h.db.Exec(`DELETE FROM job_output WHERE job_id=? AND seq=?`, jobID, first)
		h.db.Exec(`UPDATE snp_jobs SET server_truncated=1 WHERE id=?`, jobID)
		h.db.Exec(`UPDATE jobs SET truncated=1 WHERE id=?`, jobID)
	}
}

// ---- POST /node/v0/jobs/{id}/result ----

func (h *Hub) snpJobResult(c *snpCtx) {
	j := c.loadJob()
	if j == nil {
		return
	}
	rawVal, err := snp.DecodeJSON(c.plain)
	if err != nil {
		c.writeError(400, "TRN101", "invalid result JSON")
		return
	}
	root, ok := rawVal.(map[string]any)
	if !ok {
		c.writeError(400, "TRN101", "result must be an object")
		return
	}
	var res snp.JobResult
	if err := json.Unmarshal(c.plain, &res); err != nil {
		c.writeError(400, "TRN101", "invalid result JSON")
		return
	}
	switch res.State {
	case "succeeded", "unknown":
		if res.Error != nil {
			c.writeError(400, "TRN101", res.State+" must omit error")
			return
		}
	case "failed":
		if res.Error == nil || res.Error.Code == "" {
			c.writeError(400, "TRN101", "failed requires error")
			return
		}
	case "cancelled":
		if res.Error == nil || res.Error.Code != "JOB505" {
			c.writeError(400, "TRN101", "cancelled requires error.code JOB505")
			return
		}
	default:
		c.writeError(400, "TRN101", "state must be succeeded|failed|cancelled|unknown")
		return
	}
	jcs, _ := snp.JCS(root)
	replaySHA := snp.SHA256Ref(jcs)
	now := c.now.Unix()
	// Replay / conflict on an already-terminal job.
	if j.ResultState != "" {
		if j.ReplaySHA == replaySHA {
			c.empty(204)
			return
		}
		c.writeError(409, "TRN107", "conflicting result for the same job")
		return
	}
	lastSeq := int64(0)
	if res.LastSeq != nil {
		lastSeq = *res.LastSeq
	}
	if lastSeq > j.LastSeq {
		c.writeErrorLastSeq(409, "JOB501", "result.last_seq exceeds received events", j.LastSeq)
		return
	}
	if j.State != "running" {
		c.writeError(409, "TRN107", "job is not running")
		return
	}
	errJSON, outJSON := "", ""
	if res.Error != nil {
		errJSON = mustJSON(res.Error)
	}
	if res.Output != nil {
		outJSON = mustJSON(res.Output)
	}
	resJSON := mustJSON(res)
	res2, err := h.db.Exec(`UPDATE snp_jobs SET state=?,result_state=?,result_json=?,error_json=?,output_json=?,replay_sha=?,last_seq=?,updated_at=? WHERE id=? AND result_state=''`,
		res.State, res.State, resJSON, errJSON, outJSON, replaySHA, lastSeq, now, j.ID)
	if err != nil {
		c.writeError(500, "SYS803", "result could not be stored")
		return
	}
	if n, _ := res2.RowsAffected(); n != 1 {
		c.empty(204)
		return
	}
	// ライブ配信の最新 seq/時刻を確実に書き戻す (毎フレーム書かない代わりに終了時に flush)。
	h.flushLiveProgress(j.ID)
	h.snpFinishLegacy(j, &res)
	h.signal()
	c.empty(204)
}

// ---- /node/v0/jobs/{id}/content ----

// snpParseNodeRange parses `bytes <start>-<end>/<total>` or `bytes */0`.
func snpParseNodeRange(v string) (start, end, total int64, zero bool, ok bool) {
	v = strings.TrimSpace(v)
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, 0, false, false
	}
	rng, tot, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false, false
	}
	t, err := strconv.ParseInt(tot, 10, 64)
	if err != nil || t < 0 {
		return 0, 0, 0, false, false
	}
	if rng == "*" {
		if t != 0 {
			return 0, 0, 0, false, false
		}
		return 0, 0, 0, true, true
	}
	s, e, found := strings.Cut(rng, "-")
	if !found {
		return 0, 0, 0, false, false
	}
	si, err1 := strconv.ParseInt(s, 10, 64)
	ei, err2 := strconv.ParseInt(e, 10, 64)
	if err1 != nil || err2 != nil || si < 0 || ei < si || (t > 0 && ei >= t) {
		return 0, 0, 0, false, false
	}
	if t == 0 {
		return 0, 0, 0, false, false
	}
	return si, ei, t, false, true
}

// snpJobDirection returns the /content flow for the job: true when the Node
// uploads to the Server (PUT), false when the Node downloads (GET).
func snpJobDirection(j *snpJob) bool {
	switch j.Operation {
	case "std.fs.read", "std.desktop.screenshot":
		return true
	}
	return false
}

func (h *Hub) snpJobContent(c *snpCtx) {
	j := c.loadJob()
	if j == nil {
		return
	}
	if j.State != "running" && j.State != "leased" {
		c.writeError(409, "TRN107", "job is not active")
		return
	}
	if _, ok := h.transferAllowed(j.ID, j.NodeID); !ok {
		// Raw SNP jobs created through the admin API have no legacy jobs row;
		// they belong to the authenticated node only.
		var legacyCnt int
		_ = h.db.QueryRow(`SELECT count(*) FROM jobs WHERE id=?`, j.ID).Scan(&legacyCnt)
		if legacyCnt > 0 {
			c.writeError(403, "AUT205", "requester is not allowed to transfer for this job")
			return
		}
	}
	switch c.r.Method {
	case http.MethodHead:
		offset := j.UploadOffset
		if !snpJobDirection(j) {
			offset = j.DownloadOffset
		}
		c.respond(200, "", nil, map[string]string{"Node-Offset": strconv.FormatInt(offset, 10)})
	case http.MethodPut:
		h.snpContentPut(c, j)
	case http.MethodGet:
		h.snpContentGet(c, j)
	default:
		c.writeError(400, "TRN101", "method not allowed")
	}
}

func (h *Hub) snpContentPut(c *snpCtx, j *snpJob) {
	if !snpJobDirection(j) {
		c.writeError(409, "TRN107", "this job does not accept uploads")
		return
	}
	if j.Operation == "std.desktop.screenshot" && !h.snpIsLiveOnly(j) {
		// single screenshot upload is fine
	}
	data := c.plain
	if int64(len(data)) > h.snpChunkMax() {
		c.writeError(413, "TRN103", "chunk exceeds chunk_max_bytes")
		return
	}
	rangeHdr := strings.TrimSpace(c.header("Node-Range"))
	if rangeHdr == "" {
		c.writeError(400, "TRN101", "Node-Range is required on PUT /content")
		return
	}
	start, end, total, zero, ok := snpParseNodeRange(rangeHdr)
	if !ok {
		c.writeError(400, "TRN101", "malformed Node-Range")
		return
	}
	now := c.now.Unix()
	path := h.snpContentPath(j.ID)
	if zero {
		if len(data) != 0 {
			c.writeError(416, "DAT602", "zero-length content requires an empty body")
			return
		}
		_ = os.WriteFile(path, nil, 0o600)
		_, _ = h.db.Exec(`UPDATE snp_jobs SET upload_offset=0,upload_total=0,lease_at=?,updated_at=? WHERE id=?`, now, now, j.ID)
		c.empty(204)
		return
	}
	if j.UploadTotal >= 0 && j.UploadTotal != total {
		c.respondRangeError(416, "DAT602", "total does not match the declared content size", j.UploadOffset)
		return
	}
	chunkLen := end - start + 1
	if int64(len(data)) != chunkLen {
		c.respondRangeError(416, "DAT602", "body length does not match Node-Range", j.UploadOffset)
		return
	}
	if start > j.UploadOffset {
		c.respondRangeError(416, "DAT602", "gap before this chunk", j.UploadOffset)
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		c.writeError(500, "DAT606", "content file unavailable")
		return
	}
	defer f.Close()
	if start < j.UploadOffset {
		// idempotent re-send of an already stored range
		buf := make([]byte, chunkLen)
		if _, rerr := f.ReadAt(buf, start); rerr != nil || string(buf) != string(data) {
			c.respondRangeError(416, "DAT602", "re-sent range differs from stored bytes", j.UploadOffset)
			return
		}
		if end+1 >= total {
			c.empty(204)
		} else {
			c.empty(202)
		}
		return
	}
	if _, err := f.WriteAt(data, start); err != nil {
		c.writeError(500, "DAT606", "content write failed")
		return
	}
	_ = f.Sync()
	newOffset := end + 1
	if _, err := h.db.Exec(`UPDATE snp_jobs SET upload_offset=?,upload_total=?,lease_at=?,updated_at=? WHERE id=?`, newOffset, total, now, now, j.ID); err != nil {
		c.writeError(500, "DAT606", "content state could not be stored")
		return
	}
	if newOffset == total {
		// Verify declared full-file sha256 (args.content.sha256) when present.
		if declared := snpDeclaredContentSHA(j); declared != "" {
			f.Seek(0, io.SeekStart)
			hsh := sha256.New()
			if _, err := io.Copy(hsh, f); err != nil {
				c.writeError(500, "DAT606", "content verify failed")
				return
			}
			if "sha256:"+hex.EncodeToString(hsh.Sum(nil)) != declared {
				_ = os.Remove(path)
				_, _ = h.db.Exec(`UPDATE snp_jobs SET upload_offset=0,upload_total=-1 WHERE id=?`, j.ID)
				c.writeError(422, "DAT601", "full-file sha256 mismatch")
				return
			}
		}
		_, _ = h.db.Exec(`UPDATE snp_jobs SET upload_sha=? WHERE id=?`, snpDeclaredContentSHA(j), j.ID)
		c.empty(204)
		return
	}
	c.empty(202)
}

func snpDeclaredContentSHA(j *snpJob) string {
	var args struct {
		Content struct {
			SHA string `json:"sha256"`
		} `json:"content"`
	}
	_ = json.Unmarshal([]byte(j.ArgsJSON), &args)
	return args.Content.SHA
}

func (c *snpCtx) respondRangeError(status int, code, detail string, offset int64) {
	obj := snp.ErrorObjectFromCode(code, detail)
	b, _ := json.Marshal(snp.ErrorEnvelope{Error: obj})
	c.respond(status, "application/json", b, map[string]string{"Node-Offset": strconv.FormatInt(offset, 10)})
}

// snpDownloadSource returns the local file, total size and mime of data the
// Server sends to the Node for an upload-direction job (std.fs.write).
func (h *Hub) snpDownloadSource(j *snpJob) (path string, size int64, ok bool) {
	var kind string
	if err := h.db.QueryRow(`SELECT kind FROM jobs WHERE id=?`, j.ID).Scan(&kind); err != nil {
		// Raw SNP job (no legacy jobs row): std.fs.write content is pre-staged
		// at snpContentPath when the job is created.
		p := h.snpContentPath(j.ID)
		if fi, serr := os.Stat(p); serr == nil {
			return p, fi.Size(), true
		}
		return "", 0, false
	}
	if kind == "file_pull" {
		t, err := h.getTransfer(j.ID)
		if err != nil || t.FileID == "" {
			return "", 0, false
		}
		u, err := h.getUpload(t.FileID)
		if err != nil || !u.Complete {
			return "", 0, false
		}
		return h.filePath(u.ID), u.Size, true
	}
	if kind == "file_write" {
		path := h.snpContentPath(j.ID)
		fi, err := os.Stat(path)
		if err != nil {
			return "", 0, false
		}
		return path, fi.Size(), true
	}
	return "", 0, false
}

func (h *Hub) snpContentGet(c *snpCtx, j *snpJob) {
	if snpJobDirection(j) {
		c.writeError(409, "TRN107", "this job does not serve downloads")
		return
	}
	path, size, ok := h.snpDownloadSource(j)
	if !ok {
		c.writeError(404, "TRN106", "no downloadable content for this job")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		c.writeError(404, "TRN106", "content file missing")
		return
	}
	defer f.Close()
	start, end := int64(0), size-1
	rangeHdr := strings.TrimSpace(c.header("Node-Range"))
	if rangeHdr != "" {
		s, e, total, zero, okr := snpParseNodeRange(rangeHdr)
		if !okr || zero {
			c.respondRangeError(416, "DAT602", "malformed Node-Range", size)
			return
		}
		if total != size || s >= size {
			c.respondRangeError(416, "DAT602", "range is not satisfiable", size)
			return
		}
		start, end = s, e
	} else if size > h.snpChunkMax() {
		c.writeError(413, "TRN103", "file exceeds chunk_max_bytes; request a Node-Range")
		return
	}
	if end >= size {
		end = size - 1
	}
	length := end - start + 1
	buf := make([]byte, length)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		c.writeError(500, "DAT606", "content read failed")
		return
	}
	now := c.now.Unix()
	_, _ = h.db.Exec(`UPDATE snp_jobs SET download_total=?,download_offset=?,lease_at=?,updated_at=? WHERE id=?`, size, end+1, now, now, j.ID)
	nodeRange := "bytes " + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10) + "/" + strconv.FormatInt(size, 10)
	extra := map[string]string{"Node-Range": nodeRange}
	if c.e2ee {
		// E2EE mode: 200 OK with ciphertext (respond encrypts), no Content-Range.
		c.respond(200, "application/octet-stream", buf, extra)
		return
	}
	status := 200
	if rangeHdr != "" {
		status = 206
		extra["Content-Range"] = nodeRange
	}
	c.respond(status, "application/octet-stream", buf, extra)
}

// ---- POST /node/v0/jobs/{id}/live ----

// liveJobProgress keeps the newest live frame seq/time of one streaming job in
// memory. POST /jobs/{id}/live used to UPDATE snp_jobs on every accepted frame;
// at 60 fps that is 60+ writes/s on the single SQLite connection. The newest
// values live here, the row is written back at most once per second (and when
// the job reaches a terminal state).
type liveJobProgress struct {
	seq, at       int64
	flushedSeq    int64
	flushedAt     int64
	lastFlushTime time.Time
}

// liveProgressPeek returns the last accepted seq of jobID (from memory, seeded
// from the DB row) without modifying anything.
func (h *Hub) liveProgressPeek(jobID string, dbSeq, dbAt int64, now time.Time) int64 {
	h.liveProgMu.Lock()
	defer h.liveProgMu.Unlock()
	if h.liveProg == nil {
		h.liveProg = map[string]*liveJobProgress{}
	}
	p := h.liveProg[jobID]
	if p == nil {
		if len(h.liveProg) > 4096 { // 無限に増やさない
			h.liveProg = map[string]*liveJobProgress{}
		}
		p = &liveJobProgress{seq: dbSeq, at: dbAt, flushedSeq: dbSeq, flushedAt: dbAt, lastFlushTime: now}
		h.liveProg[jobID] = p
	}
	if dbSeq > p.seq { // DB の方が新しい (別経路で書かれた)
		p.seq, p.at, p.flushedSeq, p.flushedAt = dbSeq, dbAt, dbSeq, dbAt
	}
	return p.seq
}

// liveProgressAdvance records an accepted frame seq/time in memory and reports
// whether it is time to write the row back (at most once per second).
func (h *Hub) liveProgressAdvance(jobID string, seq, at int64, now time.Time) (flushSeq, flushAt int64, flush bool) {
	h.liveProgMu.Lock()
	defer h.liveProgMu.Unlock()
	p := h.liveProg[jobID]
	if p == nil {
		p = &liveJobProgress{lastFlushTime: now}
		h.liveProg[jobID] = p
	}
	// 並行 in-flight 送信の到着順が入れ替わっても seq を戻さない。
	if seq <= p.seq {
		return 0, 0, false
	}
	p.seq, p.at = seq, at
	if now.Sub(p.lastFlushTime) >= time.Second {
		p.flushedSeq, p.flushedAt = seq, at
		p.lastFlushTime = now
		return seq, at, true
	}
	return 0, 0, false
}

// flushLiveProgress writes the newest in-memory live progress of jobID to
// snp_jobs and forgets the entry (called when the job ends, and by the
// throttled periodic flush).
func (h *Hub) flushLiveProgress(jobID string) {
	h.liveProgMu.Lock()
	p := h.liveProg[jobID]
	if p == nil {
		h.liveProgMu.Unlock()
		return
	}
	seq, at := p.seq, p.at
	dirty := seq != p.flushedSeq || at != p.flushedAt
	h.liveProgMu.Unlock()
	if dirty {
		_, _ = h.db.Exec(`UPDATE snp_jobs SET live_last_seq=?,live_last_at=?,lease_at=?,updated_at=? WHERE id=?`,
			seq, at, at/1e9, at/1e9, jobID)
	}
	h.liveProgMu.Lock()
	if cur := h.liveProg[jobID]; cur == p {
		delete(h.liveProg, jobID)
	}
	h.liveProgMu.Unlock()
}

func (h *Hub) snpIsLiveOnly(j *snpJob) bool { return false }

func (h *Hub) snpLivePush(c *snpCtx) {
	j := c.loadJob()
	if j == nil {
		return
	}
	if j.Operation != "std.desktop.screenshot" {
		c.writeError(409, "TRN107", "not a live screenshot job")
		return
	}
	var liveArgs struct {
		Live bool `json:"live"`
	}
	if json.Unmarshal([]byte(j.ArgsJSON), &liveArgs) != nil || !liveArgs.Live {
		c.writeError(409, "TRN107", "not a live screenshot job")
		return
	}
	if j.State != "running" && j.State != "leased" {
		c.writeError(410, "DAT604", "live job is not active")
		return
	}
	if h.snpCancelRequested(j) {
		c.writeError(410, "DAT604", "live job cancelled")
		return
	}
	seq, err := strconv.ParseInt(strings.TrimSpace(c.header("Node-Frame-Seq")), 10, 64)
	if err != nil || seq < 1 {
		c.writeError(400, "TRN101", "Node-Frame-Seq must be an integer >= 1")
		return
	}
	nowT := c.now
	now := nowT.UnixNano()
	// 重複・順序逆転フレームはレート消費なしで静かに落とす。
	if seq <= h.liveProgressPeek(j.ID, j.LiveLastSeq, j.LiveLastAt, nowT) {
		c.empty(204) // duplicate or out of order: silently drop
		return
	}
	// Rate limit: トークンバケット (live_rate_limit_per_sec = 設定連動の上限、
	// 既定 70/秒、burst = live_screenshot_burst 既定 120)。到着梺らぎ程度で
	// 429 を返さないよう、旧ゼロジッター判定 (now-last < 1s/limit) は廃止した。
	limits := h.snpLimits()
	rate := limits.LiveRateLimitPerSec
	if rate <= 0 {
		rate = 60
	}
	burst := h.setting("live_screenshot_burst")
	if burst < 1 {
		burst = 1
	}
	if !h.allowRateWith("snplive:"+j.ID, rate, burst) {
		// バースト枠も使い切ったときだけ 429。Retry-After 0 (待機秒は 0 以上 = 直後の
		// 次フレームで再試行してよい) にし、1 秒の視聴停止を起こさない。
		c.respondWithRetry(429, "SYS801", "live frame rate exceeded", 0)
		return
	}
	frameMax := limits.FrameMaxBytes
	if frameMax <= 0 {
		frameMax = 8 << 20
	}
	var meta snp.LiveFrameMeta
	var image []byte
	var mime string
	if c.e2ee {
		// E2EE live frame: 4B BE meta length + meta JSON + image bytes.
		pt := c.plain
		if int64(len(pt)) > frameMax {
			c.writeError(413, "TRN103", "live frame exceeds frame_max_bytes")
			return
		}
		if len(pt) < 4 {
			c.writeError(400, "TRN101", "e2ee live frame too short")
			return
		}
		ml := int(pt[0])<<24 | int(pt[1])<<16 | int(pt[2])<<8 | int(pt[3])
		if ml <= 0 || ml > 16384 || 4+ml > len(pt) {
			c.writeError(400, "TRN101", "e2ee live meta length invalid")
			return
		}
		if err := json.Unmarshal(pt[4:4+ml], &meta); err != nil {
			c.writeError(400, "TRN101", "e2ee live meta invalid JSON")
			return
		}
		image = pt[4+ml:]
		if meta.MimeType == "" {
			c.writeError(400, "TRN101", "e2ee live meta requires mime_type")
			return
		}
		mime = meta.MimeType
	} else {
		if int64(len(c.body)) > frameMax {
			c.writeError(413, "TRN103", "live frame exceeds frame_max_bytes")
			return
		}
		mh := strings.TrimSpace(c.header("Node-Frame-Meta"))
		if mh == "" {
			c.writeError(400, "TRN101", "Node-Frame-Meta is required")
			return
		}
		if len(mh) > 16384 {
			c.writeError(413, "TRN103", "Node-Frame-Meta exceeds 16 KiB")
			return
		}
		mb, derr := snp.B64Decode(mh)
		if derr != nil {
			c.writeError(400, "TRN101", "Node-Frame-Meta must be unpadded base64url")
			return
		}
		if err := json.Unmarshal(mb, &meta); err != nil {
			c.writeError(400, "TRN101", "Node-Frame-Meta JSON invalid")
			return
		}
		mime = strings.ToLower(strings.TrimSpace(strings.SplitN(c.header("Content-Type"), ";", 2)[0]))
		if mime != "image/jpeg" && mime != "image/png" && mime != "image/webp" {
			c.writeError(415, "TRN104", "live frame Content-Type must be image/jpeg|png|webp")
			return
		}
		image = c.body
	}
	if meta.CaptureID == "" || meta.Width < 1 || meta.Height < 1 || meta.ActualCaptureMode == "" {
		c.writeError(400, "TRN101", "live meta requires capture_id,width,height,actual_capture_mode")
		return
	}
	if len(image) == 0 {
		c.writeError(400, "TRN101", "empty live frame")
		return
	}
	// 最新 seq/時刻はまずメモリに記録し、snip_jobs への書戻しは 1 秒に 1 回だけ。
	if fseq, fat, due := h.liveProgressAdvance(j.ID, seq, now, nowT); due {
		_, _ = h.db.Exec(`UPDATE snp_jobs SET live_last_seq=?,live_last_at=?,lease_at=?,updated_at=? WHERE id=?`,
			fseq, fat, fat/1e9, fat/1e9, j.ID)
	}
	// Deliver to a waiting legacy live-screenshot request (if any).
	f := &liveFrame{
		data: image, mimeType: normalizeImageMime(mime), captureID: meta.CaptureID,
		rectX: meta.Rect.X, rectY: meta.Rect.Y, rectWidth: meta.Rect.Width, rectHeight: meta.Rect.Height,
		width: meta.Width, height: meta.Height, windowTitle: meta.WindowTitle, app: meta.App,
	}
	if f.rectWidth <= 0 {
		f.rectWidth = meta.Width
	}
	if f.rectHeight <= 0 {
		f.rectHeight = meta.Height
	}
	h.deliverLiveFrame(j.ID, f)
	c.empty(204)
}
