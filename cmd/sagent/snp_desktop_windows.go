//go:build windows

package main

// Windows adapter wiring the existing Win32 backends (WGC + GDI capture,
// window enumeration, UI Automation elements, input injection, clipboard)
// behind the SNP desktop interface.

import (
	"context"
	"math"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"mcphub/internal/snp"
)

type windowsDesktop struct {
	a *Agent
}

func newSNPDesktop(a *Agent) snpDesktop {
	if strings.TrimSpace(os.Getenv("SAGENT_HEADLESS")) == "1" {
		return newHeadlessDesktop()
	}
	return &windowsDesktop{a: a}
}

// screenshotWithMax mirrors Agent.screenshotWithOpts with an explicit maxBytes
// budget (SNP std.desktop.screenshot max_bytes).
func (a *Agent) screenshotWithMax(windowID string, opts CaptureOpts, max int64) (*Capture, error) {
	if e := a.screenGate(); e != nil {
		return nil, e
	}
	if a.backend.SecureDesktop() {
		return nil, jobErr("secure_desktop", "secure desktop is active")
	}
	if windowID == "" || len(windowID) > 128 {
		return nil, jobErr("bad_args", "window_id is required")
	}
	if _, _, special, je := parseScreenTarget(windowID); special && je != nil {
		return nil, je
	}
	if max <= 0 {
		max = a.maxScreenshotBytes()
	}
	frame, err := a.backend.Capture(windowID, max, opts)
	if err != nil {
		return nil, asJobError(err)
	}
	img, mime, rect := frame.Image, frame.MimeType, frame.Rect
	if int64(len(img)) > max {
		return nil, jobErr("too_large", "screenshot exceeds max_bytes")
	}
	id := a.captures.add(windowID, rect)
	var title, app string
	if _, _, special, _ := parseScreenTarget(windowID); !special {
		title, app = a.backend.WindowMeta(windowID)
	}
	c := &Capture{CaptureID: id, Rect: rect, ImageBase64: b64(img), MimeType: mime, WindowTitle: title, App: app,
		CaptureMode: frame.Mode, CaptureFallbackReason: frame.FallbackReason, Raw: img}
	if fw, fh := imageDimensions(img); fw > 0 && fh > 0 {
		c.Width, c.Height = fw, fh
	} else {
		c.Width, c.Height = rect.Width, rect.Height
	}
	return c, nil
}

func rectToSNP(r Rect) snp.Rect {
	return snp.Rect{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
}

func (w *windowsDesktop) Monitors() (map[string]any, *snp.EngineError) {
	ms := listMonitors()
	out := []any{}
	for i := range ms {
		rect, err := screenRectFor("monitor", i)
		if err != nil {
			continue
		}
		out = append(out, map[string]any{
			"id": "monitor:" + itoaInt(i), "index": i,
			"rect":    snp.Rect{X: rect.X, Y: rect.Y, Width: rect.Width, Height: rect.Height},
			"primary": i == 0, "scale_factor": 1.0, "coord_space": "physical_virtual_desktop",
		})
	}
	return map[string]any{"monitors": out}, nil
}

func processCreationRFC3339(pid uint32) string {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if r, _, _ := pGetProcessTimes.Call(uintptr(h), uintptr(unsafe.Pointer(&created)), uintptr(unsafe.Pointer(&exited)),
		uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r == 0 {
		return ""
	}
	nsec := (int64(created.HighDateTime) << 32) | int64(created.LowDateTime)
	if nsec <= 0 {
		return ""
	}
	// FILETIME: 100-nanosecond intervals since 1601-01-01 UTC.
	t := time.Unix(0, 0).UTC().Add(time.Duration(nsec-116444736000000000) * 100 * time.Nanosecond)
	return t.UTC().Format(time.RFC3339)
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
		} else if hwnd, ok := hwndFromID(win.WindowID); ok {
			if r, _, _ := pIsZoomed.Call(hwnd); r != 0 {
				state = "maximized"
			}
		}
		m := map[string]any{
			"id": win.WindowID, "window_id": win.WindowID, "title": win.Title, "app": win.Process,
			"rect":  snp.Rect{X: win.Rect.X, Y: win.Rect.Y, Width: win.Rect.Width, Height: win.Rect.Height},
			"state": state, "visible": true, "foreground": win.Foreground, "minimized": win.Minimized,
			"elevated": win.Elevated, "monitor": win.Monitor, "dpi": maxInt(win.DPI, 96), "scale_factor": float64(maxInt(win.DPI, 96)) / 96.0,
		}
		if hwnd, ok := hwndFromID(win.WindowID); ok {
			var pid uint32
			pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid != 0 {
				m["pid"] = int(pid)
				if ca := processCreationRFC3339(pid); ca != "" {
					m["created_at"] = ca
				}
			}
		}
		out = append(out, m)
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
	format := strings.ToLower(strings.TrimSpace(req.Format))
	switch format {
	case "", "auto":
		format = ""
	case "jpg":
		format = "jpeg"
	case "png", "jpeg":
	case "webp":
		return nil, snp.NewError("OPS718", "webp encoding is not supported on this Node")
	default:
		return nil, snp.NewError("OPS718", "unsupported format: "+format)
	}
	mode := strings.ToLower(strings.TrimSpace(req.CaptureMode))
	switch mode {
	case "", "auto":
		mode = ""
	case "wgc", "gdi":
	default:
		return nil, snp.NewError("OPS718", "unsupported capture_mode: "+mode)
	}
	if req.Quality < 0 || req.Quality > 100 {
		return nil, snp.NewError("TRN101", "quality must be 1..100")
	}
	if req.MaxWidth != 0 && (req.MaxWidth < 320 || req.MaxWidth > 3840) {
		return nil, snp.NewError("TRN101", "max_width must be 320..3840")
	}
	max := w.a.maxScreenshotBytes()
	if req.MaxBytes > 0 && req.MaxBytes < max {
		max = req.MaxBytes
	}
	opts := CaptureOpts{Format: format, Quality: req.Quality, MaxWidth: req.MaxWidth, Mode: mode}
	cap, err := w.a.screenshotWithMax(windowID, opts, max)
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

// flattenLegacyElements converts the legacy nested UIElement tree into the SNP
// flat element list: unique id, parent_id, depth, rect, center, bounds_norm
// {x,y,width,height} (0..1000), role/name filters and truncated (>500).
func flattenLegacyElements(roots []UIElement, base snp.Rect, roleFilter, nameFilter string, maxDepth int) ([]any, bool) {
	flat := []any{}
	seen := map[string]int{}
	truncated := false
	var walk func(els []UIElement, parent string, depth int)
	walk = func(els []UIElement, parent string, depth int) {
		for _, el := range els {
			if truncated {
				return
			}
			id := el.ID
			if id == "" {
				id = "el-" + itoaInt(len(flat))
			}
			seen[id]++
			if n := seen[id]; n > 1 {
				id = id + "#" + itoaInt(n)
			}
			include := true
			if maxDepth >= 0 && depth > maxDepth {
				include = false
			}
			if include && roleFilter != "" && !equalFold(el.Role, roleFilter) {
				include = false
			}
			if include && nameFilter != "" && !containsFold(el.Name, nameFilter) {
				include = false
			}
			if include {
				if len(flat) >= 500 {
					truncated = true
					return
				}
				// bounds_norm comes from the legacy normalized rect relative to the
				// same base (window or screen), already clamped 0..1000.
				bn := map[string]any{
					"x":      clampInt(el.BoundsNorm.X, 0, 1000),
					"y":      clampInt(el.BoundsNorm.Y, 0, 1000),
					"width":  clampInt(el.BoundsNorm.Width, 0, 1000),
					"height": clampInt(el.BoundsNorm.Height, 0, 1000),
				}
				if el.BoundsNorm.Width == 0 && el.BoundsNorm.Height == 0 && el.Bounds.Width > 0 && base.Width > 0 {
					bn = normRectSNP(rectToSNP(el.Bounds), base)
				}
				m := map[string]any{
					"id": id, "enabled": el.Enabled, "depth": depth,
					"rect":        snp.Rect{X: el.Bounds.X, Y: el.Bounds.Y, Width: el.Bounds.Width, Height: el.Bounds.Height},
					"center":      map[string]any{"x": el.Center.X, "y": el.Center.Y},
					"bounds_norm": bn,
				}
				if el.Role != "" {
					m["role"] = el.Role
				}
				if el.Name != "" {
					m["name"] = el.Name
				}
				if el.Value != "" {
					m["value"] = el.Value
				}
				if el.Focused {
					m["focused"] = true
				}
				if parent != "" {
					m["parent_id"] = parent
				}
				flat = append(flat, m)
			}
			if len(el.Children) > 0 {
				walk(el.Children, id, depth+1)
				if truncated {
					return
				}
			}
		}
	}
	walk(roots, "", 0)
	return flat, truncated
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (w *windowsDesktop) Elements(args map[string]any) (map[string]any, *snp.EngineError) {
	windowID := sStr(args, "window_id")
	capID := sStr(args, "capture_id")
	if windowID == "" {
		return nil, snp.NewError("TRN101", "window_id is required on this Node")
	}
	els, err := w.a.windowElements(windowID)
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	var base snp.Rect
	if kind, idx, special, je := parseScreenTarget(windowID); special {
		if je != nil {
			return nil, jobErrToSNP(je)
		}
		r, err := screenRectFor(kind, idx)
		if err != nil {
			return nil, jobErrToSNP(err)
		}
		base = snp.Rect{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
	} else {
		r, ok := w.a.backend.WindowRect(windowID)
		if !ok {
			return nil, snp.NewError("OPS716", "window not found")
		}
		base = snp.Rect{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
	}
	roleFilter := sStr(args, "role")
	nameFilter := sStr(args, "name")
	maxDepth := -1
	if v, ok := sNum(args, "max_depth"); ok {
		maxDepth = int(v)
		if maxDepth < 0 {
			maxDepth = 0
		}
	}
	flat, truncated := flattenLegacyElements(els, base, roleFilter, nameFilter, maxDepth)
	return map[string]any{
		"elements": flat, "truncated": truncated, "window_id": windowID, "capture_id": capID,
		"coord_space": "physical_virtual_desktop",
	}, nil
}

func windowStateNow(windowID string) string {
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return "closed"
	}
	if isIconic(hwnd) {
		return "minimized"
	}
	if r, _, _ := pIsZoomed.Call(hwnd); r != 0 {
		return "maximized"
	}
	return "normal"
}

// forceCloseWindow posts WM_CLOSE and, if the window is still alive briefly
// after, terminates its process (SNP std.desktop.window close force=true).
func forceCloseWindow(windowID string) {
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return
	}
	pPostMessageW.Call(hwnd, 0x0010 /*WM_CLOSE*/, 0, 0)
	for i := 0; i < 40; i++ {
		time.Sleep(10 * time.Millisecond)
		if v, _, _ := pIsWindow.Call(hwnd); v == 0 {
			return
		}
	}
	var pid uint32
	pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	pTerminateProcess.Call(uintptr(h), 1)
}

func (w *windowsDesktop) Window(args map[string]any) (map[string]any, *snp.EngineError) {
	windowID := sStr(args, "window_id")
	action := sStr(args, "action")
	switch action {
	case "focus", "minimize", "maximize", "restore", "close", "move", "resize":
	default:
		return nil, snp.NewError("TRN101", "unknown window action: "+action)
	}
	if sBool(args, "force") && action != "close" {
		return nil, snp.NewError("OPS718", "force is only valid with action=close")
	}
	op := WindowStateOp{WindowID: windowID, Action: action}
	if v, ok := sNum(args, "x"); ok {
		if v != math.Trunc(v) {
			return nil, snp.NewError("TRN101", "x must be an integer")
		}
		n := int(v)
		op.X = &n
	}
	if v, ok := sNum(args, "y"); ok {
		if v != math.Trunc(v) {
			return nil, snp.NewError("TRN101", "y must be an integer")
		}
		n := int(v)
		op.Y = &n
	}
	if v, ok := sNum(args, "width"); ok {
		if v != math.Trunc(v) {
			return nil, snp.NewError("TRN101", "width must be an integer")
		}
		n := int(v)
		op.Width = &n
	}
	if v, ok := sNum(args, "height"); ok {
		if v != math.Trunc(v) {
			return nil, snp.NewError("TRN101", "height must be an integer")
		}
		n := int(v)
		op.Height = &n
	}
	if action == "move" && (op.X == nil || op.Y == nil) {
		return nil, snp.NewError("TRN101", "move requires x and y")
	}
	if action == "resize" && (op.Width == nil || op.Height == nil || *op.Width < 1 || *op.Height < 1 || *op.Width > 32768 || *op.Height > 32768) {
		return nil, snp.NewError("TRN101", "resize requires width and height (1..32768)")
	}
	if action == "close" && sBool(args, "force") {
		forceCloseWindow(windowID)
	} else if err := w.a.windowStateOp(op); err != nil {
		return nil, jobErrToSNP(err)
	}
	out := map[string]any{"window_id": windowID, "state": windowStateNow(windowID)}
	if rect, ok := w.a.backend.WindowRect(windowID); ok {
		out["rect"] = snp.Rect{X: rect.X, Y: rect.Y, Width: rect.Width, Height: rect.Height}
	}
	title, app := w.a.backend.WindowMeta(windowID)
	if title != "" {
		out["window_title"] = title
	}
	if app != "" {
		out["app"] = app
	}
	return out, nil
}

func (w *windowsDesktop) SecureDesktop() bool { return w.a.backend.SecureDesktop() }

// legacyKeyName maps a canonical SNP key name to the legacy resolveKey name.
// Legacy "menu" means Alt (VK_MENU); the SNP canonical "menu" (Apps key) uses
// the legacy alias "apps".
func legacyKeyName(canonical string) string {
	if canonical == "menu" {
		return "apps"
	}
	return canonical
}

func currentCursorAbs() (int, int) {
	var pt wPOINT
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	return int(pt.X), int(pt.Y)
}

// buildLegacyInputArgs converts validated SNP actions into the legacy batch
// arg map consumed by Agent.inputBatchOp, converting coordinates into the
// legacy window/screen-relative pixel convention and flipping the scroll sign.
func (w *windowsDesktop) buildLegacyInputArgs(args map[string]any, screen bool, base snp.Rect, actions []inputAction, coordMode string) (map[string]any, *snp.EngineError) {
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
		cx, cy := currentCursorAbs()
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

func (w *windowsDesktop) Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool, overlayLabel string) (map[string]any, *snp.EngineError) {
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
		if strings.TrimSpace(overlayLabel) == "" {
			overlayLabel = "AI"
		}
		globalOverlay.show(overlayLabel, nil)
		defer globalOverlay.hide()
	}
	winID := sStr(args, "window_id")
	capID := sStr(args, "capture_id")
	elemID := sStr(args, "element_id")
	coordMode := strings.ToLower(strings.TrimSpace(sStr(args, "coord_mode")))
	if coordMode == "" {
		coordMode = "pixel"
	}
	if coordMode != "pixel" && coordMode != "normalized" {
		return nil, snp.NewError("TRN101", "invalid coord_mode")
	}
	var base snp.Rect
	if screen {
		if elemID != "" {
			return nil, snp.NewError("TRN101", "element_id is not supported for std.input.send_screen")
		}
		if capID == "" {
			return nil, snp.NewError("TRN101", "capture_id is required for std.input.send_screen")
		}
		target := sStr(args, "screen")
		if target == "" {
			target = "screen"
		}
		kind, idx, special, je := parseScreenTarget(target)
		if !special || je != nil {
			if je != nil {
				return nil, jobErrToSNP(je)
			}
			return nil, snp.NewError("TRN101", "invalid screen target")
		}
		r, err := screenRectFor(kind, idx)
		if err != nil {
			return nil, jobErrToSNP(err)
		}
		base = snp.Rect{X: r.X, Y: r.Y, Width: r.Width, Height: r.Height}
		if _, je := w.a.captures.checkSNP(target, capID); je != nil {
			return nil, snp.NewError("OPS703", "unknown or expired capture_id")
		}
	} else {
		if winID == "" {
			return nil, snp.NewError("TRN101", "window_id is required for std.input.send")
		}
		if _, _, special, _ := parseScreenTarget(winID); special {
			return nil, snp.NewError("TRN101", "std.input.send requires a window_id")
		}
		if capID == "" && elemID == "" {
			return nil, snp.NewError("TRN101", "capture_id or element_id is required for std.input.send")
		}
		if capID != "" {
			r, je := w.a.captures.checkSNP(winID, capID)
			if je != nil {
				return nil, jobErrToSNP(je)
			}
			cur, ok := w.a.backend.WindowRect(winID)
			if !ok || cur != r {
				return nil, snp.NewError("OPS703", "window moved or resized after capture")
			}
			base = rectToSNP(r)
		} else {
			r, ok := w.a.backend.WindowRect(winID)
			if !ok {
				return nil, snp.NewError("OPS716", "window not found")
			}
			base = rectToSNP(r)
		}
		if elemID != "" {
			els, err := w.a.windowElements(winID)
			if err != nil {
				return nil, jobErrToSNP(err)
			}
			found, matches := findUIElementByID(els, elemID)
			if matches == 0 {
				return nil, snp.NewError("OPS716", "element_id not found in window")
			}
			if matches > 1 {
				return nil, snp.NewError("OPS712", "multiple elements match element_id")
			}
			if !found.Enabled {
				return nil, snp.NewError("OPS712", "element is disabled")
			}
			cx := float64(found.Center.X - base.X)
			cy := float64(found.Center.Y - base.Y)
			for i := range actions {
				a := &actions[i]
				switch a.Kind {
				case "click", "double_click", "right_click", "mouse_down", "mouse_up", "move", "long_press", "pinch", "scroll":
					if !a.HasXY {
						a.X, a.Y, a.HasXY = cx, cy, true
					}
				case "drag", "swipe":
					if !a.HasFrom {
						a.X1, a.Y1, a.HasFrom = cx, cy, true
					}
					if !a.HasTo {
						a.X2, a.Y2, a.HasTo = cx, cy, true
					}
				}
			}
		}
	}
	if elemID == "" {
		for _, a := range actions {
			switch a.Kind {
			case "move":
				if !a.HasXY {
					return nil, snp.NewError("TRN101", "move requires x and y")
				}
			case "drag", "swipe":
				if !a.HasFrom || !a.HasTo {
					return nil, snp.NewError("TRN101", a.Kind+" requires x1,y1,x2,y2")
				}
			}
		}
	}
	legacy, e := w.buildLegacyInputArgs(args, screen, base, actions, coordMode)
	if e != nil {
		return nil, e
	}
	if err := w.a.inputBatchOp(ctx, legacy); err != nil {
		return nil, jobErrToSNP(err)
	}
	out := map[string]any{"actions_performed": len(actions)}
	if !screen {
		out["window_id"] = winID
		title, app := w.a.backend.WindowMeta(winID)
		if title != "" {
			out["window_title"] = title
		}
		if app != "" {
			out["app"] = app
		}
	}
	return out, nil
}

func (w *windowsDesktop) ClipboardGet() (map[string]any, *snp.EngineError) {
	m, err := w.a.clipboardGet()
	if err != nil {
		return nil, jobErrToSNP(err)
	}
	text, _ := m["text"].(string)
	truncated, _ := m["truncated"].(bool)
	sensitive, _ := m["sensitive"].(bool)
	if sensitive {
		text = ""
	}
	return map[string]any{"text": text, "truncated": truncated, "sensitive": sensitive}, nil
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
