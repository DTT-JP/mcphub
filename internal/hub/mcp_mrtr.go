// #72: MCP 2026-07-28 の Multi Round-Trip Requests（MRTR）/ Elicitation（input_required）。
//
// ステートレス HTTP のまま、サーバー起点の確認・入力要求を input_required で返す。
//   - tools/call への同期 MRTR: 必須引数の不足を elicitation/create（form）で尋ね、再試行の
//     inputResponses + requestState（HMAC 署名付き）で受け取る。オーナー承認が必要な操作は、
//     下地のジョブ・承認依頼を作る前に実行元ユーザーへ確認する（タスク非対応クライアント）。
//   - Tasks 拡張との統合: Tasks 対応クライアントでは、オーナー承認が必要な操作を
//     input_required 状態のタスクにして inputRequests を返し、tasks/update の inputResponses で継続する。
//
// 権限境界は維持する:
//   - Elicitation は「引数を尋ねる」「実行元ユーザーが続行してよいか確認する」だけで、
//     同意してもオーナー承認（approvals）・署名・停止・権限チェックはそのまま必要。
//   - 秘密情報を inputRequests / requestState / 監査ログに載せない（requestState は引数のダイジェストと
//     主体・期限・ツール名だけの HMAC 署名で、引数の値そのものは入らない）。
//   - requestState は主体・ツール・引数ダイジェスト・期限を検証し、改ざん・別主体・期限切れを拒否する。
package hub

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

const (
	mrtrKindMissing = "missing"
	mrtrKindConfirm = "confirm"
)

// mrtrState は requestState の中身（HMAC 署名の対象）。引数の値や秘密は入れない。
type mrtrState struct {
	V int      `json:"v"`
	P string   `json:"p"` // 呼び出した主体ID
	E int64    `json:"e"` // 期限（unix 秒）
	M string   `json:"m"` // 元のメソッド（tools/call）
	T string   `json:"t"` // ツール名
	D string   `json:"d"` // 引数（arguments）の SHA-256
	K string   `json:"k"` // missing | confirm
	F []string `json:"f,omitempty"`
	N string   `json:"n"` // 使い回し防止の乱数
}

// mcpHasElicitationCap はこのリクエストでクライアントが Elicitation を宣言しているかを見る。
// 2026-07-28 では elicitation: {form?: {}, url?: {}}。空オブジェクトでも form 対応とみなす。
func mcpHasElicitationCap(meta map[string]any) bool {
	c := mcpClientCapabilities(meta)
	if c == nil {
		return false
	}
	e, has := c["elicitation"]
	if !has || e == nil {
		return false
	}
	if b, ok := e.(bool); ok {
		return b
	}
	return true
}

func argsDigest(args map[string]any) string {
	b, _ := json.Marshal(args)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// mrtrSecret は requestState の HMAC 鍵を hub_meta から読む（Open で作られる）。
func (h *Hub) mrtrSecret() []byte {
	var v string
	if h.db.QueryRow(`SELECT value FROM hub_meta WHERE key='mrtr_state_key'`).Scan(&v) == nil {
		if b, err := base64.RawURLEncoding.DecodeString(v); err == nil && len(b) >= 16 {
			return b
		}
	}
	key := randString(32)
	_, _ = h.db.Exec(`INSERT OR IGNORE INTO hub_meta(key,value) VALUES('mrtr_state_key',?)`, key)
	_ = h.db.QueryRow(`SELECT value FROM hub_meta WHERE key='mrtr_state_key'`).Scan(&v)
	b, _ := base64.RawURLEncoding.DecodeString(v)
	return b
}

func (h *Hub) signMRTRState(st mrtrState) string {
	st.V = 1
	b, _ := json.Marshal(st)
	mac := hmac.New(sha256.New, h.mrtrSecret())
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verifyMRTRState は requestState の署名・主体・ツール・引数ダイジェスト・期限を検証する。
func (h *Hub) verifyMRTRState(tok string, s *session, tool string, digest string) (mrtrState, *mcpFailure) {
	var st mrtrState
	bad := &mcpFailure{-32602, "invalid params: requestState is invalid"}
	parts := strings.Split(tok, ".")
	if len(parts) != 2 {
		return st, bad
	}
	payload, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	sig, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	if err1 != nil || err2 != nil {
		return st, bad
	}
	mac := hmac.New(sha256.New, h.mrtrSecret())
	mac.Write(payload)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return st, bad
	}
	if json.Unmarshal(payload, &st) != nil || st.V != 1 {
		return st, bad
	}
	if st.P != s.ID || st.T != tool || st.M != "tools/call" || st.D != digest {
		return st, bad
	}
	if st.E <= h.now().Unix() {
		return st, &mcpFailure{-32602, "invalid params: requestState has expired"}
	}
	return st, nil
}

// newMRTRState は現在の呼び出しに結び付いた requestState を作る。
func (h *Hub) newMRTRState(s *session, t tool, args map[string]any, kind string, fields []string) string {
	return h.signMRTRState(mrtrState{
		P: s.ID, E: h.now().Unix() + h.setting("mcp_mrtr_state_sec"), M: "tools/call",
		T: t.name, D: argsDigest(args), K: kind, F: fields, N: randString(8),
	})
}

// argKindOf はツール定義の引数の型（s/i/b/a/ao/o）を返す。
func argKindOf(t tool, field string) string {
	for _, f := range strings.Fields(t.args) {
		name, kind, _ := strings.Cut(f, ":")
		kind, _ = strings.CutSuffix(kind, "!")
		if name == field {
			return kind
		}
	}
	return ""
}

// missingElicitableArgs は必須（!）のうち、Elicitation の form で尋ねられる単純型（s/i/b）の不足引数を返す。
// 配列・オブジェクトの必須引数は尋ねない（従来どおりツール側のエラーに任せる）。
func missingElicitableArgs(t tool, args map[string]any) []string {
	var out []string
	for _, f := range strings.Fields(t.args) {
		name, kind, _ := strings.Cut(f, ":")
		kind, must := strings.CutSuffix(kind, "!")
		if !must || (kind != "s" && kind != "i" && kind != "b") {
			continue
		}
		v, ok := args[name]
		if !ok || v == nil {
			out = append(out, name)
			continue
		}
		if str, ok := v.(string); ok && strings.TrimSpace(str) == "" {
			out = append(out, name)
		}
	}
	return out
}

func elicitPropSchema(t tool, field string) map[string]any {
	kind := argKindOf(t, field)
	typ := map[string]string{"s": "string", "i": "integer", "b": "boolean"}[kind]
	if typ == "" {
		typ = "string"
	}
	sch := map[string]any{"type": typ, "title": field}
	if d := argDocs[field]; d != nil {
		if desc, _ := d["description"].(string); desc != "" {
			sch["description"] = desc
		}
	}
	return sch
}

// buildMissingInputRequired は不足引数を尋ねる InputRequiredResult（resultType:"input_required"）を作る。
func (h *Hub) buildMissingInputRequired(s *session, t tool, args map[string]any, fields []string) map[string]any {
	props := map[string]any{}
	for _, f := range fields {
		props[f] = elicitPropSchema(t, f)
	}
	label := toolTitle[t.name]
	if label == "" {
		label = t.name
	}
	reqs := map[string]any{
		"input": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{
				"mode":    "form",
				"message": label + " を実行するには次の入力が必要です: " + strings.Join(fields, ", "),
				"requestedSchema": map[string]any{
					"type":       "object",
					"properties": props,
					"required":   fields,
				},
			},
		},
	}
	return map[string]any{
		"inputRequests": reqs,
		"requestState":  h.newMRTRState(s, t, args, mrtrKindMissing, fields),
	}
}

// confirmSchema は実行元ユーザーへの確認フォーム（boolean の confirm）。
func confirmSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"confirm": map[string]any{
				"type":        "boolean",
				"title":       "実行を依頼する",
				"description": "true ならオーナーへ承認を依頼します。false なら依頼しません",
			},
		},
		"required": []string{"confirm"},
	}
}

func confirmInputRequests(summary string) map[string]any {
	return map[string]any{
		"confirm": map[string]any{
			"method": "elicitation/create",
			"params": map[string]any{
				"mode":            "form",
				"message":         "この操作にはオーナーの承認が必要です（" + summary + "）。実行を依頼しますか？",
				"requestedSchema": confirmSchema(),
			},
		},
	}
}

// buildConfirmInputRequired はタスク非対応クライアント向けの同期 confirmation を返す。
func (h *Hub) buildConfirmInputRequired(s *session, t tool, args map[string]any, summary string) map[string]any {
	return map[string]any{
		"inputRequests": confirmInputRequests(summary),
		"requestState":  h.newMRTRState(s, t, args, mrtrKindConfirm, nil),
	}
}

// confirmAccepted は ElicitResult（action=accept かつ content.confirm=true）かを判定する。
func confirmAccepted(responses map[string]any) bool {
	resp, _ := responses["confirm"].(map[string]any)
	if resp == nil {
		return false
	}
	if action, _ := resp["action"].(string); action != "accept" {
		return false
	}
	content, _ := resp["content"].(map[string]any)
	v, has := content["confirm"].(bool)
	return has && v
}

// elicitContent は inputResponses からフォームの入力値を取り出す。
// 標準の "input" キーに加え、フィールド名ごとのキー（{"command":{"action":"accept","content":{"command":"..."}}}）
// も受け付ける。
func elicitContent(fields []string, responses map[string]any) (content map[string]any, action string) {
	content = map[string]any{}
	if resp, ok := responses["input"].(map[string]any); ok {
		action, _ = resp["action"].(string)
		if c, ok := resp["content"].(map[string]any); ok {
			for k, v := range c {
				content[k] = v
			}
		}
	}
	for _, f := range fields {
		resp, ok := responses[f].(map[string]any)
		if !ok {
			continue
		}
		if a, _ := resp["action"].(string); action == "" {
			action = a
		}
		if a, _ := resp["action"].(string); a == "decline" || a == "cancel" {
			action = a
		}
		if c, ok := resp["content"].(map[string]any); ok {
			if v, has := c[f]; has {
				content[f] = v
			}
		}
	}
	return content, action
}

// coerceElicited はフォームの値をツール定義の型へ寄せる（整数は数値文字列も許す）。
func coerceElicited(t tool, field string, v any) any {
	switch argKindOf(t, field) {
	case "i":
		switch n := v.(type) {
		case float64:
			return n
		case string:
			if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return float64(i)
			}
		}
	case "b":
		switch b := v.(type) {
		case bool:
			return b
		case string:
			if p, err := strconv.ParseBool(strings.TrimSpace(b)); err == nil {
				return p
			}
		}
	case "s":
		switch str := v.(type) {
		case string:
			return str
		case float64:
			return strconv.FormatFloat(str, 'f', -1, 64)
		case bool:
			return strconv.FormatBool(str)
		}
	}
	return v
}

// applyElicitResponses は不足引数の応答を引数へ反映し、残りの不足と拒否を返す。
func applyElicitResponses(t tool, args map[string]any, fields []string, responses map[string]any) (map[string]any, []string, bool) {
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
	}
	content, action := elicitContent(fields, responses)
	if action == "decline" || action == "cancel" {
		return out, nil, true
	}
	var missing []string
	for _, f := range fields {
		v, has := content[f]
		if !has || v == nil {
			missing = append(missing, f)
			continue
		}
		out[f] = coerceElicited(t, f, v)
	}
	return out, missing, false
}

func (h *Hub) toolErrorResult(msg string) map[string]any {
	return map[string]any{"isError": true, "content": []any{textContent(msg)}}
}

// taskApprovalPrecheck は、このツール呼び出しがオーナー承認待ちのジョブになるかを、
// 下地のジョブや承認依頼を作らずに事前判定する（権限・停止・端末オンラインは submit と同じ判定）。
// 拒否・端末オフライン・引数不正のときは false（本来のハンドラ側のエラーに任せる）。
func (h *Hub) taskApprovalPrecheck(s *session, t tool, args map[string]any) (bool, string) {
	if !mcpTaskTools[t.name] || t.name == "ai_task" {
		return false, ""
	}
	dev, _ := args["device_id"].(string)
	if dev == "" {
		return false, ""
	}
	var kind string
	if h.db.QueryRow(`SELECT kind FROM principals WHERE id=?`, dev).Scan(&kind) != nil || kind != "device" {
		return false, ""
	}
	if h.decide(s.Principal, Access{Permission: "device.view", DeviceID: dev}) != Allow {
		return false, ""
	}
	online, stopped := h.agent(dev)
	if !online || stopped || h.stopped(dev) {
		return false, ""
	}
	switch t.name {
	case "command_run":
		if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) == "" {
			return false, ""
		}
		elev, _ := args["elevated"].(bool)
		acc := []Access{{Permission: "cmd.run", DeviceID: dev}}
		summary := "コマンド実行"
		if elev {
			acc = append(acc, Access{Permission: "cmd.admin", DeviceID: dev})
			summary = "管理者コマンド実行"
		}
		ok, need := h.evaluateQuiet(s.Principal, acc...)
		return ok && need, summary
	case "device_file_to_hub":
		rawPath, _ := args["path"].(string)
		path, okp := devicePath(rawPath)
		if !okp {
			return false, ""
		}
		name, _ := args["name"].(string)
		if name == "" {
			name = path[strings.LastIndex(path, "/")+1:]
		}
		if !validName(name) {
			return false, ""
		}
		acc := []Access{{Permission: "file.write"}, {Permission: "file.read", DeviceID: dev, Path: path}}
		ok, need := h.evaluateQuiet(s.Principal, acc...)
		return ok && need, "PCから共有ファイルへの転送"
	case "device_file_from_hub":
		rawPath, _ := args["path"].(string)
		path, okp := devicePath(rawPath)
		if !okp {
			return false, ""
		}
		fid, _ := args["file_id"].(string)
		if fid == "" {
			return false, ""
		}
		if _, e := h.readable(fid, s); e != nil {
			return false, ""
		}
		ifMatch, _ := args["if_match"].(string)
		ifMatch = strings.ToLower(strings.Trim(strings.TrimSpace(ifMatch), `"`))
		if ifMatch != "" && !validSHA(ifMatch) {
			return false, ""
		}
		acc := []Access{{Permission: "file.write", DeviceID: dev, Path: path}}
		ok, need := h.evaluateQuiet(s.Principal, acc...)
		return ok && need, "共有ファイルからPCへの転送"
	}
	return false, ""
}

func findToolByName(name string) (tool, bool) {
	for _, t := range tools {
		if t.name == name {
			return t, true
		}
	}
	return tool{}, false
}

// mcpCreateConfirmTask は、オーナー承認が必要な非同期ツールを input_required のタスクにする。
// この時点ではジョブも承認依頼も作らない。tasks/update で実行元ユーザーが同意して初めて下地を作る。
func (h *Hub) mcpCreateConfirmTask(s *session, t tool, args map[string]any, summary string) (map[string]any, string, *mcpFailure) {
	now := h.now().Unix()
	argsJSON, _ := json.Marshal(args)
	reqs, _ := json.Marshal(confirmInputRequests(summary))
	task := mcpTask{
		ID:             "task_" + randString(18),
		OwnerID:        s.ID,
		Tool:           t.name,
		RefKind:        "job",
		RefID:          "", // 下地のジョブはまだ無い
		State:          "input_required",
		StatusMessage:  "実行元ユーザーの確認待ち",
		CreatedAt:      now,
		UpdatedAt:      now,
		TTLMs:          h.setting("mcp_task_ttl_sec") * 1000,
		PollIntervalMs: h.setting("mcp_task_poll_interval_ms"),
		InputRequests:  string(reqs),
		PendingTool:    t.name,
		PendingArgs:    string(argsJSON),
		InputExpiresAt: now + h.setting("mcp_task_confirm_sec"),
	}
	if _, err := h.db.Exec(`INSERT INTO mcp_tasks(id,owner_id,tool,ref_kind,ref_id,state,status_message,created_at,updated_at,
		ttl_ms,poll_interval_ms,input_requests,pending_tool,pending_args,input_expires_at)
		VALUES(?,?,?,'job','','input_required',?,?,?,?,?,?,?,?,?)`,
		task.ID, task.OwnerID, task.Tool, task.StatusMessage, task.CreatedAt, task.UpdatedAt,
		task.TTLMs, task.PollIntervalMs, task.InputRequests, task.PendingTool, task.PendingArgs, task.InputExpiresAt); err != nil {
		return nil, "", mcpInternal
	}
	h.audit(s.ID, "mcp.task.input_required", task.ID, true, t.name)
	return taskView(task), "task", nil
}

// mcpTaskUpdate は tasks/update。input_required のタスク（実行元ユーザーの確認待ち）に
// inputResponses を渡されたら、同意なら下地のツール呼び出しを実行し、拒否なら取り消す。
// それ以外の状態・未知のキーへの応答は仕様どおり無視して空の ack を返す。
func (h *Hub) mcpTaskUpdate(r *http.Request, api http.Handler, s *session, taskID string, responses map[string]any) (map[string]any, *mcpFailure) {
	t, me := h.loadOwnTask(s, taskID)
	if me != nil {
		return nil, me
	}
	if t.State != "input_required" {
		return map[string]any{}, nil
	}
	now := h.now().Unix()
	if !confirmAccepted(responses) {
		h.setTaskCancelled(&t, "依頼者が実行をキャンセルしました", now)
		h.audit(s.ID, "mcp.task.update", t.ID, true, "declined")
		return map[string]any{}, nil
	}
	toolDef, ok := findToolByName(t.PendingTool)
	if !ok {
		clearTaskInput(&t)
		h.setTaskFailed(&t, -32603, "確認待ちの操作が見つかりません", now)
		return map[string]any{}, nil
	}
	pending := map[string]any{}
	_ = json.Unmarshal([]byte(t.PendingArgs), &pending)
	// 権限・停止・端末状態はここで下地のハンドラが最新の状態で判定し直す（同意は承認の代替ではない）。
	res, status, raw := h.callToolRaw(r, api, toolDef, pending)
	clearTaskInput(&t)
	t.UpdatedAt = now
	if status == 0 || status >= 400 || res["isError"] == true {
		b, _ := json.Marshal(res)
		t.State, t.StatusMessage = "completed", "実行できませんでした"
		t.ResultJSON, t.ErrorJSON = string(b), ""
		h.saveMcpTask(t)
		h.audit(s.ID, "mcp.task.update", t.ID, false, toolDef.name)
		return map[string]any{}, nil
	}
	var refKind, refID string
	if toolDef.name == "ai_task" {
		var o struct {
			TaskID string `json:"task_id"`
		}
		if json.Unmarshal(raw, &o) == nil && o.TaskID != "" {
			refKind, refID = "ai_task", o.TaskID
		}
	} else {
		var o struct {
			JobID string `json:"job_id"`
		}
		if json.Unmarshal(raw, &o) == nil && o.JobID != "" {
			refKind, refID = "job", o.JobID
		}
	}
	if refID == "" {
		b, _ := json.Marshal(res)
		t.State, t.StatusMessage = "completed", "実行できませんでした"
		t.ResultJSON, t.ErrorJSON = string(b), ""
		h.saveMcpTask(t)
		return map[string]any{}, nil
	}
	t.RefKind, t.RefID = refKind, refID
	t.State, t.StatusMessage = "working", ""
	h.saveMcpTask(t)
	h.syncTask(&t)
	h.audit(s.ID, "mcp.task.update", t.ID, true, toolDef.name)
	return map[string]any{}, nil
}

// mcpToolCall は tools/call の入口。MRTR（入力不足の elicitation・承認前の確認）と
// Tasks 拡張（非同期処理のタスク化）を、現代のクライアント（2026-07-28）にだけ適用する。
func (h *Hub) mcpToolCall(r *http.Request, api http.Handler, s *session, t tool, args map[string]any, meta map[string]any, reqState string, responses map[string]any, modern bool) (map[string]any, string, *mcpFailure) {
	if args == nil {
		args = map[string]any{}
	}
	if !modern {
		return h.callTool(r, api, t, args), "complete", nil
	}
	elicitOK := mcpHasElicitationCap(meta)
	tasksOK := mcpHasTasksCap(meta) && mcpTaskTools[t.name] && h.Active(s.Principal)
	confirmed := false

	if reqState != "" {
		if !elicitOK {
			return nil, "", &mcpFailure{-32602, "invalid params: requestState is not allowed"}
		}
		st, me := h.verifyMRTRState(reqState, s, t.name, argsDigest(args))
		if me != nil {
			return nil, "", me
		}
		switch st.K {
		case mrtrKindMissing:
			filled, missing, declined := applyElicitResponses(t, args, st.F, responses)
			if declined {
				return h.toolErrorResult("入力がキャンセルされました"), "complete", nil
			}
			if len(missing) > 0 {
				return h.buildMissingInputRequired(s, t, filled, missing), "input_required", nil
			}
			args = filled
		case mrtrKindConfirm:
			if !confirmAccepted(responses) {
				return h.toolErrorResult("実行元ユーザーが確認をキャンセルしました"), "complete", nil
			}
			confirmed = true
		default:
			return nil, "", &mcpFailure{-32602, "invalid params: requestState is invalid"}
		}
	} else if elicitOK {
		// 初回の呼び出しで必須引数が足りないなら、ツールを実行する前に尋ねる。
		if missing := missingElicitableArgs(t, args); len(missing) > 0 {
			return h.buildMissingInputRequired(s, t, args, missing), "input_required", nil
		}
	}

	// 2026-07-28 の Tasks 拡張: MRTR のやり取りを済ませてから CreateTaskResult を返す。
	if tasksOK {
		// Tasks 対応なら確認はタスクの input_required（tasks/update）で行う。
		return h.mcpCreateTaskCall(r, api, s, t, args, elicitOK && !confirmed)
	}
	// Tasks を使わないクライアント: オーナー承認が必要な操作を、下地を作る前にその場で確認する。
	if elicitOK && !confirmed {
		if need, summary := h.taskApprovalPrecheck(s, t, args); need {
			return h.buildConfirmInputRequired(s, t, args, summary), "input_required", nil
		}
	}
	return h.callTool(r, api, t, args), "complete", nil
}
