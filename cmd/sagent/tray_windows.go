//go:build windows

package main

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	trayCallbackMsg     = 0x8001 // WM_APP+1
	trayCmdOpen         = 1
	trayCmdToggle       = 2
	trayCmdQuit         = 3
	trayCmdCheckUpdate  = 4
	trayCmdApplyUpdate  = 5
	trayCmdSettings     = 6
	trayCmdAutostart    = 7
	trayCmdRestartAdmin = 8

	// 2 重起動時に ensureSingleInstance から状態ウィンドウを開くよう頼むメッセージ。
	wmTrayOpenStatus = wmApp + 20

	nimAdd    = 0
	nimDelete = 2
	nimModify = 1

	nifMessage = 0x01
	nifIcon    = 0x02
	nifTip     = 0x04
	nifInfo    = 0x10
	niifInfo   = 0x01

	trayTimerID = 1

	mfString     = 0x0000
	mfSeparator  = 0x0800
	tpmRightBtn  = 0x0002
	tpmReturnCmd = 0x0100
)

type notifyIconDataW struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type wndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HBrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winMSG struct {
	HWnd    uintptr
	Message uint32
	_       uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      wPOINT
	_       uint32
}

var (
	trayMu     sync.Mutex
	trayHWnd   uintptr
	trayAgent  *Agent
	trayQuit   func()
	trayMeta   trayInfo
	trayState  string
	trayWndPrc = syscall.NewCallback(trayWndProc)
)

// startTray は通知領域のアイコンとメッセージループを別スレッドで始める。
// 戻り値の関数を呼ぶとトレイを片付けて終わる。
func startTray(a *Agent, info trayInfo, quit func()) func() {
	ready := make(chan uintptr, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		hwnd := createTrayWindow(a, info, quit)
		ready <- hwnd
		if hwnd == 0 {
			return
		}
		var msg winMSG
		for {
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
			pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
		}
	}()
	hwnd := <-ready
	if hwnd == 0 {
		return nil
	}
	return func() { pPostMessageW.Call(hwnd, wmClose, 0, 0) }
}

func createTrayWindow(a *Agent, info trayInfo, quit func()) uintptr {
	trayMu.Lock()
	trayAgent, trayQuit, trayMeta, trayState = a, quit, info, ""
	trayMu.Unlock()
	hinst, _, _ := pGetModuleHandleW.Call(0)
	className := utf16Ptr("SmcphubAgentTrayWnd")
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		LpfnWndProc:   trayWndPrc,
		HInstance:     hinst,
		HIcon:         stateHICON(statusKeyOnline, 32),
		LpszClassName: className,
	}
	if atom, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 && err != syscall.Errno(1410) {
		return 0
	}
	hwnd, _, _ := pCreateWindowExW.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(utf16Ptr("sMCPHub Agent"))),
		0, 0, 0, 0, 0, 0, 0, hinst, 0)
	if hwnd == 0 {
		return 0
	}
	trayMu.Lock()
	trayHWnd = hwnd
	trayMu.Unlock()

	key, label, _ := a.agentStatusKey()
	trayMu.Lock()
	trayState = key
	trayMu.Unlock()
	nid := notifyIconDataW{CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})), HWnd: hwnd, UID: 1,
		UFlags: nifMessage | nifIcon | nifTip, UCallbackMessage: trayCallbackMsg, HIcon: stateHICON(key, 32)}
	copy(nid.SzTip[:], windows.StringToUTF16(trayStateTip(label)))
	pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	pSetTimer.Call(hwnd, trayTimerID, 1000, 0)
	showBalloon("sMCPHub Agent", "常駐を始めました。通知領域のアイコンをクリックすると状態を表示します。")
	return hwnd
}

func currentTrayState() string {
	trayMu.Lock()
	defer trayMu.Unlock()
	if trayState == "" {
		return statusKeyOnline
	}
	return trayState
}

func showBalloon(title, text string) {
	trayMu.Lock()
	hwnd := trayHWnd
	trayMu.Unlock()
	if hwnd == 0 {
		return
	}
	nid := notifyIconDataW{CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})), HWnd: hwnd, UID: 1,
		UFlags: nifInfo | nifIcon, HIcon: stateHICON(currentTrayState(), 32), DwInfoFlags: niifInfo}
	copy(nid.SzInfoTitle[:], windows.StringToUTF16(title))
	copy(nid.SzInfo[:], windows.StringToUTF16(text))
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func removeTrayIcon(hwnd uintptr) {
	nid := notifyIconDataW{CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})), HWnd: hwnd, UID: 1}
	pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

// updateTrayState はエージェントの状態を見て、トレイアイコンの色とツールチップ、
// 開いていれば状態ウィンドウの表示を更新する。UI スレッド (タイマー) から呼ぶ。
func updateTrayState() {
	trayMu.Lock()
	a, hwnd := trayAgent, trayHWnd
	trayMu.Unlock()
	if a == nil || hwnd == 0 {
		return
	}
	key, label, _ := a.agentStatusKey()
	trayMu.Lock()
	prev := trayState
	trayState = key
	trayMu.Unlock()
	if key != prev {
		nid := notifyIconDataW{CbSize: uint32(unsafe.Sizeof(notifyIconDataW{})), HWnd: hwnd, UID: 1,
			UFlags: nifIcon | nifTip, HIcon: stateHICON(key, 32)}
		copy(nid.SzTip[:], windows.StringToUTF16(trayStateTip(label)))
		pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	}
	if statusWin.hwnd != 0 {
		refreshStatusWindow()
	}
}

func trayWndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmTrayOpenStatus:
		openStatusWindow()
		return 0
	case trayCallbackMsg:
		switch lparam {
		case wmRButtonUp:
			showTrayMenu(hwnd)
		case wmLButtonUp, wmLButtonDblClk:
			openStatusWindow()
		}
		return 0
	case wmTimer:
		if wparam == trayTimerID {
			updateTrayState()
		}
		return 0
	case wmQueryEndSession:
		// ログオフ / シャットダウンは止めない
		return 1
	case wmEndSession:
		if wparam != 0 {
			// ログオフ / シャットダウン時は常駐を終了する
			trayMu.Lock()
			q := trayQuit
			trayMu.Unlock()
			if q != nil {
				q()
			}
			removeTrayIcon(hwnd)
			pDestroyWindow.Call(hwnd)
		}
		return 0
	case wmClose:
		// 常駐の終了 (終了メニュー / quit から)。状態ウィンドウも閉じる。
		// インストーラーや Restart Manager からの WM_CLOSE でもここに来るので、
		// ウィンドウを壊すだけでなくエージェント本体 (agent.Run) も終了させる (#65, #66)。
		trayMu.Lock()
		q := trayQuit
		trayMu.Unlock()
		if q != nil {
			q()
		}
		if statusWin.hwnd != 0 {
			pDestroyWindow.Call(statusWin.hwnd)
		}
		removeTrayIcon(hwnd)
		pDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pKillTimer.Call(hwnd, trayTimerID)
		removeTrayIcon(hwnd)
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

// toggleLocalStop は一時停止 / 再開 を切り替える (トレイメニューと状態ウィンドウのボタン)。
func toggleLocalStop() {
	trayMu.Lock()
	a := trayAgent
	trayMu.Unlock()
	if a == nil {
		return
	}
	a.mu.Lock()
	a.localStop = !a.localStop
	stop := a.localStop
	a.mu.Unlock()
	if stop {
		a.CancelAll()
		showBalloon("sMCPHub Agent", "一時停止しました。画面操作は止まっています。")
	} else {
		showBalloon("sMCPHub Agent", "再開しました。")
	}
	updateTrayState()
}

func showTrayMenu(hwnd uintptr) {
	trayMu.Lock()
	a := trayAgent
	meta := trayMeta
	q := trayQuit
	trayMu.Unlock()
	label := "一時停止 (画面操作を止める)"
	if a != nil {
		a.mu.Lock()
		loc := a.localStop
		a.mu.Unlock()
		if loc {
			label = "再開する"
		}
	}
	menu, _, _ := pCreatePopupMenu.Call()
	pAppendMenuW.Call(menu, mfString, trayCmdOpen, uintptr(unsafe.Pointer(utf16Ptr("状態を開く"))))
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	pAppendMenuW.Call(menu, mfString, trayCmdSettings, uintptr(unsafe.Pointer(utf16Ptr("設定を変更 (Hub URL・再登録)"))))
	pAppendMenuW.Call(menu, mfString, trayCmdAutostart, uintptr(unsafe.Pointer(utf16Ptr(autostartButtonLabel()))))
	pAppendMenuW.Call(menu, mfString, trayCmdRestartAdmin, uintptr(unsafe.Pointer(utf16Ptr("管理者として再起動"))))
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	pAppendMenuW.Call(menu, mfString, trayCmdCheckUpdate, uintptr(unsafe.Pointer(utf16Ptr("更新を確認"))))
	if updVer := availableUpdateVersion(); updVer != "" {
		pAppendMenuW.Call(menu, mfString, trayCmdApplyUpdate, uintptr(unsafe.Pointer(utf16Ptr("アップデートを適用 ("+updVer+")"))))
	}
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	pAppendMenuW.Call(menu, mfString, trayCmdToggle, uintptr(unsafe.Pointer(utf16Ptr(label))))
	pAppendMenuW.Call(menu, mfString, trayCmdQuit, uintptr(unsafe.Pointer(utf16Ptr("終了 (エージェントを閉じる)"))))
	var pt wPOINT
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pSetForegroundWindow.Call(hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(menu, tpmReturnCmd|tpmRightBtn, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	pDestroyMenu.Call(menu)
	switch cmd {
	case trayCmdOpen:
		openStatusWindow()
	case trayCmdSettings:
		openSettingsDialog(hwnd, meta.Dir, meta.HubURL, meta.PCName)
	case trayCmdAutostart:
		toggleAutostartTask(meta.Dir)
	case trayCmdRestartAdmin:
		restartAsAdmin(hwnd, meta.Dir, q)
	case trayCmdCheckUpdate:
		checkUpdateAsync(true)
	case trayCmdApplyUpdate:
		openStatusWindow()
		confirmAndApplyUpdate(statusWin.hwnd)
	case trayCmdToggle:
		toggleLocalStop()
	case trayCmdQuit:
		if q != nil {
			q()
		}
		pPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
}
