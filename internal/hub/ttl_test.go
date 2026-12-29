package hub

import (
	"testing"
	"time"
)

func TestMCPListCacheHints(t *testing.T) {
	e := newEnv(t)
	ai := e.principal("ttl-ai", "ai")
	tok := e.token(ai)
	e.clock.add(time.Minute)

	// 固定・低頻度のリストは正の ttlMs と妥当な cacheScope を返す
	check := func(method string, params map[string]any, wantTTL int64, wantScope string) map[string]any {
		t.Helper()
		res := mcpResultMap(t, e.mcpRPC(tok, true, method, params))
		ttl, ok := res["ttlMs"].(float64)
		if !ok {
			t.Fatalf("%s: ttlMs missing: %v", method, res)
		}
		if int64(ttl) != wantTTL || ttl <= 0 {
			t.Errorf("%s: ttlMs = %v, want %d (positive)", method, ttl, wantTTL)
		}
		if res["cacheScope"] != wantScope {
			t.Errorf("%s: cacheScope = %v, want %s", method, res["cacheScope"], wantScope)
		}
		return res
	}

	check("server/discover", map[string]any{}, ttlFixedListMs, "public")
	check("tools/list", map[string]any{}, ttlFixedListMs, "public")
	check("resources/templates/list", map[string]any{}, ttlFixedListMs, "public")
	check("prompts/list", map[string]any{}, ttlPromptsListMs, "public")
	// 動的な resources/list は短い TTL（private）
	check("resources/list", map[string]any{}, ttlResourcesListMs, "private")
	if ttlResourcesListMs >= ttlFixedListMs {
		t.Fatalf("resources/list TTL should be short: %d", ttlResourcesListMs)
	}

	// 個別データ・アクション結果はキャッシュヒントを付けない（ttlMs なし）
	noTTL := func(method string, params map[string]any) {
		t.Helper()
		res := mcpResultMap(t, e.mcpRPC(tok, true, method, params))
		if _, has := res["ttlMs"]; has {
			t.Errorf("%s: dynamic result must not carry ttlMs: %v", method, res)
		}
		if _, has := res["cacheScope"]; has {
			t.Errorf("%s: dynamic result must not carry cacheScope: %v", method, res)
		}
	}
	noTTL("resources/read", map[string]any{"uri": "mcphub://board"})
	noTTL("prompts/get", map[string]any{"name": "mail"})
	noTTL("tools/call", map[string]any{"name": "briefing", "arguments": map[string]any{}})

	// レガシー initialize には modern 用の ttlMs フィールドを付けない
	legacy := mcpResultMap(t, e.mcpRPC(tok, false, "tools/list", map[string]any{}))
	if _, has := legacy["ttlMs"]; has {
		t.Errorf("legacy tools/list must not contain ttlMs: %v", legacy)
	}
}
