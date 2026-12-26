package hub

import (
	"slices"
	"strings"
	"testing"
)

// v0.1.5: window_input に paste / type_keys (と delay_ms / restore_clipboard) が
// 露出していることを確かめる。
func TestWindowInputToolSchemaIncludesPasteAndTypeKeys(t *testing.T) {
	var found *tool
	for i := range tools {
		if tools[i].name == "window_input" {
			found = &tools[i]
		}
	}
	if found == nil {
		t.Fatal("window_input ツールが無い")
	}
	all := found.description + " " + found.args
	for _, want := range []string{"paste", "type_keys", "delay_ms", "restore_clipboard", "text"} {
		if !strings.Contains(all, want) {
			t.Errorf("window_input の定義に %q が無い", want)
		}
	}
	sc := schema(found.args)
	props, ok := sc["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties が無い: %v", sc)
	}
	for _, k := range []string{"text", "delay_ms", "restore_clipboard"} {
		if _, ok := props[k]; !ok {
			t.Errorf("properties に %s が無い", k)
		}
	}
	if p, ok := props["delay_ms"].(map[string]any); !ok || p["type"] != "integer" {
		t.Errorf("delay_ms の型 = %v, want integer", props["delay_ms"])
	}
	if p, ok := props["restore_clipboard"].(map[string]any); !ok || p["type"] != "boolean" {
		t.Errorf("restore_clipboard の型 = %v, want boolean", props["restore_clipboard"])
	}
	req, _ := sc["required"].([]string)
	for _, k := range []string{"device_id", "window_id", "capture_id", "action"} {
		if !slices.Contains(req, k) {
			t.Errorf("required に %s が無い: %v", k, req)
		}
	}
	for _, k := range []string{"text", "delay_ms", "restore_clipboard"} {
		if slices.Contains(req, k) {
			t.Errorf("%s は必須にしてはいけない", k)
		}
	}
}

func TestInputActionsAllowPasteAndTypeKeys(t *testing.T) {
	for _, a := range []string{"move", "click", "double_click", "drag", "scroll", "keys", "text", "paste", "type_keys"} {
		if !slices.Contains(inputActions, a) {
			t.Errorf("inputActions に %s が無い", a)
		}
	}
}
