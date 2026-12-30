//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// -pair のネイティブ Win32 画面 (コンソール無し / -H=windowsgui)。
// Suzume Node Protocol v0.2 で端末を登録する:
//  1. discovery と signed_bundle を fail-closed で検証
//  2. POST /node/v0/pair → 確認コード (Crockford XXXX-XXXX) と pairing_id を大きく表示
//  3. 持ち主が `shubctl snp approve <pairing_id> <code>` で承認 (10分以内)
//  4. 承認後に config.json と snp_state.json を保存し、node_id を表示して
//     常駐 (スケジュールタスク sMCPHub-Agent または sagent.exe) を自動で開始する。

const (
	idPairHead    = 300
	idPairUrl     = 301
	idPairName    = 302
	idPairHint    = 303
	idPairCode    = 304
	idPairStatus  = 305
	idPairNote    = 306
	idPairCmdHint = 307
	idPairIDLbl   = 308
	idPairNodeLbl = 309
	idBtnCopyCode = 310
	idBtnCopyCmd  = 311
	idBtnCancel   = 312

	wmPairApproved   = wmApp + 10
	wmPairExpired    = wmApp + 11
	wmPairFailed     = wmApp + 12
	wmPairReady      = wmApp + 13
	wmPairDaemonDone = wmApp + 14

	pairTimerNote  = 2
	pairTimerClose = 3
)

type pairWindow struct {
	hwnd     uintptr
	dir      string
	hubURL   string
	pcName   string
	cfgPath  string
	cancel   context.CancelFunc
	exitCode int
	approved bool

	lblUrl, lblName, lblCode, lblStatus, lblNote, lblCmdHint, lblPairing, lblNode uintptr
	btnCopy, btnCopyCmd, btnCancel                                                uintptr

	fontUI, fontBold, fontCode, fontNote uintptr
	bgBrush, whiteBrush                  uintptr

	mu        sync.Mutex
	code      string
	pairingID string
	nodeID    string
	failMsg   string
	daemonErr string
}

var (
	pairWin     pairWindow
	pairWndProc = syscall.NewCallback(pairWndProcFn)
)

func (s *pairWindow) setFail(msg string) {
	s.mu.Lock()
	s.failMsg = msg
	s.mu.Unlock()
}

func (s *pairWindow) getFail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failMsg
}

func (s *pairWindow) setDaemonErr(msg string) {
	s.mu.Lock()
	s.daemonErr = msg
	s.mu.Unlock()
}

func (s *pairWindow) getDaemonErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.daemonErr
}

func (s *pairWindow) setPairing(code, pairingID string) {
	s.mu.Lock()
	s.code, s.pairingID = code, pairingID
	s.mu.Unlock()
}

func (s *pairWindow) pairingInfo() (code, pairingID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code, s.pairingID
}

func (s *pairWindow) setNodeID(id string) {
	s.mu.Lock()
	s.nodeID = id
	s.mu.Unlock()
}

func (s *pairWindow) getNodeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeID
}

func (s *pairWindow) showNote(text string) {
	setControlText(s.lblNote, text)
	pKillTimer.Call(s.hwnd, pairTimerNote)
	pSetTimer.Call(s.hwnd, pairTimerNote, 2500, 0)
}

func pairWndProcFn(hwnd, msg, wparam, lparam uintptr) uintptr {
	s := &pairWin
	switch msg {
	case wmCommand:
		if int(wparam>>16) != bnClicked {
			return 0
		}
		switch int(wparam & 0xffff) {
		case idBtnCopyCode:
			code, _ := s.pairingInfo()
			if code == "" {
				s.showNote("確認コードはまだ取得できていません")
				return 0
			}
			if err := clipboardSetText(code); err == nil {
				s.showNote("コードをコピーしました ✓")
			} else {
				s.showNote("コピーできませんでした: " + asJobError(err).Message)
			}
		case idBtnCopyCmd:
			code, id := s.pairingInfo()
			if err := clipboardSetText(approveCommand(id, code)); err == nil {
				s.showNote("承認コマンドをコピーしました ✓")
			} else {
				s.showNote("コピーできませんでした: " + asJobError(err).Message)
			}
		case idBtnCancel:
			if s.approved {
				return 0
			}
			s.exitCode = 1
			if s.cancel != nil {
				s.cancel()
			}
			pDestroyWindow.Call(hwnd)
		}
		return 0
	case wmTimer:
		switch wparam {
		case pairTimerNote:
			pKillTimer.Call(hwnd, pairTimerNote)
			setControlText(s.lblNote, "")
		case pairTimerClose:
			pKillTimer.Call(hwnd, pairTimerClose)
			pDestroyWindow.Call(hwnd)
		}
		return 0
	case wmCtlColorStatic:
		hdc := wparam
		if lparam == s.lblCode {
			pSetBkMode.Call(hdc, 2 /*OPAQUE*/)
			pSetBkColor.Call(hdc, uintptr(rgbColor(0xff, 0xff, 0xff)))
			return s.whiteBrush
		}
		pSetBkMode.Call(hdc, transparent)
		if lparam == s.lblNote || lparam == s.lblCmdHint || lparam == s.lblPairing || lparam == s.lblNode {
			pSetTextColor.Call(hdc, uintptr(getSysColor(colorGrayText)))
		}
		return s.bgBrush
	case wmPairReady:
		code, id := s.pairingInfo()
		setControlText(s.lblCode, code)
		setControlText(s.lblPairing, "pairing_id: "+id)
		setControlText(s.lblCmdHint, "承認コマンド: "+approveCommand(id, code))
		enableControl(s.btnCopy, true)
		enableControl(s.btnCopyCmd, true)
		return 0
	case wmPairApproved:
		s.approved = true
		s.exitCode = 0
		nodeID := s.getNodeID()
		status := pairStatusApproved()
		if nodeID != "" {
			status += "  (node_id: " + nodeID + ")"
		}
		setControlText(s.lblStatus, status+"  常駐を開始しています…")
		if nodeID != "" {
			setControlText(s.lblNode, "node_id: "+nodeID)
		}
		enableControl(s.btnCopy, false)
		enableControl(s.btnCopyCmd, false)
		enableControl(s.btnCancel, false)
		// 常駐の起動 (schtasks /End + Sleep + /Run、フォールバックで最大3秒待ち)
		// は UI スレッドで同期実行すると画面が固まるため、ゴルーチンで行い
		// 結果を PostMessage で戻す。
		dir := s.dir
		go func() {
			err := launchDaemonAfterPair(dir)
			if err != nil {
				s.setDaemonErr(err.Error())
			} else {
				s.setDaemonErr("")
			}
			pPostMessageW.Call(hwnd, wmPairDaemonDone, 0, 0)
		}()
		return 0
	case wmPairDaemonDone:
		nodeID := s.getNodeID()
		if s.getDaemonErr() != "" {
			setControlText(s.lblStatus, "接続しました！常駐を自動で開始できませんでした。スタートメニューから sMCPHub Agent を起動してください。")
		} else {
			status := pairStatusApproved() + "  常駐を開始しました。"
			if nodeID != "" {
				status += "  (node_id: " + nodeID + ")"
			}
			setControlText(s.lblStatus, status)
		}
		pSetTimer.Call(hwnd, pairTimerClose, 1800, 0)
		return 0
	case wmPairExpired:
		if !s.approved {
			s.exitCode = 2
		}
		setControlText(s.lblStatus, pairStatusExpired())
		enableControl(s.btnCopy, false)
		enableControl(s.btnCopyCmd, false)
		return 0
	case wmPairFailed:
		if !s.approved {
			s.exitCode = 3
		}
		setControlText(s.lblStatus, pairStatusFailed(s.getFail()))
		enableControl(s.btnCopy, false)
		enableControl(s.btnCopyCmd, false)
		return 0
	case wmClose:
		if !s.approved {
			s.exitCode = 1
			if s.cancel != nil {
				s.cancel()
			}
		}
		pDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pKillTimer.Call(hwnd, pairTimerNote)
		pKillTimer.Call(hwnd, pairTimerClose)
		if s.fontUI != 0 {
			pDeleteObject.Call(s.fontUI)
			s.fontUI = 0
		}
		if s.fontBold != 0 {
			pDeleteObject.Call(s.fontBold)
			s.fontBold = 0
		}
		if s.fontCode != 0 {
			pDeleteObject.Call(s.fontCode)
			s.fontCode = 0
		}
		if s.fontNote != 0 {
			pDeleteObject.Call(s.fontNote)
			s.fontNote = 0
		}
		if s.whiteBrush != 0 {
			pDeleteObject.Call(s.whiteBrush)
			s.whiteBrush = 0
		}
		s.hwnd = 0
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return r
}

func createPairWindow(s *pairWindow) uintptr {
	hinst, _, _ := pGetModuleHandleW.Call(0)
	className := utf16Ptr("SmcphubAgentPairWnd")
	arrow, _, _ := pLoadCursorW.Call(0, idcArrow)
	wc := wndClassExW{
		CbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
		Style:         csHRedraw | csVRedraw,
		LpfnWndProc:   pairWndProc,
		HInstance:     hinst,
		HIcon:         stateHICON(statusKeyOnline, 48),
		HCursor:       arrow,
		HBrBackground: colorWindow + 1,
		LpszClassName: className,
	}
	if atom, _, err := pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); atom == 0 && err != syscall.Errno(1410) {
		return 0
	}
	const w96, h96 = 560, 404
	style := uint32(wsOverlapped | wsCaption | wsSysMenu)
	hwnd, _, _ := pCreateWindowExW.Call(wsExDlgModal|wsExAppWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("sMCPHub Agent — 端末のペアリング"))),
		uintptr(style), 0, 0, w96, h96, 0, 0, hinst, 0)
	if hwnd == 0 {
		return 0
	}
	s.hwnd = hwnd
	centerOnPrimary(hwnd, w96, h96)

	dpi := windowDPI(hwnd)
	x := func(v int) int { return dp(v, dpi) }
	s.bgBrush = getSysColorBrush(colorWindow)
	s.whiteBrush, _, _ = pCreateSolidBrush.Call(uintptr(rgbColor(0xff, 0xff, 0xff)))
	s.fontUI = createUIFont(dpi, 10, false, "Yu Gothic UI")
	s.fontBold = createUIFont(dpi, 13, true, "Yu Gothic UI")
	s.fontCode = createUIFont(dpi, 28, true, "Consolas")
	s.fontNote = createUIFont(dpi, 9, false, "Yu Gothic UI")

	child := uint32(wsChild | wsVisible)
	createControl(hwnd, "STATIC", "この端末を sMCPHub に登録します", child|ssLeft|ssNoPrefix, x(24), x(14), x(512), x(26), idPairHead, s.fontBold)
	s.lblUrl = createControl(hwnd, "STATIC", "Hub の URL:  "+s.hubURL, child|ssLeft|ssNoPrefix, x(24), x(46), x(512), x(20), idPairUrl, s.fontUI)
	s.lblName = createControl(hwnd, "STATIC", "PC の名前:   "+s.pcName, child|ssLeft|ssNoPrefix, x(24), x(68), x(512), x(20), idPairName, s.fontUI)
	createControl(hwnd, "STATIC", "持ち主は次のコマンドで承認してください（10分以内）", child|ssLeft|ssNoPrefix, x(24), x(96), x(512), x(20), idPairHint, s.fontUI)
	s.lblCode = createControl(hwnd, "STATIC", "--------", child|ssCenter|ssCenterImg|ssNoPrefix|wsBorder, x(24), x(116), x(512), x(76), idPairCode, s.fontCode)
	s.lblPairing = createControl(hwnd, "STATIC", "pairing_id: …", child|ssLeft|ssNoPrefix, x(24), x(196), x(512), x(18), idPairIDLbl, s.fontNote)
	s.lblStatus = createControl(hwnd, "STATIC", pairStatusWaiting(), child|ssLeft|ssNoPrefix, x(24), x(218), x(512), x(24), idPairStatus, s.fontUI)
	s.lblNote = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(24), x(244), x(512), x(18), idPairNote, s.fontNote)
	s.lblNode = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(24), x(266), x(512), x(18), idPairNodeLbl, s.fontNote)

	btn := child | wsTabStop | bsPushButton
	s.btnCopy = createControl(hwnd, "BUTTON", "コードをコピー", btn, x(24), x(294), x(132), x(34), idBtnCopyCode, s.fontUI)
	s.btnCopyCmd = createControl(hwnd, "BUTTON", "承認コマンドをコピー", btn, x(166), x(294), x(190), x(34), idBtnCopyCmd, s.fontUI)
	s.btnCancel = createControl(hwnd, "BUTTON", "キャンセル", btn, x(420), x(294), x(116), x(34), idBtnCancel, s.fontUI)
	s.lblCmdHint = createControl(hwnd, "STATIC", "承認コマンド: shubctl snp approve <pairing_id> <code>", child|ssLeft|ssNoPrefix, x(24), x(340), x(512), x(20), idPairCmdHint, s.fontNote)

	if hicon := stateHICON(statusKeyOnline, dp(48, dpi)); hicon != 0 {
		pSendMessageW.Call(hwnd, 0x0080 /*WM_SETICON*/, 1 /*ICON_BIG*/, hicon)
	}
	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)
	return hwnd
}

// runPairGUI はネイティブのペアリング画面を出して SNP の承認を待つ。
// 戻り値: handled=true なら GUI で処理済み (exitCode をそのまま終了コードにする)。
func runPairGUI(ctx context.Context, base, name, cfgPath, dir string) (handled bool, exitCode int) {
	// Win32 のウィンドウは作成した OS スレッドに紐づく。LockOSThread が無いと
	// GC/スケジューラでメインゴルーチンが別スレッドへ移り、GetMessageW が
	// ウィンドウのメッセージを受け取れず数秒で「応答なし」になる。
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Discovery と signed_bundle を fail-closed で検証してから画面を出す。
	dctx, dcancel := context.WithTimeout(ctx, 30*time.Second)
	_, _, derr := snpDiscover(dctx, base, nil)
	dcancel()
	if derr != nil {
		showErrorDialog("sMCPHub Agent — 端末のペアリング", "Hub の署名付きバンドル (signed_bundle) を検証できません (fail closed):\n"+derr.Error())
		return true, 1
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pairWin = pairWindow{dir: dir, hubURL: base, pcName: name, cfgPath: cfgPath, cancel: cancel}
	hwnd := createPairWindow(&pairWin)
	if hwnd == 0 {
		showErrorDialog("sMCPHub Agent — 端末のペアリング", "ペアリング画面を作れませんでした")
		return true, 1
	}

	go runSNPPairLoop(cancelCtx, hwnd, base, name, cfgPath, dir)

	var msg winMSG
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		if r, _, _ := pIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&msg))); r != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	return true, pairWin.exitCode
}

// runSNPPairLoop runs SNP pairing in the background and reports progress to the
// window via PostMessage. config.json and snp_state.json are saved only after
// the owner approved the confirmation code.
func runSNPPairLoop(ctx context.Context, hwnd uintptr, base, name, cfgPath, dir string) {
	hooks := snpPairHooks{
		OnPairing: func(pairingID, code string) {
			pairWin.setPairing(code, pairingID)
			pPostMessageW.Call(hwnd, wmPairReady, 0, 0)
		},
	}
	st, err := snpPairWithHooks(ctx, base, name, dir, nil, hooks)
	if err != nil {
		switch {
		case errors.Is(err, errSNPPairExpired):
			pPostMessageW.Call(hwnd, wmPairExpired, 0, 0)
		case errors.Is(err, errSNPPairDenied):
			pairWin.setFail("持ち主が登録を拒否しました")
			pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
		case ctx.Err() != nil:
			return // cancelled by the user or process shutdown
		default:
			pairWin.setFail(err.Error())
			pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
		}
		return
	}
	if err := saveConfig(cfgPath, config{URL: base, Name: name}); err != nil {
		pairWin.setFail("config.json を書けません: " + err.Error())
		pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
		return
	}
	if err := saveSNPState(dir, st); err != nil {
		pairWin.setFail("snp_state.json を書けません: " + err.Error())
		pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
		return
	}
	pairWin.setNodeID(st.NodeID)
	pPostMessageW.Call(hwnd, wmPairApproved, 0, 0)
}

// launchDaemonAfterPair は承認後に常駐を始める。
// タスクスケジューラの sMCPHub-Agent があればそれで起動し (ログオン時と同じ経路)、
// 無ければ sagent.exe を直接 (コンソール無しで) 起動する。
func launchDaemonAfterPair(dir string) error {
	q := exec.Command("schtasks", "/Query", "/TN", autostartTaskName)
	q.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 /*CREATE_NO_WINDOW*/}
	if q.Run() == nil {
		// 既存インスタンスが動いている場合は一旦停止して新しい設定/登録で起動する (#5)
		endCmd := exec.Command("schtasks", "/End", "/TN", autostartTaskName)
		endCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		_ = endCmd.Run()
		time.Sleep(400 * time.Millisecond)
		r := exec.Command("schtasks", "/Run", "/TN", autostartTaskName)
		r.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if err := r.Run(); err == nil {
			return nil
		}
	}
	// フォールバック: タスク未登録のまま常駐している旧インスタンスがいると
	// 単一起動のミューテクスで新プロセスが即終了してしまうため、先に閉じて
	// ミューテクスが解放されるのを待つ。
	closeRunningInstanceAndWait(3 * time.Second)
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "-dir", dir, "-elevated-launch")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x00000008 /*DETACHED_PROCESS*/}
	return cmd.Start()
}
