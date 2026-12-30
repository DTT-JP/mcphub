//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"errors"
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

// newBackend は Windows 用のバックエンドを作る。起動時に Per-Monitor DPI Aware v2 にする。
func newBackend(_ *log.Logger) Backend {
	setDPIAwareness()
	// SendInput のキーボード入力にスキャンコードを入れる (Raw Input / ゲーム向け)
	vkScanCode = func(vk uint16) uint16 {
		r, _, _ := pMapVirtualKeyW.Call(uintptr(vk), 0 /*MAPVK_VK_TO_VSC*/)
		return uint16(r)
	}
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

var (
	enumWinMu   sync.Mutex
	enumWinOnce sync.Once
	enumWinCB   uintptr
	enumWinFG   uintptr
	enumWinOut  []Window
	pGlobalSize = modKernel32.NewProc("GlobalSize")
)

func (winBackend) Windows() ([]Window, error) {
	enumWinOnce.Do(func() {
		enumWinCB = syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
			if v, _, _ := pIsWindowVisible.Call(hwnd); v == 0 {
				return 1
			}
			title := windowTitle(hwnd)
			if title == "" {
				return 1
			}
			r, ok := windowRect(hwnd)
			if !ok || r.Width <= 0 || r.Height <= 0 {
				return 1
			}
			var pid uint32
			pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			proc, elev := processInfo(pid)
			enumWinOut = append(enumWinOut, Window{
				WindowID:   fmt.Sprintf("%d", hwnd),
				Title:      title,
				Process:    proc,
				Rect:       r,
				Foreground: hwnd == enumWinFG,
				Minimized:  isIconic(hwnd),
				Elevated:   elev,
				Monitor:    monitorIndex(hwnd),
				DPI:        dpiForWindow(hwnd),
			})
			return 1
		})
	})
	enumWinMu.Lock()
	defer enumWinMu.Unlock()
	enumWinFG, _, _ = pGetForegroundWindow.Call()
	enumWinOut = nil
	pEnumWindows.Call(enumWinCB, 0)
	out := enumWinOut
	enumWinOut = nil
	return out, nil
}

var (
	monitorEnumMu   sync.Mutex
	monitorEnumList []uintptr
	monitorEnumCB   = syscall.NewCallback(func(hMonitor, _, _, _ uintptr) uintptr {
		monitorEnumList = append(monitorEnumList, hMonitor)
		return 1
	})
)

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

func (winBackend) WindowMeta(windowID string) (title, app string) {
	if _, _, special, _ := parseScreenTarget(windowID); special {
		return "", ""
	}
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return "", ""
	}
	title = windowTitle(hwnd)
	var pid uint32
	pGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid != 0 {
		app, _ = processInfo(pid)
	}
	return title, app
}

// ---- 撮影 ----

// Capture はウィンドウ (window_id) または画面全体 (screen / screen:all / monitor:<n>) を撮る。
// 既定 (opts.Mode == "") は WGC (Windows Graphics Capture) を試し、使えない・失敗したときは
// 従来の PrintWindow / BitBlt (GDI) に自動でフォールバックする。
// 実際に使われた方式とフォールバック理由を CaptureFrame.Mode / FallbackReason で返す。
func (winBackend) Capture(windowID string, maxBytes int64, opts CaptureOpts) (CaptureFrame, error) {
	if kind, index, special, je := parseScreenTarget(windowID); special {
		if je != nil {
			return CaptureFrame{}, je
		}
		return captureScreen(kind, index, maxBytes, opts)
	}
	hwnd, ok := hwndFromID(windowID)
	if !ok {
		return CaptureFrame{}, jobErr("not_found", "ウィンドウがありません")
	}
	// 最小化中のウィンドウは復元せずにエラーを返す (v0.3.0-Suzume.7)。
	// 以前は ShowWindow(SW_RESTORE) で復元していたため、ライブ閲覧中に
	// 裏のウィンドウが勝手に開いてしまった。
	if isIconic(hwnd) {
		return CaptureFrame{}, jobErr("minimized", "ウィンドウは最小化されています")
	}
	rect, ok := windowRect(hwnd)
	if !ok || rect.Width <= 0 || rect.Height <= 0 {
		return CaptureFrame{}, jobErr("not_found", "ウィンドウを撮れません")
	}
	if rect.Width > 16384 || rect.Height > 16384 || int64(rect.Width)*int64(rect.Height) > 64*1024*1024 {
		return CaptureFrame{}, jobErr("too_large", "ウィンドウが大きすぎます")
	}
	key := fmt.Sprintf("w:%s|%s|%d|%d|%d|%s", windowID, opts.Format, opts.Quality, opts.MaxWidth, maxBytes, opts.Mode)
	plan := newPlatformCapturePlan(opts.Mode, captureTargetWindow)
	return runCapture(plan,
		func() (CaptureFrame, error) {
			// WGC: ウィンドウの合成結果を直接受け取る (重なりの影響を受けない)。
			rgba, w, h, err := wgcCaptureWindow(hwnd)
			if err != nil {
				return CaptureFrame{}, err
			}
			return encodeCaptureFrameCached(key, rgba, w, h, rect, maxBytes, opts)
		},
		func() (CaptureFrame, error) {
			// 従来の GDI 経路: PrintWindow → (失敗・真っ黒なら) BitBlt。
			rgba, err := grabWindowBGRA(hwnd, rect)
			if err != nil {
				return CaptureFrame{}, err
			}
			return encodeCaptureFrameCached(key, rgba, rect.Width, rect.Height, rect, maxBytes, opts)
		})
}

// encodeCaptureFrame は画素を PNG/JPEG にエンコードして CaptureFrame にする。
// w, h は画素バッファの実寸法、rect は入力座標に使う元のウィンドウ/画面矩形 (WGC のフレームは
// 枠を除いた寸法になることがあるので、両者を分けて扱う)。
func encodeCaptureFrame(rgba []byte, w, h int, rect Rect, maxBytes int64, opts CaptureOpts) (CaptureFrame, error) {
	img, mime, err := encodeCaptureRGBA(rgba, Rect{Width: w, Height: h}, maxBytes, opts)
	if err != nil {
		return CaptureFrame{}, err
	}
	ew, eh := w, h
	if opts.MaxWidth > 0 && w > opts.MaxWidth {
		ew = opts.MaxWidth
		eh = h * ew / w
		if eh < 1 {
			eh = 1
		}
	}
	return CaptureFrame{Image: img, MimeType: mime, Rect: rect, Width: ew, Height: eh}, nil
}

// captureEncodeCache は同一条件の前フレームと画素が同じならエンコード結果を再利用する
// (静止画面での再縮小・再 JPEG エンコードを省く)。
var captureEncodeCache staticEncodeCache

func encodeCaptureFrameCached(key string, rgba []byte, w, h int, rect Rect, maxBytes int64, opts CaptureOpts) (CaptureFrame, error) {
	if img, mime, ok := captureEncodeCache.get(key, rgba, w, h); ok {
		ew, eh := w, h
		if opts.MaxWidth > 0 && w > opts.MaxWidth {
			ew = opts.MaxWidth
			eh = h * ew / w
			if eh < 1 {
				eh = 1
			}
		}
		return CaptureFrame{Image: img, MimeType: mime, Rect: rect, Width: ew, Height: eh}, nil
	}
	frame, err := encodeCaptureFrame(rgba, w, h, rect, maxBytes, opts)
	if err != nil {
		return CaptureFrame{}, err
	}
	captureEncodeCache.put(key, rgba, w, h, frame.Image, frame.MimeType)
	return frame, nil
}

// captureScreen は画面全体を撮る。kind は "screen"(主モニタ) / "all"(全モニタ) / "monitor"(番号指定)。
// "all" (仮想デスクトップ全体) は WGC の 1 項目にできないので常に GDI 経路になる。
func captureScreen(kind string, index int, maxBytes int64, opts CaptureOpts) (CaptureFrame, error) {
	rect, err := screenRectFor(kind, index)
	if err != nil {
		return CaptureFrame{}, err
	}
	if rect.Width <= 0 || rect.Height <= 0 {
		return CaptureFrame{}, jobErr("not_found", "撮影できる画面がありません")
	}
	if rect.Width > 16384 || rect.Height > 16384 || int64(rect.Width)*int64(rect.Height) > 64*1024*1024 {
		return CaptureFrame{}, jobErr("too_large", "画面が大きすぎます")
	}
	targetKind := captureTargetMonitor
	if kind == "all" {
		targetKind = captureTargetAll
	}
	key := fmt.Sprintf("s:%s:%d|%s|%d|%d|%d|%s", kind, index, opts.Format, opts.Quality, opts.MaxWidth, maxBytes, opts.Mode)
	plan := newPlatformCapturePlan(opts.Mode, targetKind)
	return runCapture(plan,
		func() (CaptureFrame, error) {
			hmon := monitorHandleFor(kind, index)
			if hmon == 0 {
				return CaptureFrame{}, wgcFail(wgcReasonCaptureFailed, errors.New("モニタのハンドルを取得できません"))
			}
			rgba, w, h, err := wgcCaptureMonitor(hmon)
			if err != nil {
				return CaptureFrame{}, err
			}
			return encodeCaptureFrameCached(key, rgba, w, h, rect, maxBytes, opts)
		},
		func() (CaptureFrame, error) {
			rgba, err := grabScreenBGRA(rect)
			if err != nil {
				return CaptureFrame{}, err
			}
			return encodeCaptureFrameCached(key, rgba, rect.Width, rect.Height, rect, maxBytes, opts)
		})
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

// encodeScratchPool reuses the encode buffer and the downscale destination for
// capture encoding (v0.3.0-Suzume.7: no per-frame bytes.Buffer / NRGBA alloc).
type encodeScratch struct {
	buf bytes.Buffer
	dst image.NRGBA
}

var encodeScratchPool = sync.Pool{New: func() any { return &encodeScratch{} }}

// encodeCaptureRGBA は RGBA の画素を PNG または JPEG にする。
// opts.Format=="jpeg" なら JPEG 優先、空なら PNG 優先 (上限を超えたら JPEG)。
// opts.MaxWidth>0 で幅が超える場合は縦横比を保って縮小する (#26)。
func encodeCaptureRGBA(rgba []byte, rect Rect, maxBytes int64, opts CaptureOpts) ([]byte, string, error) {
	img := &image.NRGBA{Pix: rgba, Stride: rect.Width * 4, Rect: image.Rect(0, 0, rect.Width, rect.Height)}
	sc := encodeScratchPool.Get().(*encodeScratch)
	defer func() {
		sc.buf.Reset()
		encodeScratchPool.Put(sc)
	}()
	if opts.MaxWidth > 0 && rect.Width > opts.MaxWidth {
		dw := opts.MaxWidth
		dh := rect.Height * dw / rect.Width
		if dh < 1 {
			dh = 1
		}
		n := dw * dh * 4
		if cap(sc.dst.Pix) < n {
			sc.dst.Pix = make([]byte, n)
		}
		sc.dst.Pix = sc.dst.Pix[:n]
		sc.dst.Stride = dw * 4
		sc.dst.Rect = image.Rect(0, 0, dw, dh)
		downscaleNRGBAInto(img, &sc.dst)
		img = &sc.dst
	}
	buf := &sc.buf
	buf.Reset()
	// buf はプールで使い回すので、戻す値は専用のスライスへコピーして返す。
	copyOut := func() []byte {
		out := make([]byte, buf.Len())
		copy(out, buf.Bytes())
		return out
	}
	if opts.Format != "jpeg" {
		encErr := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(buf, img)
		if encErr == nil && int64(buf.Len()) <= maxBytes {
			return copyOut(), "image/png", nil
		}
		if opts.Format == "png" { // 明示的な PNG 指定は JPEG に勝手に切り替えない
			if encErr != nil {
				return nil, "", jobErr("io_error", "画像を変換できません")
			}
			return nil, "", jobErr("too_large", "撮影画像が大きすぎます")
		}
		buf.Reset()
	}
	quality := opts.Quality
	if quality <= 0 || quality > 100 {
		// Hub が設定 screenshot_jpeg_quality を引数で渡す。ここは引数なしの場合の予備
		quality = 85
	}
	if encErr := jpeg.Encode(buf, img, &jpeg.Options{Quality: quality}); encErr != nil {
		return nil, "", jobErr("io_error", "画像を変換できません")
	}
	return copyOut(), "image/jpeg", nil
}

// captureSurface は画面と互換のメモリ DC に、トップダウン 32bit の描画先を用意する。
// 通常は CreateDIBSection で作った DIB セクションに直接描き、画素はそのメモリから読む
// (GetDIBits の取り回しより確実)。DIB セクションが作れない環境では
// CreateCompatibleBitmap + GetDIBits にフォールバックする。
type captureSurface struct {
	screenDC uintptr
	memDC    uintptr
	hbmp     uintptr
	oldBmp   uintptr
	dibBits  uintptr // CreateDIBSection の画素へのポインタ (0 なら GetDIBits を使う)
	w, h     int
}

// surfacePool はジオメトリ (w, h) が同じ captureSurface を再利用する。
// 毎フレームの GetDC / CreateCompatibleDC / CreateDIBSection / DeleteObject を省く。
var surfacePool struct {
	mu sync.Mutex
	s  *captureSurface
}

func acquireCaptureSurface(rect Rect, clearBits bool) (*captureSurface, error) {
	surfacePool.mu.Lock()
	if s := surfacePool.s; s != nil && s.w == rect.Width && s.h == rect.Height {
		surfacePool.s = nil
		surfacePool.mu.Unlock()
		if clearBits && s.dibBits != 0 {
			clear(unsafeSlice[byte](s.dibBits, s.w*s.h*4))
		}
		return s, nil
	}
	old := surfacePool.s
	surfacePool.s = nil
	surfacePool.mu.Unlock()
	if old != nil {
		old.close()
	}
	return newCaptureSurface(rect, clearBits)
}

func releaseCaptureSurface(s *captureSurface) {
	if s == nil {
		return
	}
	surfacePool.mu.Lock()
	if surfacePool.s == nil {
		surfacePool.s = s
		surfacePool.mu.Unlock()
		return
	}
	surfacePool.mu.Unlock()
	s.close()
}

// srcCopyCaptureBlt は画面複写の定数 (SRCCOPY | CAPTUREBLT)。
// CAPTUREBLT を付けるとレイヤードウィンドウ (DWM 合成) も写る。
const srcCopyCaptureBlt = 0x00CC0020 | 0x40000000

func makeTopDownBMI(w, h int) []byte {
	bmi := make([]byte, 40+16)                                // BITMAPINFOHEADER + 余裕
	binary.LittleEndian.PutUint32(bmi[0:], 40)                // biSize
	binary.LittleEndian.PutUint32(bmi[4:], uint32(int32(w)))  // biWidth
	binary.LittleEndian.PutUint32(bmi[8:], uint32(-int32(h))) // biHeight = -h (top-down)
	binary.LittleEndian.PutUint16(bmi[12:], 1)                // biPlanes
	binary.LittleEndian.PutUint16(bmi[14:], 32)               // biBitCount
	binary.LittleEndian.PutUint32(bmi[16:], 0)                // biCompression = BI_RGB
	return bmi
}

func newCaptureSurface(rect Rect, clearBits bool) (*captureSurface, error) {
	w, h := rect.Width, rect.Height
	screenDC, _, dcErr := pGetDC.Call(0)
	if screenDC == 0 {
		return nil, jobErr("io_error", fmt.Sprintf("画面を取得できません (GetDC: %v)", dcErr))
	}
	memDC, _, _ := pCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		pReleaseDC.Call(0, screenDC)
		return nil, jobErr("io_error", "描画領域を作れません (CreateCompatibleDC)")
	}
	bmi := makeTopDownBMI(w, h)
	var bits uintptr
	hbmp, _, _ := pCreateDIBSection.Call(screenDC, uintptr(unsafe.Pointer(&bmi[0])), 0, /*DIB_RGB_COLORS*/
		uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hbmp == 0 || bits == 0 {
		// フォールバック: 互換ビットマップ + GetDIBits
		bits = 0
		hbmp, _, _ = pCreateCompatibleBitmap.Call(screenDC, uintptr(w), uintptr(h))
		if hbmp == 0 {
			pDeleteDC.Call(memDC)
			pReleaseDC.Call(0, screenDC)
			return nil, jobErr("io_error", "ビットマップを作れません (CreateDIBSection / CreateCompatibleBitmap)")
		}
	}
	old, _, _ := pSelectObject.Call(memDC, hbmp)
	if old == 0 || old == ^uintptr(0) {
		pDeleteObject.Call(hbmp)
		pDeleteDC.Call(memDC)
		pReleaseDC.Call(0, screenDC)
		return nil, jobErr("io_error", "ビットマップを描画領域に選べません (SelectObject)")
	}
	s := &captureSurface{screenDC: screenDC, memDC: memDC, hbmp: hbmp, oldBmp: old, dibBits: bits, w: w, h: h}
	if clearBits && bits != 0 {
		// 前の内容を消しておく (PrintWindow が描かなかった領域を黒と判定するため)
		clear(unsafeSlice[byte](bits, w*h*4))
	}
	return s, nil
}

func (s *captureSurface) close() {
	if s.memDC != 0 && s.oldBmp != 0 {
		pSelectObject.Call(s.memDC, s.oldBmp)
	}
	if s.hbmp != 0 {
		pDeleteObject.Call(s.hbmp)
	}
	if s.memDC != 0 {
		pDeleteDC.Call(s.memDC)
	}
	if s.screenDC != 0 {
		pReleaseDC.Call(0, s.screenDC)
	}
}

// pixels は描いた内容をトップダウンの 32bit RGBA で取り出す。
// allBlack は全画素が黒 (RGB すべて 0) かどうか。
func (s *captureSurface) pixels() (rgba []byte, allBlack bool, err error) {
	w, h := s.w, s.h
	n := w * h * 4
	var src []byte
	out := make([]byte, n)
	if s.dibBits != 0 {
		src = unsafeSlice[byte](s.dibBits, n)
	} else {
		// GetDIBits はビットマップが DC に選ばれたままだと失敗することがあるので、いったん外す
		pSelectObject.Call(s.memDC, s.oldBmp)
		defer pSelectObject.Call(s.memDC, s.hbmp)
		bmi := makeTopDownBMI(w, h)
		lines, _, lastErr := pGetDIBits.Call(s.memDC, s.hbmp, 0, uintptr(h),
			uintptr(unsafe.Pointer(&out[0])), uintptr(unsafe.Pointer(&bmi[0])), 0 /*DIB_RGB_COLORS*/)
		if int(lines) != h {
			return nil, false, jobErr("io_error", fmt.Sprintf("画素を取得できません (GetDIBits: %d/%d 行: %v)", int(lines), h, lastErr))
		}
		src = out
	}
	allBlack = true
	// BGRA (トップダウン 32bit) → RGBA。4 バイトを uint32 単位で変換する。
	n &= ^3
	for i := 0; i < n; i += 4 {
		v := *(*uint32)(unsafe.Pointer(&src[i]))
		if v&0x00ffffff != 0 {
			allBlack = false
		}
		*(*uint32)(unsafe.Pointer(&out[i])) = ((v & 0x00ff0000) >> 16) | (v & 0x0000ff00) | ((v & 0x000000ff) << 16) | 0xff000000
	}
	return out, allBlack, nil
}

// printWindowTimeout は PrintWindow を待つ上限。対象アプリの UI スレッドが
// 応答なしだと PrintWindow は永远に戻らないため、これを超えたら BitBlt に落ちる。
const printWindowTimeout = 400 * time.Millisecond

// printWindowCooldown はタイムアウトした HWND を PrintWindow せず BitBlt にする止める期間。
const printWindowCooldown = 30 * time.Second

var printWindowStuck struct {
	mu    sync.Mutex
	until map[uintptr]time.Time
}

func printWindowTimedOutRecently(hwnd uintptr) bool {
	printWindowStuck.mu.Lock()
	defer printWindowStuck.mu.Unlock()
	until, ok := printWindowStuck.until[hwnd]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(printWindowStuck.until, hwnd)
		return false
	}
	return true
}

func markPrintWindowStuck(hwnd uintptr) {
	printWindowStuck.mu.Lock()
	defer printWindowStuck.mu.Unlock()
	if printWindowStuck.until == nil || len(printWindowStuck.until) > 256 {
		printWindowStuck.until = map[uintptr]time.Time{}
	}
	printWindowStuck.until[hwnd] = time.Now().Add(printWindowCooldown)
}

// grabWindowBGRA は PrintWindow でウィンドウ自身に描かせる。失敗したとき、または
// 結果が真っ黒 (Edge/Chrome/Electron などの GPU 描画でよくある) のときは、
// デスクトップ DC の該当位置から BitBlt (SRCCOPY | CAPTUREBLT) で複写する。
//
// v0.3.0-Suzume.7: PrintWindow は別 goroutine で呼んで printWindowTimeout で打ち切る。
// 対象アプリの UI スレッドが固まっていても撮影ゴルーチン (ライブ配信ジョブごと) が
// 永远に止まらない。打ち切り時は同じ HWND を printWindowCooldown の間 BitBlt 専用に
// して、固まった呼び出しを何度も積み重ねない。
func grabWindowBGRA(hwnd uintptr, rect Rect) ([]byte, error) {
	w, h := rect.Width, rect.Height
	if !printWindowTimedOutRecently(hwnd) {
		s, err := acquireCaptureSurface(rect, true)
		if err != nil {
			return nil, err
		}
		done := make(chan uintptr, 1)
		go func() {
			r, _, _ := pPrintWindow.Call(hwnd, s.memDC, 2 /*PW_RENDERFULLCONTENT*/)
			done <- r
		}()
		var pwOk uintptr
		timer := time.NewTimer(printWindowTimeout)
		select {
		case pwOk = <-done:
			timer.Stop()
		case <-timer.C:
			// PrintWindow がまだ対象の UI スレッドで待っている。この描画領域は
			// 戻ったら goroutine が返す (プールには戻さない) ことにして、
			// ここでは BitBlt 用に別の描画領域を取る。
			markPrintWindowStuck(hwnd)
			go func() {
				<-done
				releaseCaptureSurface(s)
			}()
			s = nil
		}
		if s != nil {
			if pwOk != 0 {
				rgba, allBlack, err := s.pixels()
				if err == nil && !allBlack {
					releaseCaptureSurface(s)
					return rgba, nil
				}
			}
			releaseCaptureSurface(s)
		}
	}
	// デスクトップ DC から複写 (画面に見えている内容)
	s, err := acquireCaptureSurface(rect, false)
	if err != nil {
		return nil, err
	}
	defer releaseCaptureSurface(s)
	r, _, bltErr := pBitBlt.Call(s.memDC, 0, 0, uintptr(w), uintptr(h),
		s.screenDC, uintptr(int32(rect.X)), uintptr(int32(rect.Y)), srcCopyCaptureBlt)
	if r == 0 {
		return nil, jobErr("io_error", fmt.Sprintf("画面を複写できません (BitBlt: %v)", bltErr))
	}
	rgba, _, err := s.pixels()
	if err != nil {
		return nil, err
	}
	return rgba, nil
}

// grabScreenBGRA は画面全体の指定矩形を BitBlt で複写して 32bit RGBA の画素を取る。
func grabScreenBGRA(rect Rect) ([]byte, error) {
	w, h := rect.Width, rect.Height
	s, err := acquireCaptureSurface(rect, false)
	if err != nil {
		return nil, err
	}
	defer releaseCaptureSurface(s)
	r, _, bltErr := pBitBlt.Call(s.memDC, 0, 0, uintptr(w), uintptr(h),
		s.screenDC, uintptr(int32(rect.X)), uintptr(int32(rect.Y)), srcCopyCaptureBlt)
	if r == 0 {
		return nil, jobErr("io_error", fmt.Sprintf("画面を複写できません (BitBlt: %v)", bltErr))
	}
	rgba, _, err := s.pixels()
	if err != nil {
		return nil, err
	}
	return rgba, nil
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

// ---- クリップボード ----

const clipboardFormatUnicodeText = 13 // CF_UNICODETEXT

// clipboardOpen はクリップボードを開く。他のアプリが握っていることがあるので少し再試行する。
func clipboardOpen() bool {
	for try := 0; try < 8; try++ {
		if ok, _, _ := pOpenClipboard.Call(0); ok != 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// clipboardGetText は今のクリップボードの文字列 (CF_UNICODETEXT) を読む。無ければ空。
func clipboardGetText() string {
	if ok, _, _ := pIsClipboardFormatAvailable.Call(clipboardFormatUnicodeText); ok == 0 {
		return ""
	}
	if !clipboardOpen() {
		return ""
	}
	defer pCloseClipboard.Call()
	h, _, _ := pGetClipboardData.Call(clipboardFormatUnicodeText)
	if h == 0 {
		return ""
	}
	ptr, _, _ := pGlobalLock.Call(h)
	if ptr == 0 {
		return ""
	}
	defer pGlobalUnlock.Call(h)
	maxUnits := 1 << 20
	if sz, _, _ := pGlobalSize.Call(h); sz > 0 && int(sz/2) < maxUnits {
		maxUnits = int(sz / 2)
	}
	return utf16PtrToString(ptr, maxUnits)
}

// clipboardSetText はクリップボードに文字列 (UTF-16, CF_UNICODETEXT) を書き込む。
func clipboardSetText(text string) error {
	units, err := syscall.UTF16FromString(text)
	if err != nil {
		return jobErr("bad_args", "クリップボードに入れられない文字列です")
	}
	if !clipboardOpen() {
		return jobErr("io_error", "クリップボードを開けません (OpenClipboard)")
	}
	defer pCloseClipboard.Call()
	if ok, _, _ := pEmptyClipboard.Call(); ok == 0 {
		return jobErr("io_error", "クリップボードを空にできません (EmptyClipboard)")
	}
	hmem, _, _ := pGlobalAlloc.Call(0x0002 /*GMEM_MOVEABLE*/, uintptr(len(units)*2))
	if hmem == 0 {
		return jobErr("io_error", "クリップボードのメモリを確保できません (GlobalAlloc)")
	}
	ptr, _, _ := pGlobalLock.Call(hmem)
	if ptr == 0 {
		pGlobalFree.Call(hmem)
		return jobErr("io_error", "クリップボードのメモリをロックできません (GlobalLock)")
	}
	copy(unsafeSlice[uint16](ptr, len(units)), units)
	pGlobalUnlock.Call(hmem)
	// 成功すると hmem の所有権は Windows に移る (こちらでは解放しない)
	if h, _, _ := pSetClipboardData.Call(clipboardFormatUnicodeText, hmem); h == 0 {
		pGlobalFree.Call(hmem)
		return jobErr("io_error", "クリップボードに書き込めません (SetClipboardData)")
	}
	return nil
}

func mouseButtons(button string) (down, up uint32) {
	switch button {
	case "right":
		return mouseRightDown, mouseRightUp
	case "middle":
		return mouseMiddleDown, mouseMiddleUp
	default:
		return mouseLeftDown, mouseLeftUp
	}
}

// currentVirtualDesk は仮想デスクトップ全体の範囲を返す (マルチモニタでは負の原点).
func currentVirtualDesk() virtualDeskRect {
	vd := virtualDeskRect{X: getSystemMetrics(76 /*SM_XVIRTUALSCREEN*/), Y: getSystemMetrics(77 /*SM_YVIRTUALSCREEN*/),
		W: getSystemMetrics(78 /*SM_CXVIRTUALSCREEN*/), H: getSystemMetrics(79 /*SM_CYVIRTUALSCREEN*/)}
	if vd.W <= 0 || vd.H <= 0 {
		vd = virtualDeskRect{W: getSystemMetrics(0 /*SM_CXSCREEN*/), H: getSystemMetrics(1 /*SM_CYSCREEN*/)}
	}
	return vd
}

// inputPaste はクリップボード経由で貼り付ける (Ctrl+V)。
// MS-IME や Electron のアプリで KEYEVENTF_UNICODE の文字が分割される問題を避ける。
func inputPaste(op InputOp) error {
	restore := op.RestoreClipboard == nil || *op.RestoreClipboard
	var prev string
	if restore {
		prev = clipboardGetText()
	}
	if err := clipboardSetText(op.Text); err != nil {
		return err
	}
	if err := sendInputs([]winINPUT{keyInput(vkControl, 0)}); err != nil {
		return err
	}
	defer func() { _ = sendInputs([]winINPUT{keyInput(vkControl, keyUp)}) }()
	time.Sleep(10 * time.Millisecond)
	if err := sendInputs([]winINPUT{keyInput('V', 0)}); err != nil {
		return err
	}
	vReleased := false
	defer func() {
		if !vReleased {
			_ = sendInputs([]winINPUT{keyInput('V', keyUp)})
		}
	}()
	time.Sleep(12 * time.Millisecond)
	if err := sendInputs([]winINPUT{keyInput('V', keyUp)}); err != nil {
		return err
	}
	vReleased = true
	time.Sleep(5 * time.Millisecond)
	if err := sendInputs([]winINPUT{keyInput(vkControl, keyUp)}); err != nil {
		return err
	}
	// 貼り付け先のアプリがクリップボードを読むのを待ってから元に戻す
	time.Sleep(120 * time.Millisecond)
	if restore && prev != "" {
		_ = clipboardSetText(prev)
	}
	return nil
}

// inputTypeKeys は ASCII 文字を仮想キー (+ Shift) で 1 文字ずつ送る。
// Canvas/JS のゲーム (JS の keydown) やローカル操作向け。
func inputTypeKeys(op InputOp) error {
	delay := clampTypeKeysDelay(op.DelayMs)
	runes := []rune(op.Text)
	for i, r := range runes {
		ks, ok := charToKeyStroke(r)
		if !ok {
			return jobErr("bad_args", fmt.Sprintf("type_keys で使えない文字です: %q", r))
		}
		if err := sendInputs(typeKeyDownInputs(ks)); err != nil {
			return err
		}
		time.Sleep(6 * time.Millisecond)
		if err := sendInputs(typeKeyUpInputs(ks)); err != nil {
			return err
		}
		if i < len(runes)-1 && delay > 0 {
			time.Sleep(delay)
		}
	}
	return nil
}

func (winBackend) Input(op InputOp, rect Rect) error {
	toScreen := func(p Point) (int32, int32) { return int32(rect.X + p.X), int32(rect.Y + p.Y) }
	vd := currentVirtualDesk()
	// 絶対座標 (MOVE|ABSOLUTE|VIRTUALDESK) 付きのマウス入力を作る。
	// 相対移動 (MOUSEEVENTF_MOVE だけ) を送るとカーソルが吹き飛ぶので必ず正規化座標を付ける。
	abs := func(buttonFlags uint32, x, y int32) winINPUT {
		nx, ny := normalizeVirtualDesk(int(x), int(y), vd)
		return absMouseInput(buttonFlags, nx, ny, 0)
	}
	switch op.Action {
	case "move":
		x, y := toScreen(*op.At)
		pSetCursorPos.Call(uintptr(x), uintptr(y))
		return sendInputs([]winINPUT{abs(mouseMove, x, y)})
	case "click", "double_click":
		x, y := toScreen(*op.At)
		down, up := mouseButtons(op.Button)
		pSetCursorPos.Call(uintptr(x), uintptr(y))
		count := 1
		if op.Action == "double_click" {
			count = 2
		}
		for i := 0; i < count; i++ {
			if err := sendInputs([]winINPUT{abs(down, x, y)}); err != nil {
				return err
			}
			time.Sleep(14 * time.Millisecond)
			if err := sendInputs([]winINPUT{abs(up, x, y)}); err != nil {
				return err
			}
			if i+1 < count {
				time.Sleep(55 * time.Millisecond)
			}
		}
		return nil
	case "drag":
		// Windows 11 のペイントなどは 0ms で一気に送ったドラッグを無視するため、
		// 押下 → 16 ステップを 1 つずつ 8ms 間隔で送る → 解除。
		x1, y1 := toScreen(*op.At)
		x2, y2 := toScreen(*op.To)
		down, up := mouseButtons(op.Button)
		pSetCursorPos.Call(uintptr(x1), uintptr(y1))
		if err := sendInputs([]winINPUT{abs(mouseMove, x1, y1)}); err != nil {
			return err
		}
		time.Sleep(8 * time.Millisecond)
		if err := sendInputs([]winINPUT{abs(down, x1, y1)}); err != nil {
			return err
		}
		time.Sleep(12 * time.Millisecond)
		const steps = 16
		for i := 1; i <= steps; i++ {
			t := float64(i) / steps
			px := int32(math.Round(float64(x1) + float64(x2-x1)*t))
			py := int32(math.Round(float64(y1) + float64(y2-y1)*t))
			pSetCursorPos.Call(uintptr(px), uintptr(py))
			if err := sendInputs([]winINPUT{abs(mouseMove, px, py)}); err != nil {
				_ = sendInputs([]winINPUT{abs(up, px, py)})
				return err
			}
			time.Sleep(8 * time.Millisecond)
		}
		time.Sleep(8 * time.Millisecond)
		return sendInputs([]winINPUT{abs(up, x2, y2)})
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
	case "paste":
		return inputPaste(op)
	case "type_keys":
		return inputTypeKeys(op)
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

var lastCPUMu sync.Mutex

func defaultSysInfo() (cpu float64, memUsed, memTotal int64) {
	lastCPUMu.Lock()
	defer lastCPUMu.Unlock()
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
