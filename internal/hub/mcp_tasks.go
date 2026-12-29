// #71: MCP 2026-07-28 の Tasks 拡張（tasks/*）。
//
// command_run / ai_task / device_file_to_hub / device_file_from_hub の非同期処理（Hub の jobs / ai_tasks）を
// 標準の MCP タスクへ写像する。クライアントが _meta.io.modelcontextprotocol/clientCapabilities で
// io.modelcontextprotocol/tasks 拡張を宣言したときだけ CreateTaskResult（resultType:"task"）を返し、
// 宣言していないクライアント・レガシー版には従来どおりの CallToolResult を返す（100% 後方互換）。
// 既存の job_get / job_cancel / ai_result ツールもそのまま動く。
//
// タスクは呼び出した主体（owner_id）以外には見えず、tasks/get・tasks/result・tasks/list・tasks/cancel は
// すべて所有者と有効状態（Active）を確認する。他人のタスクは存在を漏らさず -32602 を返す。
package hub

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
)

const mcpTasksExtension = "io.modelcontextprotocol/tasks"

// mcpTaskTools は Tasks 拡張の対象になる非同期ツール。
var mcpTaskTools = map[string]bool{
	"command_run":          true,
	"ai_task":              true,
	"device_file_to_hub":   true,
	"device_file_from_hub": true,
}

// mcpTask は mcp_tasks テーブルの1行。
type mcpTask struct {
	ID, OwnerID, Tool, RefKind, RefID, State, StatusMessage string
	CreatedAt, UpdatedAt, TTLMs, PollIntervalMs             int64
	ResultJSON, ErrorJSON                                   string
	// #72: input_required（MRTR / Elicitation）の待ち受け。
	InputRequests  string
	PendingTool    string
	PendingArgs    string
	InputExpiresAt int64
}

func mcpTaskTerminal(state string) bool {
	return state == "completed" || state == "failed" || state == "cancelled"
}

// mcpTasksCapability は server/discover / initialize で返す tasks ケイパビリティ。
// 2026-07-28 の拡張は capabilities.extensions["io.modelcontextprotocol/tasks"] で交渉し、
// tasks オブジェクトは 2025-11-25 までの形（list/cancel/requests.tools.call）も受け付ける。
func mcpTasksCapability() map[string]any {
	return map[string]any{
		"list":   map[string]any{},
		"cancel": map[string]any{},
		"requests": map[string]any{
			"tools": map[string]any{"call": map[string]any{}},
		},
	}
}

func mcpClientCapabilities(meta map[string]any) map[string]any {
	if meta == nil {
		return nil
	}
	c, _ := meta["io.modelcontextprotocol/clientCapabilities"].(map[string]any)
	return c
}

// mcpHasTasksCap はこのリクエストでクライアントが Tasks 拡張を宣言しているかを見る。
// 2026-07-28 の extensions に加え、旧来の tasks キーも受け付ける。
func mcpHasTasksCap(meta map[string]any) bool {
	c := mcpClientCapabilities(meta)
	if c == nil {
		return false
	}
	if ext, ok := c["extensions"].(map[string]any); ok {
		if _, has := ext[mcpTasksExtension]; has {
			return true
		}
	}
	if _, has := c["tasks"]; has {
		return true
	}
	return false
}

func (h *Hub) loadMcpTask(id string) (mcpTask, bool) {
	var t mcpTask
	err := h.db.QueryRow(`SELECT id,owner_id,tool,ref_kind,ref_id,state,status_message,created_at,updated_at,
		ttl_ms,poll_interval_ms,result_json,error_json,input_requests,pending_tool,pending_args,input_expires_at
		FROM mcp_tasks WHERE id=?`, id).
		Scan(&t.ID, &t.OwnerID, &t.Tool, &t.RefKind, &t.RefID, &t.State, &t.StatusMessage,
			&t.CreatedAt, &t.UpdatedAt, &t.TTLMs, &t.PollIntervalMs, &t.ResultJSON, &t.ErrorJSON,
			&t.InputRequests, &t.PendingTool, &t.PendingArgs, &t.InputExpiresAt)
	return t, err == nil
}

func (h *Hub) saveMcpTask(t mcpTask) {
	_, _ = h.db.Exec(`UPDATE mcp_tasks SET ref_kind=?,ref_id=?,state=?,status_message=?,updated_at=?,result_json=?,error_json=?,
		input_requests=?,pending_tool=?,pending_args=?,input_expires_at=? WHERE id=?`,
		t.RefKind, t.RefID, t.State, t.StatusMessage, t.UpdatedAt, t.ResultJSON, t.ErrorJSON,
		t.InputRequests, t.PendingTool, t.PendingArgs, t.InputExpiresAt, t.ID)
}

// clearTaskInput は input_required の待ち受け情報を消す。
func clearTaskInput(t *mcpTask) {
	t.InputRequests, t.PendingTool, t.PendingArgs, t.InputExpiresAt = "", "", "", 0
}

// taskView は MCP の DetailedTask / CreateTaskResult の共通部分を作る。
// 2026-07-28 の ttlMs / pollIntervalMs に加え、2025-11-25 までの ttl / pollInterval も付ける。
func taskView(t mcpTask) map[string]any {
	v := map[string]any{
		"taskId":         t.ID,
		"status":         t.State,
		"createdAt":      rfc(t.CreatedAt),
		"lastUpdatedAt":  rfc(t.UpdatedAt),
		"ttlMs":          t.TTLMs,
		"pollIntervalMs": t.PollIntervalMs,
		"ttl":            t.TTLMs,
		"pollInterval":   t.PollIntervalMs,
	}
	if t.StatusMessage != "" {
		v["statusMessage"] = t.StatusMessage
	}
	switch t.State {
	case "completed":
		if t.ResultJSON != "" {
			var r map[string]any
			if json.Unmarshal([]byte(t.ResultJSON), &r) == nil {
				v["result"] = r
			}
		}
	case "failed":
		if t.ErrorJSON != "" {
			var e map[string]any
			if json.Unmarshal([]byte(t.ErrorJSON), &e) == nil {
				v["error"] = e
			}
		}
	case "input_required":
		if t.InputRequests != "" {
			var ir map[string]any
			if json.Unmarshal([]byte(t.InputRequests), &ir) == nil {
				v["inputRequests"] = ir
			}
		}
	}
	return v
}

// toolResultFromJSON は REST の応答本文を、callTool と同じ形の CallToolResult に組み立てる。
func (h *Hub) toolResultFromJSON(toolName string, status int, body []byte) map[string]any {
	res := map[string]any{"isError": status >= 400}
	if len(body) == 0 {
		res["content"] = []any{textContent("OK")}
	} else {
		res["content"] = []any{textContent(string(body))}
	}
	if toolOutputSchema(toolName) != nil {
		var sc map[string]any
		switch {
		case len(body) > 0:
			if json.Unmarshal(body, &sc) != nil {
				sc = nil
			}
		case status < 300:
			sc = map[string]any{}
		}
		if sc != nil {
			res["structuredContent"] = sc
		}
	}
	return res
}

func (h *Hub) setTaskWorking(t *mcpTask, msg string, now int64) {
	if t.State != "working" || t.StatusMessage != msg || t.UpdatedAt != now {
		t.State, t.StatusMessage, t.UpdatedAt = "working", msg, now
		h.saveMcpTask(*t)
	}
}

func (h *Hub) setTaskFailed(t *mcpTask, code int, msg string, now int64) {
	b, _ := json.Marshal(map[string]any{"code": code, "message": msg})
	t.State, t.StatusMessage, t.UpdatedAt = "failed", msg, now
	t.ErrorJSON, t.ResultJSON = string(b), ""
	h.saveMcpTask(*t)
}

func (h *Hub) setTaskCompleted(t *mcpTask, msg string, result map[string]any, now int64) {
	b, _ := json.Marshal(result)
	t.State, t.StatusMessage, t.UpdatedAt = "completed", msg, now
	t.ResultJSON, t.ErrorJSON = string(b), ""
	h.saveMcpTask(*t)
}

func (h *Hub) setTaskCancelled(t *mcpTask, msg string, now int64) {
	t.State, t.StatusMessage, t.UpdatedAt = "cancelled", msg, now
	t.ResultJSON, t.ErrorJSON = "", ""
	clearTaskInput(t)
	h.saveMcpTask(*t)
}

// syncTask はタスクの状態を、写像元のジョブ／AI依頼の現在の状態に合わせる。
// 終端（completed / failed / cancelled）は変わらない。
func (h *Hub) syncTask(t *mcpTask) {
	if mcpTaskTerminal(t.State) {
		return
	}
	now := h.now().Unix()
	if t.State == "input_required" {
		// #72: 実行元ユーザーからの確認待ち。期限が切れたら下地の操作は作らずに取り消す。
		if t.InputExpiresAt > 0 && now >= t.InputExpiresAt {
			h.setTaskCancelled(t, "確認の期限が切れたためキャンセルしました", now)
		}
		return
	}
	switch t.RefKind {
	case "job":
		h.sweepJobs()
		var state, kind string
		var exit sql.NullInt64
		var trunc int
		err := h.db.QueryRow(`SELECT state,kind,exit_code,truncated FROM jobs WHERE id=?`, t.RefID).
			Scan(&state, &kind, &exit, &trunc)
		if err != nil {
			h.setTaskFailed(t, -32603, "タスクの元のジョブが見つかりません", now)
			return
		}
		switch state {
		case "queued":
			h.setTaskWorking(t, "待機中", now)
		case "running":
			h.setTaskWorking(t, "実行中", now)
		case "awaiting_approval":
			h.setTaskWorking(t, "オーナーの承認待ち", now)
		case "succeeded":
			out := map[string]any{"job_id": t.RefID, "state": "succeeded", "truncated": trunc != 0}
			if exit.Valid {
				out["exit_code"] = exit.Int64
			}
			stdout := h.output(t.RefID, "stdout")
			stderr := h.output(t.RefID, "stderr")
			out["output"] = string(stdout)
			if len(stderr) > 0 {
				out["stderr"] = string(stderr)
			}
			b, _ := json.Marshal(out)
			h.setTaskCompleted(t, "完了", h.toolResultFromJSON(t.Tool, 200, b), now)
		case "failed":
			out := map[string]any{"job_id": t.RefID, "state": "failed"}
			if exit.Valid {
				out["exit_code"] = exit.Int64
			}
			if msg := strings.TrimSpace(string(h.output(t.RefID, "stderr"))); msg != "" {
				out["error"] = msg
			}
			b, _ := json.Marshal(out)
			// 2026-07-28: ツール結果のエラー（isError:true）は completed に結果として入れる
			h.setTaskCompleted(t, "ジョブが失敗しました", h.toolResultFromJSON(t.Tool, 502, b), now)
		case "cancelled":
			h.setTaskCancelled(t, "ジョブが中止されました", now)
		case "unknown":
			h.setTaskFailed(t, -32603, "PCの応答がなくジョブの結果が不明になりました", now)
		default:
			h.setTaskFailed(t, -32603, "ジョブの状態が不明です", now)
		}
	case "ai_task":
		var state, model, result string
		err := h.db.QueryRow(`SELECT state,coalesce(request,''),coalesce(result,'') FROM ai_tasks WHERE id=?`, t.RefID).
			Scan(&state, &model, &result)
		if err != nil {
			h.setTaskFailed(t, -32603, "タスクの元のAI依頼が見つかりません", now)
			return
		}
		switch state {
		case "running":
			h.setTaskWorking(t, "外部AIに依頼中", now)
		case "succeeded":
			b, _ := json.Marshal(map[string]any{"task_id": t.RefID, "state": "succeeded", "model": model, "result": result})
			h.setTaskCompleted(t, "完了", h.toolResultFromJSON(t.Tool, 200, b), now)
		case "failed":
			b, _ := json.Marshal(map[string]any{"task_id": t.RefID, "state": "failed", "model": model, "error": result})
			h.setTaskCompleted(t, "AI依頼が失敗しました", h.toolResultFromJSON(t.Tool, 502, b), now)
		case "cancelled":
			h.setTaskCancelled(t, "AI依頼が中止されました", now)
		default:
			h.setTaskFailed(t, -32603, "AI依頼の状態が不明です", now)
		}
	default:
		h.setTaskFailed(t, -32603, "タスクの対象が不明です", now)
	}
}

// mcpTaskFailureNotFound は存在しない・他人のタスクに共通のエラー（存在を漏らさない）。
func mcpTaskFailureNotFound() *mcpFailure {
	return &mcpFailure{-32602, "task not found"}
}

// loadOwnTask は呼び出し元が所有するタスクを読み、状態を写像元に合わせ、TTL 切れを確認する。
func (h *Hub) loadOwnTask(s *session, id string) (mcpTask, *mcpFailure) {
	if id == "" {
		return mcpTask{}, &mcpFailure{-32602, "invalid params: taskId is required"}
	}
	if !h.Active(s.Principal) {
		return mcpTask{}, mcpTaskFailureNotFound()
	}
	t, ok := h.loadMcpTask(id)
	if !ok || t.OwnerID != s.ID {
		return mcpTask{}, mcpTaskFailureNotFound()
	}
	h.syncTask(&t)
	now := h.now().Unix()
	if mcpTaskTerminal(t.State) && t.TTLMs > 0 && now > t.CreatedAt+t.TTLMs/1000 {
		_, _ = h.db.Exec(`DELETE FROM mcp_tasks WHERE id=?`, t.ID)
		return mcpTask{}, &mcpFailure{-32602, "task has expired"}
	}
	return t, nil
}

// mcpCreateTaskCall は非同期ツールを実行してから、その jobs / ai_tasks を指す MCP タスクを作る。
// 実行自体が拒否・失敗したときはタスクを作らず、従来の CallToolResult をそのまま返す。
// #72: オーナー承認が必要な操作で、クライアントが Elicitation に対応しているときは、
// 下地のジョブ・承認依頼を作る前に input_required のタスクにして実行元ユーザーへ確認する。
func (h *Hub) mcpCreateTaskCall(r *http.Request, api http.Handler, s *session, t tool, args map[string]any, elicitOK bool) (map[string]any, string, *mcpFailure) {
	if elicitOK {
		if need, summary := h.taskApprovalPrecheck(s, t, args); need {
			return h.mcpCreateConfirmTask(s, t, args, summary)
		}
	}
	res, status, raw := h.callToolRaw(r, api, t, args)
	if status == 0 || status >= 400 || res["isError"] == true {
		return res, "complete", nil
	}
	var refKind, refID string
	if t.name == "ai_task" {
		var o struct {
			TaskID string `json:"task_id"`
		}
		if json.Unmarshal(raw, &o) != nil || o.TaskID == "" {
			return res, "complete", nil
		}
		refKind, refID = "ai_task", o.TaskID
	} else {
		var o struct {
			JobID string `json:"job_id"`
		}
		if json.Unmarshal(raw, &o) != nil || o.JobID == "" {
			return res, "complete", nil
		}
		refKind, refID = "job", o.JobID
	}
	now := h.now().Unix()
	task := mcpTask{
		ID:             "task_" + randString(18),
		OwnerID:        s.ID,
		Tool:           t.name,
		RefKind:        refKind,
		RefID:          refID,
		State:          "working",
		CreatedAt:      now,
		UpdatedAt:      now,
		TTLMs:          h.setting("mcp_task_ttl_sec") * 1000,
		PollIntervalMs: h.setting("mcp_task_poll_interval_ms"),
	}
	if _, err := h.db.Exec(`INSERT INTO mcp_tasks(id,owner_id,tool,ref_kind,ref_id,state,status_message,created_at,updated_at,ttl_ms,poll_interval_ms)
		VALUES(?,?,?,?,?,'working','',?,?,?,?)`,
		task.ID, task.OwnerID, task.Tool, task.RefKind, task.RefID, task.CreatedAt, task.UpdatedAt, task.TTLMs, task.PollIntervalMs); err != nil {
		return res, "complete", nil // タスクを作れないときは従来の結果へ戻す
	}
	h.syncTask(&task)
	h.audit(s.ID, "mcp.task.create", task.ID, true, t.name)
	return taskView(task), "task", nil
}

// mcpTaskGet は tasks/get。所有者のタスクだけを返す。
func (h *Hub) mcpTaskGet(s *session, taskID string) (map[string]any, *mcpFailure) {
	t, me := h.loadOwnTask(s, taskID)
	if me != nil {
		return nil, me
	}
	return taskView(t), nil
}

// mcpTaskResult は tasks/result。完了済みタスクの最終結果（元のツール呼び出しの CallToolResult）を返す。
// 未完了なら -32000、失敗なら保存した JSON-RPC エラーを返す。
func (h *Hub) mcpTaskResult(s *session, taskID string) (map[string]any, *mcpFailure) {
	t, me := h.loadOwnTask(s, taskID)
	if me != nil {
		return nil, me
	}
	switch t.State {
	case "completed":
		var r map[string]any
		if err := json.Unmarshal([]byte(t.ResultJSON), &r); err != nil || r == nil {
			return nil, &mcpFailure{-32603, "task result is missing"}
		}
		return r, nil
	case "failed":
		var e struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(t.ErrorJSON), &e) == nil && e.Code != 0 {
			return nil, &mcpFailure{e.Code, e.Message}
		}
		return nil, &mcpFailure{-32603, "task failed"}
	case "cancelled":
		return nil, &mcpFailure{-32000, "task was cancelled"}
	default: // working / input_required
		return nil, &mcpFailure{-32000, "task is not complete"}
	}
}

// mcpTaskList は tasks/list。呼び出し元が所有するタスクだけを新しい順に返す。
func (h *Hub) mcpTaskList(s *session, cursor string, limit int) (map[string]any, *mcpFailure) {
	out := []any{}
	if !h.Active(s.Principal) {
		return map[string]any{"tasks": out}, nil
	}
	defLimit := int(h.setting("list_limit_default"))
	maxLimit := int(h.setting("list_limit_max"))
	if defLimit <= 0 {
		defLimit = 50
	}
	if maxLimit <= 0 {
		maxLimit = 200
	}
	if limit == 0 {
		limit = defLimit
	}
	if limit < 1 || limit > maxLimit {
		return nil, &mcpFailure{-32602, "invalid params: limit is out of range"}
	}
	var before int64
	hasCursor := false
	if strings.TrimSpace(cursor) != "" {
		n, ok := decodeCursor(cursor)
		if !ok || n <= 0 {
			return nil, &mcpFailure{-32602, "invalid params: cursor is invalid"}
		}
		before, hasCursor = n, true
	}
	q := `SELECT rowid,id,owner_id,tool,ref_kind,ref_id,state,status_message,created_at,updated_at,ttl_ms,poll_interval_ms,result_json,error_json
		FROM mcp_tasks WHERE owner_id=?`
	args := []any{s.ID}
	if hasCursor {
		q += ` AND rowid<?`
		args = append(args, before)
	}
	q += ` ORDER BY rowid DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := h.db.Query(q, args...)
	if err != nil {
		return nil, mcpInternal
	}
	var tasks []mcpTask
	var rowids []int64
	for rows.Next() {
		var t mcpTask
		var rid int64
		if rows.Scan(&rid, &t.ID, &t.OwnerID, &t.Tool, &t.RefKind, &t.RefID, &t.State, &t.StatusMessage,
			&t.CreatedAt, &t.UpdatedAt, &t.TTLMs, &t.PollIntervalMs, &t.ResultJSON, &t.ErrorJSON) != nil {
			rows.Close()
			return nil, mcpInternal
		}
		tasks = append(tasks, t)
		rowids = append(rowids, rid)
	}
	rows.Close()
	hasMore := len(tasks) > limit
	if hasMore {
		tasks = tasks[:limit]
		rowids = rowids[:limit]
	}
	for i := range tasks {
		h.syncTask(&tasks[i])
		out = append(out, taskView(tasks[i]))
	}
	res := map[string]any{"tasks": out}
	if hasMore && len(rowids) > 0 {
		res["nextCursor"] = encodeCursor(rowids[len(rowids)-1])
	}
	return res, nil
}

// internalREST は /mcp の認証ヘッダーをそのまま引き継いで、同じ API のハンドラを内部で呼ぶ。
func (h *Hub) internalREST(r *http.Request, api http.Handler, method, path string, body []byte) (int, []byte) {
	req, err := http.NewRequestWithContext(r.Context(), method, path, bytes.NewReader(body))
	if err != nil {
		return 0, nil
	}
	for _, k := range []string{"Authorization", "CF-Connecting-IP"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.RemoteAddr = r.RemoteAddr
	w := &recorder{head: http.Header{}, status: 200}
	api.ServeHTTP(w, req)
	return w.status, w.body.Bytes()
}

// mcpTaskCancel は tasks/cancel。所有者のタスクだけを取り消せる（協調的キャンセル）。
// 写像元のジョブ／AI依頼も中止し、タスクを cancelled にする。
func (h *Hub) mcpTaskCancel(r *http.Request, api http.Handler, s *session, taskID string) (map[string]any, *mcpFailure) {
	t, me := h.loadOwnTask(s, taskID)
	if me != nil {
		return nil, me
	}
	if mcpTaskTerminal(t.State) {
		return taskView(t), nil
	}
	now := h.now().Unix()
	if t.State == "input_required" {
		// まだ下地のジョブ・承認依頼は作っていないので、タスクだけを取り消す
		h.setTaskCancelled(&t, "依頼者がキャンセルしました", now)
		h.audit(s.ID, "mcp.task.cancel", t.ID, true, t.Tool)
		return taskView(t), nil
	}
	switch t.RefKind {
	case "job":
		// REST の DELETE /api/v1/jobs/{id} と同じ処理（所有者確認・承認失効・転送後始末・監査を含む）。
		h.internalREST(r, api, "DELETE", "/api/v1/jobs/"+t.RefID, nil)
	case "ai_task":
		var requester, state string
		if err := h.db.QueryRow(`SELECT requester_id,state FROM ai_tasks WHERE id=?`, t.RefID).Scan(&requester, &state); err == nil && requester == t.OwnerID && state == "running" {
			h.cancelAITask(t.RefID)
			h.db.Exec(`UPDATE ai_tasks SET state='cancelled',result='依頼者により中止されました' WHERE id=? AND state='running'`, t.RefID)
			h.audit(s.ID, "ai.cancel", t.RefID, true, "mcp_task")
			h.publishDomainEvent("ai_task", t.RefID, "cancelled")
		}
	}
	h.setTaskCancelled(&t, "依頼者がキャンセルしました", now)
	h.audit(s.ID, "mcp.task.cancel", t.ID, true, t.Tool)
	return taskView(t), nil
}
