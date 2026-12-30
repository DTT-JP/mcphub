package hub

import "testing"

// Suzume.5: the legacy hub action alias "mouse_move" must translate to the SNP
// "move" kind (both as a single top-level action and inside an actions array),
// so std.input.send reaches the Node as kind=move with x/y preserved.
func TestSNPInputActionMouseMoveAliasSuzume5(t *testing.T) {
	op, out, ok := snpLegacyToSNP("input", map[string]any{
		"window_id": "w1", "capture_id": "cap-1",
		"action": "mouse_move", "x": float64(120), "y": float64(220),
	})
	if !ok || op != "std.input.send" {
		t.Fatalf("snpLegacyToSNP(input mouse_move) = %q, %v, ok=%v", op, out, ok)
	}
	acts, ok := out["actions"].([]any)
	if !ok || len(acts) != 1 {
		t.Fatalf("actions = %#v, want 1 item", out["actions"])
	}
	a := acts[0].(map[string]any)
	if a["kind"] != "move" {
		t.Errorf("kind = %v, want move (alias mouse_move)", a["kind"])
	}
	if a["x"] != float64(120) || a["y"] != float64(220) {
		t.Errorf("x,y = %v,%v, want 120,220", a["x"], a["y"])
	}

	// same alias inside a legacy actions array
	_, out2, ok2 := snpLegacyToSNP("input", map[string]any{
		"window_id": "w1", "capture_id": "cap-1",
		"actions": []any{
			map[string]any{"action": "mouse_move", "x": float64(5), "y": float64(6)},
			map[string]any{"action": "tap", "x": float64(7), "y": float64(8)},
		},
	})
	if !ok2 {
		t.Fatalf("snpLegacyToSNP(input actions array) failed")
	}
	acts2 := out2["actions"].([]any)
	if len(acts2) != 2 {
		t.Fatalf("actions = %#v, want 2 items", acts2)
	}
	if k := acts2[0].(map[string]any)["kind"]; k != "move" {
		t.Errorf("actions[0].kind = %v, want move", k)
	}
	if k := acts2[1].(map[string]any)["kind"]; k != "click" {
		t.Errorf("actions[1].kind = %v, want click (alias tap)", k)
	}
}
