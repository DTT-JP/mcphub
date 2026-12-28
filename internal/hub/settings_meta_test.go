package hub

import (
	"encoding/json"
	"testing"

	assets "mcphub"
)

func TestSettingsMetaCoversAllKeys(t *testing.T) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(assets.Settings, &raw); err != nil {
		t.Fatalf("settings.json unmarshal: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("settings.json が空")
	}
	for k := range raw {
		m, ok := settingsMeta[k]
		if !ok {
			t.Errorf("settingsMeta に %q が無い", k)
			continue
		}
		if m.Title == "" || m.Description == "" || m.Unit == "" || m.Category == "" {
			t.Errorf("settingsMeta[%q] に空フィールドがある: %+v", k, m)
		}
	}
	for k := range settingsMeta {
		if _, ok := raw[k]; !ok {
			t.Errorf("settingsMeta に settings.json に存在しないキー %q がある", k)
		}
	}
	if !settingsMeta["bootstrap_code_sec"].Deprecated {
		t.Error("bootstrap_code_sec は deprecated=true であるべき")
	}
}

func TestGetSettingsIncludesMeta(t *testing.T) {
	e := newEnv(t)
	out := e.want(200, "GET", "/api/admin/settings", e.admin, "")
	if len(out) != len(e.h.defs) {
		t.Fatalf("len(settings) = %d, want %d", len(out), len(e.h.defs))
	}
	for k, v := range out {
		item, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s がオブジェクトでない: %T", k, v)
		}
		for _, field := range []string{"value", "default", "min", "max", "title", "description", "unit", "category"} {
			if _, exists := item[field]; !exists {
				t.Errorf("%s に %s が無い", k, field)
			}
		}
	}
	boot := out["bootstrap_code_sec"].(map[string]any)
	if dep, ok := boot["deprecated"].(bool); !ok || !dep {
		t.Errorf("bootstrap_code_sec.deprecated = %v, want true", boot["deprecated"])
	}
	if _, hasDep := out["call_lease_sec"].(map[string]any)["deprecated"]; hasDep {
		t.Error("非推奨でないキーに deprecated が出ている")
	}
}
