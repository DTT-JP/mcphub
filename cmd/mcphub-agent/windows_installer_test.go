package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Windows 実機なしでも Linux CI で確かめられる、インストーラー / 更新スクリプトの
// 静的チェック (#65, #66)。実機の動作確認は別途必要。
func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join("..", "..", rel)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func mustContain(t *testing.T, name, body string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if !strings.Contains(body, n) {
			t.Errorf("%s: %q がありません", name, n)
		}
	}
}

func mustNotContain(t *testing.T, name, body string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(body, n) {
			t.Errorf("%s: 古い/危険な記述 %q が残っています", name, n)
		}
	}
}

func TestInstallerStopsAgentBeforeReplacing(t *testing.T) {
	iss := readRepoFile(t, "deploy/windows/mcphub-agent.iss")

	// Inno 既定の Restart Manager に任せない (WM_CLOSE で終了しないプロセスを
	// 閉じられず「使用中」ダイアログやコピー失敗になるため)。
	mustContain(t, "mcphub-agent.iss", iss,
		"CloseApplications=no",
		"RestartApplications=no",
		"function PrepareToInstall(var NeedsRestart: Boolean): String;",
		"function StopAgentProcess: Boolean;",
		"AgentProcessRunning",
		"schtasks.exe",
		"/End /TN \"MCPHubAgent\"",
		"taskkill.exe",
		"/F /T /IM \"mcphub-agent.exe\"",
		"常駐している mcphub-agent.exe を停止できませんでした",
	)
	// 旧 StopAgent (Stop-Process -Force だけを投げっぱなし) が残っていないこと。
	mustNotContain(t, "mcphub-agent.iss", iss,
		"Get-Process -Name ''mcphub-agent'' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue",
	)
}

func TestInstallerUpdateShortcutQuotesPath(t *testing.T) {
	iss := readRepoFile(t, "deploy/windows/mcphub-agent.iss")
	// Start-Process -ArgumentList の配列は空白をクォートせず連結するため、
	// 既定の "C:\Program Files\MCPHubAgent\update.ps1" が "C:\Program" で切れていた (#66)。
	mustNotContain(t, "mcphub-agent.iss", iss,
		"-ArgumentList '-NoProfile','-ExecutionPolicy','Bypass','-File','{app}\\update.ps1'",
	)
	mustContain(t, "mcphub-agent.iss", iss,
		"-File \"\"{app}\\update.ps1\"\"",
	)
}

func TestWindowsPowerShellScriptsStopAgentReliably(t *testing.T) {
	for _, f := range []string{
		"deploy/windows/update.ps1",
		"deploy/windows/install.ps1",
		"deploy/windows/uninstall.ps1",
	} {
		body := readRepoFile(t, f)
		mustContain(t, f, body,
			"function Stop-AgentProcess",
			"function Test-AgentProcessRunning",
			"taskkill.exe /F /T /IM 'mcphub-agent.exe'",
			"taskkill.exe /IM 'mcphub-agent.exe'",
			"Stop-ScheduledTask",
			"Start-Sleep -Milliseconds 250",
			"常駐している mcphub-agent.exe を停止できませんでした",
		)
	}
	upd := readRepoFile(t, "deploy/windows/update.ps1")
	mustContain(t, "update.ps1", upd,
		"Stop-AgentProcess",
		"for ($i = 0; $i -lt 5; $i++)",
	)
	// 旧: Stop-Process -Force を投げっぱなし + 固定 800ms 待ちをやめたこと。
	mustNotContain(t, "update.ps1", upd,
		"Get-Process -Name 'mcphub-agent' -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue\n    Start-Sleep -Milliseconds 800",
	)
}

func TestAgentExitsOnWMCloseAndSessionEnd(t *testing.T) {
	tray := readRepoFile(t, "cmd/mcphub-agent/tray_windows.go")
	ui := readRepoFile(t, "cmd/mcphub-agent/ui_windows.go")
	mustContain(t, "ui_windows.go", ui,
		"wmQueryEndSession = 0x0011",
		"wmEndSession      = 0x0016",
	)
	// wmClose / wmEndSession で trayQuit (context cancel) を呼び、agent.Run ごと終了させる。
	mustContain(t, "tray_windows.go", tray,
		"case wmQueryEndSession:",
		"case wmEndSession:",
		"case wmClose:",
		"q := trayQuit",
		"if q != nil {",
	)
}

func TestSelfUpdateRestartDoesNotUseTimeoutCommand(t *testing.T) {
	upd := readRepoFile(t, "cmd/mcphub-agent/updater_windows.go")
	// timeout コマンドはコンソール入力が無い GUI アプリからの cmd では即失敗し、
	// 待たずに schtasks /Run を呼んでしまう (IgnoreNew のタスクが起動しない)。
	mustNotContain(t, "updater_windows.go", upd,
		"\"/C\", \"timeout",
	)
	mustContain(t, "updater_windows.go", upd,
		"tasklist /FI",
		"ping -n 2 127.0.0.1 >NUL",
		"schtasks /Run /TN",
		"-elevated-launch",
		"mcphub-restart-",
	)
}
