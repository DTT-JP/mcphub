//go:build windows

package main

import (
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Hub URL・端末名の変更と再登録を行う小さなネイティブ Win32 ダイアログ。

const (
	idSetTitle    = 400
	idSetURLLbl   = 401
	idSetURLEdit  = 402
	idSetNameLbl  = 403
	idSetNameEdit = 404
	idSetHint     = 405
	idSetBtnOK    = 410
	idSetBtnClose = 411

	esAutoHScroll = 0x0080
)

type settingsDialog struct {
	hwnd      uintptr
	dir       string
	hubURL    string
	pcName    string
	submitted bool

	editURL  uintptr
	editName uintptr

	fontUI    uintptr
	fontBold  uintptr
	fontSmall uintptr
	brushBg   uintptr
}

var (
	settingsDlg     settingsDialog
	settingsWndProc = syscall.NewCallback(settingsWndProcFn)
	// settingsDialogOpen は設定ダイアログの単一インスタンスガード。
	// 二重クリック等で showSettingsModal が並行に走り、グローバルな settingsDlg を
	// 壊す (クラッシュ・フリーズ) のを防ぐ。
	settingsDialogOpen atomic.Bool
)

func settingsWndProcFn(hwnd, msg, wparam, lparam uintptr) uintptr {
	s := &settingsDlg
	switch msg {
	case wmCommand:
		if int(wparam>>16) != bnClicked {
			return 0
		}
		switch int(wparam & 0xffff) {
		case idSetBtnOK:
			rawURL := strings.TrimSpace(getControlText(s.editURL))
			base, err := validHubURL(rawURL)
			if err != nil {
				pMessageBoxW.Call(hwnd,
					uintptr(unsafe.Pointer(utf16Ptr(err.Error()))),
					uintptr(unsafe.Pointer(utf16Ptr("sMCPHub Agent"))),
					mbIconWarning)
				return 0
			}
			pc := strings.TrimSpace(getControlText(s.editName))
			if pc == "" {
				pc, _ = os.Hostname()
			}
			if pc == "" {
				pc = "windows-pc"
			}
			s.hubURL = base
			s.pcName = pc
			s.submitted = true
			pDestroyWindow.Call(hwnd)
		case idSetBtnClose:
			s.submitted = false
			pDestroyWindow.Call(hwnd)
		}
		return 0
	case wmCtlColorStatic:
		hdc := wparam
		pSetBkMode.Call(hdc, transparent)
		pSetTextColor.Call(hdc, uintptr(rgbColor(0x1A, 0x1B, 0x1D)))
		return s.brushBg
	case wmClose:
		s.submitted = false
		pDestroyWindow.Call(hwnd)
		return 0
	case 0x0040 /* DM_GETDEFID */ :
		// 素の CreateWindowExW ウィンドウでは DefWindowProc が DM_GETDEFID に
		// 応えないため、IsDialogMessageW の Enter 判定用に既定ボタン
		// (idSetBtnOK = 「登録画面を開く」) を明示的に返す。
		return (0x534B /* DC_HASDEFID */ << 16) | idSetBtnOK
	case wmDestroy:
		for _, h := range []*uintptr{&s.fontUI, &s.fontBold, &s.fontSmall, &s.brushBg} {
			if *h != 0 {
				pDeleteObject.Call(*h)
				*h = 0
			}
		}
		s.hwnd = 0
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func launchPairWithURL(dir, hubURL, pcName string) error {
	args := []string{"-pair", quoteWinArg(hubURL), "-name", quoteWinArg(pcName)}
	if !isProcessElevated() {
		return relaunchElevated(dir, args...)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	full := "-dir " + quoteWinArg(dir) + " " + strings.Join(args, " ")
	return shellExecute("open", exe, full, dir, swShowNormal)
}

func showSettingsModal(dir, curURL, curName, hint string) (submitted bool, hubURL, pcName string) {
	// 単一インスタンスガード: すでに開いていれば何もしない。
	if !settingsDialogOpen.CompareAndSwap(false, true) {
		return false, "", ""
	}
	defer settingsDialogOpen.Store(false)
	if curName == "" {
		curName, _ = os.Hostname()
	}
	if strings.TrimSpace(hint) == "" {
		hint = "「登録画面を開く」を押すとペアリングコードを発行し、完了後に常駐を再起動します。"
	}
	s := &settingsDlg
	*s = settingsDialog{dir: dir, hubURL: curURL, pcName: curName}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hinst, _, _ := pGetModuleHandleW.Call(0)
	className := utf16Ptr("SmcphubAgentSettingsWnd")
	arrow, _, _ := pLoadCursorW.Call(0, idcArrow)
	s.brushBg, _, _ = pCreateSolidBrush.Call(uintptr(rgbColor(0xFA, 0xFA, 0xFA)))
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		Style:         csHRedraw | csVRedraw,
		LpfnWndProc:   settingsWndProc,
		HInstance:     hinst,
		HIcon:         stateHICON(statusKeyOnline, 48),
		HCursor:       arrow,
		HBrBackground: s.brushBg,
		LpszClassName: className,
	}
	if atom, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 && err != syscall.Errno(1410) {
		return false, "", ""
	}

	const w96, h96 = 460, 282
	style := uint32(wsOverlapped | wsCaption | wsSysMenu)
	hwnd, _, _ := pCreateWindowExW.Call(wsExDlgModal,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("sMCPHub Agent - 設定・登録"))),
		uintptr(style), 0, 0, w96, h96, 0, 0, hinst, 0)
	if hwnd == 0 {
		return false, "", ""
	}
	s.hwnd = hwnd
	centerOnPrimary(hwnd, w96, h96)
	dpi := windowDPI(hwnd)
	x := func(v int) int { return dp(v, dpi) }

	s.fontBold = createUIFont(dpi, 11, true, "Yu Gothic UI")
	s.fontUI = createUIFont(dpi, 10, false, "Yu Gothic UI")
	s.fontSmall = createUIFont(dpi, 9, false, "Yu Gothic UI")

	child := uint32(wsChild | wsVisible)
	editStyle := child | wsTabStop | wsBorder | esAutoHScroll
	btn := child | wsTabStop | bsPushButton

	createControl(hwnd, "STATIC", "Hub 接続設定・端末の再登録", child|ssLeft|ssNoPrefix, x(20), x(16), x(404), x(24), idSetTitle, s.fontBold)
	createControl(hwnd, "STATIC", "Hub URL (https://...)", child|ssLeft|ssNoPrefix, x(20), x(48), x(404), x(18), idSetURLLbl, s.fontSmall)
	s.editURL = createControl(hwnd, "EDIT", curURL, editStyle, x(20), x(68), x(404), x(26), idSetURLEdit, s.fontUI)

	createControl(hwnd, "STATIC", "端末名 (PC 名)", child|ssLeft|ssNoPrefix, x(20), x(104), x(404), x(18), idSetNameLbl, s.fontSmall)
	s.editName = createControl(hwnd, "EDIT", curName, editStyle, x(20), x(124), x(404), x(26), idSetNameEdit, s.fontUI)

	createControl(hwnd, "STATIC", hint,
		child|ssLeft|ssNoPrefix, x(20), x(156), x(420), x(44), idSetHint, s.fontSmall)

	createControl(hwnd, "BUTTON", "登録画面を開く", btn|bsDefPushButton, x(216), x(208), x(120), x(30), idSetBtnOK, s.fontUI)
	createControl(hwnd, "BUTTON", "キャンセル", btn, x(344), x(208), x(80), x(30), idSetBtnClose, s.fontUI)

	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)

	var msg winMSG
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		// IsDialogMessageW で Enter → 既定ボタン (idSetBtnOK)、Tab → 次へ移動、
		// Esc → WM_CLOSE を処理する。無いと EDIT に Enter が WM_CHAR '\r' と
		// して渡りエラー音になる。
		if r, _, _ := pIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&msg))); r != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	return s.submitted, s.hubURL, s.pcName
}

// openSettingsDialog は状態画面・トレイから設定変更／再登録ダイアログを開く。
func openSettingsDialog(_ uintptr, dir, curURL, curName string) {
	go func() {
		ok, url, name := showSettingsModal(dir, curURL, curName, "")
		if !ok {
			return
		}
		if err := launchPairWithURL(dir, url, name); err != nil {
			showErrorDialog("sMCPHub Agent", "登録画面を開けませんでした: "+err.Error())
		}
	}()
}

// runInitialPairPrompt は未登録起動時 (または失効・再登録時) に同期で設定ダイアログを出し、
// 登録処理を開始できたら true を返す。notes を渡すとダイアログの案内文を差し替える
// (旧版からの移行・ノード失効の説明など)。
func runInitialPairPrompt(dir, curURL, curName string, notes ...string) bool {
	hint := ""
	if len(notes) > 0 {
		hint = notes[0]
	}
	ok, url, name := showSettingsModal(dir, curURL, curName, hint)
	if !ok {
		return false
	}
	if err := launchPairWithURL(dir, url, name); err != nil {
		showErrorDialog("sMCPHub Agent", "登録画面を開けませんでした: "+err.Error())
		return false
	}
	return true
}
