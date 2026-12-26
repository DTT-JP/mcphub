//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type winBackend struct{}

// captureHook は Windows.Graphics.Capture (WGC) を使う拡張ポイント。
// 既定は nil で、PrintWindow / BitBlt を使う。将来 WGC 実装をここに差し込む。
var captureHook func(hwnd uintptr, rect Rect) (img []byte, mime string, ok bool)

// newBackend は Windows 用のバックエンドを作る。起動時に Per-Monitor DPI Aware v2 にする。
func newBackend(_ *log.Logger) Backend {
	setDPIAwareness()
	return winBackend{}
}

func setDPIAwareness() {
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = (HANDLE)-4
	if pSetProcessDpiAwarenessContext.Find() == nil {
		if r, _, _ := pSetProcessDpiAwarenessContext.Call(^uintptr(3)); r != 0 {
			return
		}
	}
	if pSetProcessDPIAware.Find() == nil {
		pSetProcessDPIAware.Call()
	}
}

// ---- ウィンドウ情報 ----

func hwndFromID(id string) (uintptr, bool) {
	v, err := strconv.ParseUint(id, 10, 64)
	if err != nil || v == 0 {
		return 0, false
	}
	h := uintptr(v)
	if ok, _, _ := pIsWindow.Call(h); ok == 0 {
		return 0, false
	}
	return h, true
}

// windowRect は見た目の矩形を返す(DWM の拡張フレーム境界を優先。取れなければ GetWindowRect)。
func windowRect(hwnd uintptr) (Rect, bool) {
	var r wRECT
	if hr, _, _ := pDwmGetWindowAttribute.Call(hwnd, 9 /*DWMWA_EXTENDED_FRAME_BOUNDS*/, uintptr(unsafe.Pointer(&r)), unsafe.Sizeof(r)); hr == 0 {
		if r.Right > r.Left && r.Bottom > r.Top {
			return Rect{X: int(r.Left), Y: int(r.Top), Width: int(r.Right - r.Left), Height: int(r.Bottom - r.Top)}, true
		}
	}
	if ok, _, _ := pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r))); ok == 0 {
		return Rect{}, false
	}
	if r.Right <= r.Left || r.Bottom <= r.Top {
		return Rect{X: int(r.Left), Y: int(r.Top), Width: 0, Height: 0}, true
	}
	return Rect{X: int(r.Left), Y: int(r.Top), Width: int(r.Right - r.Left), Height: int(r.Bottom - r.Top)}, true
}

func isIconic(hwnd uintptr) bool {
	r, _, _ := pIsIconic.Call(hwnd)
	return r != 0
}

func windowTitle(hwnd uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+2)
	pGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return windows.UTF16ToString(buf)
}

func processInfo(pid uint32) (name string, elevated bool) {
	name = fmt.Sprintf("pid:%d", pid)
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return name, false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err == nil {
		full := windows.UTF16ToString(buf[:size])
		if i := strings.LastIndexAny(full, `\/`); i >= 0 {
			name = full[i+1:]
		} else {
			name = full
		}
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err == nil {
		elevated = tok.IsElevated()
		tok.Close()
	}
	return name, elevated
}

func dpiForWindow(hwnd uintptr) int {
	if pGetDpiForWindow.Find() == nil {
		if r, _, _ := pGetDpiForWindow.Call(hwnd); r != 0 {
			return int(r)
		}
	}
	return 96
}

type winMonitorEnum struct {
	monitors []uintptr
}

func (winBackend) Windows() ([]Window, error) {
	fg, _, _ := pGetForegroundWindow.Call()
	var out []Window
	cb := syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
		if v, _, _ := pIsWindowVisible.Call(hwnd); v == 0 {
			return 1
		}
		rect, ok := windowRect(hwnd)
		if !ok {
			return 1
		}
		if !isIconic(hwnd) && (rect.Width <= 0 || rect.Height <= 0) {
			return 1
		}
		var pid uint32
		pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		proc, elevated := processInfo(pid)
		out = append(out, Window{
			WindowID: strconv.FormatUint(uint64(hwnd), 10), Title: windowTitle(hwnd), Process: proc, Rect: rect,
			Foreground: hwnd == fg, Minimized: isIconic(hwnd), Elevated: elevated,
			Monitor: monitorIndex(hwnd), DPI: dpiForWindow(hwnd),
		})
		return 1
	})
	pEnumWindows.Call(cb, 0)
	if len(out) > 500 {
		out = out[:500]
	}
	return out, nil
}

var (
	monitorEnumMu   sync.Mutex
	monitorEnumList []uintptr
	monitorEnumCB   = syscall.NewCallback(func(hmon uintptr, _ uintptr, _ uintptr, _ uintptr) uintptr {
		monitorEnumList = append(monitorEnumList, hmon)
		return 1
	})
)

// listMonitors は EnumDisplayMonitors の順にモニタの HMONITOR を返す(0 から)。
// コールバックを作り直すと数に上限があるため、パッケージで1つだけ使う。
func listMonitors() []uintptr {
	monitorEnumMu.Lock()
	defer monitorEnumMu.Unlock()
	monitorEnumList = monitorEnumList[:0]
	pEnumDisplayMonitors.Call(0, 0, monitorEnumCB, 0)
	out := make([]uintptr, len(monitorEnumList))
	copy(out, monitorEnumList)
	monitorEnumList = nil
	return out
}

// monitorIndex は MonitorFromWindow が返すモニタの番号(0から)。取れなければ 0。
func monitorIndex(hwnd uintptr) int {
	mon, _, _ := pMonitorFromWindow.Call(hwnd, 2 /*MONITOR_DEFAULTTONEAREST*/)
	if mon == 0 {
		return 0
	}
	for i, m := range listMonitors() {
		if m == mon {
			return i
		}
	}
	return 0
}

func (winBackend) WindowRect(windowID string) (Rect, bool) {
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return Rect{}, false
	}
	return windowRect(hwnd)
}

// ---- 撮影 ----

func (winBackend) Capture(windowID string, maxBytes int64) ([]byte, string, Rect, error) {
	if kind, index, special, je := parseScreenTarget(windowID); special {
		if je != nil {
			return nil, "", Rect{}, je
		}
		return captureScreen(kind, index, maxBytes)
	}
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return nil, "", Rect{}, jobErr("not_found", "ウィンドウがありません")
	}
	// 最小化中は復元してから撮る
	if isIconic(hwnd) {
		pShowWindow.Call(hwnd, 9 /*SW_RESTORE*/)
		time.Sleep(150 * time.Millisecond)
	}
	rect, ok := windowRect(hwnd)
	if !ok || rect.Width <= 0 || rect.Height <= 0 {
		return nil, "", Rect{}, jobErr("not_found", "ウィンドウを撮れません")
	}
	if rect.Width > 16384 || rect.Height > 16384 {
		return nil, "", Rect{}, jobErr("too_large", "ウィンドウが大きすぎます")
	}
	if captureHook != nil { // WGC 拡張ポイント
		if img, mime, ok := captureHook(hwnd, rect); ok {
			return img, mime, rect, nil
		}
	}
	rgba, err := grabWindowBGRA(hwnd, rect)
	if err != nil {
		return nil, "", Rect{}, err
	}
	img, mime, err := encodeCaptureRGBA(rgba, rect, maxBytes)
	if err != nil {
		return nil, "", Rect{}, err
	}
	return img, mime, rect, nil
}

// captureScreen は画面全体を撮る。kind は "screen"(主モニタ) / "all"(全モニタ) / "monitor"(番号指定)。
func captureScreen(kind string, index int, maxBytes int64) ([]byte, string, Rect, error) {
	rect, err := screenRectFor(kind, index)
	if err != nil {
		return nil, "", Rect{}, err
	}
	if rect.Width <= 0 || rect.Height <= 0 {
		return nil, "", Rect{}, jobErr("not_found", "撮影できる画面がありません")
	}
	if rect.Width > 16384 || rect.Height > 16384 || int64(rect.Width)*int64(rect.Height) > 64*1024*1024 {
		return nil, "", Rect{}, jobErr("too_large", "画面が大きすぎます")
	}
	rgba, err := grabScreenBGRA(rect)
	if err != nil {
		return nil, "", Rect{}, err
	}
	img, mime, err := encodeCaptureRGBA(rgba, rect, maxBytes)
	if err != nil {
		return nil, "", Rect{}, err
	}
	return img, mime, rect, nil
}

// screenRectFor は撮る画面の矩形を仮想デスクトップ座標で返す(左・上のモニタは負の座標)。
func screenRectFor(kind string, index int) (Rect, error) {
	switch kind {
	case "screen":
		w := getSystemMetrics(0 /*SM_CXSCREEN*/)
		h := getSystemMetrics(1 /*SM_CYSCREEN*/)
		if w <= 0 || h <= 0 {
			return Rect{}, jobErr("io_error", "画面の大きさを取得できません")
		}
		return Rect{X: 0, Y: 0, Width: w, Height: h}, nil
	case "all":
		x := getSystemMetrics(76 /*SM_XVIRTUALSCREEN*/)
		y := getSystemMetrics(77 /*SM_YVIRTUALSCREEN*/)
		w := getSystemMetrics(78 /*SM_CXVIRTUALSCREEN*/)
		h := getSystemMetrics(79 /*SM_CYVIRTUALSCREEN*/)
		if w <= 0 || h <= 0 {
			return Rect{}, jobErr("io_error", "画面の大きさを取得できません")
		}
		return Rect{X: x, Y: y, Width: w, Height: h}, nil
	case "monitor":
		monitors := listMonitors()
		if index < 0 || index >= len(monitors) {
			return Rect{}, jobErr("not_found", fmt.Sprintf("その番号のモニタがありません (モニタは %d 台)", len(monitors)))
		}
		var mi winMonitorInfo
		mi.Size = uint32(unsafe.Sizeof(mi))
		if ok, _, _ := pGetMonitorInfoW.Call(monitors[index], uintptr(unsafe.Pointer(&mi))); ok == 0 {
			return Rect{}, jobErr("not_found", "モニタの情報を取得できません")
		}
		r := mi.Monitor
		if r.Right <= r.Left || r.Bottom <= r.Top {
			return Rect{}, jobErr("not_found", "モニタの範囲を取得できません")
		}
		return Rect{X: int(r.Left), Y: int(r.Top), Width: int(r.Right - r.Left), Height: int(r.Bottom - r.Top)}, nil
	}
	return Rect{}, jobErr("bad_args", "知らない撮影対象です")
}

func getSystemMetrics(index int) int {
	r, _, _ := pGetSystemMetrics.Call(uintptr(index))
	return int(int32(r))
}

// encodeCaptureRGBA は RGBA の画素を PNG (上限を超えたら JPEG) にする。
func encodeCaptureRGBA(rgba []byte, rect Rect, maxBytes int64) ([]byte, string, error) {
	img := &image.NRGBA{Pix: rgba, Stride: rect.Width * 4, Rect: image.Rect(0, 0, rect.Width, rect.Height)}
	var buf bytes.Buffer
	if encErr := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img); encErr == nil && int64(buf.Len()) <= maxBytes {
		return buf.Bytes(), "image/png", nil
	}
	buf.Reset()
	if encErr := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); encErr != nil {
		return nil, "", jobErr("io_error", "画像を変換できません")
	}
	return buf.Bytes(), "image/jpeg", nil
}

// captureSurface は画面と互換のメモリ DC に 32bit ビットマップを用意する。
type captureSurface struct {
	screenDC uintptr
	memDC    uintptr
	hbmp     uintptr
	oldBmp   uintptr
}

func newCaptureSurface(rect Rect) (*captureSurface, error) {
	screenDC, _, _ := pGetDC.Call(0)
	if screenDC == 0 {
		return nil, jobErr("io_error", "画面を取得できません")
	}
	memDC, _, _ := pCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		pReleaseDC.Call(0, screenDC)
		return nil, jobErr("io_error", "描画領域を作れません")
	}
	hbmp, _, _ := pCreateCompatibleBitmap.Call(screenDC, uintptr(rect.Width), uintptr(rect.Height))
	if hbmp == 0 {
		pDeleteDC.Call(memDC)
		pReleaseDC.Call(0, screenDC)
		return nil, jobErr("io_error", "ビットマップを作れません")
	}
	old, _, _ := pSelectObject.Call(memDC, hbmp)
	return &captureSurface{screenDC: screenDC, memDC: memDC, hbmp: hbmp, oldBmp: old}, nil
}

func (s *captureSurface) close() {
	pSelectObject.Call(s.memDC, s.oldBmp)
	pDeleteObject.Call(s.hbmp)
	pDeleteDC.Call(s.memDC)
	pReleaseDC.Call(0, s.screenDC)
}

// pixels は描いた内容をトップダウンの 32bit RGBA で取り出す。
func (s *captureSurface) pixels(w, h int) ([]byte, error) {
	bmi := make([]byte, 40+16)
	binary.LittleEndian.PutUint32(bmi[0:], 40)                   // biSize
	binary.LittleEndian.PutUint32(bmi[4:], uint32(w))            // biWidth
	binary.LittleEndian.PutUint32(bmi[8:], uint32(^uint32(h-1))) // biHeight = -h (top-down)
	binary.LittleEndian.PutUint16(bmi[12:], 1)                   // biPlanes
	binary.LittleEndian.PutUint16(bmi[14:], 32)                  // biBitCount
	// biCompression=BI_RGB(0)
	buf := make([]byte, w*h*4)
	lines, _, _ := pGetDIBits.Call(s.memDC, s.hbmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bmi[0])), 0)
	if lines == 0 {
		return nil, jobErr("io_error", "画素を取得できません")
	}
	// BGRA → RGBA (alpha は 255)
	for i := 0; i < len(buf); i += 4 {
		buf[i], buf[i+2] = buf[i+2], buf[i]
		buf[i+3] = 0xff
	}
	return buf, nil
}

// grabWindowBGRA は PrintWindow(できなければ画面からの BitBlt)で 32bit BGRA の画素を取る。
func grabWindowBGRA(hwnd uintptr, rect Rect) ([]byte, error) {
	w, h := rect.Width, rect.Height
	s, err := newCaptureSurface(rect)
	if err != nil {
		return nil, err
	}
	defer s.close()

	// 1) PrintWindow でウィンドウ自身に描かせる(重なりの影響を受けない)
	ok, _, _ := pPrintWindow.Call(hwnd, s.memDC, 2 /*PW_RENDERFULLCONTENT*/)
	if ok == 0 {
		// 2) 失敗したら画面の該当位置から複写する
		pBitBlt.Call(s.memDC, 0, 0, uintptr(w), uintptr(h), s.screenDC, uintptr(rect.X), uintptr(rect.Y), 0x00CC0020 /*SRCCOPY*/)
	}
	return s.pixels(w, h)
}

// grabScreenBGRA は画面全体の指定矩形を BitBlt で複写して 32bit BGRA の画素を取る。
func grabScreenBGRA(rect Rect) ([]byte, error) {
	w, h := rect.Width, rect.Height
	s, err := newCaptureSurface(rect)
	if err != nil {
		return nil, err
	}
	defer s.close()
	r, _, _ := pBitBlt.Call(s.memDC, 0, 0, uintptr(w), uintptr(h), s.screenDC, uintptr(rect.X), uintptr(rect.Y), 0x00CC0020 /*SRCCOPY*/)
	if r == 0 {
		return nil, jobErr("io_error", "画面を複写できません")
	}
	return s.pixels(w, h)
}

// ---- 入力 ----
// (INPUT / MOUSEINPUT / KEYBDINPUT の構造体と各入力の組み立ては input_types.go)

func sendInputs(list []winINPUT) error {
	if len(list) == 0 {
		return nil
	}
	r, _, err := pSendInput.Call(uintptr(len(list)), uintptr(unsafe.Pointer(&list[0])), unsafe.Sizeof(list[0]))
	if int(r) != len(list) {
		return jobErr("io_error", "入力がブロックされました(セキュリティデスクトップの可能性): "+err.Error())
	}
	return nil
}

func (winBackend) Input(op InputOp, rect Rect) error {
	toScreen := func(p Point) (int32, int32) { return int32(rect.X + p.X), int32(rect.Y + p.Y) }
	switch op.Action {
	case "move":
		x, y := toScreen(*op.At)
		pSetCursorPos.Call(uintptr(x), uintptr(y))
		return sendInputs([]winINPUT{mouseInput(mouseMove, x, y, 0)})
	case "click", "double_click":
		x, y := toScreen(*op.At)
		var down, up uint32
		switch op.Button {
		case "right":
			down, up = mouseRightDown, mouseRightUp
		case "middle":
			down, up = mouseMiddleDown, mouseMiddleUp
		default:
			down, up = mouseLeftDown, mouseLeftUp
		}
		pSetCursorPos.Call(uintptr(x), uintptr(y))
		var list []winINPUT
		count := 1
		if op.Action == "double_click" {
			count = 2
		}
		for i := 0; i < count; i++ {
			list = append(list, mouseInput(mouseMove, x, y, 0), mouseInput(down, x, y, 0), mouseInput(up, x, y, 0))
		}
		return sendInputs(list)
	case "drag":
		x1, y1 := toScreen(*op.At)
		x2, y2 := toScreen(*op.To)
		var down, up uint32
		switch op.Button {
		case "right":
			down, up = mouseRightDown, mouseRightUp
		case "middle":
			down, up = mouseMiddleDown, mouseMiddleUp
		default:
			down, up = mouseLeftDown, mouseLeftUp
		}
		pSetCursorPos.Call(uintptr(x1), uintptr(y1))
		list := []winINPUT{mouseInput(mouseMove, x1, y1, 0), mouseInput(down, x1, y1, 0)}
		const steps = 12
		for i := 1; i <= steps; i++ {
			t := float64(i) / steps
			list = append(list, mouseInput(mouseMove, int32(math.Round(float64(x1)+float64(x2-x1)*t)), int32(math.Round(float64(y1)+float64(y2-y1)*t)), 0))
			time.Sleep(10 * time.Millisecond)
		}
		list = append(list, mouseInput(up, x2, y2, 0))
		return sendInputs(list)
	case "scroll":
		if op.At != nil {
			x, y := toScreen(*op.At)
			pSetCursorPos.Call(uintptr(x), uintptr(y))
		}
		var list []winINPUT
		if op.DeltaY != 0 {
			list = append(list, mouseInput(mouseWheel, 0, 0, uint32(int32(op.DeltaY)*120)))
		}
		if op.DeltaX != 0 {
			list = append(list, mouseInput(mouseHWheel, 0, 0, uint32(int32(op.DeltaX)*120)))
		}
		return sendInputs(list)
	case "keys":
		vks, err := parseKeys(op.Keys)
		if err != nil {
			return err
		}
		list := make([]winINPUT, 0, len(vks)*2)
		for _, vk := range vks {
			list = append(list, keyInput(vk, 0))
			time.Sleep(5 * time.Millisecond)
		}
		for i := len(vks) - 1; i >= 0; i-- {
			list = append(list, keyInput(vks[i], keyUp))
		}
		return sendInputs(list)
	case "text":
		units := syscall.StringToUTF16(op.Text)
		if len(units) > 0 && units[len(units)-1] == 0 {
			units = units[:len(units)-1]
		}
		list := make([]winINPUT, 0, len(units)*2)
		for _, u := range units {
			list = append(list, keyUnicodeInput(u, 0), keyUnicodeInput(u, keyUp))
		}
		return sendInputs(list)
	}
	return jobErr("bad_args", "知らない action です")
}

// ---- 重なり判定 ----

// rootWindow は hwnd のトップレベル祖先 (無ければ自分) を返す。
func rootWindow(hwnd uintptr) uintptr {
	if r, _, _ := pGetAncestor.Call(hwnd, 2 /*GA_ROOT*/); r != 0 {
		return r
	}
	return hwnd
}

func windowClassName(hwnd uintptr) string {
	buf := make([]uint16, 256)
	n, _, _ := pGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// isIgnorableOverlay は「重なり」とみなさない補助ウィンドウかを返す。
// 透明・クリック透過・クローク済み・入力用のオーバーレイ (TextInputHost.exe)・デスクトップが対象。
// WindowFromPoint や Z 順の列挙はこうした見えない窓も返すことがあるため、ここで除く。
func isIgnorableOverlay(hwnd uintptr) bool {
	if hwnd == 0 {
		return true
	}
	// DWM がクローク (非表示扱い) しているか
	var cloaked uint32
	if hr, _, _ := pDwmGetWindowAttribute.Call(hwnd, 14 /*DWMWA_CLOAKED*/, uintptr(unsafe.Pointer(&cloaked)), unsafe.Sizeof(cloaked)); hr == 0 && cloaked != 0 {
		return true
	}
	ex, _, _ := pGetWindowLongPtrW.Call(hwnd, ^uintptr(19) /*GWL_EXSTYLE = -20*/)
	if ex&0x00000020 /*WS_EX_TRANSPARENT*/ != 0 {
		return true
	}
	if ex&0x00080000 /*WS_EX_LAYERED*/ != 0 {
		var key, flags uint32
		var alpha byte
		if ok, _, _ := pGetLayeredWindowAttributes.Call(hwnd, uintptr(unsafe.Pointer(&key)), uintptr(unsafe.Pointer(&alpha)), uintptr(unsafe.Pointer(&flags))); ok != 0 {
			if flags&0x00000002 /*LWA_ALPHA*/ != 0 && alpha == 0 {
				return true
			}
		}
	}
	switch windowClassName(hwnd) {
	case "Progman", "WorkerW": // デスクトップ
		return true
	}
	var pid uint32
	pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid != 0 {
		if proc, _ := processInfo(pid); strings.EqualFold(proc, "TextInputHost.exe") {
			return true
		}
	}
	return false
}

// pointHit は「その点を実際に覆っている一番上のトップレベルウィンドウ」を Z 順に探すための状態。
type pointHit struct {
	pt         wPOINT
	targetRoot uintptr
	hitRoot    uintptr
	done       bool
}

var (
	hitMu    sync.Mutex
	hitState pointHit
	hitCB    = syscall.NewCallback(func(hwnd uintptr, lparam uintptr) uintptr {
		if hitState.done {
			return 0
		}
		if v, _, _ := pIsWindowVisible.Call(hwnd); v == 0 {
			return 1
		}
		if isIconic(hwnd) {
			return 1
		}
		if isIgnorableOverlay(hwnd) {
			return 1
		}
		rect, ok := windowRect(hwnd)
		if !ok || rect.Width <= 0 || rect.Height <= 0 {
			return 1
		}
		x, y := int(hitState.pt.X), int(hitState.pt.Y)
		if x < rect.X || x >= rect.X+rect.Width || y < rect.Y || y >= rect.Y+rect.Height {
			return 1
		}
		// この点を含む、見えるトップレベルウィンドウが一番上に見つかった
		hitState.done = true
		hitState.hitRoot = hwnd
		return 0
	})
)

// Obscured は画面上の点が、そのウィンドウとは別のウィンドウに覆われているかを返す。
// WindowFromPoint は子ウィンドウや透明なオーバーレイも返して誤判定するため、
// トップレベルウィンドウを Z 順 (上から下) に列挙し、透明・クローク済みを除いた
// 「見える一番上のウィンドウ」が対象と同じトップレベルかを調べる。
func (winBackend) Obscured(windowID string, screen Point) bool {
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return true // 無ければ操作できない
	}
	targetRoot := rootWindow(hwnd)
	hitMu.Lock()
	defer hitMu.Unlock()
	hitState = pointHit{pt: wPOINT{X: int32(screen.X), Y: int32(screen.Y)}, targetRoot: targetRoot}
	pEnumWindows.Call(hitCB, 0)
	return hitMeansObscured(targetRoot, hitState.hitRoot, hitState.done)
}

// ---- ウィンドウ操作 ----

func foregroundThread(hwnd uintptr) uintptr {
	tid, _, _ := pGetWindowThreadProcessId.Call(hwnd, 0)
	return tid
}

func (winBackend) WindowState(op WindowStateOp) error {
	hwnd, ok := hwndFromID(op.WindowID)
	if !ok {
		return jobErr("not_found", "ウィンドウがありません")
	}
	switch op.Action {
	case "focus":
		if isIconic(hwnd) {
			pShowWindow.Call(hwnd, 9 /*SW_RESTORE*/)
		}
		// 前面ウィンドウのスレッドに一時的に結び付けると SetForegroundWindow が通りやすい
		fg, _, _ := pGetForegroundWindow.Call()
		cur := currentThreadID()
		fgTid := foregroundThread(fg)
		if fgTid != 0 && fgTid != cur {
			pAttachThreadInput.Call(cur, fgTid, 1)
			defer pAttachThreadInput.Call(cur, fgTid, 0)
		}
		pShowWindow.Call(hwnd, 5 /*SW_SHOW*/)
		pBringWindowToTop.Call(hwnd)
		pSetForegroundWindow.Call(hwnd)
		return nil
	case "minimize":
		pShowWindow.Call(hwnd, 6 /*SW_MINIMIZE*/)
		return nil
	case "maximize":
		pShowWindow.Call(hwnd, 3 /*SW_MAXIMIZE*/)
		return nil
	case "restore":
		pShowWindow.Call(hwnd, 9 /*SW_RESTORE*/)
		return nil
	case "close":
		pPostMessageW.Call(hwnd, 0x0010 /*WM_CLOSE*/, 0, 0)
		return nil
	case "move":
		r, _ := windowRect(hwnd)
		const flags = 0x0004 | 0x0010 // SWP_NOZORDER | SWP_NOACTIVATE
		pSetWindowPos.Call(hwnd, 0, uintptr(*op.X), uintptr(*op.Y), uintptr(r.Width), uintptr(r.Height), flags)
		return nil
	case "resize":
		r, _ := windowRect(hwnd)
		const flags = 0x0004 | 0x0010
		pSetWindowPos.Call(hwnd, 0, uintptr(r.X), uintptr(r.Y), uintptr(*op.Width), uintptr(*op.Height), flags)
		return nil
	}
	return jobErr("bad_args", "知らない action です")
}

func currentThreadID() uintptr {
	id, _, _ := pGetCurrentThreadId.Call()
	return id
}

// ---- デスクトップの状態 ----

// secureDesktop は UAC の確認画面やロック画面(入力デスクトップが Default 以外)なら true。
func secureDesktop() bool {
	h, _, _ := pOpenInputDesktop.Call(0, 0, 0x0001 /*DESKTOP_READOBJECTS*/ |0x0080 /*DESKTOP_SWITCHDESKTOP*/)
	if h == 0 {
		return true // 取れない時は安全側に倒す
	}
	defer pCloseDesktop.Call(h)
	var need uint32
	pGetUserObjectInfoW.Call(h, 2 /*UOI_NAME*/, 0, 0, uintptr(unsafe.Pointer(&need)))
	if need == 0 {
		return true
	}
	buf := make([]uint16, need/2+1)
	if ok, _, _ := pGetUserObjectInfoW.Call(h, 2, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&need))); ok == 0 {
		return true
	}
	name := windows.UTF16ToString(buf)
	return !strings.EqualFold(name, "Default")
}

func (winBackend) SecureDesktop() bool { return secureDesktop() }

// ---- システム情報 ----

var lastCPU cpuSample

type cpuSample struct {
	idle, kernel, user uint64
	ok                 bool
}

func filetimeToUint(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func defaultSysInfo() (cpu float64, memUsed, memTotal int64) {
	var idle, kernel, user windows.Filetime
	if r, _, _ := pGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r != 0 {
		cur := cpuSample{idle: filetimeToUint(idle), kernel: filetimeToUint(kernel), user: filetimeToUint(user), ok: true}
		if lastCPU.ok {
			dIdle := cur.idle - lastCPU.idle
			dTotal := (cur.kernel - lastCPU.kernel) + (cur.user - lastCPU.user)
			if dTotal > 0 {
				cpu = math.Round((1-float64(dIdle)/float64(dTotal))*1000) / 10
				if cpu < 0 {
					cpu = 0
				}
				if cpu > 100 {
					cpu = 100
				}
			}
		}
		lastCPU = cur
	}
	var ms winMemoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if r, _, _ := pGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		memTotal = int64(ms.TotalPhys)
		memUsed = int64(ms.TotalPhys - ms.AvailPhys)
	}
	return cpu, memUsed, memTotal
}

// Command は command_windows.go にある。
var _ Backend = winBackend{}
