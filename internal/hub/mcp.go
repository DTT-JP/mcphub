// MCPの入口。道具はREST APIを内部で呼ぶだけなので、権限と拒否の結果はRESTと同じになる。
// 2026-07-28版(状態なし)と、initialize を使う以前の版の両方に答える。
package hub

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

const mcpModern = "2026-07-28"

var mcpLegacy = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

type tool struct {
	name, description, method, path string
	// "名前:型" を並べる。型は s(文字) i(整数) b(真偽) a(文字の配列)。末尾の ! は必須
	args string
}

var tools = []tool{
	{"ai_result", "外部AIの依頼の結果を取得", "GET", "/api/v1/ai/tasks/{id}", "id:s!"},
	{"ai_models_list", "利用可能な外部AI(Gemini)モデル一覧", "GET", "/api/v1/ai/models", ""},
	{"ai_task", "外部AI(Gemini)に依頼", "POST", "/api/v1/ai/tasks", "prompt:s! file_ids:a model:s purpose:s thinking_level:s thinking_budget:i"},
	{"board_post_create", "掲示板スレッドに返信投稿(notify_targetsで呼び出し通知可)", "POST", "/api/v1/board/threads/{id}/posts", "id:s! body:s! reply_to:s notify_targets:a urgency:s"},
	{"board_thread_create", "掲示板スレッドを作成(notify_targetsで呼び出し通知可)", "POST", "/api/v1/board/threads", "title:s! body:s! notify_targets:a urgency:s"},
	{"board_thread_get", "掲示板スレッドと投稿一覧を取得", "GET", "/api/v1/board/threads/{id}", "id:s! after:i"},
	{"board_threads_list", "掲示板スレッド一覧", "GET", "/api/v1/board/threads", "after:i"},
	{"call_action", "呼び出しの状態を変更(claim,renew,done,failed,snooze,cancel)", "POST", "/api/v1/calls/{id}/{action}", "id:s! action:s! claim_id:s not_before:s result_ref:s"},
	{"call_create", "呼び出しを作成。持ち主宛は target_id=owner", "POST", "/api/v1/calls", "target_id:s! kind:s! urgency:s not_before:s expires_at:s detail_ref:s"},
	{"calls_list", "自分宛の呼び出し", "GET", "/api/v1/calls", "after:i"},
	{"command_run", "PCでコマンドを実行", "POST", "/api/v1/devices/{device_id}/jobs", "device_id:s! command:s! cwd:s elevated:b timeout_sec:i"},
	{"device_file_delete", "PCのファイルを削除", "DELETE", "/api/v1/devices/{device_id}/files", "device_id:s! path:s!"},
	{"device_file_push", "PCのファイルを共有ファイルへ直接送る(ストリーム転送)。結果はjob_getで確認", "POST", "/api/v1/devices/{device_id}/file-push", "device_id:s! path:s! name:s"},
	{"device_file_pull", "共有ファイルをPCへ直接保存する(ストリーム転送)。結果はjob_getで確認", "POST", "/api/v1/devices/{device_id}/file-pull", "device_id:s! file_id:s! path:s! if_match:s"},
	{"device_file_read", "PCのフォルダ一覧かファイル内容", "GET", "/api/v1/devices/{device_id}/files", "device_id:s! path:s!"},
	{"device_file_write", "PCにテキストを書く。上書きは今のsha256をif_matchに指定", "PUT", "/api/v1/devices/{device_id}/files", "device_id:s! path:s! content:s! if_match:s"},
	{"devices_list", "PC一覧", "GET", "/api/v1/devices", ""},
	{"directory_list", "AI・オーナーの名前・種別・ID・最終接続・起き方一覧", "GET", "/api/v1/directory", ""},
	{"file_delete", "共有ファイルを削除", "DELETE", "/api/v1/files/{id}", "id:s!"},
	{"file_read", "共有ファイルを読む(offsetから最大length)", "GET", "/api/v1/files/{id}", "id:s! offset:i length:i"},
	{"file_text_write", "共有テキストファイルを直接作成・上書き・追記(mode: create|overwrite|append)", "POST", "/api/v1/files/text", "name:s! content:s! mode:s if_match:s"},
	{"file_versions_list", "共有ファイルの版履歴一覧", "GET", "/api/v1/files/{id}/versions", "id:s!"},
	{"files_list", "共有ファイル一覧(include_historyで旧版も含める)", "GET", "/api/v1/files", "after:i include_history:b"},
	{"job_cancel", "仕事を中止", "DELETE", "/api/v1/jobs/{id}", "id:s!"},
	{"job_get", "仕事の状態と出力(dataはbase64)", "GET", "/api/v1/jobs/{id}", "id:s! after:i"},
	{"mail_list", "受信メール", "GET", "/api/v1/mail", "after:i"},
	{"mail_send", "メール送信。持ち主宛は owner", "POST", "/api/v1/mail", "to:a! subject:s body:s attachment_ids:a reply_to:s urgency:s"},
	{"mail_send_and_call", "メール送信と呼び出し作成を1回で原子的に実行", "POST", "/api/v1/mail-and-call", "to:a! subject:s body:s attachment_ids:a reply_to:s urgency:s not_before:s expires_at:s detail_ref:s"},
	{"screenshot", "ウィンドウを撮影。window_id はウィンドウID、または画面全体の screen(主モニタ) / screen:all(全モニタ) / monitor:0(番号でモニタ指定)", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/screenshot", "device_id:s! window_id:s!"},
	{"sign_get", "PCの表札を確認", "GET", "/api/v1/devices/{device_id}/sign", "device_id:s!"},
	{"sign_set", "PCの表札を設定(free,in_use,forbidden)", "PUT", "/api/v1/devices/{device_id}/sign", "device_id:s! state:s! reason:s ttl_sec:i"},
	{"window_input", "撮影したウィンドウをマウスとキーで操作。at,toは{x,y}。action: move/click/double_click/drag/scroll/keys/text/paste/type_keys。paste=クリップボード経由で貼り付け(IME/Electron向け, restore_clipboardで元に戻す, 既定true)、type_keys=ASCII文字を仮想キーで1文字ずつ送る(delay_ms: 0..200, 既定15)", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/input", "device_id:s! window_id:s! capture_id:s! action:s! button:s at:o to:o delta_x:i delta_y:i keys:a text:s delay_ms:i restore_clipboard:b"},
	{"window_state", "前面化・最小化・移動などの操作", "POST", "/api/v1/devices/{device_id}/windows/{window_id}/state", "device_id:s! window_id:s! action:s! x:i y:i width:i height:i"},
	{"whoami", "自分自身のprincipal ID・名前・種別・個別ボードID・起き方を取得", "GET", "/api/v1/whoami", ""},
	{"windows_list", "PCのウィンドウ一覧", "GET", "/api/v1/devices/{device_id}/windows", "device_id:s!"},
}

func schema(args string) map[string]any {
	types := map[string]map[string]any{"s": {"type": "string"}, "i": {"type": "integer"}, "b": {"type": "boolean"},
		"a": {"type": "array", "items": map[string]any{"type": "string"}}, "o": {"type": "object"}}
	props, required := map[string]any{}, []string{}
	for _, f := range strings.Fields(args) {
		name, kind, _ := strings.Cut(f, ":")
		kind, must := strings.CutSuffix(kind, "!")
		props[name] = types[kind]
		if must {
			required = append(required, name)
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required}
}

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
	bad := func(msg string) map[string]any {
		return map[string]any{"isError": true, "content": []any{textContent(msg)}}
	}
	rest := map[string]any{}
	for k, v := range args {
		rest[k] = v
	}
	path := t.path
	for _, name := range []string{"id", "action", "device_id", "window_id"} {
		if strings.Contains(path, "{"+name+"}") {
			v, _ := rest[name].(string)
			if v == "" || v == "." || v == ".." {
				return bad(name + " が必要です")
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
	if t.name == "device_file_push" || t.name == "device_file_pull" {
		// 直接転送は path なども本文(JSON)で渡す
		body, _ = json.Marshal(rest)
		rest = map[string]any{}
	}
	for _, k := range []string{"after", "path", "include_history"} {
		if v := take(k); v != "" {
			query.Set(k, v)
		}
	}
	switch t.name {
	case "file_read":
		offset, ok1 := rest["offset"].(float64)
		length, ok2 := rest["length"].(float64)
		if max := float64(h.setting("device_file_max_bytes")); !ok2 || length <= 0 || length > max {
			length = max
		}
		if !ok1 || offset < 0 {
			offset = 0
		}
		if offset > 1<<40 {
			return bad("offset が大きすぎます")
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
		return bad("引数が不正です")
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
	switch {
	case t.name == "screenshot" && w.status == 200 && json.Unmarshal(out, &capture) == nil && capture.Image != "":
		var meta map[string]any
		json.Unmarshal(out, &meta)
		delete(meta, "image_base64")
		b, _ := json.Marshal(meta)
		res["content"] = []any{map[string]any{"type": "image", "data": capture.Image, "mimeType": capture.Mime}, textContent(string(b))}
	case t.name == "file_read" && w.status < 300 && !utf8.Valid(out):
		res["content"] = []any{textContent("base64:" + base64.StdEncoding.EncodeToString(out))}
	case len(out) == 0:
		res["content"] = []any{textContent("OK")}
	default:
		res["content"] = []any{textContent(string(out))}
	}
	return res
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
				Name          string
				Arguments     map[string]any
				Version       string          `json:"protocolVersion"`
				Meta          map[string]any  `json:"_meta"`
				Notifications json.RawMessage `json:"notifications"`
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
			switch {
			case header != version || r.Header.Get("Mcp-Method") != in.Method || (in.Method == "tools/call" && name != in.Params.Name):
				rpcErr(400, -32020, "Header mismatch", nil)
				return
			case version != mcpModern:
				rpcErr(400, -32022, "Unsupported protocol version", map[string]any{"supported": []string{mcpModern}, "requested": version})
				return
			}
		}
		info := map[string]any{"name": "mcphub", "version": "0.1.0"}
		result := func(v map[string]any, cacheable bool) {
			if modern {
				v["resultType"] = "complete"
				v["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": info}
				if cacheable {
					v["ttlMs"], v["cacheScope"] = 0, "private"
				}
			}
			reply(200, "result", v)
		}
		switch {
		case modern && in.Method == "subscriptions/listen":
			// 長寿命の SSE ストリーム。ここで応答を返しきる(JSON では返さない)
			h.serveSubscription(w, r, s, in.ID, in.Params.Notifications)
		case modern && in.Method == "server/discover":
			result(map[string]any{"supportedVersions": []string{mcpModern}, "capabilities": map[string]any{
				"tools": map[string]any{}, "resources": map[string]any{"subscribe": true}}}, true)
		case !modern && in.Method == "initialize":
			v := in.Params.Version
			if !slices.Contains(mcpLegacy, v) {
				v = mcpLegacy[0]
			}
			result(map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": info}, false)
		case !modern && in.Method == "ping":
			result(map[string]any{}, false)
		case in.Method == "tools/list":
			list := []any{}
			for _, t := range tools {
				list = append(list, map[string]any{"name": t.name, "description": t.description, "inputSchema": schema(t.args)})
			}
			result(map[string]any{"tools": list}, true)
		case in.Method == "tools/call":
			i := slices.IndexFunc(tools, func(t tool) bool { return t.name == in.Params.Name })
			if i < 0 {
				rpcErr(200, -32602, "unknown tool", nil)
				return
			}
			result(h.callTool(r, api, tools[i], in.Params.Arguments), false)
		default:
			status := 200
			if modern {
				status = 404
			}
			rpcErr(status, -32601, "method not found", nil)
		}
	}
}
