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
	tray := readRepoFile(t, "cmd/sagent/tray_windows.go")
	ui := readRepoFile(t, "cmd/sagent/ui_windows.go")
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
	upd := readRepoFile(t, "cmd/sagent/updater_windows.go")
	// timeout コマンドはコンソール入力が無い GUI アプリからの cmd では即失敗し、
	// 待たずに schtasks /Run を呼んでしまう (IgnoreNew のタスクが起動しない)。
	mustNotContain(t, "updater_windows.go", upd,
		"\"/C\", \"timeout",
	)
	// 旧 .cmd の tasklist パイプ＋find 部分一致 (旧 PID 4104 が消えているのに
	// find が待ち続けてハング) と ping 待ちを二度と使わない。
	mustNotContain(t, "updater_windows.go", upd,
		"tasklist /FI",
		"| find",
		"find \\\"",
		"ping -n",
		"cmd.exe",
		"sagent-restart-%d.cmd",
	)
	// 新方式: PowerShell の Get-Process -Id <pid> 完全一致ループ (上限 60 秒) →
	// schtasks /Run → 失敗時は exe を -elevated-launch で起動 → スクリプトを自己削除。
	mustContain(t, "updater_windows.go", upd,
		"sagent-restart-",
		"powershell.exe",
		"Get-Process -Id",
		"AddSeconds(60)",
		"Start-Sleep -Milliseconds 250",
		"schtasks.exe /Run /TN",
		"-elevated-launch",
		"Remove-Item -LiteralPath $PSCommandPath",
		"-NoProfile",
		"-ExecutionPolicy",
	)
}

// P1-4 / P1-5 / P2-10 / P2-11 / P2-14: the Suzume installer protects
// snp_state.json like token.dat, checks SNP state for the paired flag,
// validates loopback Hub URLs strictly, and sends an explicit User-Agent.
func TestSuzumeInstallerProtectsSNPState(t *testing.T) {
	iss := readRepoFile(t, "deploy/windows/sagent.iss")
	mustContain(t, "sagent.iss", iss,
		"0.3.0-Suzume.7",
		"snp_state.json",
		"token.dat",
		"[::1]",
		"http://",
	)
	mustNotContain(t, "sagent.iss", iss, "0.3.0-Suzume.2")

	sin := readRepoFile(t, "deploy/windows/sinstall.ps1")
	mustContain(t, "sinstall.ps1", sin,
		"$SecretNames = @('snp_state.json', 'token.dat', 'config.json', 'agent.log')",
		"shubctl snp approve <pairing_id>",
		"snp_state.json",
	)
	mustNotContain(t, "sinstall.ps1", sin, "shubctl approve <コード>", `.\install.ps1`)

	sun := readRepoFile(t, "deploy/windows/suninstall.ps1")
	mustContain(t, "suninstall.ps1", sun, "snp_state.json", "shubctl snp nodes", "shubctl snp revoke <node_id>")
	mustNotContain(t, "suninstall.ps1", sun, `"scope":"device"`, "GET /api/admin/principals", `.\uninstall.ps1`)

	spair := readRepoFile(t, "deploy/windows/spair.ps1")
	mustContain(t, "spair.ps1", spair, "snp_state.json", "shubctl snp approve <pairing_id>", `.\spair.ps1`)
	mustNotContain(t, "spair.ps1", spair, "shubctl approve <コード>", `.\pair.ps1`)

	upd := readRepoFile(t, "deploy/windows/supdate.ps1")
	mustContain(t, "supdate.ps1", upd, "snp_state.json", "'User-Agent' = 'sagent-updater'")
	for _, line := range strings.Split(upd, "\n") {
		if strings.Contains(line, "Invoke-WebRequest") && !strings.Contains(line, "'User-Agent' = 'sagent-updater'") {
			t.Errorf("supdate.ps1 Invoke-WebRequest without User-Agent: %s", strings.TrimSpace(line))
		}
	}
}
