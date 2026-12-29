package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMCPPromptsListGet(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("prompt-ai", "ai")
	tok := e.token(ai)
	e.clock.add(time.Minute)

	// レガシー initialize の capabilities に prompts(listChanged) がある
	init := e.mcpRPC(tok, false, "initialize", map[string]any{"protocolVersion": "2025-11-25"})
	icaps := mcpResultMap(t, init)["capabilities"].(map[string]any)
	if pc, ok := icaps["prompts"].(map[string]any); !ok || pc["listChanged"] != true {
		t.Fatalf("legacy capabilities.prompts = %v", icaps["prompts"])
	}
	// server/discover の capabilities にも prompts(listChanged) がある
	disc := e.mcpRPC(tok, true, "server/discover", map[string]any{})
	dcaps := mcpResultMap(t, disc)["capabilities"].(map[string]any)
	if pc, ok := dcaps["prompts"].(map[string]any); !ok || pc["listChanged"] != true {
		t.Fatalf("discover capabilities.prompts = %v", dcaps["prompts"])
	}

	// prompts/list: guides の見出し情報のみ・body は含めない
	out := e.mcpRPC(tok, true, "prompts/list", map[string]any{})
	listRes := mcpResultMap(t, out)
	if _, ok := listRes["ttlMs"]; !ok {
		t.Fatalf("prompts/list modern result missing ttlMs: %v", listRes)
	}
	if listRes["cacheScope"] == "" || listRes["cacheScope"] == nil {
		t.Fatalf("prompts/list modern result missing cacheScope: %v", listRes)
	}
	items, _ := listRes["prompts"].([]any)
	if len(items) != len(builtinGuides) || len(items) < 8 {
		t.Fatalf("prompts/list count = %d, want %d", len(items), len(builtinGuides))
	}
	byName := map[string]map[string]any{}
	for _, raw := range items {
		m := raw.(map[string]any)
		name, _ := m["name"].(string)
		if name == "" || m["title"] == nil || m["description"] == nil {
			t.Fatalf("prompt heading fields: %v", m)
		}
		if _, hasBody := m["body"]; hasBody {
			t.Fatalf("prompts/list must not include body: %v", m)
		}
		args, _ := m["arguments"].([]any)
		if len(args) != 1 {
			t.Fatalf("prompt %s arguments = %v", name, m["arguments"])
		}
		arg := args[0].(map[string]any)
		if arg["name"] != "goal" || arg["required"] != false {
			t.Fatalf("prompt %s goal argument = %v", name, arg)
		}
		byName[name] = m
	}
	mg := byName["mail"]
	if mg == nil {
		t.Fatal("mail prompt missing")
	}
	desc, _ := mg["description"].(string)
	g, err := e.h.loadGuide("mail")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(desc, g.Summary) || !strings.Contains(desc, g.WhenToUse) {
		t.Fatalf("mail prompt description must combine summary and when_to_use: %q", desc)
	}

	// prompts/get: 本文を messages[role:user] で返す
	getRes := mcpResultMap(t, e.mcpRPC(tok, true, "prompts/get", map[string]any{"name": "mail"}))
	msgs, _ := getRes["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("prompts/get messages = %v", getRes)
	}
	m0 := msgs[0].(map[string]any)
	content := m0["content"].(map[string]any)
	if m0["role"] != "user" || content["type"] != "text" || content["text"] != g.Body {
		t.Fatalf("prompts/get message = %v", m0)
	}
	if strings.Contains(content["text"].(string), "## 目的") {
		t.Fatal("goal was appended without being given")
	}

	// 任意引数 goal は末尾に付く
	getGoal := mcpResultMap(t, e.mcpRPC(tok, true, "prompts/get", map[string]any{
		"name": "mail", "arguments": map[string]any{"goal": "目的テストを完了する"},
	}))
	gtext := getGoal["messages"].([]any)[0].(map[string]any)["content"].(map[string]any)["text"].(string)
	if !strings.HasPrefix(gtext, strings.TrimRight(g.Body, "\n")) || !strings.HasSuffix(gtext, "## 目的\n目的テストを完了する") {
		t.Fatalf("prompts/get with goal = %q", gtext)
	}

	// 存在しない name は -32602
	if code := mcpErrCode(e.mcpRPC(tok, true, "prompts/get", map[string]any{"name": "no_such_prompt"})); code != -32602 {
		t.Fatalf("unknown prompt code = %v", code)
	}

	// Mcp-Name ヘッダーの食い違いは 400 -32020
	e.clock.add(time.Second)
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "prompts/get",
		"params": map[string]any{"name": "mail", "_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": mcpModern}}})
	req, _ := http.NewRequest("POST", "/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("MCP-Protocol-Version", mcpModern)
	req.Header.Set("Mcp-Method", "prompts/get")
	req.Header.Set("Mcp-Name", "board")
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, req)
	var hdrOut map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &hdrOut)
	if w.Code != 400 || mcpErrCode(hdrOut) != -32020 {
		t.Fatalf("Mcp-Name mismatch = %d %v", w.Code, hdrOut)
	}

	// ガイド変更（提案承認）が prompts/list / prompts/get に即反映される
	prop := e.want(201, "POST", "/api/v1/guides/mail/proposals", tok,
		`{"title":"メール（改）","summary":"新しいサマリ","when_to_use":"新しい用途","body":"# 新しい本文"}`)
	pid, _ := prop["id"].(string)
	if pid == "" {
		t.Fatalf("proposal = %v", prop)
	}
	e.want(200, "POST", "/api/admin/guides/proposals/"+pid+"/decision", e.admin, `{"decision":"approve"}`)

	list2 := mcpResultMap(t, e.mcpRPC(tok, true, "prompts/list", map[string]any{}))
	var mailDesc string
	for _, raw := range list2["prompts"].([]any) {
		m := raw.(map[string]any)
		if m["name"] == "mail" {
			mailDesc, _ = m["description"].(string)
		}
	}
	if !strings.Contains(mailDesc, "新しいサマリ") || !strings.Contains(mailDesc, "新しい用途") {
		t.Fatalf("prompts/list did not reflect guide update: %q", mailDesc)
	}
	get2 := mcpResultMap(t, e.mcpRPC(tok, true, "prompts/get", map[string]any{"name": "mail"}))
	if txt := get2["messages"].([]any)[0].(map[string]any)["content"].(map[string]any)["text"].(string); txt != "# 新しい本文" {
		t.Fatalf("prompts/get did not reflect guide update: %q", txt)
	}

	// 既存の guides_list / guide_get ツールは影響を受けない
	h := e.h.Handler()
	failed, gtxt := e.mcpTool(h, tok, "guides_list", map[string]any{})
	if failed || !strings.Contains(gtxt, "mail") {
		t.Fatalf("guides_list affected: %v %.200s", failed, gtxt)
	}
	failed, gtxt = e.mcpTool(h, tok, "guide_get", map[string]any{"id": "mail"})
	if failed {
		t.Fatalf("guide_get failed: %s", gtxt)
	}
	var gm map[string]any
	if json.Unmarshal([]byte(gtxt), &gm) != nil || gm["body"] != "# 新しい本文" {
		t.Fatalf("guide_get body = %s", gtxt)
	}
}

func TestSubscriptionsPromptsListChanged(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("prompt-sub-ai", "ai")
	tok := e.token(ai)
	srv := httptest.NewServer(e.h.Handler())
	t.Cleanup(func() {
		e.h.ShutdownSubscribers("test_end")
		srv.Close()
	})
	modern := []string{"MCP-Protocol-Version", "2026-07-28", "Mcp-Method", "subscriptions/listen"}

	_, st := openListen(t, srv.URL, tok, listenBody("5", map[string]any{"promptsListChanged": true}), modern...)
	if st == nil {
		t.Fatal("not SSE")
	}
	ack := st.next(t)
	notif := ack["params"].(map[string]any)["notifications"].(map[string]any)
	if notif["promptsListChanged"] != true {
		t.Fatalf("ack must include promptsListChanged: %v", notif)
	}

	// ガイド提案の承認で prompts/list_changed が届く
	prop := e.want(201, "POST", "/api/v1/guides/mail/proposals", tok,
		`{"title":"t","summary":"s","when_to_use":"w","body":"# body"}`)
	e.want(200, "POST", "/api/admin/guides/proposals/"+prop["id"].(string)+"/decision", e.admin, `{"decision":"approve"}`)
	ev := st.next(t)
	if ev["method"] != "notifications/prompts/list_changed" || subID(ev) != float64(5) {
		t.Fatalf("list_changed event = %v", ev)
	}
	st.res.Body.Close()
	<-st.done
}
