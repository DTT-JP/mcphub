//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// 常駐 (トレイ) の状態ウィンドウ。
// モダンなモノクロ (#FAFAFA / #F0F1F3 / #1A1B1D / #5A5E66) を基調とし、
// 色差で面を区切って囲み線・絵文字・不要な装飾を排した設計。
// × で閉じても通知領域に隠れるだけで、常駐は続ける。

const (
	idStatusDot       = 201
	idStatusLabel     = 202
	idStatusSubtitle  = 203
	idLblHubKey       = 204
	idLblHubVal       = 205
	idLblPCKey        = 206
	idLblPCVal        = 207
	idLblVerKey       = 208
	idLblVerVal       = 209
	idLblContactKey   = 210
	idLblContactVal   = 211
	idLblUpdateTitle  = 212
	idLblUpdateStatus = 213
	idBtnCheckUpdate  = 214
	idBtnApplyUpdate  = 215
	idBtnToggle       = 216
	idBtnLog          = 217
	idBtnQuit         = 218
	idStatusHint      = 219
	idBtnSettings     = 220
	idBtnAutostart    = 221
	idBtnRestartAdmin = 222
	statusTimerID     = 1

	wmEraseBkgnd   = 0x0014
	mbYesNo        = 0x00000004
	mbIconQuestion = 0x00000020
	idYes          = 6
)

// winDRAWITEMSTRUCT matches Win32 tagDRAWITEMSTRUCT field order on x64.
type winDRAWITEMSTRUCT struct {
	CtlType    uint32
	CtlID      uint32
	ItemID     uint32
	ItemAction uint32
	ItemState  uint32
	_          uint32
	HwndItem   uintptr
	HDC        uintptr
	RcItem     wRECT
	ItemData   uintptr
}

type paintStruct struct {
	HDC         uintptr
	FErase      int32
	RcPaint     wRECT
	FRestore    int32
	FIncUpdate  int32
	RGBReserved [32]byte
}

var (
	pStatusFillRect   = modUser32.NewProc("FillRect")
	pStatusBeginPaint = modUser32.NewProc("BeginPaint")
	pStatusEndPaint   = modUser32.NewProc("EndPaint")

	statusWin     statusWindow
	statusWndProc = syscall.NewCallback(statusWndProcFn)
)

type statusWindow struct {
	hwnd   uintptr
	agent  *Agent
	dir    string
	hubURL string
	pcName string
	quit   func()

	dot             uintptr
	lblStatus       uintptr
	lblSubtitle     uintptr
	lblHubKey       uintptr
	lblHubVal       uintptr
	lblPCKey        uintptr
	lblPCVal        uintptr
	lblVerKey       uintptr
	lblVerVal       uintptr
	lblContactKey   uintptr
	lblContactVal   uintptr
	lblUpdTitle     uintptr
	lblUpdStatus    uintptr
	btnCheckUpdate  uintptr
	btnApplyUpdate  uintptr
	btnToggle       uintptr
	btnLog          uintptr
	btnQuit         uintptr
	btnSettings     uintptr
	btnAutostart    uintptr
	btnRestartAdmin uintptr
	lblHint         uintptr

	fontUI       uintptr
	fontSmall    uintptr
	fontSemibold uintptr
	fontTitle    uintptr

	brushBg      uintptr // #FAFAFA
	brushSurface uintptr // #F0F1F3

	colText    uint32 // #1A1B1D
	colMuted   uint32 // #5A5E66
	colAccent  uint32 // #2563EB (update available only)
	dotColor   uint32
	updIsAvail bool

	infoRect wRECT
	updRect  wRECT
}

func autostartButtonLabel() string {
	if isAutostartTaskRegistered() {
		return "自動起動を解除"
	}
	return "自動起動を登録"
}

func toggleAutostartTask(dir string) {
	action := "register-task"
	if isAutostartTaskRegistered() {
		action = "unregister-task"
	}
	if err := launchElevatedHelper(dir, action); err != nil {
		showErrorDialog("sMCPHub Agent", "自動起動の設定を変更できませんでした: "+err.Error())
	}
}

func restartAsAdmin(hwnd uintptr, dir string, quit func()) {
	if err := launchElevatedHelper(dir, "restart"); err != nil {
		showErrorDialog("sMCPHub Agent", "管理者として再起動できませんでした: "+err.Error())
		return
	}
	if !isProcessElevated() {
		if quit != nil {
			quit()
		}
		if hwnd != 0 {
			pDestroyWindow.Call(hwnd)
		}
	}
}

func statusWndProcFn(hwnd, msg, wparam, lparam uintptr) uintptr {
	s := &statusWin
	switch msg {
	case wmCommand:
		switch int(wparam & 0xffff) {
		case idBtnToggle:
			toggleLocalStop()
		case idBtnCheckUpdate:
			checkUpdateAsync(true)
			refreshStatusWindow()
		case idBtnApplyUpdate:
			confirmAndApplyUpdate(hwnd)
		case idBtnSettings:
			openSettingsDialog(hwnd, s.dir, s.hubURL, s.pcName)
		case idBtnAutostart:
			toggleAutostartTask(s.dir)
			setControlText(s.btnAutostart, autostartButtonLabel())
		case idBtnRestartAdmin:
			restartAsAdmin(hwnd, s.dir, s.quit)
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
	case wmEraseBkgnd:
		return 1
	case wmPaint:
		var ps paintStruct
		hdc, _, _ := pStatusBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		if hdc != 0 {
			var cr wRECT
			pGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&cr)))
			pStatusFillRect.Call(hdc, uintptr(unsafe.Pointer(&cr)), s.brushBg)
			pStatusFillRect.Call(hdc, uintptr(unsafe.Pointer(&s.infoRect)), s.brushSurface)
			pStatusFillRect.Call(hdc, uintptr(unsafe.Pointer(&s.updRect)), s.brushSurface)
			pStatusEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		}
		return 0
	case wmDrawItem:
		if lparam != 0 {
			dis := ptrAs[winDRAWITEMSTRUCT](lparam)
			if dis != nil && dis.CtlID == idStatusDot {
				pStatusFillRect.Call(dis.HDC, uintptr(unsafe.Pointer(&dis.RcItem)), s.brushBg)
				drawColorDot(dis.HDC, dis.RcItem, s.dotColor)
			}
		}
		return 1
	case wmCtlColorStatic:
		hdc := wparam
		pSetBkMode.Call(hdc, transparent)
		switch lparam {
		case s.lblSubtitle, s.lblHubKey, s.lblPCKey, s.lblVerKey, s.lblContactKey, s.lblHint:
			pSetTextColor.Call(hdc, uintptr(s.colMuted))
		case s.lblUpdStatus:
			if s.updIsAvail {
				pSetTextColor.Call(hdc, uintptr(s.colAccent))
			} else {
				pSetTextColor.Call(hdc, uintptr(s.colMuted))
			}
		default:
			pSetTextColor.Call(hdc, uintptr(s.colText))
		}
		switch lparam {
		case s.lblHubKey, s.lblHubVal, s.lblPCKey, s.lblPCVal, s.lblVerKey, s.lblVerVal,
			s.lblContactKey, s.lblContactVal, s.lblUpdTitle, s.lblUpdStatus:
			return s.brushSurface
		default:
			return s.brushBg
		}
	case wmClose:
		// × では終了しない。通知領域へ隠すだけ。
		pShowWindow.Call(hwnd, swHide)
		return 0
	case wmDestroy:
		pKillTimer.Call(hwnd, statusTimerID)
		s.cleanupGDI()
		s.hwnd = 0
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func (s *statusWindow) cleanupGDI() {
	for _, h := range []*uintptr{&s.fontUI, &s.fontSmall, &s.fontSemibold, &s.fontTitle, &s.brushBg, &s.brushSurface} {
		if *h != 0 {
			pDeleteObject.Call(*h)
			*h = 0
		}
	}
}

func confirmAndApplyUpdate(hwnd uintptr) {
	ver := availableUpdateVersion()
	if ver == "" {
		return
	}
	msg := fmt.Sprintf("sMCPHub Agent を %s に更新します。\nDTT-JP/mcphub Releases からダウンロードし、ハッシュ検証のうえ置き換えます。\n\n適用しますか？", ver)
	r, _, _ := pMessageBoxW.Call(hwnd,
		uintptr(unsafe.Pointer(utf16Ptr(msg))),
		uintptr(unsafe.Pointer(utf16Ptr("アップデートの確認"))),
		mbYesNo|mbIconQuestion)
	if r == idYes {
		applyUpdateAsync()
		refreshStatusWindow()
	}
}

// openStatusWindow は状態ウィンドウを開く (既に開いていれば前面へ)。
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
	className := utf16Ptr("SmcphubAgentStatusWnd")
	arrow, _, _ := pLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		Style:         csHRedraw | csVRedraw,
		LpfnWndProc:   statusWndProc,
		HInstance:     hinst,
		HIcon:         stateHICON(statusKeyOnline, 48),
		HCursor:       arrow,
		LpszClassName: className,
	}
	if atom, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 && err != syscall.Errno(1410) {
		return 0
	}

	const w96, h96 = 504, 456
	style := uint32(wsOverlapped | wsCaption | wsSysMenu)
	hwnd, _, _ := pCreateWindowExW.Call(wsExDlgModal,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("sMCPHub Agent"))),
		uintptr(style), 0, 0, w96, h96, 0, 0, hinst, 0)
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

	// Modern monochrome palette (#FAFAFA base, #F0F1F3 surface, #1A1B1D text, #5A5E66 muted)
	s.colText = rgbColor(0x1A, 0x1B, 0x1D)
	s.colMuted = rgbColor(0x5A, 0x5E, 0x66)
	s.colAccent = rgbColor(0x25, 0x63, 0xEB)
	s.brushBg, _, _ = pCreateSolidBrush.Call(uintptr(rgbColor(0xFA, 0xFA, 0xFA)))
	s.brushSurface, _, _ = pCreateSolidBrush.Call(uintptr(rgbColor(0xF0, 0xF1, 0xF3)))

	s.fontTitle = createUIFont(dpi, 15, true, "Yu Gothic UI")
	s.fontSemibold = createUIFont(dpi, 10, true, "Yu Gothic UI")
	s.fontUI = createUIFont(dpi, 10, false, "Yu Gothic UI")
	s.fontSmall = createUIFont(dpi, 9, false, "Yu Gothic UI")

	// Surface bands separated by color difference (no outer box borders).
	s.infoRect = wRECT{Left: int32(x(20)), Top: int32(x(82)), Right: int32(x(468)), Bottom: int32(x(202))}
	s.updRect = wRECT{Left: int32(x(20)), Top: int32(x(216)), Right: int32(x(468)), Bottom: int32(x(308))}

	child := uint32(wsChild | wsVisible)
	btn := child | wsTabStop | bsPushButton

	// Header band
	s.dot = createControl(hwnd, "STATIC", "", child|ssOwnerDraw, x(22), x(24), x(16), x(16), idStatusDot, 0)
	s.lblStatus = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(46), x(18), x(416), x(28), idStatusLabel, s.fontTitle)
	s.lblSubtitle = createControl(hwnd, "STATIC", s.pcName+"  |  sMCPHub Windows Agent", child|ssLeft|ssNoPrefix, x(46), x(48), x(416), x(20), idStatusSubtitle, s.fontSmall)

	// Connection info band (aligned 2-column label/value rows)
	rowY := func(i int) int { return x(96 + i*24) }
	s.lblHubKey = createControl(hwnd, "STATIC", "Hub URL", child|ssLeft|ssNoPrefix, x(36), rowY(0), x(92), x(20), idLblHubKey, s.fontSmall)
	s.lblHubVal = createControl(hwnd, "STATIC", s.hubURL, child|ssLeft|ssNoPrefix, x(132), rowY(0), x(320), x(20), idLblHubVal, s.fontUI)

	s.lblPCKey = createControl(hwnd, "STATIC", "端末名", child|ssLeft|ssNoPrefix, x(36), rowY(1), x(92), x(20), idLblPCKey, s.fontSmall)
	s.lblPCVal = createControl(hwnd, "STATIC", s.pcName, child|ssLeft|ssNoPrefix, x(132), rowY(1), x(320), x(20), idLblPCVal, s.fontUI)

	s.lblVerKey = createControl(hwnd, "STATIC", "バージョン", child|ssLeft|ssNoPrefix, x(36), rowY(2), x(92), x(20), idLblVerKey, s.fontSmall)
	s.lblVerVal = createControl(hwnd, "STATIC", agentVersion, child|ssLeft|ssNoPrefix, x(132), rowY(2), x(320), x(20), idLblVerVal, s.fontUI)

	s.lblContactKey = createControl(hwnd, "STATIC", "最終連絡", child|ssLeft|ssNoPrefix, x(36), rowY(3), x(92), x(20), idLblContactKey, s.fontSmall)
	s.lblContactVal = createControl(hwnd, "STATIC", "-", child|ssLeft|ssNoPrefix, x(132), rowY(3), x(320), x(20), idLblContactVal, s.fontUI)

	// Update band (periodic check status + direct GUI controls)
	s.lblUpdTitle = createControl(hwnd, "STATIC", "アップデート", child|ssLeft|ssNoPrefix, x(36), x(228), x(140), x(20), idLblUpdateTitle, s.fontSemibold)
	s.lblUpdStatus = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(36), x(250), x(416), x(20), idLblUpdateStatus, s.fontSmall)
	s.btnCheckUpdate = createControl(hwnd, "BUTTON", "今すぐ確認", btn, x(36), x(274), x(108), x(26), idBtnCheckUpdate, s.fontSmall)
	s.btnApplyUpdate = createControl(hwnd, "BUTTON", "アップデート適用", btn, x(152), x(274), x(136), x(26), idBtnApplyUpdate, s.fontSmall)

	// Primary action bar
	s.btnToggle = createControl(hwnd, "BUTTON", "一時停止する", btn, x(20), x(322), x(132), x(30), idBtnToggle, s.fontUI)
	s.btnLog = createControl(hwnd, "BUTTON", "ログを開く", btn, x(160), x(322), x(106), x(30), idBtnLog, s.fontUI)
	s.btnQuit = createControl(hwnd, "BUTTON", "終了", btn, x(372), x(322), x(96), x(30), idBtnQuit, s.fontUI)

	// Secondary management bar (#4 / #10)
	s.btnSettings = createControl(hwnd, "BUTTON", "設定を変更", btn, x(20), x(360), x(124), x(28), idBtnSettings, s.fontSmall)
	s.btnAutostart = createControl(hwnd, "BUTTON", autostartButtonLabel(), btn, x(152), x(360), x(132), x(28), idBtnAutostart, s.fontSmall)
	s.btnRestartAdmin = createControl(hwnd, "BUTTON", "管理者として再起動", btn, x(292), x(360), x(176), x(28), idBtnRestartAdmin, s.fontSmall)

	hint := "× で閉じても通知領域に常駐します（更新確認は6時間ごと・DTT-JP/mcphub）。"
	if !isProcessElevated() {
		hint = "現在は標準権限で動作中。管理者コマンドは使えません。"
	}
	s.lblHint = createControl(hwnd, "STATIC", hint,
		child|ssLeft|ssNoPrefix, x(20), x(398), x(452), x(18), idStatusHint, s.fontSmall)

	pSetTimer.Call(hwnd, statusTimerID, 1000, 0)
}

func refreshStatusWindow() {
	s := &statusWin
	if s.hwnd == 0 || s.agent == nil {
		return
	}
	key, label, last := s.agent.agentStatusKey()
	setControlText(s.lblStatus, label)
	setControlText(s.lblContactVal, formatContactTime(last, s.agent.now()))
	// 版の表示 (Hub 版と互換下限より古い場合の警告) (#30)
	verText := agentVersion
	if hubVer, minAgent := s.agent.hubVersionInfo(); hubVer != "" {
		verText += " / Hub v" + strings.TrimPrefix(hubVer, "v")
		if s.agent.agentVersionOutdated() {
			verText += "  ⚠ 要更新 (最小 v" + strings.TrimPrefix(minAgent, "v") + ")"
		}
	}
	setControlText(s.lblVerVal, verText)
	setControlText(s.btnToggle, statusToggleLabel(key == statusKeyPaused))
	switch key {
	case statusKeyOnline:
		s.dotColor = rgbColor(0x16, 0xA3, 0x4A) // #16A34A
	case statusKeyPaused:
		s.dotColor = rgbColor(0xD9, 0x77, 0x06) // #D97706
	default:
		s.dotColor = rgbColor(0x64, 0x74, 0x8B) // #64748B
	}
	pInvalidateRect.Call(s.dot, 0, 1)

	updSummary, canApply, isBusy, isAvail := updateStatusSnapshot()
	prevAvail := s.updIsAvail
	s.updIsAvail = isAvail
	setControlText(s.lblUpdStatus, updSummary)
	if isBusy {
		pEnableWindow.Call(s.btnCheckUpdate, 0)
		pEnableWindow.Call(s.btnApplyUpdate, 0)
	} else {
		pEnableWindow.Call(s.btnCheckUpdate, 1)
		if canApply {
			pEnableWindow.Call(s.btnApplyUpdate, 1)
		} else {
			pEnableWindow.Call(s.btnApplyUpdate, 0)
		}
	}
	if prevAvail != isAvail {
		pInvalidateRect.Call(s.lblUpdStatus, 0, 1)
	}
}

// shellExecute は既定のアプリを開く。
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

// openLogFile は agent.log を既定のテキストエディタで開く。
func openLogFile(dir string) {
	p := filepath.Join(dir, "agent.log")
	if _, err := os.Stat(p); err != nil {
		_ = writeSecretFile(p, nil)
	}
	if err := shellExecute("open", p, "", dir, swShowNormal); err != nil {
		_ = shellExecute("open", "notepad.exe", `"`+p+`"`, dir, swShowNormal)
	}
}
