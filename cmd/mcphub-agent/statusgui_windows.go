//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// 常駐 (トレイ) の状態ウィンドウ。
// トレイアイコンの左クリック / ダブルクリック、または右クリックメニューの「状態を開く」で開く。
// × で閉じても通知領域に隠れるだけで、常駐は続ける。

const (
	idStatusDot      = 201
	idStatusLabel    = 202
	idStatusHub      = 203
	idStatusPC       = 204
	idStatusVersion  = 205
	idStatusContact  = 206
	idStatusHint     = 207
	idBtnToggle      = 210
	idBtnUpdate      = 211
	idBtnLog         = 212
	idBtnQuit        = 213
	statusTimerID    = 1
)

type winDRAWITEMSTRUCT struct {
	CtlType    uint32
	CtlID      uint32
	ItemID     uint32
	ItemState  uint32
	ItemAction uint32
	_          uint32
	HwndItem   uintptr
	HDC        uintptr
	RcItem     wRECT
	ItemData   uintptr
}

type statusWindow struct {
	hwnd       uintptr
	agent      *Agent
	dir        string
	hubURL     string
	pcName     string
	quit       func()

	dot        uintptr
	lblStatus  uintptr
	lblHub     uintptr
	lblPC      uintptr
	lblVer     uintptr
	lblContact uintptr
	lblHint    uintptr
	btnToggle  uintptr
	btnUpdate  uintptr
	btnLog     uintptr
	btnQuit    uintptr

	fontUI   uintptr
	fontBold uintptr
	bgBrush  uintptr
	dotColor uint32
}

var (
	statusWin     statusWindow
	statusWndProc = syscall.NewCallback(statusWndProcFn)
)

func statusWndProcFn(hwnd, msg, wparam, lparam uintptr) uintptr {
	s := &statusWin
	switch msg {
	case wmCommand:
		switch int(wparam & 0xffff) {
		case idBtnToggle:
			toggleLocalStop()
		case idBtnUpdate:
			openUpdater(s.dir)
		case idBtnLog:
			openLogFile(s.dir)
		case idBtnQuit:
			if s.quit != nil {
				s.quit()
			}
			pDestroyWindow.Call(hwnd)
		}
		return 0
	case wmTimer:
		refreshStatusWindow()
		return 0
	case wmDrawItem:
		if lparam != 0 {
			dis := ptrAs[winDRAWITEMSTRUCT](lparam)
			if dis != nil {
				drawColorDot(dis.HDC, dis.RcItem, s.dotColor)
			}
		}
		return 1
	case wmCtlColorStatic:
		hdc := wparam
		pSetBkMode.Call(hdc, transparent)
		if lparam == s.lblHint {
			pSetTextColor.Call(hdc, uintptr(getSysColor(colorGrayText)))
		}
		return s.bgBrush
	case wmClose:
		// × では終了しない。通知領域へ隠すだけ。
		pShowWindow.Call(hwnd, swHide)
		return 0
	case wmDestroy:
		pKillTimer.Call(hwnd, statusTimerID)
		if s.fontUI != 0 {
			pDeleteObject.Call(s.fontUI)
			s.fontUI = 0
		}
		if s.fontBold != 0 {
			pDeleteObject.Call(s.fontBold)
			s.fontBold = 0
		}
		s.hwnd = 0
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

// openStatusWindow は状態ウィンドウを開く (既に開いていれば前面へ)。
// UI スレッド (トレイのメッセージループ) から呼ばれる。
func openStatusWindow() {
	if statusWin.hwnd != 0 {
		pShowWindow.Call(statusWin.hwnd, swShow)
		pShowWindow.Call(statusWin.hwnd, swRestore)
		pSetForegroundWindow.Call(statusWin.hwnd)
		refreshStatusWindow()
		return
	}
	trayMu.Lock()
	a, meta, quit := trayAgent, trayMeta, trayQuit
	trayMu.Unlock()
	if a == nil {
		return
	}
	createStatusWindow(a, meta, quit)
}

func createStatusWindow(a *Agent, meta trayInfo, quit func()) uintptr {
	s := &statusWin
	s.agent = a
	s.dir = meta.Dir
	s.hubURL = meta.HubURL
	s.pcName = meta.PCName
	s.quit = quit

	hinst, _, _ := pGetModuleHandleW.Call(0)
	className := utf16Ptr("McphubAgentStatusWnd")
	arrow, _, _ := pLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		Style:         csHRedraw | csVRedraw,
		LpfnWndProc:   statusWndProc,
		HInstance:     hinst,
		HIcon:         stateHICON(statusKeyOnline, 48),
		HCursor:       arrow,
		HBrBackground: colorWindow + 1, // COLOR_WINDOW + 1
		LpszClassName: className,
	}
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	const w96, h96 = 470, 322
	style := uint32(wsOverlapped | wsCaption | wsSysMenu | wsVisible)
	hwnd, _, _ := pCreateWindowExW.Call(wsExDlgModal,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("MCP Hub Agent — 状態"))),
		uintptr(style), 0, 0, 470, 322, 0, 0, hinst, 0)
	if hwnd == 0 {
		return 0
	}
	s.hwnd = hwnd
	centerOnPrimary(hwnd, w96, h96)
	s.buildControls()
	dpi := windowDPI(hwnd)
	if hicon := stateHICON(statusKeyOnline, dp(48, dpi)); hicon != 0 {
		pSendMessageW.Call(hwnd, 0x0080 /*WM_SETICON*/, 1 /*ICON_BIG*/, hicon)
	}
	refreshStatusWindow()
	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)
	return hwnd
}

func (s *statusWindow) buildControls() {
	hwnd := s.hwnd
	dpi := windowDPI(hwnd)
	x := func(v int) int { return dp(v, dpi) }
	s.bgBrush = getSysColorBrush(colorWindow)
	s.fontUI = createUIFont(dpi, 10, false, "Yu Gothic UI")
	s.fontBold = createUIFont(dpi, 15, true, "Yu Gothic UI")

	child := uint32(wsChild | wsVisible)
	s.dot = createControl(hwnd, "STATIC", "", child|ssOwnerDraw, x(20), x(20), x(26), x(26), idStatusDot, 0)
	s.lblStatus = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(56), x(20), x(380), x(30), idStatusLabel, s.fontBold)
	hub, pc, ver := statusInfoLines(s.hubURL, s.pcName)
	s.lblHub = createControl(hwnd, "STATIC", hub, child|ssLeft|ssNoPrefix, x(22), x(62), x(430), x(22), idStatusHub, s.fontUI)
	s.lblPC = createControl(hwnd, "STATIC", pc, child|ssLeft|ssNoPrefix, x(22), x(88), x(430), x(22), idStatusPC, s.fontUI)
	s.lblVer = createControl(hwnd, "STATIC", ver, child|ssLeft|ssNoPrefix, x(22), x(114), x(430), x(22), idStatusVersion, s.fontUI)
	s.lblContact = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(22), x(140), x(430), x(22), idStatusContact, s.fontUI)

	btn := child | wsTabStop | bsPushButton
	s.btnToggle = createControl(hwnd, "BUTTON", "一時停止する", btn, x(20), x(190), x(118), x(34), idBtnToggle, s.fontUI)
	s.btnUpdate = createControl(hwnd, "BUTTON", "更新を確認", btn, x(146), x(190), x(100), x(34), idBtnUpdate, s.fontUI)
	s.btnLog = createControl(hwnd, "BUTTON", "ログを開く", btn, x(254), x(190), x(92), x(34), idBtnLog, s.fontUI)
	s.btnQuit = createControl(hwnd, "BUTTON", "終了", btn, x(354), x(190), x(72), x(34), idBtnQuit, s.fontUI)
	s.lblHint = createControl(hwnd, "STATIC", "× で閉じても通知領域に常駐します（右クリックで停止・終了）。",
		child|ssLeft|ssNoPrefix, x(22), x(240), x(430), x(20), idStatusHint, s.fontUI)
	pSetTimer.Call(hwnd, statusTimerID, 1000, 0)
}

func refreshStatusWindow() {
	s := &statusWin
	if s.hwnd == 0 || s.agent == nil {
		return
	}
	key, label, last := s.agent.agentStatusKey()
	setControlText(s.lblStatus, label)
	setControlText(s.lblContact, formatContactTime(last, s.agent.now()))
	setControlText(s.btnToggle, statusToggleLabel(key == statusKeyPaused))
	switch key {
	case statusKeyOnline:
		s.dotColor = rgbColor(0x10, 0xB9, 0x81) // #10B981
	case statusKeyPaused:
		s.dotColor = rgbColor(0xF5, 0x9E, 0x0B) // #F59E0B
	default:
		s.dotColor = rgbColor(0x64, 0x74, 0x8B) // #64748B
	}
	pInvalidateRect.Call(s.dot, 0, 1)
}

// shellExecute は既定のアプリや PowerShell を開く。
func shellExecute(verb, file, args, dir string, show int) error {
	ptr := func(s string) uintptr {
		if s == "" {
			return 0
		}
		return uintptr(unsafe.Pointer(utf16Ptr(s)))
	}
	r, _, _ := pShellExecuteW.Call(0, ptr(verb), ptr(file), ptr(args), ptr(dir), uintptr(show))
	if r <= 32 {
		return fmt.Errorf("ShellExecuteW に失敗しました (%d)", r)
	}
	return nil
}

// openUpdater は「更新を確認」ボタン。update.ps1 があれば実行し (最新か確認して必要なら更新)、
// 無ければ最新リリースのページを開く。
func openUpdater(dir string) {
	script := filepath.Join(dir, "update.ps1")
	if _, err := os.Stat(script); err == nil {
		args := `-NoProfile -ExecutionPolicy Bypass -File "` + script + `" -NoPause`
		if err := shellExecute("open", "powershell.exe", args, dir, swShowNormal); err == nil {
			return
		}
	}
	_ = shellExecute("open", "https://github.com/DTT-JP/mcphub/releases/latest", "", dir, swShowNormal)
}

// openLogFile は agent.log を既定のテキストエディタで開く。
func openLogFile(dir string) {
	p := filepath.Join(dir, "agent.log")
	if _, err := os.Stat(p); err != nil {
		_ = os.WriteFile(p, []byte{}, 0o600)
	}
	if err := shellExecute("open", p, "", dir, swShowNormal); err != nil {
		_ = shellExecute("open", "notepad.exe", `"`+p+`"`, dir, swShowNormal)
	}
}
