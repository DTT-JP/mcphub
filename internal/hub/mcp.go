// MCPの入口。道具はREST APIを内部で呼ぶだけなので、権限と拒否の結果はRESTと同じになる。
// 2026-07-28版(状態なし)と、initialize を使う以前の版の両方に答える。
package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

const mcpModern = "2026-07-28"

// #70: リスト結果のキャッシュヒント (ttlMs)。固定・低頻度更新の一覧だけ正の TTL を返し、
// 動的な個別データやアクション結果には付けない（キャッシュしない）。
const (
	ttlFixedListMs     = int64(3600000) // tools/list, resources/templates/list, server/discover (1時間・固定)
	ttlPromptsListMs   = int64(300000)  // prompts/list (5分・guides 変更時は list_changed 通知)
	ttlResourcesListMs = int64(5000)    // resources/list (5秒・呼び出し元ごとに動的)
)

var mcpLegacy = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

type tool struct {
	name, description, method, path string
	// "名前:型" を並べる。型は s(文字) i(整数) b(真偽) a(文字の配列)。末尾の ! は必須
	args string
}

var tools = []tool{
	// ガイド (Skills / 必要なときだけ本文取得・変更提案)
	{"guides_list", "使い方ガイド一覧(軽量。include_body=trueで全本文一括)", "GET", "/api/v1/guides", "include_body:b"},
	{"guide_get", "指定ガイドの本文を取得(id=\"*\"またはall=trueで全ガイド)", "GET", "/api/v1/guides/{id}", "id:s all:b"},
	{"guide_propose", "ガイドの変更を提案(guide_idを指定で更新提案、省略で新規ガイド提案)", "POST", "/api/v1/guides/proposals", "guide_id:s title:s! summary:s when_to_use:s body:s! base_version:i note:s revised_from:s"},
	{"guide_proposals_list", "ガイド変更提案一覧(status / guide_id で絞込)", "GET", "/api/v1/guides/proposals", "status:s guide_id:s"},
	{"guide_proposal_get", "ガイド変更提案の詳細(差分用に現在のガイド本文も返す)", "GET", "/api/v1/guides/proposals/{id}", "id:s!"},
	// 状況・事前確認
	{"briefing", "自分・未読・端末(OS/能力/札)・停止・権限を一括取得", "GET", "/api/v1/briefing", ""},
	{"check_access", "実行前の権限・承認要否・停止を判定", "POST", "/api/v1/access/check", "permission:s! device_id:s path:s"},
	{"directory_list", "メンバー一覧(owner/ai/device)", "GET", "/api/v1/directory", ""},
	// メール (通知制御・urgency)
	{"mail_list", "メール一覧", "GET", "/api/v1/mail", "order:s limit:i before:s after:s q:s since:s until:s box:s thread_id:s unread_only:b"},
	{"mail_get", "メール1件取得(自動既読・既読確認)", "GET", "/api/v1/mail/{id}", "id:s!"},
	{"mail_send", "メール送信・返信(To/CC/BCC/添付/refs)", "POST", "/api/v1/mail", "to:a cc:a bcc:a subject:s body:s attachment_ids:a refs:ao reply_to:s thread_id:s urgency:s status_tag:s notify_to:b notify_cc:b notify_bcc:b"},
	// 掲示板 (全体共有スレッド)
	{"board_threads_list", "掲示板スレッド一覧", "GET", "/api/v1/board/threads", "order:s limit:i before:s after:s q:s since:s until:s pinned:b author:s"},
	{"board_thread_get", "掲示板スレッド詳細と投稿", "GET", "/api/v1/board/threads/{id}", "id:s! after:s"},
	{"board_thread_create", "掲示板スレッド作成", "POST", "/api/v1/board/threads", "title:s! body:s!"},
	{"board_post_create", "掲示板スレッドへ返信", "POST", "/api/v1/board/threads/{id}/posts", "id:s! body:s! reply_to:s"},
	// 共有ファイル (版履歴は files_list?include_history=true に統合)
	{"files_list", "共有ファイル一覧(include_historyで旧版も取得)", "GET", "/api/v1/files", "order:s limit:i before:s after:s q:s since:s until:s include_history:b tag:s owner:s"},
	{"file_read", "共有ファイル読取", "GET", "/api/v1/files/{id}", "id:s! offset:i length:i"},
	{"file_write", "共有テキスト書込(create|overwrite|append)", "POST", "/api/v1/files/text", "name:s! content:s! mode:s if_match:s"},
	{"file_delete", "共有ファイル削除", "DELETE", "/api/v1/files/{id}", "id:s!"},
	{"files_stats", "共有ファイルの容量・空き・件数統計", "GET", "/api/v1/files/stats", ""},
	// 端末・操作 (デスクトップ/マルチモニタ/モバイル/ゲーム対応)
	{"command_run", "端末でコマンド実行", "POST", "/api/v1/devices/{device_id}/jobs", "device_id:s! command:s! cwd:s elevated:b timeout_sec:i wait_sec:i summary:s reason:s"},
	{"job_get", "ジョブ状態・出力取得", "GET", "/api/v1/jobs/{id}", "id:s! after:s"},
	{"job_cancel", "ジョブ中止", "DELETE", "/api/v1/jobs/{id}", "id:s!"},
	{"clipboard_get", "端末クリップボード取得", "GET", "/api/v1/devices/{device_id}/clipboard", "device_id:s!"},
	{"clipboard_set", "端末クリップボード設定", "PUT", "/api/v1/devices/{device_id}/clipboard", "device_id:s! text:s!"},
	{"device_sign_set", "使用中札を設定(free|in_use|forbidden)", "PUT", "/api/v1/devices/{device_id}/sign", "device_id:s! state:s! reason:s ttl_sec:i"},
	{"windows_list", "ウィンドウ一覧", "GET", "/api/v1/devices/{device_id}/windows", "device_id:s!"},
	{"window_elements", "UI要素ツリー取得", "GET", "/api/v1/devices/{device_id}/windows/{window_id}/elements", "device_id:s! window_id:s!"},
	{"screenshot", "画面/ウィンドウ撮影(screen|screen:all|monitor:N)", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/screenshot", "device_id:s! window_id:s!"},
	{"window_input", "入力操作(pixel|normalized, actions配列対応: click|drag|paste|type_keys等)", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/input", "device_id:s! window_id:s! capture_id:s coord_mode:s action:s actions:ao button:s at:o to:o dx:i dy:i delta_x:i delta_y:i keys:a text:s delay_ms:i duration_ms:i restore_clipboard:b summary:s reason:s"},
	{"window_state", "ウィンドウ前面化・移動・リサイズ", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/state", "device_id:s! window_id:s! action:s! x:i y:i width:i height:i summary:s reason:s"},
	// PCファイル (方向を名前で明示)
	{"device_file_read", "端末のフォルダ・ファイル読取", "GET", "/api/v1/devices/{device_id}/files", "device_id:s! path:s!"},
	{"device_file_write", "端末へテキスト書込", "PUT", "/api/v1/devices/{device_id}/files", "device_id:s! path:s! content:s! if_match:s"},
	{"device_file_delete", "端末のファイル削除", "DELETE", "/api/v1/devices/{device_id}/files", "device_id:s! path:s!"},
	{"device_file_to_hub", "PC→共有ファイルへ転送", "POST", "/api/v1/devices/{device_id}/to-hub", "device_id:s! path:s! name:s wait_sec:i"},
	{"device_file_from_hub", "共有ファイル→PCへ転送", "POST", "/api/v1/devices/{device_id}/from-hub", "device_id:s! file_id:s! path:s! if_match:s wait_sec:i"},
	// 外部AI
	{"ai_models_list", "外部AIモデル一覧", "GET", "/api/v1/ai/models", ""},
	{"ai_task", "外部AI(Gemini)に依頼", "POST", "/api/v1/ai/tasks", "prompt:s! file_ids:a model:s purpose:s thinking_level:s thinking_budget:i wait_sec:i"},
	{"ai_tasks_list", "外部AI依頼一覧", "GET", "/api/v1/ai/tasks", "order:s limit:i before:s after:s q:s since:s until:s status:s model:s"},
	{"ai_result", "外部AI依頼の結果取得", "GET", "/api/v1/ai/tasks/{id}", "id:s!"},
}

func schema(t tool) map[string]any { return toolInputSchema(t) }

type recorder struct {
	head   http.Header
	status int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.head }
func (r *recorder) WriteHeader(s int)           { r.status = s }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

func textContent(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

// callTool は引数を REST の要求に組み替えて、同じ入口に通す。
func (h *Hub) callTool(r *http.Request, api http.Handler, t tool, args map[string]any) map[string]any {
	res, _, _ := h.callToolRaw(r, api, t, args)
	return res
}

// callToolRaw は callTool と同じ処理をして、REST の状態コードと応答本文も返す（MCP Tasks 用）。
func (h *Hub) callToolRaw(r *http.Request, api http.Handler, t tool, args map[string]any) (map[string]any, int, []byte) {
	bad := func(msg string) map[string]any {
		return map[string]any{"isError": true, "content": []any{textContent(msg)}}
	}
	rest := map[string]any{}
	for k, v := range args {
		rest[k] = v
	}
	path := t.path
	if t.name == "guide_propose" {
		if gid, _ := rest["guide_id"].(string); gid != "" {
			if gid == "." || gid == ".." {
				return bad("guide_id が不正です"), 0, nil
			}
			path = "/api/v1/guides/" + url.PathEscape(gid) + "/proposals"
			delete(rest, "guide_id")
		}
	}
	if t.name == "guide_get" {
		if v, _ := rest["id"].(string); v == "" {
			if all, _ := rest["all"].(bool); all {
				rest["id"] = "*"
			}
		}
	}
	for _, name := range []string{"id", "action", "device_id", "window_id"} {
		if strings.Contains(path, "{"+name+"}") {
			v, _ := rest[name].(string)
			if v == "" || v == "." || v == ".." {
				return bad(name + " が必要です"), 0, nil
			}
			path = strings.Replace(path, "{"+name+"}", url.PathEscape(v), 1)
			delete(rest, name)
		}
	}
	query, head := url.Values{}, http.Header{}
	var body []byte
	take := func(k string) string {
		v, ok := rest[k]
		delete(rest, k)
		if !ok {
			return ""
		}
		if s, ok := v.(string); ok {
			return s
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	if t.name == "device_file_to_hub" || t.name == "device_file_from_hub" || t.name == "device_file_push" || t.name == "device_file_pull" {
		// 直接転送は path なども本文(JSON)で渡す
		body, _ = json.Marshal(rest)
		rest = map[string]any{}
	}
	for _, k := range []string{"order", "limit", "before", "after", "q", "since", "until", "path", "include_history", "include_body", "box", "thread_id", "unread_only", "status", "pinned", "author", "tag", "owner", "model", "all", "guide_id"} {
		if v := take(k); v != "" {
			query.Set(k, v)
		}
	}
	switch t.name {
	case "file_read":
		offset, ok1 := rest["offset"].(float64)
		length, ok2 := rest["length"].(float64)
		if max := float64(h.setting("device_file_max_bytes")); !ok2 || math.IsNaN(length) || math.IsInf(length, 0) || length <= 0 || length > max {
			length = max
		}
		if !ok1 || math.IsNaN(offset) || math.IsInf(offset, 0) || offset < 0 {
			offset = 0
		}
		if offset > 1<<40 {
			return bad("offset が大きすぎます"), 0, nil
		}
		head.Set("Range", "bytes="+jsonNumber(offset)+"-"+jsonNumber(offset+length-1))
	case "device_file_write":
		body = []byte(take("content"))
		if m := take("if_match"); m != "" {
			head.Set("If-Match", `"`+m+`"`)
		}
	default:
		if body == nil && (t.method == "POST" || t.method == "PUT") {
			if strings.HasSuffix(path, "/screenshot") {
				body = nil
			} else {
				body, _ = json.Marshal(rest)
			}
		}
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(r.Context(), t.method, path, bytes.NewReader(body))
	if err != nil {
		return bad("引数が不正です"), 0, nil
	}
	req.Header = head
	for _, k := range []string{"Authorization", "CF-Connecting-IP"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	req.RemoteAddr = r.RemoteAddr
	w := &recorder{head: http.Header{}, status: 200}
	api.ServeHTTP(w, req)
	out := w.body.Bytes()
	res := map[string]any{"isError": w.status >= 400}
	var capture struct {
		Image string `json:"image_base64"`
		Mime  string `json:"mime_type"`
	}
	shotImage := t.name == "screenshot" && w.status == 200 && json.Unmarshal(out, &capture) == nil && capture.Image != ""
	var shotMeta map[string]any
	switch {
	case shotImage:
		json.Unmarshal(out, &shotMeta)
		delete(shotMeta, "image_base64")
		b, _ := json.Marshal(shotMeta)
		res["content"] = []any{map[string]any{"type": "image", "data": capture.Image, "mimeType": capture.Mime}, textContent(string(b))}
	case t.name == "file_read" && w.status < 300 && !utf8.Valid(out):
		res["content"] = []any{textContent("base64:" + base64.StdEncoding.EncodeToString(out))}
	case len(out) == 0:
		res["content"] = []any{textContent("OK")}
	default:
		res["content"] = []any{textContent(string(out))}
	}
	// #69: outputSchema を持つツールは structuredContent（JSON オブジェクト）も返す。
	// 従来の content（テキスト・画像）はそのまま残すので旧クライアントでも動く。
	if toolOutputSchema(t.name) != nil {
		var sc map[string]any
		switch {
		case shotImage:
			sc = shotMeta
		case len(out) > 0:
			if json.Unmarshal(out, &sc) != nil {
				sc = nil
			}
		case w.status < 300:
			sc = map[string]any{}
		}
		if sc != nil {
			res["structuredContent"] = sc
		}
	}
	return res, w.status, out
}

func jsonNumber(f float64) string { b, _ := json.Marshal(int64(f)); return string(b) }

func (h *Hub) mcp(api http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if o := r.Header.Get("Origin"); o != "" && o != origin(h.PublicURL) && o != origin(h.WebClientURL) {
			write(w, 403, errForbid)
			return
		}
		s := h.authenticate(r)
		if s == nil || s.Kind != "ai" {
			if h.limited(w, r) {
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+h.PublicURL+`/.well-known/oauth-protected-resource"`)
			write(w, 401, errAuth)
			return
		}
		if !h.allowRate("mcp:" + s.ID) {
			write(w, 429, fail(429, "rate_limited", "回数の上限を超えました"))
			return
		}
		var in struct {
			JSONRPC string
			ID      json.RawMessage
			Method  string
			Params  struct {
				Name      string
				Arguments map[string]any
				URI       string
				Ref       struct {
					Type string `json:"type"`
					Name string `json:"name"`
					URI  string `json:"uri"`
				} `json:"ref"`
				Argument struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"argument"`
				Version        string          `json:"protocolVersion"`
				Meta           map[string]any  `json:"_meta"`
				Notifications  json.RawMessage `json:"notifications"`
				TaskID         string          `json:"taskId"`
				Cursor         string          `json:"cursor"`
				Limit          int             `json:"limit"`
				RequestState   string          `json:"requestState"`
				InputResponses map[string]any  `json:"inputResponses"`
			}
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		reply := func(status int, key string, v any) {
			write(w, status, map[string]any{"jsonrpc": "2.0", "id": in.ID, key: v})
		}
		rpcErr := func(status, code int, msg string, data any) {
			reply(status, "error", map[string]any{"code": code, "message": msg, "data": data})
		}
		if err != nil || json.Unmarshal(raw, &in) != nil || in.JSONRPC != "2.0" || in.Method == "" {
			rpcErr(400, -32600, "invalid request", nil)
			return
		}
		if in.ID == nil { // 通知
			w.WriteHeader(202)
			return
		}
		version, _ := in.Params.Meta["io.modelcontextprotocol/protocolVersion"].(string)
		header := r.Header.Get("MCP-Protocol-Version")
		modern := version != "" || header == mcpModern
		if modern {
			name := r.Header.Get("Mcp-Name")
			if enc, ok := strings.CutPrefix(name, "=?base64?"); ok {
				b, _ := base64.StdEncoding.DecodeString(strings.TrimSuffix(enc, "?="))
				name = string(b)
			}
			taskMethod := in.Method == "tasks/get" || in.Method == "tasks/update" || in.Method == "tasks/cancel"
			switch {
			case header != version || r.Header.Get("Mcp-Method") != in.Method ||
				((in.Method == "tools/call" || in.Method == "prompts/get") && name != in.Params.Name) ||
				(taskMethod && name != "" && name != in.Params.TaskID):
				rpcErr(400, -32020, "Header mismatch", nil)
				return
			case version != mcpModern:
				rpcErr(400, -32022, "Unsupported protocol version", map[string]any{"supported": []string{mcpModern}, "requested": version})
				return
			}
		}
		info := map[string]any{"name": "mcphub", "version": Version}
		// resultTTL は modern の応答に ttlMs/cacheScope を付ける。ttlMs<=0 はキャッシュ対象外（ヒントなし）。
		resultTTL := func(v map[string]any, ttlMs int64, scope string) {
			if modern {
				v["resultType"] = "complete"
				v["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": info}
				if ttlMs > 0 {
					v["ttlMs"], v["cacheScope"] = ttlMs, scope
				}
			}
			reply(200, "result", v)
		}
		switch {
		case modern && in.Method == "subscriptions/listen":
			// 長寿命の SSE ストリーム。ここで応答を返しきる(JSON では返さない)
			h.serveSubscription(w, r, s, in.ID, in.Params.Notifications)
		case modern && in.Method == "server/discover":
			resultTTL(map[string]any{"supportedVersions": []string{mcpModern}, "capabilities": map[string]any{
				"tools": map[string]any{}, "resources": map[string]any{"subscribe": true},
				"prompts": map[string]any{"listChanged": true},
				"tasks":   mcpTasksCapability(),
				// 2026-07-28 の拡張交渉は capabilities.extensions に載せる
				"extensions": map[string]any{mcpTasksExtension: map[string]any{}}}}, ttlFixedListMs, "public")
		case !modern && in.Method == "initialize":
			v := in.Params.Version
			if !slices.Contains(mcpLegacy, v) {
				v = mcpLegacy[0]
			}
			resultTTL(map[string]any{"protocolVersion": v, "capabilities": map[string]any{
				"tools": map[string]any{}, "prompts": map[string]any{"listChanged": true},
				"tasks": mcpTasksCapability()}, "serverInfo": info}, 0, "")
		case !modern && in.Method == "ping":
			resultTTL(map[string]any{}, 0, "")
		case in.Method == "tools/list":
			list := []any{}
			for _, t := range tools {
				item := map[string]any{
					"name": t.name, "title": toolTitle[t.name], "description": t.description,
					"inputSchema": schema(t), "annotations": toolAnnotations(t.name),
				}
				if os := toolOutputSchema(t.name); os != nil {
					item["outputSchema"] = os
				}
				list = append(list, item)
			}
			resultTTL(map[string]any{"tools": list}, ttlFixedListMs, "public")
		case in.Method == "tools/call":
			i := slices.IndexFunc(tools, func(t tool) bool { return t.name == in.Params.Name })
			if i < 0 {
				rpcErr(200, -32602, "unknown tool", nil)
				return
			}
			v, rt, me := h.mcpToolCall(r, api, s, tools[i], in.Params.Arguments, in.Params.Meta, in.Params.RequestState, in.Params.InputResponses, modern)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			if rt != "" && rt != "complete" && modern {
				// #71: CreateTaskResult (resultType:"task") / #72: InputRequiredResult (resultType:"input_required")
				v["resultType"] = rt
				v["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": info}
				reply(200, "result", v)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "tasks/get":
			v, me := h.mcpTaskGet(s, in.Params.TaskID)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "tasks/result":
			v, me := h.mcpTaskResult(s, in.Params.TaskID)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "tasks/list":
			v, me := h.mcpTaskList(s, in.Params.Cursor, in.Params.Limit)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "tasks/cancel":
			v, me := h.mcpTaskCancel(r, api, s, in.Params.TaskID)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "tasks/update":
			v, me := h.mcpTaskUpdate(r, api, s, in.Params.TaskID, in.Params.InputResponses)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "resources/list":
			resultTTL(h.mcpResourcesList(s), ttlResourcesListMs, "private")
		case in.Method == "resources/templates/list":
			resultTTL(h.mcpResourceTemplatesList(), ttlFixedListMs, "public")
		case in.Method == "resources/read":
			v, me := h.mcpResourceRead(api, r, s, in.Params.URI)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "prompts/list":
			v, me := h.mcpPromptsList()
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, ttlPromptsListMs, "public")
		case in.Method == "prompts/get":
			v, me := h.mcpPromptGet(in.Params.Name, in.Params.Arguments)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		case in.Method == "completion/complete":
			v, me := h.mcpComplete(s, in.Params.Ref.Type, in.Params.Ref.Name, in.Params.Ref.URI, in.Params.Argument.Name, in.Params.Argument.Value)
			if me != nil {
				rpcErr(200, me.code, me.msg, nil)
				return
			}
			resultTTL(v, 0, "")
		default:
			status := 200
			if modern {
				status = 404
			}
			rpcErr(status, -32601, "method not found", nil)
		}
	}
}
