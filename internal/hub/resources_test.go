package hub

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mcpRPC は MCP の JSON-RPC を直接呼ぶ（modern=true で 2026-07-28 のヘッダーと _meta を付ける）。
func (e *env) mcpRPC(token string, modern bool, method string, params map[string]any) map[string]any {
	e.t.Helper()
	e.clock.add(time.Second)
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	if modern {
		p["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": mcpModern}
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": p})
	r := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+token)
	if modern {
		r.Header.Set("MCP-Protocol-Version", mcpModern)
		r.Header.Set("Mcp-Method", method)
		if method == "tools/call" || method == "prompts/get" {
			if name, _ := params["name"].(string); name != "" {
				r.Header.Set("Mcp-Name", name)
			}
		}
	}
	w := httptest.NewRecorder()
	e.h.Handler().ServeHTTP(w, r)
	var out map[string]any
	if json.Unmarshal(w.Body.Bytes(), &out) != nil {
		e.t.Fatalf("mcp %s: %d %s", method, w.Code, w.Body)
	}
	return out
}

func mcpResultMap(t *testing.T, out map[string]any) map[string]any {
	t.Helper()
	res, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result: %v", out)
	}
	return res
}

func mcpErrCode(out map[string]any) float64 {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return c
}

func resourceURIs(res map[string]any) map[string]bool {
	got := map[string]bool{}
	items, _ := res["resources"].([]any)
	for _, raw := range items {
		if m, ok := raw.(map[string]any); ok {
			if u, _ := m["uri"].(string); u != "" {
				got[u] = true
			}
		}
	}
	return got
}

func TestMCPResourcesListReadTemplates(t *testing.T) {
	e := newEnv(t)
	d := e.newPC()
	a, b := e.principal("res-a", "ai"), e.principal("res-b", "ai")
	aTok, bTok := e.token(a), e.token(b)
	e.clock.add(time.Minute)

	// server/discover の capabilities に resources がある
	disc := e.mcpRPC(aTok, true, "server/discover", map[string]any{})
	caps := mcpResultMap(t, disc)["capabilities"].(map[string]any)
	resCaps, ok := caps["resources"].(map[string]any)
	if !ok || resCaps["subscribe"] != true {
		t.Fatalf("resources capability = %v", caps["resources"])
	}

	// 権限どおりの一覧: 既定の AI は mail.use のみ → mail と board だけ（files は出ない）
	list := mcpResultMap(t, e.mcpRPC(aTok, true, "resources/list", map[string]any{}))
	uris := resourceURIs(list)
	if !uris["mcphub://mail"] || !uris["mcphub://board"] {
		t.Fatalf("resources/list missing mail/board: %v", uris)
	}
	if uris["mcphub://files"] {
		t.Fatalf("resources/list leaked files without file.read: %v", uris)
	}

	// templates/list は 5 種類のテンプレート
	tpl := mcpResultMap(t, e.mcpRPC(aTok, true, "resources/templates/list", map[string]any{}))
	titems, _ := tpl["resourceTemplates"].([]any)
	wantTpl := []string{"mcphub://jobs/{id}", "mcphub://files/{file_id}", "mcphub://guides/{guide_id}", "mcphub://devices/{device_id}", "mcphub://ai/models/{model}"}
	if len(titems) != len(wantTpl) {
		t.Fatalf("resourceTemplates = %v", titems)
	}
	gotTpl := map[string]bool{}
	for _, raw := range titems {
		gotTpl[raw.(map[string]any)["uriTemplate"].(string)] = true
	}
	for _, w := range wantTpl {
		if !gotTpl[w] {
			t.Errorf("missing template %s", w)
		}
	}

	// mail は読める（REST と同じ一覧 JSON）
	e.want(201, "POST", "/api/v1/mail", aTok, `{"to":["`+b.ID+`"],"subject":"res-subject","body":"res-body"}`)
	rd := mcpResultMap(t, e.mcpRPC(bTok, true, "resources/read", map[string]any{"uri": "mcphub://mail"}))
	contents := rd["contents"].([]any)
	c0 := contents[0].(map[string]any)
	if c0["uri"] != "mcphub://mail" || c0["mimeType"] != "application/json" {
		t.Fatalf("mail content meta = %v", c0)
	}
	if text, _ := c0["text"].(string); !strings.Contains(text, "res-subject") {
		t.Fatalf("mail content = %s", text)
	}

	// 権限のないリソースは存在を漏らさず -32002、不正 URI は -32602
	up := e.uploadSmall(e.admin, "res.txt", []byte("hello"))
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://files"})); code != -32002 {
		t.Fatalf("files without permission = %v", code)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://files/" + up})); code != -32002 {
		t.Fatalf("file template without permission = %v", code)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://jobs/nope"})); code != -32002 {
		t.Fatalf("unknown job = %v", code)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "http://evil/x"})); code != -32602 {
		t.Fatalf("unknown scheme = %v", code)
	}

	// file.read を付けると files が一覧と読み取りに載る
	e.putGrants(a.ID, 1, `[{"permission":"file.read","effect":"allow"}]`)
	uris = resourceURIs(mcpResultMap(t, e.mcpRPC(aTok, true, "resources/list", map[string]any{})))
	if !uris["mcphub://files"] {
		t.Fatalf("files not listed after grant: %v", uris)
	}
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://files"}))
	if text := rd["contents"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, up) {
		t.Fatalf("files content = %s", text)
	}
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://files/" + up}))
	if text := rd["contents"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, `"name":"res.txt"`) {
		t.Fatalf("file template content = %s", text)
	}

	// ジョブは本人のものだけ一覧・読み取りできる
	now := e.clock.now().Unix()
	e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES('resjob-a',?,?,'command','{}','succeeded',?,?)`, d.id, a.ID, now, now)
	e.h.db.Exec(`INSERT INTO jobs(id,device_id,requester_id,kind,args,state,created_at,updated_at) VALUES('resjob-b',?,?,'command','{}','succeeded',?,?)`, d.id, b.ID, now, now)
	uris = resourceURIs(mcpResultMap(t, e.mcpRPC(aTok, true, "resources/list", map[string]any{})))
	if !uris["mcphub://jobs/resjob-a"] || uris["mcphub://jobs/resjob-b"] {
		t.Fatalf("job resources leak or missing: %v", uris)
	}
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://jobs/resjob-a"}))
	if text := rd["contents"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, `"job_id":"resjob-a"`) {
		t.Fatalf("job content = %s", text)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://jobs/resjob-b"})); code != -32002 {
		t.Fatalf("other's job = %v", code)
	}

	// guide テンプレートは本文を markdown で返す
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://guides/mail"}))
	g0 := rd["contents"].([]any)[0].(map[string]any)
	if g0["mimeType"] != "text/markdown" || !strings.Contains(g0["text"].(string), "mail_send") {
		t.Fatalf("guide content = %v", g0)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://guides/nope"})); code != -32002 {
		t.Fatalf("unknown guide = %v", code)
	}

	// device テンプレートは device.view が必要
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://devices/" + d.id})); code != -32002 {
		t.Fatalf("device without permission = %v", code)
	}
	e.putGrants(a.ID, 2, `[{"permission":"file.read","effect":"allow"},{"permission":"device.view","effect":"allow"}]`)
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://devices/" + d.id}))
	if text := rd["contents"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, d.id) {
		t.Fatalf("device content = %s", text)
	}

	// model テンプレートは ai.invoke が必要
	e.h.GeminiModel = "gemini-res-test"
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://ai/models/gemini-res-test"})); code != -32002 {
		t.Fatalf("model without permission = %v", code)
	}
	e.putGrants(a.ID, 3, `[{"permission":"file.read","effect":"allow"},{"permission":"device.view","effect":"allow"},{"permission":"ai.invoke","effect":"allow"}]`)
	rd = mcpResultMap(t, e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://ai/models/gemini-res-test"}))
	if text := rd["contents"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, `"default":true`) {
		t.Fatalf("model content = %s", text)
	}
	if code := mcpErrCode(e.mcpRPC(aTok, true, "resources/read", map[string]any{"uri": "mcphub://ai/models/unknown-model"})); code != -32002 {
		t.Fatalf("unknown model = %v", code)
	}

	// レガシー initialize でも resources/list が呼べる
	legacy := e.mcpRPC(aTok, false, "resources/list", map[string]any{})
	if _, ok := legacy["result"].(map[string]any)["resources"]; !ok {
		t.Fatalf("legacy resources/list = %v", legacy)
	}
}
