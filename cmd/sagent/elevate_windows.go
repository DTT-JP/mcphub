//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	autostartTaskName       = "sMCPHub-Agent"
	singleInstanceMutexName = `Local\sMCPHub-Agent_SingleInstance`
	mbIconWarning           = 0x00000030
)

var (
	pFindWindowW = modUser32.NewProc("FindWindowW")
	// singleInstanceMutex keeps the named mutex handle open for the process lifetime.
	singleInstanceMutex windows.Handle
)

func isProcessElevated() bool {
	return processElevated()
}

// isAccessDenied はエラーが権限不足 (ACCESS_DENIED / ErrPermission) かを返す。
func isAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrPermission) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// canReadDirOrConfig は設定フォルダと既存の設定ファイルを読み取れるかを判定する。
// ファイルがまだ存在しない場合 (ENOENT) は読み取り権限エラーとはみなさない。
func canReadDirOrConfig(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		if isAccessDenied(err) {
			return false
		}
		return true
	}
	f.Close()

	for _, name := range []string{"config.json", "snp_state.json", "token.dat"} {
		p := filepath.Join(dir, name)
		fi, err := os.Open(p)
		if err != nil {
			if isAccessDenied(err) {
				return false
			}
			continue
		}
		fi.Close()
	}
	return true
}

// canWriteDir はフォルダに一時ファイルを作れるか (書き込めるか) を調べる。
// インストール直後はフォルダが Users:(RX) だけで書けないため、-pair や
// -unpair が config.json / snp_state.json を書く前に昇格が必要かを判定する。
func canWriteDir(dir string) bool {
	f, err := os.CreateTemp(dir, ".sagent-probe-*")
	if err != nil {
		if isAccessDenied(err) {
			return false
		}
		// フォルダが無い等の別理由は昇格しても直らないので、ここでは通す。
		return true
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func relaunchElevated(dir string, extraArgs ...string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	parts := []string{"-dir", quoteWinArg(dir)}
	parts = append(parts, extraArgs...)
	args := strings.Join(parts, " ")
	return shellExecute("runas", exe, args, dir, swShowNormal)
}

func launchElevatedHelper(dir, action string) error {
	if isProcessElevated() {
		code := handleElevatedAction(dir, action)
		if code != 0 {
			return fmt.Errorf("操作に失敗しました (%s / code=%d)", action, code)
		}
		return nil
	}
	return relaunchElevated(dir, "-elevated", quoteWinArg(action))
}

func hiddenCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd
}

func isAutostartTaskRegistered() bool {
	return hiddenCmd("schtasks", "/Query", "/TN", autostartTaskName).Run() == nil
}

func resolveCurrentUserAccount() string {
	user := strings.TrimSpace(os.Getenv("USERNAME"))
	domain := strings.TrimSpace(os.Getenv("USERDOMAIN"))
	if user == "" {
		return ""
	}
	if domain != "" {
		return domain + `\` + user
	}
	return user
}

func registerAutostartTask(dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	tr := fmt.Sprintf(`"%s" -dir "%s"`, exe, dir)
	args := []string{
		"/Create", "/F",
		"/TN", autostartTaskName,
		"/TR", tr,
		"/SC", "ONLOGON",
		"/RL", "HIGHEST",
	}
	if acct := resolveCurrentUserAccount(); acct != "" {
		args = append(args, "/RU", acct)
	}
	out, err := hiddenCmd("schtasks", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("タスク登録に失敗しました: %s (%v)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func unregisterAutostartTask() error {
	out, err := hiddenCmd("schtasks", "/Delete", "/F", "/TN", autostartTaskName).CombinedOutput()
	if err != nil {
		return fmt.Errorf("タスク解除に失敗しました: %s (%v)", strings.TrimSpace(string(out)), err)
	}
	return nil
}

func restartAgentElevated(dir string) error {
	if isAutostartTaskRegistered() {
		_ = hiddenCmd("schtasks", "/End", "/TN", autostartTaskName).Run()
		time.Sleep(400 * time.Millisecond)
		if err := hiddenCmd("schtasks", "/Run", "/TN", autostartTaskName).Run(); err == nil {
			return nil
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return shellExecute("open", exe, "-dir "+quoteWinArg(dir)+" -elevated-launch", dir, swShowNormal)
}

func handleElevatedAction(dir, action string) int {
	if !isProcessElevated() {
		if err := relaunchElevated(dir, "-elevated", quoteWinArg(action)); err != nil {
			showErrorDialog("sMCPHub Agent", "管理者権限での起動がキャンセルされました。")
			return 0
		}
		return 0
	}
	switch action {
	case "register-task":
		if err := registerAutostartTask(dir); err != nil {
			showErrorDialog("sMCPHub Agent", err.Error())
			return 1
		}
		showInfoDialog("sMCPHub Agent", "ログオン時の自動起動（タスク: sMCPHub-Agent）を登録しました。")
		return 0
	case "unregister-task":
		if err := unregisterAutostartTask(); err != nil {
			showErrorDialog("sMCPHub Agent", err.Error())
			return 1
		}
		showInfoDialog("sMCPHub Agent", "ログオン時の自動起動（タスク: sMCPHub-Agent）を解除しました。")
		return 0
	case "restart":
		if err := restartAgentElevated(dir); err != nil {
			showErrorDialog("sMCPHub Agent", "再起動に失敗しました: "+err.Error())
			return 1
		}
		return 0
	default:
		showErrorDialog("sMCPHub Agent", "不明な管理アクションです: "+action)
		return 1
	}
}

// ensureAutostartTask は昇格起動時に sMCPHub-Agent タスクが無ければ登録を確認する。
func ensureAutostartTask(dir string) {
	if !isProcessElevated() || isAutostartTaskRegistered() {
		return
	}
	msg := "Windows サインイン時に sMCPHub Agent を管理者権限で自動起動するタスク（sMCPHub-Agent）を登録しますか？"
	r, _, _ := pMessageBoxW.Call(0,
		uintptr(unsafe.Pointer(utf16Ptr(msg))),
		uintptr(unsafe.Pointer(utf16Ptr("自動起動の登録"))),
		mbYesNo|mbIconQuestion)
	if r != idYes {
		return
	}
	if err := registerAutostartTask(dir); err != nil {
		showErrorDialog("sMCPHub Agent", err.Error())
		return
	}
	showInfoDialog("sMCPHub Agent", "自動起動タスク（sMCPHub-Agent）を登録しました。")
}

// tryAcquireSingleInstance takes the single-instance mutex. already=true means
// another instance currently holds it.
func tryAcquireSingleInstance() (acquired bool, already bool) {
	name, err := windows.UTF16PtrFromString(singleInstanceMutexName)
	if err != nil {
		return true, false
	}
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		return false, true
	}
	if err != nil {
		return true, false
	}
	singleInstanceMutex = h
	return true, false
}

// bringRunningInstanceToFront asks the already running instance to show its
// status window (tray message, or the status window itself).
func bringRunningInstanceToFront() {
	// 状態ウィンドウはまだ開いていないことが多いので、トレイに
	// 「状態を開く」メッセージを送る。トレイが居なければ状態ウィンドウを直接前面化。
	if trayHwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentTrayWnd"))), 0); trayHwnd != 0 {
		pPostMessageW.Call(trayHwnd, wmTrayOpenStatus, 0, 0)
		return
	}
	if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentStatusWnd"))), 0); hwnd != 0 {
		pShowWindow.Call(hwnd, swShow)
		pShowWindow.Call(hwnd, swRestore)
		pSetForegroundWindow.Call(hwnd)
	}
}

// acquireSingleInstance は多重起動を防ぎ、既に起動中なら状態ウィンドウを前面へ出す。
func acquireSingleInstance() bool { return acquireSingleInstanceWait(0) }

// acquireSingleInstanceFor is the entry point used by main: a self-update
// restart (-elevated-launch) may start while the previous process is still
// shutting down, so it waits up to restartMutexWait for the mutex to be
// released instead of exiting immediately and leaving no agent running.
func acquireSingleInstanceFor(restart bool) bool {
	if restart {
		return acquireSingleInstanceWait(restartMutexWait)
	}
	return acquireSingleInstanceWait(0)
}

// restartMutexWait is how long a restart-launched instance waits for the old
// process to release the single-instance mutex.
const restartMutexWait = 30 * time.Second

func acquireSingleInstanceWait(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		acquired, already := tryAcquireSingleInstance()
		if acquired {
			return true
		}
		if !already {
			return true
		}
		if wait > 0 && time.Now().Before(deadline) {
			time.Sleep(250 * time.Millisecond)
			continue
		}
		bringRunningInstanceToFront()
		return false
	}
}

// closeRunningInstanceAndWait asks the running tray instance to exit (WM_CLOSE)
// and waits until the single-instance mutex is released or timeout elapses.
func closeRunningInstanceAndWait(timeout time.Duration) {
	if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentTrayWnd"))), 0); hwnd != 0 {
		pPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
	if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentStatusWnd"))), 0); hwnd != 0 {
		pPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
	name, err := windows.UTF16PtrFromString(singleInstanceMutexName)
	if err != nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h, oerr := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
		if oerr != nil {
			return // mutex gone: previous instance exited
		}
		_ = windows.CloseHandle(h)
		time.Sleep(100 * time.Millisecond)
	}
}

// stopRunningAgent stops the scheduled task and asks the tray instance to quit
// (used by -unpair so the daemon does not keep using the deleted state).
func stopRunningAgent() {
	_ = hiddenCmd("schtasks", "/End", "/TN", autostartTaskName).Run()
	if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentTrayWnd"))), 0); hwnd != 0 {
		pPostMessageW.Call(hwnd, wmClose, 0, 0)
	} else if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("SmcphubAgentStatusWnd"))), 0); hwnd != 0 {
		pPostMessageW.Call(hwnd, wmClose, 0, 0)
	}
	time.Sleep(300 * time.Millisecond)
}
