//go:build windows

package main

// Pure-Go (CGO-free) AI actor overlay: a click-through, non-activating, topmost
// layered window showing a subtle accent border + label while AI-attributed
// input is being sent. Uses Win32 via golang.org/x/sys/windows.

import (
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                    = windows.NewLazySystemDLL("user32.dll")
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	procRegisterClassExW      = user32.NewProc("RegisterClassExW")
	procCreateWindowExW       = user32.NewProc("CreateWindowExW")
	procShowWindow            = user32.NewProc("ShowWindow")
	procSetWindowPos          = user32.NewProc("SetWindowPos")
	procSetLayeredWindowAttrs = user32.NewProc("SetLayeredWindowAttributes")
	procDefWindowProcW        = user32.NewProc("DefWindowProcW")
	procPeekMessageW          = user32.NewProc("PeekMessageW")
	procTranslateMessage      = user32.NewProc("TranslateMessage")
	procDispatchMessageW      = user32.NewProc("DispatchMessageW")
	procSetWindowTextW        = user32.NewProc("SetWindowTextW")
	procGetSystemMetrics      = user32.NewProc("GetSystemMetrics")
	procGetModuleHandleW      = kernel32.NewProc("GetModuleHandleW")
)

const (
	ovExLayered      = 0x00080000
	ovExTransparent  = 0x00000020
	ovExTopmost      = 0x00000008
	ovExNoActivate   = 0x08000000
	ovExToolWindow   = 0x00000080
	ovWsPopup        = 0x80000000
	ovWsChild        = 0x40000000
	ovWsVisible      = 0x10000000
	ovLwaAlpha       = 0x00000002
	ovSwShowNoActive = 4
	ovSwHide         = 0
	ovHwndTopmost    = ^uintptr(0)
	ovSwpNoActivate  = 0x0010
	ovSwpShowWindow  = 0x0040
	ovSmCxScreen     = 0
	ovSmCyScreen     = 1
	ovWmDestroy      = 0x0002
)

type ovWndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type actorOverlayWin struct {
	once  sync.Once
	mu    sync.Mutex
	hwnd  uintptr
	label uintptr
	ready chan struct{}
	slot  *overlaySlot
	ok    bool

	// UI-loop-thread-only state used to skip redundant window updates (a
	// repeated SetWindowPos/SetWindowTextW on the layered topmost window can
	// make the overlay flicker/blink the cursor while input jobs run).
	shown   bool
	shownLb string
	shownRc ovRect
	hasRect bool
}

type ovMsg struct {
	Hwnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      struct{ X, Y int32 }
}

var (
	ovWin     actorOverlayWin
	ovWndProc = syscall.NewCallback(overlayWndProc)
)

func overlayWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == ovWmDestroy {
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

func (o *actorOverlayWin) supported() bool {
	o.init()
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.ok
}

func (o *actorOverlayWin) init() {
	o.once.Do(func() {
		o.ready = make(chan struct{})
		o.slot = newOverlaySlot()
		go o.uiLoop()
		<-o.ready
	})
}

func (o *actorOverlayWin) uiLoop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	className, _ := syscall.UTF16PtrFromString("SuzumeActorOverlay")
	title, _ := syscall.UTF16PtrFromString("AI")
	hInst, _, _ := procGetModuleHandleW.Call(0)
	var wc ovWndClassExW
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	wc.lpfnWndProc = ovWndProc
	wc.hInstance = hInst
	wc.lpszClassName = className
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	exStyle := uintptr(ovExLayered | ovExTransparent | ovExTopmost | ovExNoActivate | ovExToolWindow)
	style := uintptr(ovWsPopup | ovWsVisible)
	hwnd, _, _ := procCreateWindowExW.Call(exStyle, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(title)), style,
		0, 0, 120, 24, 0, 0, hInst, 0)
	if hwnd == 0 {
		close(o.ready)
		return
	}
	staticName, _ := syscall.UTF16PtrFromString("STATIC")
	labelText, _ := syscall.UTF16PtrFromString("AI")
	child, _, _ := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(staticName)), uintptr(unsafe.Pointer(labelText)),
		uintptr(ovWsChild|ovWsVisible), 4, 2, 112, 20, hwnd, 0, hInst, 0)
	procSetLayeredWindowAttrs.Call(hwnd, 0, 120, ovLwaAlpha)
	o.mu.Lock()
	o.hwnd, o.label, o.ok = hwnd, child, true
	o.mu.Unlock()
	procShowWindow.Call(hwnd, ovSwHide)
	close(o.ready)

	var msg ovMsg
	for {
		for {
			r, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0, 1)
			if r == 0 {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
		select {
		case <-o.slot.notify:
			// 最新コマンド 1 個だけを適用する (hide が消えない)。
			for {
				c, ok := o.slot.take()
				if !ok {
					break
				}
				o.apply(c)
			}
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func (o *actorOverlayWin) apply(c overlayCmd) {
	o.mu.Lock()
	hwnd, child := o.hwnd, o.label
	o.mu.Unlock()
	if hwnd == 0 {
		return
	}
	if !c.show {
		if o.shown {
			procShowWindow.Call(hwnd, ovSwHide)
			o.shown = false
		}
		return
	}
	x, y, w, h := 0, 0, 0, 0
	var rc ovRect
	hasRect := false
	if c.rect != nil && c.rect.W > 0 && c.rect.H > 0 {
		rc = *c.rect
		hasRect = true
		x, y, w, h = c.rect.X-2, c.rect.Y-2, c.rect.W+4, c.rect.H+4
	} else {
		sw, _, _ := procGetSystemMetrics.Call(ovSmCxScreen)
		sh, _, _ := procGetSystemMetrics.Call(ovSmCyScreen)
		w, h = int(sw), int(sh)
	}
	// 既に同じラベル・同じ矩形で表示中なら何もしない (無駄な SetWindowPos/再描画を避ける)
	if o.shown && o.shownLb == c.label && o.hasRect == hasRect && (!hasRect || o.shownRc == rc) {
		return
	}
	if o.shownLb != c.label {
		text, _ := syscall.UTF16PtrFromString(c.label)
		if child != 0 {
			procSetWindowTextW.Call(child, uintptr(unsafe.Pointer(text)))
		}
		o.shownLb = c.label
	}
	procSetWindowPos.Call(hwnd, ovHwndTopmost, uintptr(x), uintptr(y), uintptr(w), uintptr(h), ovSwpNoActivate|ovSwpShowWindow)
	if !o.shown {
		procShowWindow.Call(hwnd, ovSwShowNoActive)
	}
	o.shown, o.shownRc, o.hasRect = true, rc, hasRect
}

func (o *actorOverlayWin) show(label string, rect *ovRect) {
	o.init()
	// Never block the job goroutine if the UI loop is busy/stalled; the slot keeps
	// the latest command so a later hide always replaces a stale show.
	o.slot.post(overlayCmd{show: true, label: label, rect: rect})
}

func (o *actorOverlayWin) hide() {
	o.init()
	o.slot.post(overlayCmd{show: false})
}

func newOverlayImpl() overlayImpl { return &ovWin }
