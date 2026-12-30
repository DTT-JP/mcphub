// Desktop abstraction for SNP operations (std.desktop.*, std.input.*,
// std.clipboard.*). headless implementation is used in tests / non-Windows;
// the Windows adapter wires the existing Win32 backends.
package main

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"

	"mcphub/internal/snp"
)

type shotReq struct {
	WindowID, Screen, Format, CaptureMode string
	Quality, MaxWidth                     int
	MaxBytes                              int64
}

type shotOut struct {
	Image                 []byte
	MimeType              string
	CaptureID             string
	Width, Height         int
	Rect                  snp.Rect
	WindowTitle, App      string
	ActualCaptureMode     string
	CaptureFallbackReason string
	CoordSpace            string
}

type snpDesktop interface {
	Monitors() (map[string]any, *snp.EngineError)
	Windows() (map[string]any, *snp.EngineError)
	Screenshot(ctx context.Context, req shotReq) (*shotOut, *snp.EngineError)
	Elements(args map[string]any) (map[string]any, *snp.EngineError)
	Window(args map[string]any) (map[string]any, *snp.EngineError)
	Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool, overlayLabel string) (map[string]any, *snp.EngineError)
	ClipboardGet() (map[string]any, *snp.EngineError)
	ClipboardSet(args map[string]any) (map[string]any, *snp.EngineError)
	SecureDesktop() bool
}

type captureRec struct {
	ID       string
	Target   string // window:<id> or screen:<name>
	Rect     snp.Rect
	Created  time.Time
	Elements []snpElement
}

type snpElement struct {
	ID      string
	Role    string
	Name    string
	Enabled bool
	Parent  string
	Depth   int
	// pixel bounds relative to the window rect origin
	X, Y, W, H int
}

// inputAction is one validated SNP v0.2 input_action (19 kinds).
type inputAction struct {
	Kind   string
	Button string

	HasXY   bool
	X, Y    float64
	HasFrom bool
	X1, Y1  float64
	HasTo   bool
	X2, Y2  float64

	DeltaX, DeltaY int
	DX, DY         int

	Key       string   // canonical name (kind "key")
	Keys      []string // canonical names (key_down / key_up)
	KeysText  string   // literal string (type_keys)
	DelayMS   int
	Text      string
	HasData64 bool
	Data64    string
	Charset   string
	RestoreCB *bool

	DurationMS int
	MS         int
	Scale      float64
	SysAction  string
}

// canonical SNP key names (operations.json $defs/canonical_key_names).
var snpCanonicalKeys = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range []string{
		"ctrl", "shift", "alt", "meta", "enter", "escape", "tab", "backspace", "delete", "insert", "space",
		"up", "down", "left", "right", "home", "end", "page_up", "page_down",
		"minus", "equal", "comma", "period", "slash", "backslash", "semicolon", "quote",
		"bracket_left", "bracket_right", "backquote",
		"numlock", "capslock", "scrolllock", "printscreen", "pause", "menu",
		"numpad0", "numpad1", "numpad2", "numpad3", "numpad4", "numpad5", "numpad6", "numpad7", "numpad8", "numpad9",
		"numpad_add", "numpad_subtract", "numpad_multiply", "numpad_divide", "numpad_decimal", "numpad_enter",
	} {
		m[k] = true
	}
	for _, c := range "abcdefghijklmnopqrstuvwxyz0123456789" {
		m[string(c)] = true
	}
	for i := 1; i <= 24; i++ {
		m["f"+strconv.Itoa(i)] = true
	}
	return m
}()

// documented aliases resolved to their canonical name ($defs/key_name).
var snpKeyAliases = map[string]string{
	"control": "ctrl", "super": "meta", "win": "meta", "cmd": "meta", "command": "meta",
	"return": "enter", "esc": "escape", "del": "delete", "apps": "menu",
}

// snpCanonicalKey resolves one key name to its canonical form.
// ok=false means the name is unknown (OPS709).
func snpCanonicalKey(name string) (string, bool) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return "", false
	}
	if a, ok := snpKeyAliases[n]; ok {
		n = a
	}
	if snpCanonicalKeys[n] {
		return n, true
	}
	return "", false
}

// jobErrToSNP converts a legacy jobError to a typed SNP engine error.
func jobErrToSNP(err error) *snp.EngineError {
	if err == nil {
		return nil
	}
	je := asJobError(err)
	if je == nil {
		return snp.NewError("SYS803", err.Error())
	}
	return snp.NewError(mapLegacyJobCode(je.Code), je.Message)
}

// mapLegacyJobCode maps legacy agent error codes to SNP v0.2 codes.
func mapLegacyJobCode(c string) string {
	switch c {
	case "bad_args":
		return "TRN101"
	case "stale_capture":
		return "OPS703"
	case "obscured":
		return "OPS704"
	case "out_of_bounds":
		return "OPS705"
	case "secure_desktop":
		return "OPS706"
	case "elevation_failed":
		return "OPS707"
	case "timeout":
		return "JOB504"
	case "cancelled":
		return "JOB505"
	case "conflict":
		return "OPS712"
	case "too_large":
		return "OPS719"
	case "permission_denied":
		return "OPS715"
	case "not_found":
		return "OPS716"
	case "minimized":
		// 最小化中のウィンドウは復元せずに撮影を断る (Suzume.7)。
		return "OPS704"
	case "command_failed", "io_error", "internal":
		return "DAT606"
	case "unsupported":
		return "OPS709"
	case "path_mismatch":
		return "OPS701"
	case "symlink_forbidden":
		return "OPS702"
	}
	return "SYS803"
}

var snpSystemActions = map[string]bool{
	"volume_up": true, "volume_down": true, "volume_mute": true, "home": true, "recents": true, "overview": true, "back": true,
	"lock_screen": true, "sleep": true, "power": true, "escape": true, "notifications": true, "ctrl_alt_del": true,
}

// parseInputActions validates a SNP action_list and returns the parsed actions
// plus the combined wait budget (seconds). Errors follow SNP v0.2 codes.
func parseInputActions(raw any) ([]inputAction, float64, *snp.EngineError) {
	list, ok := raw.([]any)
	if !ok || len(list) < 1 || len(list) > 100 {
		return nil, 0, snp.NewError("TRN101", "actions must contain 1..100 items")
	}
	var out []inputAction
	budgetMS := 0.0
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, 0, snp.NewError("TRN101", "invalid action")
		}
		a := inputAction{Kind: strings.ToLower(strings.TrimSpace(sStr(m, "kind"))), Button: strings.ToLower(strings.TrimSpace(sStr(m, "button")))}
		if a.Kind == "" {
			return nil, 0, snp.NewError("TRN101", "action kind is required")
		}
		if a.Button == "" {
			a.Button = "left"
		}
		if a.Button != "left" && a.Button != "right" && a.Button != "middle" {
			return nil, 0, snp.NewError("TRN101", "invalid button")
		}
		pair := func(xk, yk string) (x, y float64, has bool, err *snp.EngineError) {
			xv, okx := sNum(m, xk)
			yv, oky := sNum(m, yk)
			if okx != oky {
				return 0, 0, false, snp.NewError("TRN101", xk+" and "+yk+" must be supplied together")
			}
			if !okx {
				return 0, 0, false, nil
			}
			return xv, yv, true, nil
		}
		intField := func(k string) (int, bool, *snp.EngineError) {
			v, ok := sNum(m, k)
			if !ok {
				return 0, false, nil
			}
			if v != math.Trunc(v) {
				return 0, false, snp.NewError("TRN101", k+" must be an integer")
			}
			return int(v), true, nil
		}
		var e *snp.EngineError
		switch a.Kind {
		case "click", "double_click", "right_click", "mouse_down", "mouse_up", "move", "long_press", "pinch":
			a.X, a.Y, a.HasXY, e = pair("x", "y")
		case "scroll":
			a.X, a.Y, a.HasXY, e = pair("x", "y")
		case "drag", "swipe":
			a.X1, a.Y1, a.HasFrom, e = pair("x1", "y1")
			if e == nil {
				a.X2, a.Y2, a.HasTo, e = pair("x2", "y2")
			}
		}
		if e != nil {
			return nil, 0, e
		}
		switch a.Kind {
		case "click", "double_click", "right_click", "mouse_down", "mouse_up", "move":
			// coordinates optional (current pointer / element center); move requires
			// x,y when no element_id is supplied (checked in Input)
		case "scroll":
			a.DeltaX, _, e = intField("delta_x")
			if e == nil {
				a.DeltaY, _, e = intField("delta_y")
			}
			if e != nil {
				return nil, 0, e
			}
			if a.DeltaX < -100 || a.DeltaX > 100 || a.DeltaY < -100 || a.DeltaY > 100 {
				return nil, 0, snp.NewError("TRN101", "scroll delta out of range (-100..100)")
			}
		case "mouse_move_rel":
			var okx, oky bool
			a.DX, okx, e = intField("dx")
			if e == nil {
				a.DY, oky, e = intField("dy")
			}
			if e != nil {
				return nil, 0, e
			}
			if !okx || !oky {
				return nil, 0, snp.NewError("TRN101", "mouse_move_rel requires dx and dy")
			}
			if a.DX < -10000 || a.DX > 10000 || a.DY < -10000 || a.DY > 10000 {
				return nil, 0, snp.NewError("TRN101", "dx/dy out of range (-10000..10000)")
			}
		case "key":
			raw := sStr(m, "key")
			if raw == "" {
				return nil, 0, snp.NewError("TRN101", "key is required")
			}
			if strings.Contains(raw, "+") {
				return nil, 0, snp.NewError("TRN101", "chord strings are not accepted; use key_down/key_up")
			}
			ck, ok := snpCanonicalKey(raw)
			if !ok {
				return nil, 0, snp.NewError("OPS709", "unknown key name: "+raw)
			}
			a.Key = ck
		case "key_down", "key_up":
			rawList, ok := m["keys"].([]any)
			if !ok || len(rawList) == 0 || len(rawList) > 8 {
				return nil, 0, snp.NewError("TRN101", "keys must contain 1..8 key names")
			}
			for _, kv := range rawList {
				s, ok := kv.(string)
				if !ok || strings.Contains(s, "+") {
					return nil, 0, snp.NewError("TRN101", "invalid key entry")
				}
				ck, ok := snpCanonicalKey(s)
				if !ok {
					return nil, 0, snp.NewError("OPS709", "unknown key name: "+s)
				}
				a.Keys = append(a.Keys, ck)
			}
		case "type_keys":
			ks := sStr(m, "keys")
			if ks == "" {
				return nil, 0, snp.NewError("TRN101", "type_keys requires keys")
			}
			for _, r := range ks {
				if !((r >= 0x20 && r <= 0x7E) || r == '\n' || r == '\t') {
					return nil, 0, snp.NewError("TRN101", "type_keys allows printable ASCII, \\n and \\t only")
				}
			}
			a.KeysText = ks
			var okd bool
			a.DelayMS, okd, e = intField("delay_ms")
			if e != nil {
				return nil, 0, e
			}
			if !okd {
				a.DelayMS = 15
			}
			if a.DelayMS < 0 || a.DelayMS > 200 {
				return nil, 0, snp.NewError("TRN101", "delay_ms must be 0..200")
			}
			budgetMS += float64(len([]rune(ks)) * a.DelayMS)
		case "type_text":
			txt := sStr(m, "text")
			if txt == "" || len(txt) > 4096 {
				return nil, 0, snp.NewError("TRN101", "text is required (max 4096 bytes)")
			}
			a.Text = txt
		case "paste":
			txt, hasText := m["text"].(string)
			b64, hasB64 := m["data_base64"].(string)
			if hasText == hasB64 {
				return nil, 0, snp.NewError("TRN101", "provide text XOR data_base64")
			}
			if hasText && sStr(m, "charset") != "" {
				return nil, 0, snp.NewError("TRN101", "charset is valid only with data_base64")
			}
			if hasText {
				a.Text = txt
				if txt == "" || len(txt) > maxClipboardBytes {
					return nil, 0, snp.NewError("TRN101", "paste text is empty or too large")
				}
			} else {
				a.HasData64 = true
				a.Data64 = b64
				a.Charset = sStr(m, "charset")
			}
			if rb, ok := m["restore_clipboard"].(bool); ok {
				a.RestoreCB = &rb
			}
		case "long_press":
			var okd bool
			a.DurationMS, okd, e = intField("duration_ms")
			if e != nil {
				return nil, 0, e
			}
			if !okd || a.DurationMS < 50 || a.DurationMS > 30000 {
				return nil, 0, snp.NewError("TRN101", "long_press duration_ms must be 50..30000")
			}
			budgetMS += float64(a.DurationMS)
		case "wait":
			var okd bool
			a.MS, okd, e = intField("ms")
			if e != nil {
				return nil, 0, e
			}
			if !okd || a.MS < 0 || a.MS > 60000 {
				return nil, 0, snp.NewError("TRN101", "wait ms must be 0..60000")
			}
			budgetMS += float64(a.MS)
		case "drag", "swipe":
			var okd bool
			a.DurationMS, okd, e = intField("duration_ms")
			if e != nil {
				return nil, 0, e
			}
			if !okd {
				a.DurationMS = 200
			}
			if a.DurationMS < 0 || a.DurationMS > 60000 {
				return nil, 0, snp.NewError("TRN101", "duration_ms must be 0..60000")
			}
			budgetMS += float64(a.DurationMS)
		case "pinch":
			a.Scale = 1.0
			if v, ok := sNum(m, "scale"); ok {
				a.Scale = v
			}
			var okd bool
			a.DurationMS, okd, e = intField("duration_ms")
			if e != nil {
				return nil, 0, e
			}
			if okd && (a.DurationMS < 0 || a.DurationMS > 30000) {
				return nil, 0, snp.NewError("TRN101", "pinch duration_ms must be 0..30000")
			}
			if okd {
				budgetMS += float64(a.DurationMS)
			}
		case "system_action":
			act := strings.ToLower(strings.TrimSpace(sStr(m, "action")))
			if act == "" || !snpSystemActions[act] {
				return nil, 0, snp.NewError("TRN101", "unknown system_action: "+act)
			}
			a.SysAction = act
		default:
			return nil, 0, snp.NewError("TRN101", "unknown action kind: "+a.Kind)
		}
		out = append(out, a)
	}
	if budgetMS > 60000 {
		return nil, budgetMS / 1000, snp.NewError("TRN101", "combined input wait exceeds 60 seconds")
	}
	return out, budgetMS / 1000, nil
}

// resolveNorm maps a normalized 0..1000 coordinate onto a length using the SNP
// formula clamp(floor(n*(size-1)/1000),0,size-1). Values may be fractional.
func resolveNorm1(n float64, size int) int {
	if size <= 0 {
		return 0
	}
	v := int(math.Floor(n * float64(size-1) / 1000))
	if v < 0 {
		v = 0
	}
	if v > size-1 {
		v = size - 1
	}
	return v
}

// resolvePoint converts one SNP coordinate pair into the coordinate space used
// for logging/validation: window-relative pixels for std.input.send (screen=false)
// and absolute coord_space pixels for std.input.send_screen (screen=true).
func resolvePoint(x, y float64, coordMode string, rect snp.Rect, screen bool) (int, int, *snp.EngineError) {
	if coordMode == "normalized" {
		if math.IsNaN(x) || math.IsNaN(y) || x < 0 || x > 1000 || y < 0 || y > 1000 {
			return 0, 0, snp.NewError("TRN101", "normalized coordinates must be 0..1000")
		}
		lx := resolveNorm1(x, rect.Width)
		ly := resolveNorm1(y, rect.Height)
		if screen {
			return rect.X + lx, rect.Y + ly, nil
		}
		return lx, ly, nil
	}
	if x != math.Trunc(x) || y != math.Trunc(y) {
		return 0, 0, snp.NewError("TRN101", "pixel coordinates must be integers")
	}
	px, py := int(x), int(y)
	if screen {
		if px < rect.X || px >= rect.X+rect.Width || py < rect.Y || py >= rect.Y+rect.Height {
			return 0, 0, snp.NewError("OPS705", "point outside the screen rect")
		}
		return px, py, nil
	}
	if px < 0 || px >= rect.Width || py < 0 || py >= rect.Height {
		return 0, 0, snp.NewError("OPS705", "point outside the window rect")
	}
	return px, py, nil
}

// resolveInputActions resolves coordinates for all actions against a capture
// record. relative=true for window-scoped (std.input.send), false for screen.
func resolveInputActions(actions []inputAction, cap *captureRec, coordMode string, screen bool, overlayReq, overlayOK bool) ([]map[string]any, *snp.EngineError) {
	if coordMode == "" {
		coordMode = "pixel"
	}
	if coordMode != "pixel" && coordMode != "normalized" {
		return nil, snp.NewError("TRN101", "invalid coord_mode")
	}
	performed := make([]map[string]any, 0, len(actions))
	for _, a := range actions {
		out := map[string]any{"kind": a.Kind}
		if a.Button != "" {
			out["button"] = a.Button
		}
		if a.HasXY {
			px, py, e := resolvePoint(a.X, a.Y, coordMode, cap.Rect, screen)
			if e != nil {
				return nil, e
			}
			out["x"], out["y"] = px, py
		}
		if a.HasFrom {
			px, py, e := resolvePoint(a.X1, a.Y1, coordMode, cap.Rect, screen)
			if e != nil {
				return nil, e
			}
			out["x1"], out["y1"] = px, py
		}
		if a.HasTo {
			px, py, e := resolvePoint(a.X2, a.Y2, coordMode, cap.Rect, screen)
			if e != nil {
				return nil, e
			}
			out["x2"], out["y2"] = px, py
		}
		switch a.Kind {
		case "scroll":
			out["delta_x"], out["delta_y"] = a.DeltaX, a.DeltaY
		case "mouse_move_rel":
			out["dx"], out["dy"] = a.DX, a.DY
		case "key":
			out["key"] = a.Key
		case "key_down", "key_up":
			out["keys"] = append([]string(nil), a.Keys...)
		case "type_keys":
			out["keys"] = a.KeysText
			out["delay_ms"] = a.DelayMS
		case "type_text":
			out["text"] = a.Text
		case "paste":
			if a.HasData64 {
				out["data_base64"] = a.Data64
				if a.Charset != "" {
					out["charset"] = a.Charset
				}
			} else {
				out["text"] = a.Text
			}
		case "long_press":
			out["duration_ms"] = a.DurationMS
		case "wait":
			out["ms"] = a.MS
		case "drag", "swipe":
			out["duration_ms"] = a.DurationMS
		case "pinch":
			out["scale"] = a.Scale
			if a.DurationMS > 0 {
				out["duration_ms"] = a.DurationMS
			}
		case "system_action":
			out["action"] = a.SysAction
		}
		performed = append(performed, out)
	}
	return performed, nil
}

// elemRect converts a window-relative element to absolute rect.
func elemRect(rec *captureRec, el snpElement) snp.Rect {
	return snp.Rect{X: rec.Rect.X + el.X, Y: rec.Rect.Y + el.Y, Width: el.W, Height: el.H}
}

func parseCoordInt(v any, def int) int {
	if s, ok := v.(string); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return n
		}
	}
	if f, ok := sNum(map[string]any{"v": v}, "v"); ok {
		return int(f)
	}
	return def
}

// parsePointArg reads a point from {"at":{x,y}} / nestedKey or flat x/y keys.
// It accepts every numeric shape via numArg (float64 from JSON, Go ints from
// buildLegacyInputArgs, json.Number).
func parsePointArg(m map[string]any, xKey, yKey string, nestedKey string) (Point, bool) {
	if nested, ok := m[nestedKey].(map[string]any); ok {
		x := int(numArg(nested, "x", 0))
		y := int(numArg(nested, "y", 0))
		return Point{X: x, Y: y}, true
	}
	if _, hasX := m[xKey]; hasX {
		return Point{X: int(numArg(m, xKey, 0)), Y: int(numArg(m, yKey, 0))}, true
	}
	return Point{}, false
}

// legacyKeyName maps a canonical SNP key name to the legacy resolveKey name.
// Legacy "menu" means Alt (VK_MENU); the SNP canonical "menu" (Apps key) uses
// the legacy alias "apps".
func legacyKeyName(canonical string) string {
	if canonical == "menu" {
		return "apps"
	}
	return canonical
}

// buildLegacyInputArgs converts validated SNP actions into the legacy batch
// arg map consumed by Agent.inputBatchOp, converting coordinates into the
// legacy window/screen-relative pixel convention and flipping the scroll sign.
// Values are written as Go ints/float64 directly (no JSON round trip), so
// inputBatchOp must read them type-agnostically (numArg/parsePointArg).
// cursorAbs returns the current pointer position in absolute screen pixels.
func buildLegacyInputArgs(args map[string]any, screen bool, base snp.Rect, actions []inputAction, coordMode string, cursorAbs func() (int, int)) (map[string]any, *snp.EngineError) {
	legacy := map[string]any{"coord_mode": "pixel", "capture_id": sStr(args, "capture_id"), "element_id": sStr(args, "element_id")}
	if screen {
		sc := sStr(args, "screen")
		if sc == "" {
			sc = "screen"
		}
		legacy["window_id"] = sc
	} else {
		legacy["window_id"] = sStr(args, "window_id")
	}
	// toLegacy converts an SNP-space resolved point to legacy coordinates:
	// window: relative to the window rect (same as SNP); screen: legacy adds
	// base.X/base.Y, so pass abs-base.
	toLegacy := func(x, y float64, has bool) (int, int, bool, *snp.EngineError) {
		if !has {
			return 0, 0, false, nil
		}
		px, py, e := resolvePoint(x, y, coordMode, base, screen)
		if e != nil {
			return 0, 0, false, e
		}
		if screen {
			px -= base.X
			py -= base.Y
		}
		return px, py, true, nil
	}
	cursorLegacy := func() (int, int) {
		var cx, cy int
		if cursorAbs != nil {
			cx, cy = cursorAbs()
		}
		return cx - base.X, cy - base.Y
	}
	conv := make([]any, 0, len(actions)*2)
	for _, a := range actions {
		m := map[string]any{}
		switch a.Kind {
		case "click", "double_click", "right_click", "long_press":
			x, y, has, e := toLegacy(a.X, a.Y, a.HasXY)
			if e != nil {
				return nil, e
			}
			if !has {
				if a.Kind == "click" {
					// SNP allows click without coordinates (current pointer): legacy
					// mouse_down/mouse_up without a point use the current position.
					conv = append(conv,
						map[string]any{"action": "mouse_down", "button": a.Button},
						map[string]any{"action": "mouse_up", "button": a.Button})
					continue
				}
				x, y = cursorLegacy()
			}
			switch a.Kind {
			case "long_press":
				m["action"] = "long_press"
				m["duration_ms"] = a.DurationMS
			case "click":
				m["action"] = "click"
				if a.Button != "" {
					m["button"] = a.Button
				}
			case "double_click":
				m["action"] = "double_click"
				if a.Button != "" {
					m["button"] = a.Button
				}
			case "right_click":
				m["action"] = "right_click"
			}
			m["x"], m["y"] = x, y
		case "mouse_down", "mouse_up":
			x, y, has, e := toLegacy(a.X, a.Y, a.HasXY)
			if e != nil {
				return nil, e
			}
			m["action"] = a.Kind
			m["button"] = a.Button
			if has {
				m["x"], m["y"] = x, y
			}
		case "move":
			x, y, _, e := toLegacy(a.X, a.Y, a.HasXY)
			if e != nil {
				return nil, e
			}
			m["action"] = "move"
			m["x"], m["y"] = x, y
		case "mouse_move_rel":
			m["action"] = "mouse_move_rel"
			m["dx"], m["dy"] = a.DX, a.DY
		case "scroll":
			m["action"] = "scroll"
			if a.HasXY {
				x, y, _, e := toLegacy(a.X, a.Y, true)
				if e != nil {
					return nil, e
				}
				m["x"], m["y"] = x, y
			}
			// SNP positive delta_y = down; legacy positive = wheel up.
			m["delta_x"], m["delta_y"] = a.DeltaX, -a.DeltaY
		case "drag", "swipe":
			x1, y1, _, e := toLegacy(a.X1, a.Y1, a.HasFrom)
			if e != nil {
				return nil, e
			}
			x2, y2, _, e := toLegacy(a.X2, a.Y2, a.HasTo)
			if e != nil {
				return nil, e
			}
			m["action"] = a.Kind
			m["x1"], m["y1"], m["x2"], m["y2"] = x1, y1, x2, y2
			m["duration_ms"] = a.DurationMS
			if a.Button != "" {
				m["button"] = a.Button
			}
		case "pinch":
			m["action"] = "pinch"
			m["scale"] = a.Scale
			if a.DurationMS > 0 {
				m["duration_ms"] = a.DurationMS
			}
			if a.HasXY {
				x, y, _, e := toLegacy(a.X, a.Y, true)
				if e != nil {
					return nil, e
				}
				m["x"], m["y"] = x, y
			}
		case "key":
			m["action"] = "key_press"
			m["keys"] = []any{legacyKeyName(a.Key)}
		case "key_down", "key_up":
			ks := make([]any, 0, len(a.Keys))
			for _, k := range a.Keys {
				ks = append(ks, legacyKeyName(k))
			}
			m["action"] = a.Kind
			m["keys"] = ks
		case "type_keys":
			m["action"] = "type_keys"
			m["text"] = a.KeysText
			m["delay_ms"] = a.DelayMS
		case "type_text":
			m["action"] = "type_text"
			m["text"] = a.Text
		case "paste":
			if a.HasData64 {
				return nil, snp.NewError("OPS718", "paste with data_base64 is not supported on this Node")
			}
			m["action"] = "paste"
			m["text"] = a.Text
			if a.RestoreCB != nil {
				m["restore_clipboard"] = *a.RestoreCB
			}
		case "wait":
			m["action"] = "wait"
			m["ms"] = a.MS
		case "system_action":
			// Legacy inputBatchOp reads kind from "type" (takes precedence over
			// "action") and the action name from "action".
			m["type"] = "system_action"
			m["action"] = a.SysAction
		default:
			return nil, snp.NewError("TRN101", "unsupported action kind: "+a.Kind)
		}
		conv = append(conv, m)
	}
	legacy["actions"] = conv
	return legacy, nil
}
