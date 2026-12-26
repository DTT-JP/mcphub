package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

var versions = map[string]bool{"2025-03-26": true, "2025-06-18": true, "2025-11-25": true}

func authenticate(r *http.Request) (name string, ok bool) {
	tok, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found || tok == "" {
		return "", false
	}
	h := hash(tok)
	mu.Lock()
	defer mu.Unlock()
	for _, g := range state.Grants {
		if g.AccessHash == h && !g.Disabled && (g.Kind == "static" || time.Now().Before(g.AccessExp)) {
			g.LastUsed, g.LastIP, g.Agent = time.Now(), clientIP(r), r.UserAgent()
			save()
			return g.Name, true
		}
	}
	return "", false
}

func tool(name, desc string, readOnly bool, props map[string]any, required []string) map[string]any {
	return map[string]any{"name": name, "description": desc,
		"inputSchema": map[string]any{"type": "object", "properties": props, "required": required},
		"annotations": map[string]any{"readOnlyHint": readOnly, "destructiveHint": false, "openWorldHint": false}}
}

func mcpRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /mcp", handleMCP)
}

func handleMCP(w http.ResponseWriter, r *http.Request) {
	who, ok := authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+baseURL+`/.well-known/oauth-protected-resource/mcp"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// 2026-07-28 は未対応。空の400を返して旧方式(initialize)に切り替えてもらう
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !versions[v] {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Name            string         `json:"name"`
			Arguments       map[string]any `json:"arguments"`
		} `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, rpcErr(nil, -32700, "parse error"))
		return
	}
	args, _ := json.Marshal(req.Params.Arguments)
	if len(args) > 500 {
		args = append(args[:500], "..."...)
	}
	entry := LogEntry{Who: who, IP: clientIP(r), Method: req.Method, Tool: req.Params.Name}
	if req.Params.Arguments != nil {
		entry.Args = strings.ToValidUTF8(string(args), "")
	}
	defer func() { addLog(entry) }()

	if req.ID == nil { // 通知
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		v := req.Params.ProtocolVersion
		if !versions[v] {
			v = "2025-11-25"
		}
		result = map[string]any{"protocolVersion": v, "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "dttjp-hub", "version": "0.1.0"}}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": []any{
			tool("ping", "Hubとの接続を確認する", true, map[string]any{}, []string{}),
			tool("write_note", "Hubのログにメモを書き込む(書き込み操作のテスト用)", false,
				map[string]any{"text": map[string]any{"type": "string"}}, []string{"text"}),
		}}
		result.(map[string]any)["tools"] = append(result.(map[string]any)["tools"].([]any), deviceTools()...)
	case "tools/call":
		text := ""
		switch req.Params.Name {
		case "ping":
			text = "pong " + time.Now().Format(time.RFC3339)
		case "write_note":
			s, _ := req.Params.Arguments["text"].(string)
			if s == "" {
				entry.Note = "error"
				writeJSON(w, 200, rpcErr(req.ID, -32602, "text is required"))
				return
			}
			text = "メモを記録しました"
		default:
			res, failed := callDevice(r.Context(), req.Params.Name, req.Params.Arguments)
			if failed {
				entry.Note = "error"
			}
			writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
			return
		}
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
	default:
		writeJSON(w, 200, rpcErr(req.ID, -32601, "method not found"))
		return
	}
	writeJSON(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

func rpcErr(id json.RawMessage, code int, msg string) any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}
}
