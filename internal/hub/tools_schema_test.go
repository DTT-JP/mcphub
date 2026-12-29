package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestToolSchemaMetadata(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("schema-ai", "ai")
	tok := e.token(ai)
	e.clock.add(time.Minute)

	res := mcpResultMap(t, e.mcpRPC(tok, true, "tools/list", map[string]any{}))
	list, _ := res["tools"].([]any)
	if len(list) != len(tools) || len(list) != 40 {
		t.Fatalf("tools/list count = %d, want %d", len(list), len(tools))
	}
	byName := map[string]map[string]any{}
	for _, raw := range list {
		tool := raw.(map[string]any)
		name, _ := tool["name"].(string)
		byName[name] = tool
		// #67: 呼び出し系ツールは無い
		if name == "calls_list" || name == "call_create" || name == "call_action" {
			t.Fatalf("removed tool still listed: %s", name)
		}
		// title / description
		if title, _ := tool["title"].(string); title == "" {
			t.Errorf("%s: title missing", name)
		}
		if desc, _ := tool["description"].(string); desc == "" {
			t.Errorf("%s: description missing", name)
		}
		// inputSchema (JSON Schema 2020-12)
		is, _ := tool["inputSchema"].(map[string]any)
		if is["$schema"] != jsonSchemaDialect || is["type"] != "object" {
			t.Errorf("%s: inputSchema header = %v %v", name, is["$schema"], is["type"])
		}
		if is["additionalProperties"] != false {
			t.Errorf("%s: additionalProperties must be false", name)
		}
		props, _ := is["properties"].(map[string]any)
		for arg, pv := range props {
			pm, _ := pv.(map[string]any)
			if pm == nil {
				t.Errorf("%s.%s: property is not an object", name, arg)
				continue
			}
			if d, _ := pm["description"].(string); d == "" {
				t.Errorf("%s.%s: description missing", name, arg)
			}
			if pm["type"] == nil {
				t.Errorf("%s.%s: type missing", name, arg)
			}
		}
		if _, ok := is["required"].([]any); !ok {
			t.Errorf("%s: required must be an array", name)
		}
		// annotations (4 hints)
		ann, ok := tool["annotations"].(map[string]any)
		if !ok {
			t.Errorf("%s: annotations missing", name)
		} else {
			for _, k := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
				if _, ok := ann[k].(bool); !ok {
					t.Errorf("%s: annotations.%s missing", name, k)
				}
			}
			if ann["readOnlyHint"] == true && ann["destructiveHint"] == true {
				t.Errorf("%s: readOnlyHint=true requires destructiveHint=false", name)
			}
		}
		// outputSchema (file_read はバイナリのため無し)
		if name == "file_read" {
			if _, has := tool["outputSchema"]; has {
				t.Errorf("file_read must not have outputSchema")
			}
		} else {
			os, ok := tool["outputSchema"].(map[string]any)
			if !ok || os["type"] != "object" || os["$schema"] != jsonSchemaDialect {
				t.Errorf("%s: outputSchema = %v", name, tool["outputSchema"])
			}
		}
	}

	// 代表的な引数の説明・enum・範囲・ネスト構造
	prop := func(toolName, arg string) map[string]any {
		t.Helper()
		tl := byName[toolName]
		if tl == nil {
			t.Fatalf("tool %s missing", toolName)
		}
		p := tl["inputSchema"].(map[string]any)["properties"].(map[string]any)[arg].(map[string]any)
		if p == nil {
			t.Fatalf("%s.%s missing", toolName, arg)
		}
		return p
	}
	lim := prop("mail_list", "limit")
	if lim["minimum"] != float64(1) || lim["maximum"] != float64(200) || lim["type"] != "integer" {
		t.Errorf("mail_list.limit schema = %v", lim)
	}
	order := prop("mail_list", "order")
	if en, _ := order["enum"].([]any); len(en) != 2 || en[0] != "asc" || en[1] != "desc" {
		t.Errorf("mail_list.order enum = %v", order["enum"])
	}
	refs := prop("mail_send", "refs")
	ritems, _ := refs["items"].(map[string]any)
	rprops, _ := ritems["properties"].(map[string]any)
	if rprops == nil || rprops["type"] == nil || rprops["id"] == nil {
		t.Errorf("mail_send.refs nested schema = %v", refs)
	}
	if en, _ := rprops["type"].(map[string]any)["enum"].([]any); len(en) < 5 {
		t.Errorf("mail_send.refs[].type enum = %v", rprops["type"])
	}
	at := prop("window_input", "at")
	if at["type"] != "object" || at["properties"].(map[string]any)["x"] == nil || at["properties"].(map[string]any)["y"] == nil {
		t.Errorf("window_input.at schema = %v", at)
	}
	to := prop("window_input", "to")
	if to["type"] != "object" {
		t.Errorf("window_input.to schema = %v", to)
	}
	acts := prop("window_input", "actions")
	aitems, _ := acts["items"].(map[string]any)
	aprops, _ := aitems["properties"].(map[string]any)
	if aprops == nil || aprops["action"] == nil {
		t.Errorf("window_input.actions nested schema = %v", acts)
	}
	if en, _ := aprops["action"].(map[string]any)["enum"].([]any); len(en) < 10 {
		t.Errorf("window_input.actions[].action enum = %v", aprops["action"])
	}
	if aprops["duration_ms"].(map[string]any)["maximum"] == nil {
		t.Errorf("window_input.actions[].duration_ms bounds missing: %v", aprops["duration_ms"])
	}
	cm := prop("window_input", "coord_mode")
	if en, _ := cm["enum"].([]any); len(en) != 2 {
		t.Errorf("window_input.coord_mode enum = %v", cm["enum"])
	}
	wsAct := prop("window_state", "action")
	if en, _ := wsAct["enum"].([]any); len(en) != 7 {
		t.Errorf("window_state.action enum = %v", wsAct["enum"])
	}

	// annotations の代表例
	if ann := byName["mail_list"]["annotations"].(map[string]any); ann["readOnlyHint"] != true || ann["destructiveHint"] != false || ann["idempotentHint"] != true || ann["openWorldHint"] != false {
		t.Errorf("mail_list annotations = %v", ann)
	}
	if ann := byName["command_run"]["annotations"].(map[string]any); ann["readOnlyHint"] != false || ann["destructiveHint"] != true || ann["openWorldHint"] != true {
		t.Errorf("command_run annotations = %v", ann)
	}
	if ann := byName["ai_task"]["annotations"].(map[string]any); ann["openWorldHint"] != true || ann["destructiveHint"] != false {
		t.Errorf("ai_task annotations = %v", ann)
	}
	if ann := byName["file_write"]["annotations"].(map[string]any); ann["destructiveHint"] != true || ann["readOnlyHint"] != false {
		t.Errorf("file_write annotations = %v", ann)
	}
}

func TestToolStructuredContentKeepsTextContent(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("structured-ai", "ai")
	tok := e.token(ai)
	e.clock.add(time.Minute)

	out := e.mcpRPC(tok, true, "tools/call", map[string]any{
		"name": "guides_list", "arguments": map[string]any{"include_body": false},
	})
	res := mcpResultMap(t, out)
	if res["isError"] != false {
		t.Fatalf("guides_list failed: %v", res)
	}
	content, _ := res["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("content = %v", content)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	sc, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("structuredContent missing: %v", res)
	}
	var fromText map[string]any
	if json.Unmarshal([]byte(text), &fromText) != nil {
		t.Fatalf("text content is not JSON: %s", text)
	}
	if _, ok := sc["items"].([]any); !ok {
		t.Fatalf("structuredContent.items = %v", sc)
	}
	// 従来の content テキストはそのまま残っている
	if !strings.Contains(text, `"items"`) {
		t.Fatalf("text content changed: %s", text)
	}

	// レガシー initialize の tools/call でも content は従来どおり読める
	outLegacy := e.mcpRPC(tok, false, "tools/call", map[string]any{
		"name": "guide_get", "arguments": map[string]any{"id": "mail"},
	})
	resLegacy := mcpResultMap(t, outLegacy)
	lc, _ := resLegacy["content"].([]any)
	if len(lc) != 1 || !strings.Contains(lc[0].(map[string]any)["text"].(string), "mail_send") {
		t.Fatalf("legacy content = %v", resLegacy)
	}

	// エラー時は isError=true で structuredContent もエラー JSON オブジェクト
	outErr := e.mcpRPC(tok, true, "tools/call", map[string]any{
		"name": "guide_get", "arguments": map[string]any{"id": "no_such_guide"},
	})
	resErr := mcpResultMap(t, outErr)
	if resErr["isError"] != true {
		t.Fatalf("expected isError: %v", resErr)
	}
	if _, ok := resErr["structuredContent"].(map[string]any); !ok {
		t.Fatalf("error structuredContent missing: %v", resErr)
	}
}
