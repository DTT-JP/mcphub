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
	autostartTaskName = "sMCPHub-Agent"
	mbIconWarning     = 0x00000030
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

	for _, name := range []string{"config.json", "token.dat"} {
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

func quoteWinArg(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return `""`
	}
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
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

// acquireSingleInstance は多重起動を防ぎ、既に起動中なら状態ウィンドウを前面へ出す。
func acquireSingleInstance() bool {
	name, err := windows.UTF16PtrFromString(`Local\sMCPHub-Agent_SingleInstance`)
	if err != nil {
		return true
	}
	h, err := windows.CreateMutex(nil, false, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
		if hwnd, _, _ := pFindWindowW.Call(uintptr(unsafe.Pointer(utf16Ptr("McphubAgentStatusWnd"))), 0); hwnd != 0 {
			pShowWindow.Call(hwnd, swShow)
			pShowWindow.Call(hwnd, swRestore)
			pSetForegroundWindow.Call(hwnd)
		}
		return false
	}
	if err != nil {
		return true
	}
	singleInstanceMutex = h
	return true
}
