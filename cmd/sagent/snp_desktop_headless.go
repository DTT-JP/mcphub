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
	"sync"
	"time"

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
		out = append(out, map[string]any{
			"id": w.ID, "window_id": w.ID, "title": w.Title, "app": w.App, "rect": w.Rect,
			"state": w.State, "z_order": w.Z, "pid": 1000 + w.Z, "created_at": created,
			"minimized": w.State == "minimized", "elevated": false, "monitor": 0,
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
	case req.Screen != "" || req.Screen == "":
		screen := req.Screen
		if screen == "" {
			screen = "screen"
		}
		target = "screen:" + screen
		rect = snp.Rect{X: 0, Y: 0, Width: 1920, Height: 1080}
		if screen == "monitor:1" {
			rect = snp.Rect{X: 1920, Y: 0, Width: 1280, Height: 1024}
		}
		if screen != "screen" && screen != "screen:all" && screen != "monitor:0" && screen != "monitor:1" {
			return nil, snp.NewError("OPS718", "unsupported screen target: "+screen)
		}
	default:
		return nil, snp.NewError("TRN101", "window_id or screen is required")
	}
	format := req.Format
	if format == "" || format == "auto" {
		format = "png"
	}
	if format != "png" && format != "jpeg" && format != "jpg" {
		return nil, snp.NewError("OPS718", "unsupported format: "+format)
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
		return nil, snp.NewError("OPS713", "screenshot exceeds max_bytes")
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

// bounds_norm: 0..1000 relative to the element's window rect.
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
	w := h.windows[windowID]
	if w == nil || w.State == "closed" {
		return nil, snp.NewError("OPS716", "window not found")
	}
	rect := w.Rect
	if rec != nil {
		rect = rec.Rect
	}
	roleFilter := sStr(args, "role")
	nameFilter := sStr(args, "name")
	maxDepth := -1
	if v, ok := sNum(args, "max_depth"); ok {
		maxDepth = int(v)
	}
	// Re-enumerate fresh elements as a flat list (parent_id/depth carry the tree).
	flat := buildElementList(w.Elements, rect, roleFilter, nameFilter, maxDepth)
	out := map[string]any{"elements": flat, "window_id": windowID, "capture_id": capID, "coord_space": headlessCoordSpace}
	return out, nil
}

func buildElementList(els []snpElement, rect snp.Rect, roleFilter, nameFilter string, maxDepth int) []any {
	out := []any{}
	for _, el := range els {
		if maxDepth >= 0 && el.Depth > maxDepth {
			continue
		}
		if roleFilter != "" && !equalFold(el.Role, roleFilter) {
			continue
		}
		if nameFilter != "" && !containsFold(el.Name, nameFilter) {
			continue
		}
		x0 := el.X * 1000 / maxInt(rect.Width, 1)
		y0 := el.Y * 1000 / maxInt(rect.Height, 1)
		x1 := (el.X + el.W) * 1000 / maxInt(rect.Width, 1)
		y1 := (el.Y + el.H) * 1000 / maxInt(rect.Height, 1)
		m := map[string]any{
			"id": el.ID, "role": el.Role, "name": el.Name, "enabled": el.Enabled,
			"depth":       el.Depth,
			"rect":        snp.Rect{X: rect.X + el.X, Y: rect.Y + el.Y, Width: el.W, Height: el.H},
			"center":      map[string]any{"x": rect.X + el.X + el.W/2, "y": rect.Y + el.Y + el.H/2},
			"bounds_norm": map[string]any{"x0": x0, "y0": y0, "x1": x1, "y1": y1},
		}
		if el.Parent != "" {
			m["parent_id"] = el.Parent
		}
		out = append(out, m)
	}
	return out
}

func buildElementTree(els []snpElement, rect snp.Rect, roleFilter, nameFilter string, maxDepth, depth int) []any {
	out := []any{}
	for _, el := range els {
		if el.Depth != depth {
			continue
		}
		if maxDepth >= 0 && el.Depth > maxDepth {
			continue
		}
		if roleFilter != "" && !equalFold(el.Role, roleFilter) {
			continue
		}
		if nameFilter != "" && !containsFold(el.Name, nameFilter) {
			continue
		}
		x0 := el.X * 1000 / maxInt(rect.Width, 1)
		y0 := el.Y * 1000 / maxInt(rect.Height, 1)
		x1 := (el.X + el.W) * 1000 / maxInt(rect.Width, 1)
		y1 := (el.Y + el.H) * 1000 / maxInt(rect.Height, 1)
		m := map[string]any{
			"id": el.ID, "role": el.Role, "name": el.Name, "enabled": el.Enabled,
			"depth":       el.Depth,
			"rect":        snp.Rect{X: rect.X + el.X, Y: rect.Y + el.Y, Width: el.W, Height: el.H},
			"center":      map[string]any{"x": rect.X + el.X + el.W/2, "y": rect.Y + el.Y + el.H/2},
			"bounds_norm": map[string]any{"x0": x0, "y0": y0, "x1": x1, "y1": y1},
		}
		if el.Parent != "" {
			m["parent_id"] = el.Parent
		}
		kids := buildElementTree(els, rect, roleFilter, nameFilter, maxDepth, depth+1)
		if len(kids) > 0 {
			m["children"] = kids
		}
		out = append(out, m)
	}
	return out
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
	w := h.windows[id]
	if w == nil || w.State == "closed" {
		return nil, snp.NewError("OPS716", "window not found")
	}
	action := sStr(args, "action")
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
	default:
		return nil, snp.NewError("OPS718", "unsupported window action")
	}
	return map[string]any{"window_id": id, "state": w.State, "rect": w.Rect, "window_title": w.Title, "app": w.App}, nil
}

func (h *headlessDesktop) SecureDesktop() bool { return false }

func (h *headlessDesktop) Input(ctx context.Context, args map[string]any, screen bool, overlayReq, overlayOK bool) (map[string]any, *snp.EngineError) {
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
		globalOverlay.show("AI", nil)
		defer globalOverlay.hide()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pruneLocked(time.Now())
	capID := sStr(args, "capture_id")
	rec, ok := h.captures[capID]
	if !ok {
		return nil, snp.NewError("OPS703", "unknown or expired capture_id")
	}
	if screen {
		target := sStr(args, "screen")
		if target == "" {
			target = "screen"
		}
		if rec.Target != "screen:"+target {
			return nil, snp.NewError("OPS703", "capture_id belongs to another screen target")
		}
	} else {
		winID := sStr(args, "window_id")
		if winID == "" {
			return nil, snp.NewError("TRN101", "window_id is required for std.input.send")
		}
		if rec.Target != "window:"+winID {
			return nil, snp.NewError("OPS703", "capture_id belongs to another window")
		}
	}
	// Element resolution (window scoped).
	elemID := sStr(args, "element_id")
	if elemID != "" && !screen {
		var found *snpElement
		var matches []*snpElement
		if w := h.windows[sStr(args, "window_id")]; w != nil {
			for i := range w.Elements {
				if w.Elements[i].ID == elemID {
					matches = append(matches, &w.Elements[i])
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
		cx := found.X + found.W/2
		cy := found.Y + found.H/2
		for i := range actions {
			if !actions[i].HasXY {
				actions[i].X, actions[i].Y, actions[i].HasXY = float64(cx), float64(cy), true
			}
		}
	} else if elemID != "" && screen {
		// element_id not valid for send_screen
		return nil, snp.NewError("TRN101", "element_id is not supported for std.input.send_screen")
	}
	// Coordinates in normalized mode are mapped inside resolveInputActions for window;
	// screen normalized is mapped with absolute origin.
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
			case <-time.After(time.Duration(a.Seconds * float64(time.Second))):
			}
		case "long_press":
			select {
			case <-ctx.Done():
				return nil, snp.NewError("JOB505", "cancelled")
			case <-time.After(time.Duration(a.LongPress) * time.Millisecond):
			}
		case "click", "move", "drag", "swipe":
			if p, ok := performed[i]["x"].(int); ok {
				h.pointerX, h.pointerY = p, performed[i]["y"].(int)
			}
		}
		h.inputLog = append(h.inputLog, performed[i])
	}
	return map[string]any{"actions_performed": len(actions)}, nil
}

func (h *headlessDesktop) ClipboardGet() (map[string]any, *snp.EngineError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	txt := h.clipboard
	if len(txt) > 256*1024 {
		return map[string]any{"text": txt[:256*1024], "truncated": true, "sensitive": false, "charset": "utf-8"}, nil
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
