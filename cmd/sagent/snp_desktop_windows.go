//go:build windows

package main

// Windows adapter wiring the existing Win32 backends (WGC + GDI capture,
// window enumeration, UI Automation elements, input injection, clipboard)
// behind the SNP desktop interface.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"mcphub/internal/snp"
)

type windowsDesktop struct {
	a *Agent
}

func newSNPDesktop(a *Agent) snpDesktop {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SAGENT_HEADLESS")), "1") {
		return newHeadlessDesktop()
	}
	return &windowsDesktop{a: a}
}

func jobErrToSNP(err error) *snp.EngineError {
	var je *jobError
	if errors.As(err, &je) {
		code := mapLegacyJobCode(je.Code)
		return snp.NewError(code, je.Message)
	}
	return snp.NewError("OPS717", err.Error())
}

func mapLegacyJobCode(c string) string {
	switch c {
	case "bad_args":
		return "TRN101"
	case "stale_capture":
		return "OPS703"
	case "obscured":
		return "OPS705"
	case "secure_desktop":
		return "OPS706"
	case "not_found":
		return "OPS716"
	case "too_large":
		return "OPS713"
	case "timeout":
		return "JOB504"
	case "cancelled":
		return "JOB505"
	case "unsupported":
		return "OPS709"
	case "permission_denied":
		return "OPS715"
	}
	return "OPS717"
}

func (w *windowsDesktop) Monitors() (map[string]any, *snp.EngineError) {
	ms := listMonitors()
	out := []any{}
	for i, hmon := range ms {
		rect, err := screenRectFor("monitor", i)
		if err != nil {
			continue
		}
		_ = hmon
		out = append(out, map[string]any{
			"id": "monitor:" + itoaInt(i), "index": i,
			"rect":    snp.Rect{X: rect.X, Y: rect.Y, Width: rect.Width, Height: rect.Height},
			"primary": i == 0, "scale": 1.0, "coord_space": "physical_virtual_desktop",
		})
	}
	return map[string]any{"monitors": out}, nil
}

func (w *windowsDesktop) Windows() (map[string]any, *snp.EngineError) {
	ws, err := w.a.windowsList()
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	out := []any{}
	for _, win := range ws {
		state := "normal"
		if win.Minimized {
			state = "minimized"
		}
		out = append(out, map[string]any{
			"id": win.WindowID, "window_id": win.WindowID, "title": win.Title, "app": win.Process,
			"rect":  snp.Rect{X: win.Rect.X, Y: win.Rect.Y, Width: win.Rect.Width, Height: win.Rect.Height},
			"state": state, "minimized": win.Minimized, "elevated": win.Elevated, "monitor": win.Monitor, "dpi": win.DPI,
		})
	}
	return map[string]any{"windows": out}, nil
}

func (w *windowsDesktop) Screenshot(ctx context.Context, req shotReq) (*shotOut, *snp.EngineError) {
	if w.a.backend.SecureDesktop() {
		return nil, snp.NewError("OPS706", "secure desktop is active")
	}
	windowID := req.WindowID
	if windowID == "" {
		windowID = req.Screen
		if windowID == "" {
			windowID = "screen"
		}
	}
	opts := CaptureOpts{Format: req.Format, Quality: req.Quality, MaxWidth: req.MaxWidth, Mode: req.CaptureMode}
	if opts.Format == "jpg" {
		opts.Format = "jpeg"
	}
	if opts.Format == "auto" {
		opts.Format = ""
	}
	if opts.Mode == "auto" {
		opts.Mode = ""
	}
	cap, err := w.a.screenshotWithOpts(windowID, opts)
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	img := cap.Raw
	if len(img) == 0 {
		img = []byte{}
	}
	actual := cap.CaptureMode
	if actual == "" {
		actual = "gdi"
	}
	return &shotOut{
		Image: img, MimeType: cap.MimeType, CaptureID: cap.CaptureID, Width: cap.Width, Height: cap.Height,
		Rect:        snp.Rect{X: cap.Rect.X, Y: cap.Rect.Y, Width: cap.Rect.Width, Height: cap.Rect.Height},
		WindowTitle: cap.WindowTitle, App: cap.App, ActualCaptureMode: actual,
		CaptureFallbackReason: cap.CaptureFallbackReason, CoordSpace: "physical_virtual_desktop",
	}, nil
}

func (w *windowsDesktop) Elements(args map[string]any) (map[string]any, *snp.EngineError) {
	windowID := sStr(args, "window_id")
	if windowID == "" {
		return nil, snp.NewError("TRN101", "window_id is required")
	}
	els, err := w.a.windowElements(windowID)
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	b, _ := json.Marshal(map[string]any{"elements": els, "window_id": windowID, "capture_id": sStr(args, "capture_id"), "coord_space": "physical_virtual_desktop"})
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out, nil
}

func (w *windowsDesktop) Window(args map[string]any) (map[string]any, *snp.EngineError) {
	op := WindowStateOp{WindowID: sStr(args, "window_id"), Action: sStr(args, "action")}
	if v, ok := sNum(args, "x"); ok {
		n := int(v)
		op.X = &n
	}
	if v, ok := sNum(args, "y"); ok {
		n := int(v)
		op.Y = &n
	}
	if v, ok := sNum(args, "width"); ok {
		n := int(v)
		op.Width = &n
	}
	if v, ok := sNum(args, "height"); ok {
		n := int(v)
		op.Height = &n
	}
	if err := w.a.windowStateOp(op); err != nil {
		return nil, jobErrToSNP(err)
	}
	out := map[string]any{"window_id": op.WindowID, "state": "normal"}
	if rect, ok := w.a.backend.WindowRect(op.WindowID); ok {
		out["rect"] = snp.Rect{X: rect.X, Y: rect.Y, Width: rect.Width, Height: rect.Height}
	}
	title, app := w.a.backend.WindowMeta(op.WindowID)
	if title != "" {
		out["window_title"] = title
	}
	if app != "" {
		out["app"] = app
	}
	return out, nil
}

func (w *windowsDesktop) SecureDesktop() bool { return w.a.backend.SecureDesktop() }

// legacyInputArgs rewrites SNP input actions into the internal legacy map
// consumed by Agent.inputBatchOp (with the legacy scroll sign convention).
func legacyInputArgs(args map[string]any, screen bool) map[string]any {
	out := map[string]any{"coord_mode": sStr(args, "coord_mode"), "capture_id": sStr(args, "capture_id")}
	if screen {
		out["window_id"] = sStr(args, "screen")
		if out["window_id"] == "" {
			out["window_id"] = "screen"
		}
	} else {
		out["window_id"] = sStr(args, "window_id")
	}
	acts, _ := args["actions"].([]any)
	conv := make([]any, 0, len(acts))
	for _, it := range acts {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		c := map[string]any{}
		for k, v := range m {
			c[k] = v
		}
		if k, _ := c["kind"].(string); k != "" {
			c["action"] = k
			delete(c, "kind")
		}
		if dy, ok := c["delta_y"].(float64); ok {
			c["delta_y"] = -dy
		}
		conv = append(conv, c)
	}
	out["actions"] = conv
	return out
}

func (w *windowsDesktop) Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool) (map[string]any, *snp.EngineError) {
	actions, _, perr := parseInputActions(args["actions"])
	if perr != nil {
		return nil, perr
	}
	if overlayReq {
		if w.a.backend.SecureDesktop() {
			return nil, snp.NewError("OPS706", "secure desktop is active")
		}
		if !overlayOK || globalOverlay == nil || !globalOverlay.supported() {
			return nil, snp.NewError("OPS709", "AI actor overlay is unavailable; refusing attributed input")
		}
		globalOverlay.show("AI", nil)
		defer globalOverlay.hide()
	}
	// Validate coordinates/geometry locally (same rules the headless node uses)
	// is delegated to inputBatchOp, which enforces capture_id/bounds/keys.
	if err := w.a.inputBatchOp(ctx, legacyInputArgs(args, screen)); err != nil {
		return nil, jobErrToSNP(err)
	}
	return map[string]any{"actions_performed": len(actions)}, nil
}

func (w *windowsDesktop) ClipboardGet() (map[string]any, *snp.EngineError) {
	m, err := w.a.clipboardGet()
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	return m, nil
}

func (w *windowsDesktop) ClipboardSet(args map[string]any) (map[string]any, *snp.EngineError) {
	text, hasText := args["text"].(string)
	_, hasB64 := args["data_base64"].(string)
	if hasText == hasB64 {
		return nil, snp.NewError("TRN101", "provide text XOR data_base64")
	}
	if hasText && sStr(args, "charset") != "" {
		return nil, snp.NewError("TRN101", "charset is valid only with data_base64")
	}
	if hasB64 {
		return nil, snp.NewError("OPS718", "raw clipboard bytes (data_base64) are not supported on Windows")
	}
	if err := w.a.clipboardSet(text); err != nil {
		return nil, jobErrToSNP(err)
	}
	return map[string]any{"bytes_written": len([]byte(text)), "truncated": false}, nil
}

var _ = strings.TrimSpace
