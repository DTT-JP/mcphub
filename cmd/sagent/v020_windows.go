//go:build windows

package main

import (
	"context"
	"math"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"
)

const (
	maxClipboardBytes = 256 * 1024
	maxBatchActions   = 100
	maxBatchWaitMs    = 60000
)

var (
	v020User32           = syscall.NewLazyDLL("user32.dll")
	pV020EnumChild       = v020User32.NewProc("EnumChildWindows")
	pV020IsWindowVisible = v020User32.NewProc("IsWindowVisible")
	pV020IsWindowEnabled = v020User32.NewProc("IsWindowEnabled")
	pV020GetWindowTextW  = v020User32.NewProc("GetWindowTextW")
	pV020GetClassNameW   = v020User32.NewProc("GetClassNameW")
	pV020GetDlgCtrlID    = v020User32.NewProc("GetDlgCtrlID")

	actorOverlayMu    sync.Mutex
	activeActorLabel  string
	activeActorKind   string
	activeActorActive bool
	activeActorCount  int

	enumChildMu       sync.Mutex
	enumChildOnce     sync.Once
	enumChildCallback uintptr
	enumChildWindowID string
	enumChildBase     Rect
	enumChildOut      []UIElement
)

// UIElement represents a structured UI element inside a window or screen.
type UIElement struct {
	ID         string      `json:"id"`
	Role       string      `json:"role"`
	Name       string      `json:"name,omitempty"`
	Value      string      `json:"value,omitempty"`
	Enabled    bool        `json:"enabled"`
	Focused    bool        `json:"focused,omitempty"`
	Bounds     Rect        `json:"bounds"`
	BoundsNorm Rect        `json:"bounds_norm"`
	Center     Point       `json:"center"`
	Children   []UIElement `json:"children,omitempty"`
}

func (a *Agent) clipboardGet() (map[string]any, error) {
	if e := a.screenGate(); e != nil {
		return nil, e
	}
	if a.backend.SecureDesktop() {
		return nil, jobErr("secure_desktop", "UAC確認画面またはロック画面ではクリップボードを取得しません")
	}
	// SNP v0.2: concealed content (password managers etc.) returns {text:"", sensitive:true}.
	if clipboardHasSensitiveContent() {
		return map[string]any{"text": "", "truncated": false, "sensitive": true}, nil
	}
	text := clipboardGetText()
	truncated := false
	if len(text) > maxClipboardBytes {
		end := maxClipboardBytes
		for end > 0 && !utf8.RuneStart(text[end]) {
			end--
		}
		text = text[:end]
		truncated = true
	}
	return map[string]any{"text": text, "truncated": truncated, "sensitive": false}, nil
}

func clipboardFormatID(name string) uint32 {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0
	}
	r, _, _ := pRegisterClipboardFmt.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}

// clipboardHasSensitiveContent checks the standard Windows confidentiality
// markers ExcludeClipboardContentFromMonitorProcessing and
// CanIncludeInClipboardHistory=0 (password managers set these).
func clipboardHasSensitiveContent() bool {
	if id := clipboardFormatID("ExcludeClipboardContentFromMonitorProcessing"); id != 0 {
		if ok, _, _ := pIsClipboardFormatAvailable.Call(uintptr(id)); ok != 0 {
			return true
		}
	}
	id := clipboardFormatID("CanIncludeInClipboardHistory")
	if id == 0 {
		return false
	}
	if ok, _, _ := pIsClipboardFormatAvailable.Call(uintptr(id)); ok == 0 {
		return false
	}
	if !clipboardOpen() {
		return false
	}
	defer pCloseClipboard.Call()
	h, _, _ := pGetClipboardData.Call(uintptr(id))
	if h == 0 {
		return false
	}
	ptr, _, _ := pGlobalLock.Call(h)
	if ptr == 0 {
		return false
	}
	val := unsafeSlice[uint32](ptr, 1)[0]
	pGlobalUnlock.Call(h)
	return val == 0
}

func (a *Agent) clipboardSet(text string) error {
	if e := a.screenGate(); e != nil {
		return e
	}
	if a.backend.SecureDesktop() {
		return jobErr("secure_desktop", "UAC確認画面またはロック画面ではクリップボードを変更しません")
	}
	if len(text) > maxClipboardBytes {
		return jobErr("bad_args", "clipboard text が長すぎます (最大 256KB)")
	}
	return clipboardSetText(text)
}

func setActorOverlay(args map[string]any) {
	raw, ok := args["actor"].(map[string]any)
	if !ok {
		return
	}
	overlay, _ := raw["overlay"].(bool)
	label, _ := raw["label"].(string)
	kind, _ := raw["kind"].(string)
	actorOverlayMu.Lock()
	activeActorCount++
	activeActorActive = overlay || activeActorActive
	if label != "" {
		activeActorLabel = label
	}
	if kind != "" {
		activeActorKind = kind
	}
	actorOverlayMu.Unlock()
}

func clearActorOverlay() {
	actorOverlayMu.Lock()
	if activeActorCount > 0 {
		activeActorCount--
	}
	if activeActorCount == 0 {
		activeActorActive = false
		activeActorLabel = ""
		activeActorKind = ""
	}
	actorOverlayMu.Unlock()
}

func currentActorOverlay() (bool, string, string) {
	actorOverlayMu.Lock()
	defer actorOverlayMu.Unlock()
	return activeActorActive, activeActorLabel, activeActorKind
}

func normRect(r, base Rect) Rect {
	if base.Width <= 0 || base.Height <= 0 {
		return Rect{}
	}
	nx := (r.X - base.X) * 1000 / base.Width
	ny := (r.Y - base.Y) * 1000 / base.Height
	nw := r.Width * 1000 / base.Width
	nh := r.Height * 1000 / base.Height
	if nx < 0 {
		nx = 0
	} else if nx > 1000 {
		nx = 1000
	}
	if ny < 0 {
		ny = 0
	} else if ny > 1000 {
		ny = 1000
	}
	if nw < 0 {
		nw = 0
	} else if nw > 1000 {
		nw = 1000
	}
	if nh < 0 {
		nh = 0
	} else if nh > 1000 {
		nh = 1000
	}
	return Rect{X: nx, Y: ny, Width: nw, Height: nh}
}

func winClassToRole(cls string) string {
	c := strings.ToLower(cls)
	switch {
	case strings.Contains(c, "button"):
		return "button"
	case strings.Contains(c, "edit"), strings.Contains(c, "richedit"):
		return "textbox"
	case strings.Contains(c, "static"):
		return "text"
	case strings.Contains(c, "combobox"):
		return "combobox"
	case strings.Contains(c, "listbox"):
		return "listbox"
	case strings.Contains(c, "treeview"):
		return "tree"
	case strings.Contains(c, "listview"):
		return "list"
	case strings.Contains(c, "tabcontrol"):
		return "tab"
	default:
		return "control"
	}
}

func v020WindowText(hwnd uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := pV020GetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

func v020ClassName(hwnd uintptr) string {
	buf := make([]uint16, 128)
	n, _, _ := pV020GetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

// windowElements returns structured UI element geometry for a target window.
// It uses Win32 child window enumeration as a reliable zero-COM baseline so
// buttons, inputs, and controls return exact bounds, normalized bounds (0..1000),
// and center coordinates without requiring image recognition.
func (a *Agent) windowElements(windowID string) ([]UIElement, error) {
	if e := a.screenGate(); e != nil {
		return nil, e
	}
	if a.backend.SecureDesktop() {
		return nil, jobErr("secure_desktop", "UAC確認画面またはロック画面では取得しません")
	}
	if _, _, special, _ := parseScreenTarget(windowID); special {
		ws, err := a.windowsList()
		if err != nil {
			return nil, err
		}
		kind, idx, _, _ := parseScreenTarget(windowID)
		base, err := screenRectFor(kind, idx)
		if err != nil {
			return nil, err
		}
		out := make([]UIElement, 0, len(ws))
		for _, w := range ws {
			if w.Minimized {
				continue
			}
			cx := w.Rect.X + w.Rect.Width/2
			cy := w.Rect.Y + w.Rect.Height/2
			out = append(out, UIElement{
				ID:         w.WindowID,
				Role:       "window",
				Name:       w.Title,
				Enabled:    true,
				Focused:    w.Foreground,
				Bounds:     w.Rect,
				BoundsNorm: normRect(w.Rect, base),
				Center:     Point{X: cx, Y: cy},
			})
		}
		return out, nil
	}

	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return nil, jobErr("stale_capture", "ウィンドウが見つかりません")
	}
	base, ok := windowRect(hwnd)
	if !ok {
		return nil, jobErr("stale_capture", "ウィンドウ矩形を取得できません")
	}

	const maxChildren = 500
	enumChildOnce.Do(func() {
		enumChildCallback = syscall.NewCallback(func(child uintptr, _ uintptr) uintptr {
			if len(enumChildOut) >= maxChildren {
				return 0
			}
			vis, _, _ := pV020IsWindowVisible.Call(child)
			if vis == 0 {
				return 1
			}
			r, ok := windowRect(child)
			if !ok || r.Width <= 0 || r.Height <= 0 {
				return 1
			}
			en, _, _ := pV020IsWindowEnabled.Call(child)
			ctrlID, _, _ := pV020GetDlgCtrlID.Call(child)
			cls := v020ClassName(child)
			name := v020WindowText(child)
			enumChildOut = append(enumChildOut, UIElement{
				ID:         enumChildWindowID + ":ctrl:" + itoaInt(int(int32(ctrlID))),
				Role:       winClassToRole(cls),
				Name:       name,
				Enabled:    en != 0,
				Bounds:     r,
				BoundsNorm: normRect(r, enumChildBase),
				Center:     Point{X: r.X + r.Width/2, Y: r.Y + r.Height/2},
			})
			return 1
		})
	})
	enumChildMu.Lock()
	enumChildWindowID = windowID
	enumChildBase = base
	enumChildOut = make([]UIElement, 0, 64)
	pV020EnumChild.Call(hwnd, enumChildCallback, 0)
	children := enumChildOut
	enumChildOut = nil
	enumChildMu.Unlock()

	root := UIElement{
		ID:         windowID,
		Role:       "window",
		Name:       windowTitle(hwnd),
		Enabled:    true,
		Bounds:     base,
		BoundsNorm: Rect{X: 0, Y: 0, Width: 1000, Height: 1000},
		Center:     Point{X: base.X + base.Width/2, Y: base.Y + base.Height/2},
		Children:   children,
	}
	return []UIElement{root}, nil
}

func findUIElementByID(list []UIElement, targetID string) (UIElement, int) {
	var hit UIElement
	matches := 0
	var walk func(items []UIElement)
	walk = func(items []UIElement) {
		for _, el := range items {
			if el.ID == targetID {
				hit = el
				matches++
			}
			if len(el.Children) > 0 {
				walk(el.Children)
			}
		}
	}
	walk(list)
	return hit, matches
}

func itoaInt(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func hasBatchInput(args map[string]any) bool {
	if _, ok := args["actions"].([]any); ok {
		return true
	}
	if cm, _ := args["coord_mode"].(string); cm != "" {
		return true
	}
	if wid, _ := args["window_id"].(string); wid != "" {
		if _, _, special, _ := parseScreenTarget(wid); special {
			return true
		}
	}
	return false
}

func scalePointCoord(p Point, coordMode string, base Rect) Point {
	if strings.EqualFold(coordMode, "normalized") {
		px, py := p.X, p.Y
		if px < 0 {
			px = 0
		} else if px > 1000 {
			px = 1000
		}
		if py < 0 {
			py = 0
		} else if py > 1000 {
			py = 1000
		}
		x := base.X + int(math.Round(float64(px)*float64(base.Width)/1000.0))
		y := base.Y + int(math.Round(float64(py)*float64(base.Height)/1000.0))
		if base.Width > 0 && x >= base.X+base.Width {
			x = base.X + base.Width - 1
		}
		if base.Height > 0 && y >= base.Y+base.Height {
			y = base.Y + base.Height - 1
		}
		return Point{X: x, Y: y}
	}
	return Point{X: base.X + p.X, Y: base.Y + p.Y}
}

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

func resolveActionKeys(act map[string]any) ([]string, error) {
	if k, ok := act["key"].(string); ok && k != "" {
		return []string{k}, nil
	}
	if raw, ok := act["keys"].([]any); ok && len(raw) > 0 {
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			s, ok := v.(string)
			if !ok || s == "" {
				return nil, jobErr("bad_args", "keys の要素が不正です")
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, jobErr("bad_args", "key または keys が必要です")
}

// inputBatchOp executes v0.2.0 extended input jobs including desktop/multi-monitor
// targets, normalized coordinates (0..1000), relative mouse motion, separated
// press/release, touch emulation, system actions, wait steps, and AI actor overlay state.
func (a *Agent) inputBatchOp(ctx context.Context, args map[string]any) (retErr error) {
	if e := a.screenGate(); e != nil {
		return e
	}
	if a.backend.SecureDesktop() {
		return jobErr("secure_desktop", "UAC確認画面またはロック画面では操作しません")
	}
	windowID := strArg(args, "window_id")
	if windowID == "" {
		windowID = "screen"
	}
	coordMode := strings.ToLower(strArg(args, "coord_mode"))
	if coordMode == "" {
		coordMode = "pixel"
	}
	if coordMode != "pixel" && coordMode != "normalized" {
		return jobErr("bad_args", "coord_mode は pixel または normalized にしてください")
	}

	var base Rect
	isSpecialTarget := false
	if kind, idx, special, je := parseScreenTarget(windowID); special {
		isSpecialTarget = true
		if je != nil {
			return je
		}
		var err error
		base, err = screenRectFor(kind, idx)
		if err != nil {
			return err
		}
	} else {
		captureID := strArg(args, "capture_id")
		elementID := strArg(args, "element_id")
		if captureID != "" {
			r, je := a.captures.check(windowID, captureID)
			if je != nil {
				return je
			}
			cur, ok := a.backend.WindowRect(windowID)
			if !ok || cur != r {
				return jobErr("stale_capture", "撮影後にウィンドウが移動・リサイズされました")
			}
			base = r
		} else if elementID != "" {
			r, ok := a.backend.WindowRect(windowID)
			if !ok {
				return jobErr("stale_capture", "ウィンドウが見つかりません")
			}
			els, err := a.windowElements(windowID)
			if err != nil {
				return err
			}
			found, matches := findUIElementByID(els, elementID)
			if matches == 0 {
				return jobErr("not_found", "指定された element_id が見つかりません")
			}
			if matches > 1 {
				return jobErr("conflict", "指定された element_id が複数一致しました")
			}
			if !found.Enabled {
				return jobErr("conflict", "指定された要素は無効です")
			}
			base = r
			// 座標未指定の単発操作では要素の中心座標を自動補完する
			if _, hasX := args["x"]; !hasX {
				if _, hasAt := args["at"]; !hasAt {
					coordMode = "pixel"
					args["x"] = found.Center.X - base.X
					args["y"] = found.Center.Y - base.Y
				}
			}
		} else {
			return jobErr("bad_args", "通常ウィンドウの操作には capture_id または element_id が必要です")
		}
	}

	var actions []map[string]any
	if rawList, ok := args["actions"].([]any); ok {
		if len(rawList) == 0 || len(rawList) > maxBatchActions {
			return jobErr("bad_args", "actions は1〜100件にしてください")
		}
		actions = make([]map[string]any, 0, len(rawList))
		for _, item := range rawList {
			m, ok := item.(map[string]any)
			if !ok {
				return jobErr("bad_args", "actions の要素はオブジェクトにしてください")
			}
			actions = append(actions, m)
		}
	} else {
		actions = []map[string]any{args}
	}

	setActorOverlay(args)
	heldKeys := map[uint16]bool{}
	heldButtons := map[uint32]bool{}
	defer func() {
		clearActorOverlay()
		if len(heldKeys) > 0 || len(heldButtons) > 0 {
			var release []winINPUT
			for vk, down := range heldKeys {
				if down {
					release = append(release, keyInput(vk, keyUp))
				}
			}
			for up, down := range heldButtons {
				if down {
					release = append(release, mouseInput(up, 0, 0, 0))
				}
			}
			if len(release) > 0 {
				_ = sendInputs(release)
			}
		}
	}()

	vd := currentVirtualDesk()
	abs := func(buttonFlags uint32, x, y int) winINPUT {
		nx, ny := normalizeVirtualDesk(x, y, vd)
		return absMouseInput(buttonFlags, nx, ny, 0)
	}

	checkBounds := func(sp Point) error {
		if !isSpecialTarget {
			if !inRect(base, Point{X: sp.X - base.X, Y: sp.Y - base.Y}) {
				return jobErr("out_of_bounds", "座標がウィンドウ外です")
			}
			if a.backend.Obscured(windowID, sp) {
				return jobErr("obscured", "対象ウィンドウが他のウィンドウに隠れています")
			}
		}
		return nil
	}
	sleepCtx := func(d time.Duration) error {
		if d <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return jobErr("cancelled", "中止しました")
		case <-time.After(d):
			return nil
		}
	}

	totalWait := 0
	for _, act := range actions {
		if ctx.Err() != nil {
			return jobErr("cancelled", "中止しました")
		}
		if a.backend.SecureDesktop() {
			return jobErr("secure_desktop", "UAC確認画面またはロック画面では操作しません")
		}
		kind := strings.ToLower(strArg(act, "type"))
		if kind == "" {
			kind = strings.ToLower(strArg(act, "action"))
		}
		btn := strings.ToLower(strArg(act, "button"))
		if btn == "" {
			btn = "left"
		}
		downFlag, upFlag := mouseButtons(btn)

		switch kind {
		case "wait":
			ms := int(numArg(act, "ms", numArg(act, "duration_ms", 0)))
			if ms < 0 || ms > maxBatchWaitMs {
				return jobErr("bad_args", "wait の ms が不正です")
			}
			totalWait += ms
			if totalWait > maxBatchWaitMs {
				return jobErr("bad_args", "合計待機時間が60秒を超えています")
			}
			if ms > 0 {
				select {
				case <-ctx.Done():
					return jobErr("cancelled", "中止しました")
				case <-time.After(time.Duration(ms) * time.Millisecond):
				}
			}

		case "mouse_move", "move":
			p, ok := parsePointArg(act, "x", "y", "at")
			if !ok {
				return jobErr("bad_args", "mouse_move には座標が必要です")
			}
			sp := scalePointCoord(p, coordMode, base)
			if err := checkBounds(sp); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			if err := sendInputs([]winINPUT{abs(mouseMove, sp.X, sp.Y)}); err != nil {
				return err
			}

		case "mouse_move_rel":
			dxi := int(numArg(act, "dx", 0))
			dyi := int(numArg(act, "dy", 0))
			if dxi < -10000 || dxi > 10000 || dyi < -10000 || dyi > 10000 {
				return jobErr("bad_args", "mouse_move_rel の dx/dy が範囲外です (-10000..10000)")
			}
			dx, dy := int32(dxi), int32(dyi)
			if err := sendInputs([]winINPUT{mouseInput(mouseMove, dx, dy, 0)}); err != nil {
				return err
			}

		case "click", "tap":
			p, ok := parsePointArg(act, "x", "y", "at")
			if !ok {
				return jobErr("bad_args", kind+" には座標が必要です")
			}
			sp := scalePointCoord(p, coordMode, base)
			if err := checkBounds(sp); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			heldButtons[upFlag] = true
			if err := sendInputs([]winINPUT{abs(downFlag, sp.X, sp.Y)}); err != nil {
				return err
			}
			time.Sleep(14 * time.Millisecond)
			if err := sendInputs([]winINPUT{abs(upFlag, sp.X, sp.Y)}); err != nil {
				return err
			}
			delete(heldButtons, upFlag)

		case "double_click", "double_tap":
			p, ok := parsePointArg(act, "x", "y", "at")
			if !ok {
				return jobErr("bad_args", kind+" には座標が必要です")
			}
			sp := scalePointCoord(p, coordMode, base)
			if err := checkBounds(sp); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			for i := 0; i < 2; i++ {
				heldButtons[upFlag] = true
				if err := sendInputs([]winINPUT{abs(downFlag, sp.X, sp.Y)}); err != nil {
					return err
				}
				time.Sleep(14 * time.Millisecond)
				if err := sendInputs([]winINPUT{abs(upFlag, sp.X, sp.Y)}); err != nil {
					return err
				}
				delete(heldButtons, upFlag)
				if i == 0 {
					if err := sleepCtx(55 * time.Millisecond); err != nil {
						return err
					}
				}
			}

		case "right_click":
			p, ok := parsePointArg(act, "x", "y", "at")
			if !ok {
				return jobErr("bad_args", "right_click には座標が必要です")
			}
			sp := scalePointCoord(p, coordMode, base)
			if err := checkBounds(sp); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			heldButtons[mouseRightUp] = true
			if err := sendInputs([]winINPUT{abs(mouseRightDown, sp.X, sp.Y)}); err != nil {
				return err
			}
			time.Sleep(14 * time.Millisecond)
			if err := sendInputs([]winINPUT{abs(mouseRightUp, sp.X, sp.Y)}); err != nil {
				return err
			}
			delete(heldButtons, mouseRightUp)

		case "long_press":
			p, ok := parsePointArg(act, "x", "y", "at")
			if !ok {
				return jobErr("bad_args", "long_press には座標が必要です")
			}
			ms := int(numArg(act, "duration_ms", 600))
			if ms < 50 || ms > maxBatchWaitMs {
				return jobErr("bad_args", "long_press の duration_ms が不正です")
			}
			totalWait += ms
			if totalWait > maxBatchWaitMs {
				return jobErr("bad_args", "合計待機時間が60秒を超えています")
			}
			sp := scalePointCoord(p, coordMode, base)
			if err := checkBounds(sp); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			heldButtons[upFlag] = true
			if err := sendInputs([]winINPUT{abs(downFlag, sp.X, sp.Y)}); err != nil {
				return err
			}
			if err := sleepCtx(time.Duration(ms) * time.Millisecond); err != nil {
				return err
			}
			if err := sendInputs([]winINPUT{abs(upFlag, sp.X, sp.Y)}); err != nil {
				return err
			}
			delete(heldButtons, upFlag)

		case "mouse_down":
			if p, ok := parsePointArg(act, "x", "y", "at"); ok {
				sp := scalePointCoord(p, coordMode, base)
				if err := checkBounds(sp); err != nil {
					return err
				}
				heldButtons[upFlag] = true
				pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
				if err := sendInputs([]winINPUT{abs(downFlag, sp.X, sp.Y)}); err != nil {
					return err
				}
			} else {
				heldButtons[upFlag] = true
				if err := sendInputs([]winINPUT{mouseInput(downFlag, 0, 0, 0)}); err != nil {
					return err
				}
			}

		case "mouse_up":
			if p, ok := parsePointArg(act, "x", "y", "at"); ok {
				sp := scalePointCoord(p, coordMode, base)
				if err := checkBounds(sp); err != nil {
					return err
				}
				pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
				if err := sendInputs([]winINPUT{abs(upFlag, sp.X, sp.Y)}); err != nil {
					return err
				}
			} else {
				if err := sendInputs([]winINPUT{mouseInput(upFlag, 0, 0, 0)}); err != nil {
					return err
				}
			}
			delete(heldButtons, upFlag)

		case "swipe", "drag":
			p1, ok1 := parsePointArg(act, "x1", "y1", "at")
			p2, ok2 := parsePointArg(act, "x2", "y2", "to")
			if !ok1 || !ok2 {
				return jobErr("bad_args", kind+" には始点と終点が必要です")
			}
			ms := int(numArg(act, "duration_ms", 200))
			if ms < 0 || ms > maxBatchWaitMs {
				return jobErr("bad_args", kind+" の duration_ms が不正です")
			}
			totalWait += ms
			if totalWait > maxBatchWaitMs {
				return jobErr("bad_args", "合計待機時間が60秒を超えています")
			}
			s1 := scalePointCoord(p1, coordMode, base)
			s2 := scalePointCoord(p2, coordMode, base)
			if err := checkBounds(s1); err != nil {
				return err
			}
			if err := checkBounds(s2); err != nil {
				return err
			}
			pSetCursorPos.Call(uintptr(s1.X), uintptr(s1.Y))
			heldButtons[upFlag] = true
			if err := sendInputs([]winINPUT{abs(downFlag, s1.X, s1.Y)}); err != nil {
				return err
			}
			const steps = 16
			stepDelay := time.Duration(ms/steps) * time.Millisecond
			if stepDelay < 4*time.Millisecond {
				stepDelay = 4 * time.Millisecond
			}
			for i := 1; i <= steps; i++ {
				t := float64(i) / steps
				px := int(math.Round(float64(s1.X) + float64(s2.X-s1.X)*t))
				py := int(math.Round(float64(s1.Y) + float64(s2.Y-s1.Y)*t))
				pSetCursorPos.Call(uintptr(px), uintptr(py))
				if err := sendInputs([]winINPUT{abs(mouseMove, px, py)}); err != nil {
					return err
				}
				if err := sleepCtx(stepDelay); err != nil {
					return err
				}
			}
			if err := sendInputs([]winINPUT{abs(upFlag, s2.X, s2.Y)}); err != nil {
				return err
			}
			delete(heldButtons, upFlag)

		case "scroll":
			if p, ok := parsePointArg(act, "x", "y", "at"); ok {
				sp := scalePointCoord(p, coordMode, base)
				if err := checkBounds(sp); err != nil {
					return err
				}
				pSetCursorPos.Call(uintptr(sp.X), uintptr(sp.Y))
			}
			dx := int(numArg(act, "delta_x", numArg(act, "dx", 0)))
			dy := int(numArg(act, "delta_y", numArg(act, "dy", 0)))
			if dx == 0 && dy == 0 {
				return jobErr("bad_args", "scroll には dx/dy が必要です")
			}
			if dx < -100 || dx > 100 || dy < -100 || dy > 100 {
				return jobErr("bad_args", "scroll 量が範囲外です (-100..100)")
			}
			var list []winINPUT
			if dy != 0 {
				list = append(list, mouseInput(mouseWheel, 0, 0, uint32(int32(dy*120))))
			}
			if dx != 0 {
				list = append(list, mouseInput(mouseHWheel, 0, 0, uint32(int32(dx*120))))
			}
			if err := sendInputs(list); err != nil {
				return err
			}

		case "pinch":
			// Desktop emulation: Ctrl + mouse wheel zoom.
			scale := numArg(act, "scale", 1.0)
			ticks := int32(120)
			if scale < 1.0 {
				ticks = -120
			}
			if err := sendInputs([]winINPUT{
				keyInput(vkControl, 0),
				mouseInput(mouseWheel, 0, 0, uint32(ticks)),
				keyInput(vkControl, keyUp),
			}); err != nil {
				return err
			}

		case "key_down":
			keys, err := resolveActionKeys(act)
			if err != nil {
				return err
			}
			vks, err := parseKeys(keys)
			if err != nil {
				return err
			}
			var list []winINPUT
			for _, vk := range vks {
				list = append(list, keyInput(vk, 0))
				heldKeys[vk] = true
			}
			if err := sendInputs(list); err != nil {
				return err
			}

		case "key_up":
			keys, err := resolveActionKeys(act)
			if err != nil {
				return err
			}
			vks, err := parseKeys(keys)
			if err != nil {
				return err
			}
			var list []winINPUT
			for i := len(vks) - 1; i >= 0; i-- {
				list = append(list, keyInput(vks[i], keyUp))
			}
			if err := sendInputs(list); err != nil {
				return err
			}
			for _, vk := range vks {
				delete(heldKeys, vk)
			}

		case "key_press", "keys":
			keys, err := resolveActionKeys(act)
			if err != nil {
				return err
			}
			vks, err := parseKeys(keys)
			if err != nil {
				return err
			}
			var list []winINPUT
			for _, vk := range vks {
				list = append(list, keyInput(vk, 0))
			}
			for i := len(vks) - 1; i >= 0; i-- {
				list = append(list, keyInput(vks[i], keyUp))
			}
			if err := sendInputs(list); err != nil {
				return err
			}

		case "type_keys":
			text := strArg(act, "text")
			if text == "" {
				text = strArg(act, "keys")
			}
			if err := validateTypeKeysText(text); err != nil {
				return err
			}
			var dm *int
			if v, ok := act["delay_ms"].(float64); ok {
				n := int(v)
				dm = &n
			}
			if err := inputTypeKeys(InputOp{Text: text, DelayMs: dm}); err != nil {
				return err
			}

		case "type_text", "text":
			text := strArg(act, "text")
			if text == "" || len(text) > 4096 {
				return jobErr("bad_args", "text が空か長すぎます")
			}
			units, err := syscall.UTF16FromString(text)
			if err != nil {
				return jobErr("bad_args", "text を UTF-16 に変換できません")
			}
			var list []winINPUT
			for _, u := range units {
				if u == 0 {
					continue
				}
				list = append(list, keyUnicodeInput(u, 0), keyUnicodeInput(u, keyUp))
			}
			if err := sendInputs(list); err != nil {
				return err
			}

		case "paste":
			text := strArg(act, "text")
			if err := validatePasteText(text); err != nil {
				return err
			}
			restore := true
			if r, ok := act["restore_clipboard"].(bool); ok {
				restore = r
			}
			if err := inputPaste(InputOp{Text: text, RestoreClipboard: &restore}); err != nil {
				return err
			}

		case "system_action":
			name := strings.ToLower(strArg(act, "action"))
			if name == "" {
				name = strings.ToLower(strArg(act, "name"))
			}
			switch name {
			case "volume_up":
				if err := sendInputs([]winINPUT{keyInput(0xAF, 0), keyInput(0xAF, keyUp)}); err != nil {
					return err
				}
			case "volume_down":
				if err := sendInputs([]winINPUT{keyInput(0xAE, 0), keyInput(0xAE, keyUp)}); err != nil {
					return err
				}
			case "volume_mute":
				if err := sendInputs([]winINPUT{keyInput(0xAD, 0), keyInput(0xAD, keyUp)}); err != nil {
					return err
				}
			case "home":
				// Win+D toggles desktop on Windows.
				if err := sendInputs([]winINPUT{keyInput(0x5B, 0), keyInput('D', 0), keyInput('D', keyUp), keyInput(0x5B, keyUp)}); err != nil {
					return err
				}
			case "recents", "overview":
				// Win+Tab opens Task View on Windows.
				if err := sendInputs([]winINPUT{keyInput(0x5B, 0), keyInput(0x09, 0), keyInput(0x09, keyUp), keyInput(0x5B, keyUp)}); err != nil {
					return err
				}
			case "back":
				// Alt+Left
				if err := sendInputs([]winINPUT{keyInput(0x12, 0), keyInput(0x25, 0), keyInput(0x25, keyUp), keyInput(0x12, keyUp)}); err != nil {
					return err
				}
			default:
				return jobErr("unsupported", "Windows では未対応の system_action です: "+name)
			}

		default:
			return jobErr("bad_args", "知らない action です: "+kind)
		}
	}
	return nil
}
