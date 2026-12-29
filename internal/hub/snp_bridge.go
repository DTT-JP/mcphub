package hub

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"

	"mcphub/internal/snp"
)

// snpLegacyErrCode maps SNP error codes back to legacy agent error codes so
// the existing Hub error surface (agentError, WebUI, MCP tools) stays intact.
var snpLegacyErrCode = map[string]string{
	"OPS701": "path_mismatch",
	"OPS702": "symlink_forbidden",
	"OPS703": "stale_capture",
	"OPS704": "obscured",
	"OPS705": "out_of_bounds",
	"OPS706": "secure_desktop",
	"OPS707": "elevation_failed",
	"OPS708": "command_failed",
	"OPS709": "unsupported",
	"OPS710": "conflict",
	"OPS711": "conflict",
	"OPS712": "conflict",
	"OPS713": "too_large",
	"OPS714": "conflict",
	"OPS715": "permission_denied",
	"OPS716": "not_found",
	"OPS717": "command_failed",
	"OPS718": "unsupported",
	"OPS719": "too_large",
	"DAT601": "io_error",
	"DAT602": "bad_args",
	"DAT603": "conflict",
	"DAT606": "io_error",
	"JOB504": "timeout",
	"JOB505": "cancelled",
	"AUT207": "stopped",
	"TRN101": "bad_args",
	"TRN103": "too_large",
	"SYS804": "offline",
	"SYS801": "rate_limited",
}

func snpLegacyErrorMessage(code, detail string) string {
	if detail != "" {
		return detail
	}
	if name := "エラー"; code != "" {
		return "PCの操作が完了しませんでした (" + code + " " + name + ")"
	}
	return "PCの操作が完了しませんでした"
}

func snpLegacyJobStderr(errObj *snp.ErrorObject) []byte {
	if errObj == nil {
		return nil
	}
	code := snpLegacyErrCode[errObj.Code]
	if code == "" {
		code = "agent_error"
	}
	b, _ := json.Marshal(map[string]string{"code": code, "message": snpLegacyErrorMessage(errObj.Code, errObj.Detail)})
	return b
}

func (h *Hub) nextJobOutputSeq(jobID string) int64 {
	var maxSeq int64
	_ = h.db.QueryRow(`SELECT coalesce(max(seq),0) FROM job_output WHERE job_id=?`, jobID).Scan(&maxSeq)
	return maxSeq + 1
}

func (h *Hub) appendJobOutput(jobID, stream string, data []byte) {
	if len(data) == 0 {
		return
	}
	_, _ = h.db.Exec(`INSERT OR IGNORE INTO job_output(job_id,seq,stream,data) VALUES(?,?,?,?)`,
		jobID, h.nextJobOutputSeq(jobID), stream, data)
}

// snpFinishLegacyFailure handles an ack rejection: the legacy job fails.
func (h *Hub) snpFinishLegacyFailure(j *snpJob, errObj *snp.ErrorObject) {
	now := h.now().Unix()
	var kind, requester string
	if h.db.QueryRow(`SELECT kind,requester_id FROM jobs WHERE id=?`, j.ID).Scan(&kind, &requester) != nil {
		return
	}
	stderr := snpLegacyJobStderr(errObj)
	h.appendJobOutput(j.ID, "stderr", stderr)
	res, err := h.db.Exec(`UPDATE jobs SET state='failed',updated_at=? WHERE id=? AND state IN('queued','running')`, now, j.ID)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 1 {
			h.onTerminalTransfer(j.ID)
			h.emit(resJobsPfx+j.ID, requester)
			h.publishJobEvent(j.ID)
		}
	}
	// If a snapshot was created for the legacy job we leave it; the legacy job is terminal.
	_, _ = h.db.Exec(`UPDATE snp_jobs SET cancel=0 WHERE id=?`, j.ID)
	h.signal()
}

// snpFinishLegacy mirrors the result into the legacy jobs table so the public
// Hub API and MCP tools keep their existing contracts.
func (h *Hub) snpFinishLegacy(j *snpJob, res *snp.JobResult) {
	now := h.now().Unix()
	var kind, requester, state string
	if h.db.QueryRow(`SELECT kind,requester_id,state FROM jobs WHERE id=?`, j.ID).Scan(&kind, &requester, &state) != nil {
		return
	}
	legacyState := res.State
	var exitCode *int64
	if res.Output != nil {
		if v, ok := res.Output["exit_code"]; ok {
			if f, ok := v.(float64); ok {
				n := int64(f)
				exitCode = &n
			}
		}
	}

	// Build legacy-shaped output / error payloads.
	var stdoutPayload []byte
	if res.State == "succeeded" {
		if kind == "command" {
			// output already streamed as events
		} else if kind == "screenshot" && j.Operation == "std.desktop.screenshot" && func() bool {
			var a struct {
				Live bool `json:"live"`
			}
			return json.Unmarshal([]byte(j.ArgsJSON), &a) == nil && a.Live
		}() {
			// live frames are delivered via /live and never stored in job_output
		} else {
			stdoutPayload = h.snpLegacyStdout(j, kind, res.Output)
		}
	} else if res.Error != nil {
		h.appendJobOutput(j.ID, "stderr", snpLegacyJobStderr(res.Error))
	}

	// Transfer jobs need their verification step before final state is set.
	if res.State == "succeeded" && (kind == "file_push" || kind == "file_pull") {
		if kind == "file_push" {
			if t, terr := h.getTransfer(j.ID); terr == nil && t.Received == 0 {
				h.snpPromotePushContent(j, t.Size)
			}
		}
		repOut, _ := json.Marshal(snpTransferReport(res.Output))
		st, msg := h.finishTransfer(j.ID, kind, requester, repOut)
		if st != "succeeded" {
			legacyState = st
			b, _ := json.Marshal(map[string]string{"code": "transfer_failed", "message": msg})
			h.appendJobOutput(j.ID, "stderr", b)
		}
	} else if res.State == "succeeded" && len(stdoutPayload) > 0 {
		h.appendJobOutput(j.ID, "stdout", stdoutPayload)
	}

	var exitArg any
	if exitCode != nil {
		exitArg = *exitCode
	}
	r, err := h.db.Exec(`UPDATE jobs SET state=?,exit_code=coalesce(?,exit_code),updated_at=? WHERE id=? AND state IN('running','queued')`,
		legacyState, exitArg, now, j.ID)
	updated := false
	if err == nil {
		if n, _ := r.RowsAffected(); n == 1 {
			updated = true
		}
	}
	if !updated {
		return
	}
	// Side effects that legacy jobEvent used to perform.
	if kind == "screenshot" && jobArgsLive(snpLegacyKeptArgs(j)) {
		switch res.State {
		case "succeeded":
			// live frames were already delivered via /live
		case "failed", "cancelled", "unknown":
			h.deliverLiveError(j.ID, agentError(snpLegacyJobStderr(res.Error), res.State))
		}
	}
	if res.State == "succeeded" && (kind == "input" || kind == "window_state" || kind == "window_elements") {
		h.applyWindowMetaFromOutput(j.ID, j.NodeID, "", h.output(j.ID, "stdout"))
	}
	if res.State == "failed" || res.State == "cancelled" || res.State == "unknown" {
		h.onTerminalTransfer(j.ID)
	}
	h.emit(resJobsPfx+j.ID, requester)
	h.publishJobEvent(j.ID)
	h.signal()
}

func snpLegacyKeptArgs(j *snpJob) string {
	// jobs.args for a running job keeps only {access, args:{live}, timeout_sec}.
	var raw string
	if j != nil && j.Operation == "std.desktop.screenshot" {
		raw = `{"args":{"live":true}}`
	}
	return raw
}

// snpPromotePushContent moves a file_push job's SNP-uploaded content into the
// legacy transfer file and marks the transfers row received so finishTransfer
// can verify it.
func (h *Hub) snpPromotePushContent(j *snpJob, wantSize int64) {
	path := h.snpContentPath(j.ID)
	f, err := os.Open(path)
	if err != nil {
		return
	}
	hsh := sha256.New()
	n, cerr := io.Copy(hsh, f)
	f.Close()
	if cerr != nil {
		return
	}
	sum := hex.EncodeToString(hsh.Sum(nil))
	if err := os.Rename(path, h.xferPath(j.ID)); err != nil {
		return
	}
	_, _ = h.db.Exec(`UPDATE transfers SET received=1,size=?,sha256=? WHERE job_id=? AND received=0`, n, sum, j.ID)
	h.publishDomainEvent("transfer", j.ID, "received")
	_ = wantSize
}

func snpTransferReport(output map[string]any) map[string]any {
	rep := map[string]any{}
	if output == nil {
		return rep
	}
	if sha, ok := output["sha256"].(string); ok {
		rep["sha256"] = strings.ToLower(strings.TrimPrefix(sha, "sha256:"))
	}
	if size, ok := output["size"].(float64); ok {
		rep["size"] = int64(size)
	}
	return rep
}

// snpLegacyStdout converts a SNP result.output into the JSON the legacy Hub
// consumers (WebUI, MCP tools, tests) expected from the old agent.
func (h *Hub) snpLegacyStdout(j *snpJob, kind string, out map[string]any) []byte {
	if out == nil {
		out = map[string]any{}
	}
	getStr := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	getNum := func(m map[string]any, k string) int {
		if f, ok := m[k].(float64); ok {
			return int(f)
		}
		return 0
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	switch kind {
	case "screenshot":
		cp := map[string]any{
			"capture_id": getStr(out, "capture_id"),
			"mime_type":  getStr(out, "mime_type"),
			"width":      getNum(out, "width"),
			"height":     getNum(out, "height"),
		}
		if rect, ok := out["rect"].(map[string]any); ok {
			cp["rect"] = rect
		}
		if v := getStr(out, "window_title"); v != "" {
			cp["window_title"] = v
		}
		if v := getStr(out, "app"); v != "" {
			cp["app"] = v
		}
		if v := getStr(out, "actual_capture_mode"); v != "" {
			cp["capture_mode"] = v
		} else if v := getStr(out, "capture_mode"); v != "" {
			cp["capture_mode"] = v
		}
		if v := getStr(out, "capture_fallback_reason"); v != "" {
			cp["capture_fallback_reason"] = v
		}
		if data, err := os.ReadFile(h.snpContentPath(j.ID)); err == nil {
			cp["image_base64"] = b64(data)
		}
		b, _ := json.Marshal(cp)
		return b
	case "windows":
		list := []any{}
		if ws, ok := out["windows"].([]any); ok {
			for _, w := range ws {
				wm, ok := w.(map[string]any)
				if !ok {
					continue
				}
				lw := map[string]any{
					"window_id":  getStr(wm, "id"),
					"title":      getStr(wm, "title"),
					"process":    getStr(wm, "app"),
					"foreground": wm["foreground"],
					"minimized":  wm["minimized"],
					"elevated":   wm["elevated"],
					"monitor":    wm["monitor"],
					"dpi":        wm["dpi"],
				}
				if lw["window_id"] == "" {
					lw["window_id"] = getStr(wm, "window_id")
				}
				if lw["process"] == "" {
					lw["process"] = getStr(wm, "process")
				}
				if r, ok := wm["rect"]; ok {
					lw["rect"] = r
				}
				list = append(list, lw)
			}
		}
		b, _ := json.Marshal(list)
		return b
	case "window_elements":
		els, _ := out["elements"].([]any)
		type node struct {
			m        map[string]any
			children []*node
		}
		nodes := map[string]*node{}
		order := []*node{}
		for _, e := range els {
			em, ok := e.(map[string]any)
			if !ok {
				continue
			}
			n := &node{m: em}
			id := getStr(em, "id")
			if id != "" {
				nodes[id] = n
			}
			order = append(order, n)
		}
		var roots []*node
		for _, n := range order {
			if pid := getStr(n.m, "parent_id"); pid != "" {
				if p, ok := nodes[pid]; ok && p != n {
					p.children = append(p.children, n)
					continue
				}
			}
			roots = append(roots, n)
		}
		var render func(n *node) map[string]any
		render = func(n *node) map[string]any {
			m := n.m
			le := map[string]any{
				"id":      getStr(m, "id"),
				"role":    getStr(m, "role"),
				"enabled": m["enabled"],
			}
			if v := getStr(m, "name"); v != "" {
				le["name"] = v
			}
			if v := getStr(m, "value"); v != "" {
				le["value"] = v
			}
			if f, ok := m["focused"].(bool); ok && f {
				le["focused"] = true
			}
			if r, ok := m["rect"]; ok {
				le["bounds"] = r
			} else if r, ok := m["bounds"]; ok {
				le["bounds"] = r
			}
			if v, ok := m["bounds_norm"]; ok {
				le["bounds_norm"] = v
			}
			if v, ok := m["center"]; ok {
				le["center"] = v
			}
			if len(n.children) > 0 {
				kids := make([]map[string]any, 0, len(n.children))
				for _, c := range n.children {
					kids = append(kids, render(c))
				}
				le["children"] = kids
			}
			return le
		}
		arr := make([]map[string]any, 0, len(roots))
		for _, r := range roots {
			arr = append(arr, render(r))
		}
		b, _ := json.Marshal(arr)
		return b
	case "window_state", "input":
		meta := map[string]any{}
		for _, k := range []string{"window_id", "window_title", "app"} {
			if v := getStr(out, k); v != "" {
				meta[k] = v
			}
		}
		if _, ok := meta["window_id"]; !ok {
			var args map[string]any
			_ = json.Unmarshal([]byte(j.ArgsJSON), &args)
			for _, k := range []string{"window_id", "screen"} {
				if v, _ := args[k].(string); v != "" {
					meta["window_id"] = v
					break
				}
			}
		}
		b, _ := json.Marshal(meta)
		return b
	case "clipboard_get":
		b, _ := json.Marshal(map[string]any{"text": getStr(out, "text")})
		return b
	case "clipboard_set", "file_delete":
		return []byte("{}")
	case "file_read":
		if isDirResult(out) {
			entries := []map[string]any{}
			if es, ok := out["entries"].([]any); ok {
				for _, e := range es {
					em, ok := e.(map[string]any)
					if !ok {
						continue
					}
					kindName := getStr(em, "kind")
					entries = append(entries, map[string]any{
						"name": getStr(em, "name"), "dir": kindName == "dir",
						"size": getNum(em, "size"), "modified": getStr(em, "modified_at"),
					})
				}
			}
			b, _ := json.Marshal(map[string]any{"type": "dir", "entries": entries})
			return b
		}
		// std.fs.read: build legacy file result from stored content.
		size := int64(getNum(out, "size"))
		sha := strings.TrimPrefix(getStr(out, "sha256"), "sha256:")
		var data []byte
		if f, err := os.Open(h.snpContentPath(j.ID)); err == nil {
			if fi, serr := f.Stat(); serr == nil {
				data = make([]byte, fi.Size())
				_, _ = f.ReadAt(data, 0)
				if size == 0 {
					size = fi.Size()
				}
			}
			f.Close()
		}
		if sha == "" && len(data) > 0 {
			sha = snp.SHA256Hex(data)
		}
		b, _ := json.Marshal(map[string]any{"type": "file", "size": size, "sha256": sha, "data_base64": b64(data)})
		return b
	case "file_write":
		b, _ := json.Marshal(map[string]any{
			"sha256": strings.TrimPrefix(getStr(out, "sha256"), "sha256:"),
			"size":   getNum(out, "size"),
		})
		return b
	case "file_push", "file_pull":
		b, _ := json.Marshal(snpTransferReport(out))
		return b
	}
	b, _ := json.Marshal(out)
	return b
}

func isDirResult(out map[string]any) bool {
	if es, ok := out["entries"].([]any); ok {
		_ = es
		if _, isFile := out["slice_offset"]; !isFile {
			return true
		}
	}
	return false
}

var _ = sql.ErrNoRows
