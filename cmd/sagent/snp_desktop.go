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
	Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool) (map[string]any, *snp.EngineError)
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

type inputAction struct {
	Kind      string
	X, Y      float64
	HasXY     bool
	Button    string
	Count     int
	DeltaX    int
	DeltaY    int
	Text      string
	Keys      []string
	Key       string
	Seconds   float64
	LongPress int
	ElementID string
}

// parseInputActions validates the action list and returns the parsed actions
// plus the combined wait budget (seconds). Errors follow SNP v0.2 codes.
func parseInputActions(raw any) ([]inputAction, float64, *snp.EngineError) {
	list, ok := raw.([]any)
	if !ok || len(list) < 1 || len(list) > 100 {
		return nil, 0, snp.NewError("TRN101", "actions must contain 1..100 items")
	}
	var out []inputAction
	budget := 0.0
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			return nil, 0, snp.NewError("TRN101", "invalid action")
		}
		a := inputAction{Kind: sStr(m, "kind"), Button: sStr(m, "button"), Text: sStr(m, "text"), ElementID: sStr(m, "element_id")}
		if a.Button == "" {
			a.Button = "left"
		}
		if a.Button != "left" && a.Button != "right" && a.Button != "middle" {
			return nil, 0, snp.NewError("TRN101", "invalid button")
		}
		if a.Kind == "" {
			return nil, 0, snp.NewError("TRN101", "action kind is required")
		}
		if x, okx := sNum(m, "x"); okx {
			if y, oky := sNum(m, "y"); oky {
				a.X, a.Y, a.HasXY = x, y, true
			} else {
				return nil, 0, snp.NewError("TRN101", "x and y must be supplied together")
			}
		} else if _, oky := sNum(m, "y"); oky {
			return nil, 0, snp.NewError("TRN101", "x and y must be supplied together")
		}
		if v, ok := sNum(m, "count"); ok {
			a.Count = int(v)
		}
		if v, ok := sNum(m, "delta_x"); ok {
			a.DeltaX = int(v)
		}
		if v, ok := sNum(m, "delta_y"); ok {
			a.DeltaY = int(v)
		}
		if v, ok := sNum(m, "seconds"); ok {
			a.Seconds = v
		}
		if v, ok := sNum(m, "long_press_ms"); ok {
			a.LongPress = int(v)
		}
		if keys, ok := m["keys"].([]any); ok {
			for _, kv := range keys {
				if s, ok := kv.(string); ok {
					a.Keys = append(a.Keys, s)
				}
			}
		}
		a.Key = sStr(m, "key")
		switch a.Kind {
		case "click":
			if a.Count < 0 || a.Count > 3 {
				return nil, 0, snp.NewError("TRN101", "count must be 0..3")
			}
		case "move", "drag", "swipe":
			// coordinates required unless element_id is supplied on std.input.send
			if a.Kind == "scroll" {
			}
		case "scroll":
			if a.DeltaX < -100 || a.DeltaX > 100 || a.DeltaY < -100 || a.DeltaY > 100 {
				return nil, 0, snp.NewError("TRN101", "scroll delta out of range")
			}
		case "wait":
			if a.Seconds <= 0 || a.Seconds > 60 {
				return nil, 0, snp.NewError("TRN101", "wait seconds out of range")
			}
			budget += a.Seconds
		case "long_press":
			if a.LongPress < 50 || a.LongPress > 30000 {
				return nil, 0, snp.NewError("TRN101", "long_press_ms must be 50..30000")
			}
			budget += float64(a.LongPress) / 1000
		case "type_text", "key_press", "key_combo", "key_down", "key_up", "paste":
		default:
			return nil, 0, snp.NewError("TRN101", "unknown action kind: "+a.Kind)
		}
		if a.Kind == "type_text" && len(a.Text) > 10000 {
			return nil, 0, snp.NewError("TRN101", "text too long")
		}
		if a.Kind == "key_combo" && len(a.Keys) == 0 {
			return nil, 0, snp.NewError("TRN101", "key_combo requires keys")
		}
		out = append(out, a)
	}
	if budget > 60 {
		return nil, budget, snp.NewError("TRN101", "combined input wait exceeds 60 seconds")
	}
	return out, budget, nil
}

// resolveNorm maps a normalized 0..1000 coordinate onto a rect using the SNP
// formula clamp(floor(n*(size-1)/1000),0,size-1).
func resolveNorm(x, y float64, rect snp.Rect, relative bool) (int, int, *snp.EngineError) {
	if math.IsNaN(x) || math.IsNaN(y) || x < 0 || x > 1000 || y < 0 || y > 1000 {
		return 0, 0, snp.NewError("TRN101", "normalized coordinates must be 0..1000")
	}
	lx := int(math.Floor(x * float64(rect.Width-1) / 1000))
	if lx < 0 {
		lx = 0
	}
	if lx > rect.Width-1 {
		lx = rect.Width - 1
	}
	ly := int(math.Floor(y * float64(rect.Height-1) / 1000))
	if ly < 0 {
		ly = 0
	}
	if ly > rect.Height-1 {
		ly = rect.Height - 1
	}
	if relative {
		return lx, ly, nil
	}
	return rect.X + lx, rect.Y + ly, nil
}

// commonInput resolves coordinates for all actions against a capture record.
// relative=true for window-scoped (std.input.send), false for screen.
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
		if a.Kind == "click" || a.Kind == "move" || a.Kind == "scroll" || a.Kind == "drag" || a.Kind == "swipe" || a.Kind == "long_press" {
			if a.HasXY {
				var px, py int
				if coordMode == "normalized" {
					var e *snp.EngineError
					px, py, e = resolveNorm(a.X, a.Y, cap.Rect, !screen)
					if e != nil {
						return nil, e
					}
				} else {
					if a.X != math.Trunc(a.X) || a.Y != math.Trunc(a.Y) {
						return nil, snp.NewError("TRN101", "pixel coordinates must be integers")
					}
					px, py = int(a.X), int(a.Y)
					if screen {
						if px < cap.Rect.X || px >= cap.Rect.X+cap.Rect.Width || py < cap.Rect.Y || py >= cap.Rect.Y+cap.Rect.Height {
							return nil, snp.NewError("OPS705", "point outside the screen rect")
						}
					} else {
						if px < 0 || px >= cap.Rect.Width || py < 0 || py >= cap.Rect.Height {
							return nil, snp.NewError("OPS705", "point outside the window rect")
						}
						px += cap.Rect.X
						py += cap.Rect.Y
					}
				}
				out["x"] = px
				out["y"] = py
			}
		}
		if a.Kind == "click" {
			out["button"] = a.Button
			if a.Count > 0 {
				out["count"] = a.Count
			}
		}
		if a.Kind == "scroll" {
			out["delta_x"] = a.DeltaX
			out["delta_y"] = a.DeltaY
		}
		if a.Kind == "type_text" {
			out["text"] = a.Text
		}
		if a.Kind == "key_press" {
			out["key"] = a.Key
		}
		if a.Kind == "key_combo" {
			out["keys"] = a.Keys
		}
		if a.Kind == "wait" {
			out["seconds"] = a.Seconds
		}
		performed = append(performed, out)
	}
	return performed, nil
}

// checkElementBounds converts a window-relative element to absolute rect.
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
