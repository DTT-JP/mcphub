//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// -pair のネイティブ Win32 画面 (コンソール無し / -H=windowsgui)。
// 8 文字のコードを大きく表示し、承認を待つ。承認されたら config.json と token.dat を
// 保存し、常駐 (スケジュールタスクまたは mcphub-agent.exe) を自動で開始する。

const (
	idPairHead     = 300
	idPairUrl      = 301
	idPairName     = 302
	idPairHint     = 303
	idPairCode     = 304
	idPairStatus   = 305
	idPairNote     = 306
	idPairCmdHint  = 307
	idBtnCopyCode  = 310
	idBtnCopyCmd   = 311
	idBtnCancel    = 312

	wmPairApproved = wmApp + 10
	wmPairExpired  = wmApp + 11
	wmPairFailed   = wmApp + 12

	pairTimerNote  = 2
	pairTimerClose = 3
)

type pairWindow struct {
	hwnd     uintptr
	dir      string
	hubURL   string
	pcName   string
	code     string
	cfgPath  string
	store    tokenStore
	cancel   context.CancelFunc
	exitCode int
	approved bool

	lblUrl, lblName, lblCode, lblStatus, lblNote, lblCmdHint uintptr
	btnCopy, btnCopyCmd, btnCancel                           uintptr

	fontUI, fontBold, fontCode, fontNote uintptr
	bgBrush, whiteBrush                  uintptr

	mu      sync.Mutex
	failMsg string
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
			if err := clipboardSetText(s.code); err == nil {
				s.showNote("コードをコピーしました ✓")
			} else {
				s.showNote("コピーできませんでした: " + asJobError(err).Message)
			}
		case idBtnCopyCmd:
			if err := clipboardSetText(approveCommand(s.code)); err == nil {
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
		if lparam == s.lblNote || lparam == s.lblCmdHint {
			pSetTextColor.Call(hdc, uintptr(getSysColor(colorGrayText)))
		}
		return s.bgBrush
	case wmPairApproved:
		s.approved = true
		s.exitCode = 0
		setControlText(s.lblStatus, pairStatusApproved())
		enableControl(s.btnCopy, false)
		enableControl(s.btnCopyCmd, false)
		enableControl(s.btnCancel, false)
		if err := launchDaemonAfterPair(s.dir); err != nil {
			setControlText(s.lblStatus, "接続しました！常駐を自動で開始できませんでした。スタートメニューから MCP Hub Agent を起動してください。")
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
	className := utf16Ptr("McphubAgentPairWnd")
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
	const w96, h96 = 560, 396
	style := uint32(wsOverlapped | wsCaption | wsSysMenu)
	hwnd, _, _ := pCreateWindowExW.Call(wsExDlgModal|wsExAppWindow,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16Ptr("MCP Hub Agent — 端末のペアリング"))),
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
	createControl(hwnd, "STATIC", "この端末を MCP Hub に登録します", child|ssLeft|ssNoPrefix, x(24), x(14), x(512), x(26), idPairHead, s.fontBold)
	s.lblUrl = createControl(hwnd, "STATIC", "Hub の URL:  "+s.hubURL, child|ssLeft|ssNoPrefix, x(24), x(48), x(512), x(20), idPairUrl, s.fontUI)
	s.lblName = createControl(hwnd, "STATIC", "PC の名前:   "+s.pcName, child|ssLeft|ssNoPrefix, x(24), x(70), x(512), x(20), idPairName, s.fontUI)
	createControl(hwnd, "STATIC", "持ち主は次のコードを hubctl で承認してください（10分以内）", child|ssLeft|ssNoPrefix, x(24), x(98), x(512), x(20), idPairHint, s.fontUI)
	s.lblCode = createControl(hwnd, "STATIC", s.code, child|ssCenter|ssCenterImg|ssNoPrefix|wsBorder, x(24), x(120), x(512), x(76), idPairCode, s.fontCode)
	s.lblStatus = createControl(hwnd, "STATIC", pairStatusWaiting(), child|ssLeft|ssNoPrefix, x(24), x(204), x(512), x(24), idPairStatus, s.fontUI)
	s.lblNote = createControl(hwnd, "STATIC", "", child|ssLeft|ssNoPrefix, x(24), x(230), x(512), x(20), idPairNote, s.fontNote)

	btn := child | wsTabStop | bsPushButton
	s.btnCopy = createControl(hwnd, "BUTTON", "コードをコピー", btn, x(24), x(262), x(132), x(34), idBtnCopyCode, s.fontUI)
	s.btnCopyCmd = createControl(hwnd, "BUTTON", "承認コマンドをコピー", btn, x(166), x(262), x(190), x(34), idBtnCopyCmd, s.fontUI)
	s.btnCancel = createControl(hwnd, "BUTTON", "キャンセル", btn, x(420), x(262), x(116), x(34), idBtnCancel, s.fontUI)
	s.lblCmdHint = createControl(hwnd, "STATIC", "承認コマンド: "+approveCommand(s.code), child|ssLeft|ssNoPrefix, x(24), x(330), x(512), x(20), idPairCmdHint, s.fontNote)

	if hicon := stateHICON(statusKeyOnline, dp(48, dpi)); hicon != 0 {
		pSendMessageW.Call(hwnd, 0x0080 /*WM_SETICON*/, 1 /*ICON_BIG*/, hicon)
	}
	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)
	return hwnd
}

// runPairGUI はネイティブのペアリング画面を出して承認を待つ。
// 戻り値: handled=true なら GUI で処理済み (exitCode をそのまま終了コードにする)。
func runPairGUI(ctx context.Context, base, name, cfgPath, dir string, store tokenStore) (handled bool, exitCode int) {
	c := newClient(base, "")
	sctx, scancel := context.WithTimeout(ctx, 30*time.Second)
	p, err := c.startPairing(sctx, name)
	scancel()
	if err != nil {
		showErrorDialog("MCP Hub Agent — 端末のペアリング", "登録を始められません: "+err.Error())
		return true, 1
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	pairWin = pairWindow{dir: dir, hubURL: base, pcName: name, code: p.Code, cfgPath: cfgPath, store: store, cancel: cancel}
	hwnd := createPairWindow(&pairWin)
	if hwnd == 0 {
		showErrorDialog("MCP Hub Agent — 端末のペアリング", "ペアリング画面を作れませんでした")
		return true, 1
	}

	go pollPairingLoop(cancelCtx, hwnd, c, p, cfgPath, store)

	var msg winMSG
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	return true, pairWin.exitCode
}

// pollPairingLoop は 3 秒ごとに承認状況を確認し、結果を画面へメッセージで知らせる。
func pollPairingLoop(ctx context.Context, hwnd uintptr, c *client, p *pairStart, cfgPath string, store tokenStore) {
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		st, err := c.pollPairing(ctx, p.ID, p.PollSecret)
		if err != nil {
			var he *httpErr
			if errors.As(err, &he) && he.Status == 404 {
				pPostMessageW.Call(hwnd, wmPairExpired, 0, 0)
				return
			}
			continue // 一時的な通信エラーは待つ
		}
		switch st.Status {
		case "pending":
			continue
		case "approved":
			if st.Token == "" {
				pairWin.setFail("トークンを受け取れませんでした")
				pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
				return
			}
			if err := saveConfig(cfgPath, config{URL: pairWin.hubURL, Name: pairWin.pcName}); err != nil {
				pairWin.setFail("config.json を書けません")
				pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
				return
			}
			if err := store.save(st.Token); err != nil {
				pairWin.setFail("端末トークンを保存できません")
				pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
				return
			}
			pPostMessageW.Call(hwnd, wmPairApproved, 0, 0)
			return
		default:
			pairWin.setFail(st.Status)
			pPostMessageW.Call(hwnd, wmPairFailed, 0, 0)
			return
		}
	}
	pPostMessageW.Call(hwnd, wmPairExpired, 0, 0)
}

// launchDaemonAfterPair は承認後に常駐を始める。
// タスクスケジューラの MCPHubAgent があればそれで起動し (ログオン時と同じ経路)、
// 無ければ mcphub-agent.exe を直接 (コンソール無しで) 起動する。
func launchDaemonAfterPair(dir string) error {
	q := exec.Command("schtasks", "/Query", "/TN", "MCPHubAgent")
	q.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000 /*CREATE_NO_WINDOW*/}
	if q.Run() == nil {
		// 既存インスタンスが動いている場合は一旦停止して新しい設定/トークンで起動する (#5)
		endCmd := exec.Command("schtasks", "/End", "/TN", "MCPHubAgent")
		endCmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		_ = endCmd.Run()
		time.Sleep(400 * time.Millisecond)
		r := exec.Command("schtasks", "/Run", "/TN", "MCPHubAgent")
		r.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if err := r.Run(); err == nil {
			return nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "-dir", dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x00000008 /*DETACHED_PROCESS*/}
	return cmd.Start()
}
