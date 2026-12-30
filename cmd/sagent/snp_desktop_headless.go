// Headless (virtual) desktop for SNP operations: Linux/tests and the
// SAGENT_HEADLESS=1 mode on Windows. It produces real PNG/JPEG screenshots,
// deterministic element trees and validates all input geometry per SNP v0.2.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mcphub/internal/snp"
)

type headlessDesktop struct {
	mu         sync.Mutex
	captures   map[string]*captureRec
	clipboard  string
	windows    map[string]*virtualWindow
	pointerX   int
	pointerY   int
	inputLog   []map[string]any
	clockStart time.Time
}

type virtualWindow struct {
	ID       string
	Title    string
	App      string
	Rect     snp.Rect
	State    string
	Z        int
	Elements []snpElement
}

const headlessCoordSpace = "physical_virtual_desktop"

func newHeadlessDesktop() *headlessDesktop {
	h := &headlessDesktop{captures: map[string]*captureRec{}, clockStart: time.Now()}
	h.windows = map[string]*virtualWindow{
		"101": {
			ID: "101", Title: "テストウィンドウ", App: "testapp.exe", State: "normal", Z: 2,
			Rect: snp.Rect{X: 100, Y: 100, Width: 800, Height: 600},
			Elements: []snpElement{
				{ID: "el-101-root", Role: "window", Name: "テストウィンドウ", Enabled: true, Depth: 0, X: 0, Y: 0, W: 800, H: 600},
				{ID: "el-101-edit", Role: "textbox", Name: "入力欄", Enabled: true, Parent: "el-101-root", Depth: 1, X: 40, Y: 60, W: 400, H: 32},
				{ID: "el-101-ok", Role: "button", Name: "OK", Enabled: true, Parent: "el-101-root", Depth: 1, X: 40, Y: 520, W: 120, H: 40},
				{ID: "el-101-cancel", Role: "button", Name: "キャンセル", Enabled: true, Parent: "el-101-root", Depth: 1, X: 180, Y: 520, W: 120, H: 40},
				{ID: "el-101-disabled", Role: "button", Name: "無効ボタン", Enabled: false, Parent: "el-101-root", Depth: 1, X: 320, Y: 520, W: 120, H: 40},
			},
		},
		"102": {
			ID: "102", Title: "メモ帳", App: "notepad.exe", State: "normal", Z: 1,
			Rect: snp.Rect{X: 50, Y: 50, Width: 400, Height: 300},
			Elements: []snpElement{
				{ID: "el-102-root", Role: "window", Name: "メモ帳", Enabled: true, Depth: 0, X: 0, Y: 0, W: 400, H: 300},
				{ID: "el-102-text", Role: "document", Name: "テキスト", Enabled: true, Parent: "el-102-root", Depth: 1, X: 8, Y: 32, W: 384, H: 260},
			},
		},
	}
	return h
}

func (h *headlessDesktop) pruneLocked(now time.Time) {
	for id, c := range h.captures {
		if now.Sub(c.Created) > 300*time.Second {
			delete(h.captures, id)
		}
	}
}

// headlessScreenRect resolves a SNP screen target on the virtual headless desktop.
func headlessScreenRect(screen string) (snp.Rect, *snp.EngineError) {
	switch screen {
	case "screen", "monitor:0":
		return snp.Rect{X: 0, Y: 0, Width: 1920, Height: 1080}, nil
	case "monitor:1":
		return snp.Rect{X: 1920, Y: 0, Width: 1280, Height: 1024}, nil
	case "screen:all":
		return snp.Rect{X: 0, Y: 0, Width: 3200, Height: 1080}, nil
	}
	if rest, ok := strings.CutPrefix(screen, "monitor:"); ok {
		if rest != "" && onlyDigits(rest) {
			return snp.Rect{}, snp.NewError("OPS716", "unknown monitor: "+screen)
		}
		return snp.Rect{}, snp.NewError("TRN101", "invalid monitor target")
	}
	return snp.Rect{}, snp.NewError("TRN101", "unsupported screen target: "+screen)
}

func onlyDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func (h *headlessDesktop) Monitors() (map[string]any, *snp.EngineError) {
	return map[string]any{"monitors": []any{map[string]any{
		"id": "monitor:0", "index": 0, "rect": snp.Rect{X: 0, Y: 0, Width: 1920, Height: 1080},
		"primary": true, "scale": 1.0, "name": "Virtual Monitor", "coord_space": headlessCoordSpace,
	}}}, nil
}

func (h *headlessDesktop) Windows() (map[string]any, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []any{}
	for _, id := range []string{"101", "102"} {
		w := h.windows[id]
		if w == nil || w.State == "closed" {
			continue
		}
		created := h.clockStart.Add(time.Duration(w.Z) * time.Second).UTC().Format(time.RFC3339)
		fg := w.State != "minimized" && w.Z >= 2
		out = append(out, map[string]any{
			"id": w.ID, "window_id": w.ID, "title": w.Title, "app": w.App, "rect": w.Rect,
			"state": w.State, "z_order": w.Z, "pid": 1000 + w.Z, "created_at": created,
			"minimized": w.State == "minimized", "elevated": false, "monitor": 0,
			"visible": true, "foreground": fg, "dpi": 96, "scale_factor": 1.0,
		})
	}
	return map[string]any{"windows": out}, nil
}

func (h *headlessDesktop) newCaptureID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "cap-" + hex.EncodeToString(b[:])
}

func (h *headlessDesktop) Screenshot(ctx context.Context, req shotReq) (*shotOut, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(time.Now())
	// Resolve target.
	var target string
	var rect snp.Rect
	var title, app string
	switch {
	case req.WindowID != "":
		w := h.windows[req.WindowID]
		if w == nil || w.State == "closed" {
			return nil, snp.NewError("OPS716", "window not found: "+req.WindowID)
		}
		if w.State == "minimized" {
			return nil, snp.NewError("OPS704", "window is minimized")
		}
		target = "window:" + req.WindowID
		rect = w.Rect
		title, app = w.Title, w.App
	default:
		screen := req.Screen
		if screen == "" {
			screen = "screen"
		}
		r, e := headlessScreenRect(screen)
		if e != nil {
			return nil, e
		}
		target = "screen:" + screen
		rect = r
	}
	format := req.Format
	if format == "" || format == "auto" {
		format = "png"
	}
	if format != "png" && format != "jpeg" && format != "jpg" {
		return nil, snp.NewError("OPS718", "unsupported format: "+format)
	}
	if req.Quality < 0 || req.Quality > 100 {
		return nil, snp.NewError("TRN101", "quality must be 1..100")
	}
	if req.MaxWidth != 0 && (req.MaxWidth < 320 || req.MaxWidth > 3840) {
		return nil, snp.NewError("TRN101", "max_width must be 320..3840")
	}
	if req.CaptureMode != "" && req.CaptureMode != "auto" && req.CaptureMode != "framebuffer" && req.CaptureMode != "virtual" {
		return nil, snp.NewError("OPS718", "unsupported capture_mode: "+req.CaptureMode)
	}
	// Render a fresh gradient image (width capped by max_width).
	imgW, imgH := rect.Width, rect.Height
	if req.MaxWidth > 0 && req.MaxWidth < imgW {
		imgH = imgH * req.MaxWidth / imgW
		imgW = req.MaxWidth
		if imgH < 1 {
			imgH = 1
		}
	}
	phase := uint8(time.Now().UnixNano() / 1e6)
	im := image.NewRGBA(image.Rect(0, 0, imgW, imgH))
	for y := 0; y < imgH; y++ {
		for x := 0; x < imgW; x++ {
			im.SetRGBA(x, y, color.RGBA{R: uint8((x*255)/imgW) ^ phase, G: uint8((y * 255) / imgH), B: 0x80, A: 0xff})
		}
	}
	var buf bytes.Buffer
	mime := "image/png"
	if format == "jpeg" || format == "jpg" {
		q := req.Quality
		if q <= 0 {
			q = 80
		}
		if q > 100 {
			q = 100
		}
		if err := jpeg.Encode(&buf, im, &jpeg.Options{Quality: q}); err != nil {
			return nil, snp.NewError("OPS711", err.Error())
		}
		mime = "image/jpeg"
	} else {
		if err := png.Encode(&buf, im); err != nil {
			return nil, snp.NewError("OPS711", err.Error())
		}
	}
	if req.MaxBytes > 0 && int64(buf.Len()) > req.MaxBytes {
		return nil, snp.NewError("OPS719", "screenshot exceeds max_bytes")
	}
	capID := h.newCaptureID()
	rec := &captureRec{ID: capID, Target: target, Rect: rect, Created: time.Now()}
	if req.WindowID != "" {
		if w := h.windows[req.WindowID]; w != nil {
			rec.Elements = append([]snpElement(nil), w.Elements...)
		}
	}
	h.captures[capID] = rec
	return &shotOut{
		Image: buf.Bytes(), MimeType: mime, CaptureID: capID, Width: imgW, Height: imgH,
		Rect: rect, WindowTitle: title, App: app,
		ActualCaptureMode: "framebuffer", CoordSpace: headlessCoordSpace,
	}, nil
}

// clampNorm scales n (relative to size) into 0..1000.
func clampNorm(n, size int) int {
	if size <= 0 {
		return 0
	}
	v := n * 1000 / size
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

// normRectSNP builds a SNP norm_rect {x,y,width,height} (0..1000) of r relative to base.
func normRectSNP(r, base snp.Rect) map[string]any {
	return map[string]any{
		"x":      clampNorm(r.X-base.X, base.Width),
		"y":      clampNorm(r.Y-base.Y, base.Height),
		"width":  clampNorm(r.Width, base.Width),
		"height": clampNorm(r.Height, base.Height),
	}
}

// elementToSNP builds one SNP element record (id/role/name/rect/bounds_norm/center/depth/parent_id).
func elementToSNP(id, parent, role, name string, enabled, focused bool, depth int, rect, base snp.Rect) map[string]any {
	m := map[string]any{
		"id": id, "role": role, "enabled": enabled, "depth": depth,
		"rect":        rect,
		"center":      map[string]any{"x": rect.X + rect.Width/2, "y": rect.Y + rect.Height/2},
		"bounds_norm": normRectSNP(rect, base),
	}
	if name != "" {
		m["name"] = name
	}
	if parent != "" {
		m["parent_id"] = parent
	}
	if focused {
		m["focused"] = true
	}
	return m
}

func (h *headlessDesktop) Elements(args map[string]any) (map[string]any, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(time.Now())
	windowID := sStr(args, "window_id")
	capID := sStr(args, "capture_id")
	var rec *captureRec
	if capID != "" {
		r, ok := h.captures[capID]
		if !ok {
			return nil, snp.NewError("OPS703", "unknown or expired capture_id")
		}
		rec = r
		if windowID == "" && len(rec.Target) > 7 && rec.Target[:7] == "window:" {
			windowID = rec.Target[7:]
		} else if windowID != "" && rec.Target != "window:"+windowID {
			return nil, snp.NewError("OPS703", "capture_id belongs to another window")
		}
	}
	if windowID == "" {
		return nil, snp.NewError("TRN101", "window_id or capture_id is required")
	}
	roleFilter := sStr(args, "role")
	nameFilter := sStr(args, "name")
	maxDepth := -1
	if v, ok := sNum(args, "max_depth"); ok {
		maxDepth = int(v)
	}
	const maxElements = 500
	// Screen targets return the visible top-level windows as role="window" elements.
	if _, _, special, _ := parseScreenTarget(windowID); special {
		base, e := headlessScreenRect(windowID)
		if e != nil {
			return nil, e
		}
		flat := []any{}
		for _, id := range []string{"101", "102"} {
			w := h.windows[id]
			if w == nil || w.State == "closed" || w.State == "minimized" {
				continue
			}
			if roleFilter != "" && !equalFold("window", roleFilter) {
				continue
			}
			if nameFilter != "" && !containsFold(w.Title, nameFilter) {
				continue
			}
			flat = append(flat, elementToSNP(w.ID, "", "window", w.Title, true, id == "101", 0, w.Rect, base))
		}
		truncated := false
		if len(flat) > maxElements {
			flat, truncated = flat[:maxElements], true
		}
		return map[string]any{"elements": flat, "truncated": truncated, "window_id": windowID, "capture_id": capID, "coord_space": headlessCoordSpace}, nil
	}
	w := h.windows[windowID]
	if w == nil || w.State == "closed" {
		return nil, snp.NewError("OPS716", "window not found")
	}
	rect := w.Rect
	if rec != nil {
		rect = rec.Rect
	}
	flat := []any{}
	truncated := false
	for _, el := range w.Elements {
		if maxDepth >= 0 && el.Depth > maxDepth {
			continue
		}
		if roleFilter != "" && !equalFold(el.Role, roleFilter) {
			continue
		}
		if nameFilter != "" && !containsFold(el.Name, nameFilter) {
			continue
		}
		if len(flat) >= maxElements {
			truncated = true
			break
		}
		r := snp.Rect{X: rect.X + el.X, Y: rect.Y + el.Y, Width: el.W, Height: el.H}
		flat = append(flat, elementToSNP(el.ID, el.Parent, el.Role, el.Name, el.Enabled, false, el.Depth, r, rect))
	}
	return map[string]any{"elements": flat, "truncated": truncated, "window_id": windowID, "capture_id": capID, "coord_space": headlessCoordSpace}, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func equalFold(a, b string) bool { return len(a) == len(b) && (a == b || toLower(a) == toLower(b)) }
func containsFold(s, sub string) bool {
	return len(sub) == 0 || indexFold(toLower(s), toLower(sub)) >= 0
}
func toLower(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 32
		}
	}
	return string(b)
}
func indexFold(hay, needle string) int {
	for i := 0; i+len(needle) <= len(hay); i++ {
		if hay[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func (h *headlessDesktop) Window(args map[string]any) (map[string]any, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := sStr(args, "window_id")
	action := sStr(args, "action")
	switch action {
	case "focus", "minimize", "maximize", "restore", "close", "move", "resize":
	default:
		return nil, snp.NewError("TRN101", "unknown window action: "+action)
	}
	if sBool(args, "force") && action != "close" {
		return nil, snp.NewError("OPS718", "force is only valid with action=close")
	}
	w := h.windows[id]
	if w == nil || w.State == "closed" {
		return nil, snp.NewError("OPS716", "window not found")
	}
	switch action {
	case "focus", "restore":
		w.State = "normal"
	case "minimize":
		w.State = "minimized"
	case "maximize":
		w.State = "maximized"
	case "move":
		x, okx := sNum(args, "x")
		y, oky := sNum(args, "y")
		if !okx || !oky {
			return nil, snp.NewError("TRN101", "move requires x and y")
		}
		w.Rect.X, w.Rect.Y = int(x), int(y)
		w.State = "normal"
	case "resize":
		ww, okw := sNum(args, "width")
		hh, okh := sNum(args, "height")
		if !okw || !okh || ww < 1 || hh < 1 || ww > 32768 || hh > 32768 {
			return nil, snp.NewError("TRN101", "resize requires width and height")
		}
		w.Rect.Width, w.Rect.Height = int(ww), int(hh)
		w.State = "normal"
	case "close":
		force := sBool(args, "force")
		if !force && id == "101" {
			// pretend the app declined a graceful close (returns current state)
			return map[string]any{"window_id": id, "state": w.State, "rect": w.Rect, "window_title": w.Title, "app": w.App}, nil
		}
		w.State = "closed"
		delete(h.windows, id)
		return map[string]any{"window_id": id, "state": "closed", "rect": w.Rect, "window_title": w.Title, "app": w.App}, nil
	}
	return map[string]any{"window_id": id, "state": w.State, "rect": w.Rect, "window_title": w.Title, "app": w.App}, nil
}

func (h *headlessDesktop) SecureDesktop() bool { return false }

func (h *headlessDesktop) Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool, overlayLabel string) (map[string]any, *snp.EngineError) {
	actions, _, perr := parseInputActions(args["actions"])
	if perr != nil {
		return nil, perr
	}
	if overlayReq {
		if h.SecureDesktop() {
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
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(time.Now())
	capID := sStr(args, "capture_id")
	elemID := sStr(args, "element_id")
	if elemID != "" && screen {
		return nil, snp.NewError("TRN101", "element_id is not supported for std.input.send_screen")
	}
	var rec *captureRec
	var win *virtualWindow
	if screen {
		target := sStr(args, "screen")
		if target == "" {
			return nil, snp.NewError("TRN101", "screen is required for std.input.send_screen")
		}
		if capID == "" {
			return nil, snp.NewError("TRN101", "capture_id is required for std.input.send_screen")
		}
		r, ok := h.captures[capID]
		if !ok {
			return nil, snp.NewError("OPS703", "unknown or expired capture_id")
		}
		if r.Target != "screen:"+target {
			return nil, snp.NewError("OPS703", "capture_id belongs to another screen target")
		}
		rec = r
	} else {
		winID := sStr(args, "window_id")
		if winID == "" {
			return nil, snp.NewError("TRN101", "window_id is required for std.input.send")
		}
		if capID == "" && elemID == "" {
			return nil, snp.NewError("TRN101", "capture_id or element_id is required for std.input.send")
		}
		win = h.windows[winID]
		if win == nil || win.State == "closed" {
			return nil, snp.NewError("OPS716", "window not found")
		}
		if capID != "" {
			r, ok := h.captures[capID]
			if !ok {
				return nil, snp.NewError("OPS703", "unknown or expired capture_id")
			}
			if r.Target != "window:"+winID {
				return nil, snp.NewError("OPS703", "capture_id belongs to another window")
			}
			rec = r
		} else {
			// element_id only: use the window's current rect as the capture rect.
			rec = &captureRec{Rect: win.Rect, Target: "window:" + winID}
		}
	}
	// Element resolution (window scoped). Omitted coordinates default to the element center.
	if elemID != "" {
		var found *snpElement
		var matches []*snpElement
		if win != nil {
			for i := range win.Elements {
				if win.Elements[i].ID == elemID {
					matches = append(matches, &win.Elements[i])
				}
			}
		}
		if len(matches) == 0 {
			return nil, snp.NewError("OPS716", "element_id not found in window")
		}
		if len(matches) > 1 {
			return nil, snp.NewError("OPS712", "multiple elements match element_id")
		}
		found = matches[0]
		if !found.Enabled {
			return nil, snp.NewError("OPS712", "element is disabled")
		}
		cx := float64(found.X + found.W/2)
		cy := float64(found.Y + found.H/2)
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
	// Without element_id, move / drag / swipe require explicit coordinates.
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
	performed, e := resolveInputActions(actions, rec, sStr(args, "coord_mode"), screen, overlayReq, overlayOK)
	if e != nil {
		return nil, e
	}
	// Simulate the actions (wait / long_press respect ctx).
	for i, a := range actions {
		switch a.Kind {
		case "wait":
			select {
			case <-ctx.Done():
				return nil, snp.NewError("JOB505", "cancelled")
			case <-time.After(time.Duration(a.MS) * time.Millisecond):
			}
		case "long_press":
			select {
			case <-ctx.Done():
				return nil, snp.NewError("JOB505", "cancelled")
			case <-time.After(time.Duration(a.DurationMS) * time.Millisecond):
			}
		case "system_action":
			switch a.SysAction {
			case "volume_up", "volume_down", "volume_mute", "home", "recents", "overview", "back":
			default:
				return nil, snp.NewError("OPS709", "unsupported system_action on this Node: "+a.SysAction)
			}
		case "click", "move", "drag", "swipe", "right_click", "double_click":
			if p, ok := performed[i]["x"].(int); ok {
				h.pointerX, h.pointerY = p, performed[i]["y"].(int)
			}
			if p, ok := performed[i]["x2"].(int); ok {
				h.pointerX, h.pointerY = p, performed[i]["y2"].(int)
			}
		}
		h.inputLog = append(h.inputLog, performed[i])
	}
	out := map[string]any{"actions_performed": len(actions)}
	if !screen && win != nil {
		out["window_id"] = win.ID
		out["window_title"] = win.Title
		out["app"] = win.App
	}
	return out, nil
}

func (h *headlessDesktop) ClipboardGet() (map[string]any, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	txt := h.clipboard
	if len(txt) > 256*1024 {
		end := 256 * 1024
		for end > 0 && !utf8.RuneStart(txt[end]) {
			end--
		}
		return map[string]any{"text": txt[:end], "truncated": true, "sensitive": false, "charset": "utf-8"}, nil
	}
	return map[string]any{"text": txt, "truncated": false, "sensitive": false, "charset": "utf-8"}, nil
}

func (h *headlessDesktop) ClipboardSet(args map[string]any) (map[string]any, *snp.EngineError) {
	text, hasText := args["text"].(string)
	b64d, hasB64 := args["data_base64"].(string)
	charset := sStr(args, "charset")
	if hasText == hasB64 {
		return nil, snp.NewError("TRN101", "provide text XOR data_base64")
	}
	if hasText && charset != "" {
		return nil, snp.NewError("TRN101", "charset is valid only with data_base64")
	}
	var data []byte
	if hasText {
		data = []byte(text)
	} else {
		d, err := base64.StdEncoding.DecodeString(b64d)
		if err != nil {
			return nil, snp.NewError("TRN101", "invalid data_base64")
		}
		data = d
	}
	if len(data) > 256*1024 {
		return nil, snp.NewError("TRN101", "clipboard payload exceeds 256 KiB")
	}
	h.mu.Lock()
	h.clipboard = string(data)
	h.mu.Unlock()
	return map[string]any{"bytes_written": len(data), "truncated": false}, nil
}

var _ = json.Marshal
