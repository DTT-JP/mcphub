package main

import (
	"encoding/json"
	"testing"

	"mcphub/internal/snp"
)

// buildLegacyInputArgs writes Go ints/float64 straight into the legacy arg map
// (no JSON round trip). numArg / intPtrArg / parsePoint / parsePointArg must
// read those in-memory values without turning coordinates, durations or deltas
// into 0, otherwise every click lands at the window's top-left corner.
func TestLegacyInputArgsRoundTripNumericValues(t *testing.T) {
	base := snp.Rect{X: 100, Y: 50, Width: 800, Height: 600}
	args := map[string]any{"window_id": "win-1", "capture_id": "cap-1"}
	raw := []any{
		map[string]any{"kind": "click", "x": float64(120), "y": float64(220)},
		map[string]any{"kind": "move", "x": float64(130), "y": float64(230)},
		map[string]any{"kind": "mouse_move_rel", "dx": float64(35), "dy": float64(-25)},
		map[string]any{"kind": "scroll", "x": float64(140), "y": float64(240), "delta_x": float64(3), "delta_y": float64(4)},
		map[string]any{"kind": "long_press", "x": float64(150), "y": float64(250), "duration_ms": float64(750)},
		map[string]any{"kind": "wait", "ms": float64(120)},
		map[string]any{"kind": "drag", "x1": float64(10), "y1": float64(20), "x2": float64(300), "y2": float64(400), "duration_ms": float64(500)},
		map[string]any{"kind": "swipe", "x1": float64(11), "y1": float64(21), "x2": float64(310), "y2": float64(410), "duration_ms": float64(450)},
		map[string]any{"kind": "pinch", "scale": float64(1.5), "duration_ms": float64(300), "x": float64(200), "y": float64(300)},
		map[string]any{"kind": "type_keys", "keys": "ab", "delay_ms": float64(25)},
	}
	actions, _, perr := parseInputActions(raw)
	if perr != nil {
		t.Fatalf("parseInputActions: %v", perr)
	}
	legacy, e := buildLegacyInputArgs(args, false, base, actions, "pixel", nil)
	if e != nil {
		t.Fatalf("buildLegacyInputArgs: %v", e)
	}
	actsAny, ok := legacy["actions"].([]any)
	if !ok || len(actsAny) != len(raw) {
		t.Fatalf("legacy actions = %#v (len %d), want %d", legacy["actions"], len(actsAny), len(raw))
	}
	act := func(i int) map[string]any { return actsAny[i].(map[string]any) }

	// click: x=120, y=220 survive the in-memory int assignment
	if p, ok := parsePointArg(act(0), "x", "y", "at"); !ok || p.X != 120 || p.Y != 220 {
		t.Errorf("click point = (%d,%d) ok=%v, want (120,220)", p.X, p.Y, ok)
	}
	// move: x=130, y=230
	if p, ok := parsePointArg(act(1), "x", "y", "at"); !ok || p.X != 130 || p.Y != 230 {
		t.Errorf("move point = (%d,%d) ok=%v, want (130,230)", p.X, p.Y, ok)
	}
	// mouse_move_rel: dx=35, dy=-25
	if got := numArg(act(2), "dx", 0); got != 35 {
		t.Errorf("mouse_move_rel dx = %v, want 35", got)
	}
	if got := numArg(act(2), "dy", 0); got != -25 {
		t.Errorf("mouse_move_rel dy = %v, want -25", got)
	}
	// scroll: x=140, y=240, delta_x=3, delta_y=-4 (SNP down -> legacy wheel up)
	if p, ok := parsePointArg(act(3), "x", "y", "at"); !ok || p.X != 140 || p.Y != 240 {
		t.Errorf("scroll point = (%d,%d) ok=%v, want (140,240)", p.X, p.Y, ok)
	}
	if got := numArg(act(3), "delta_x", 0); got != 3 {
		t.Errorf("scroll delta_x = %v, want 3", got)
	}
	if got := numArg(act(3), "delta_y", 0); got != -4 {
		t.Errorf("scroll delta_y = %v, want -4", got)
	}
	// long_press: x=150, y=250, duration_ms=750
	if p, ok := parsePointArg(act(4), "x", "y", "at"); !ok || p.X != 150 || p.Y != 250 {
		t.Errorf("long_press point = (%d,%d) ok=%v, want (150,250)", p.X, p.Y, ok)
	}
	if got := numArg(act(4), "duration_ms", 0); got != 750 {
		t.Errorf("long_press duration_ms = %v, want 750", got)
	}
	// wait: ms=120
	if got := numArg(act(5), "ms", 0); got != 120 {
		t.Errorf("wait ms = %v, want 120", got)
	}
	// drag: x1,y1,x2,y2 + duration_ms
	if p1, ok := parsePointArg(act(6), "x1", "y1", "at"); !ok || p1.X != 10 || p1.Y != 20 {
		t.Errorf("drag start = (%d,%d) ok=%v, want (10,20)", p1.X, p1.Y, ok)
	}
	if p2, ok := parsePointArg(act(6), "x2", "y2", "to"); !ok || p2.X != 300 || p2.Y != 400 {
		t.Errorf("drag end = (%d,%d) ok=%v, want (300,400)", p2.X, p2.Y, ok)
	}
	if got := numArg(act(6), "duration_ms", 0); got != 500 {
		t.Errorf("drag duration_ms = %v, want 500", got)
	}
	// swipe: x1,y1,x2,y2 + duration_ms
	if p1, ok := parsePointArg(act(7), "x1", "y1", "at"); !ok || p1.X != 11 || p1.Y != 21 {
		t.Errorf("swipe start = (%d,%d) ok=%v, want (11,21)", p1.X, p1.Y, ok)
	}
	if p2, ok := parsePointArg(act(7), "x2", "y2", "to"); !ok || p2.X != 310 || p2.Y != 410 {
		t.Errorf("swipe end = (%d,%d) ok=%v, want (310,410)", p2.X, p2.Y, ok)
	}
	if got := numArg(act(7), "duration_ms", 0); got != 450 {
		t.Errorf("swipe duration_ms = %v, want 450", got)
	}
	// pinch: scale=1.5, duration_ms=300, x=200, y=300
	if got := numArg(act(8), "scale", 1.0); got != 1.5 {
		t.Errorf("pinch scale = %v, want 1.5", got)
	}
	if got := numArg(act(8), "duration_ms", 0); got != 300 {
		t.Errorf("pinch duration_ms = %v, want 300", got)
	}
	if p, ok := parsePointArg(act(8), "x", "y", "at"); !ok || p.X != 200 || p.Y != 300 {
		t.Errorf("pinch point = (%d,%d) ok=%v, want (200,300)", p.X, p.Y, ok)
	}
	// type_keys: delay_ms=25 (int, read by intPtrArg/numValue in inputBatchOp)
	if got := numArg(act(9), "delay_ms", 0); got != 25 {
		t.Errorf("type_keys delay_ms = %v, want 25", got)
	}
	if v := intPtrArg(act(9), "delay_ms"); v == nil || *v != 25 {
		t.Errorf("type_keys delay_ms via intPtrArg = %v, want 25", v)
	}
}

// Screen-scoped legacy args carry absolute-minus-base coordinates; the legacy
// executor adds base back (scalePointCoord pixel mode), so the stored values
// must be preserved exactly as non-zero ints.
func TestLegacyInputArgsScreenCoordinates(t *testing.T) {
	base := snp.Rect{X: 100, Y: 50, Width: 800, Height: 600}
	args := map[string]any{"screen": "monitor:0", "capture_id": "cap-s"}
	raw := []any{
		map[string]any{"kind": "click", "x": float64(500), "y": float64(400)},
		map[string]any{"kind": "move", "x": float64(505), "y": float64(405)},
	}
	actions, _, perr := parseInputActions(raw)
	if perr != nil {
		t.Fatalf("parseInputActions: %v", perr)
	}
	legacy, e := buildLegacyInputArgs(args, true, base, actions, "pixel", nil)
	if e != nil {
		t.Fatalf("buildLegacyInputArgs: %v", e)
	}
	acts := legacy["actions"].([]any)
	p0, ok := parsePointArg(acts[0].(map[string]any), "x", "y", "at")
	if !ok || p0.X != 400 || p0.Y != 350 {
		t.Errorf("screen click point = (%d,%d) ok=%v, want (400,350)", p0.X, p0.Y, ok)
	}
	p1, ok := parsePointArg(acts[1].(map[string]any), "x", "y", "at")
	if !ok || p1.X != 405 || p1.Y != 355 {
		t.Errorf("screen move point = (%d,%d) ok=%v, want (405,355)", p1.X, p1.Y, ok)
	}
}

// All numeric shapes must be readable: JSON float64, in-memory Go ints, int64,
// float32, uint and json.Number.
func TestNumArgAcceptsAllNumericTypes(t *testing.T) {
	m := map[string]any{
		"f64": float64(11), "f32": float32(12), "i": int(13), "i64": int64(14),
		"i32": int32(15), "u": uint(16), "u32": uint32(17), "u64": uint64(18), "jn": json.Number("19"),
	}
	for k, want := range map[string]float64{
		"f64": 11, "f32": 12, "i": 13, "i64": 14, "i32": 15, "u": 16, "u32": 17, "u64": 18, "jn": 19,
	} {
		if got := numArg(m, k, -1); got != want {
			t.Errorf("numArg(%s) = %v, want %v", k, got, want)
		}
	}
	if got := numArg(m, "missing", 7); got != 7 {
		t.Errorf("numArg(missing) = %v, want default 7", got)
	}
	if p := parsePoint(map[string]any{"x": int(4), "y": int(9)}); p == nil || p.X != 4 || p.Y != 9 {
		t.Errorf("parsePoint with int values = %v, want (4,9)", p)
	}
	if v := intPtrArg(map[string]any{"width": int(640)}, "width"); v == nil || *v != 640 {
		t.Errorf("intPtrArg with int value = %v, want 640", v)
	}
}

// parseInputActions must accept "move" (and mouse_down/mouse_up) instead of
// falling through to "unknown action kind".
func TestParseInputActionsAcceptsMove(t *testing.T) {
	acts, budget, e := parseInputActions([]any{
		map[string]any{"kind": "move", "x": float64(10), "y": float64(20)},
		map[string]any{"kind": "mouse_down", "button": "left"},
		map[string]any{"kind": "mouse_up", "button": "left"},
	})
	if e != nil {
		t.Fatalf("parseInputActions: %v", e)
	}
	if len(acts) != 3 || acts[0].Kind != "move" || acts[1].Kind != "mouse_down" || acts[2].Kind != "mouse_up" {
		t.Fatalf("unexpected actions: %#v", acts)
	}
	if !acts[0].HasXY || acts[0].X != 10 || acts[0].Y != 20 {
		t.Errorf("move coords = (%v,%v) has=%v, want (10,20)", acts[0].X, acts[0].Y, acts[0].HasXY)
	}
	if budget != 0 {
		t.Errorf("budget = %v, want 0", budget)
	}
	// move with x but no y is rejected
	if _, _, e := parseInputActions([]any{map[string]any{"kind": "move", "x": float64(10)}}); e == nil {
		t.Errorf("move with only x should be rejected (TRN101)")
	}
}
