//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"mcphub/internal/selfupdate"

	"golang.org/x/sys/windows"
)

const updateCheckInterval = 6 * time.Hour

type updateState struct {
	mu              sync.Mutex
	dir             string // -dir (exeDir() の代わりに使う)
	checking        bool
	applying        bool
	lastChecked     time.Time
	latestVersion   string
	updateAvailable bool
	notes           string
	lastErr         string
	manifest        *selfupdate.Manifest
	notifiedVersion string
}

var updState updateState

// cleanupOldBackups removes leftover *.bak executables created by Windows self-update.
func cleanupOldBackups(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, "sagent.exe.*.bak"))
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// cleanupOldRestartScripts removes stale %TEMP%\sagent-restart-<pid>.ps1 / .cmd
// files left behind by earlier versions (e.g. the old .cmd tasklist|find
// waiters) or by a restart script that was killed before its finally block.
// Scripts belonging to a process that is still alive (and our own PID) are kept.
func cleanupOldRestartScripts() {
	dir := os.TempDir()
	pidAlive := func(pid int) bool {
		if pid <= 0 || pid == os.Getpid() {
			return true
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
		if err != nil {
			return false
		}
		defer windows.CloseHandle(h)
		var code uint32
		if err := windows.GetExitCodeProcess(h, &code); err != nil {
			return false
		}
		return code == 259 // STILL_ACTIVE
	}
	for _, pat := range []string{"sagent-restart-*.ps1", "sagent-restart-*.cmd"} {
		matches, err := filepath.Glob(filepath.Join(dir, pat))
		if err != nil {
			continue
		}
		for _, m := range matches {
			base := filepath.Base(m)
			stem := strings.TrimSuffix(strings.TrimPrefix(base, "sagent-restart-"), filepath.Ext(base))
			pid, perr := strconv.Atoi(stem)
			if perr == nil && pidAlive(pid) {
				continue
			}
			_ = os.Remove(m)
		}
	}
}

func writeVersionFile(dir, ver string) {
	v := strings.TrimSpace(ver)
	if v == "" {
		return
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	_ = os.WriteFile(filepath.Join(dir, "version.txt"), []byte(v+"\n"), 0o644)
}

// psSingleQuote escapes a literal for a PowerShell single-quoted string.
func psSingleQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

// restartScriptBody builds the PowerShell script that waits for this process
// (the given PID) to exit and then restarts the agent.
//
// 旧 .cmd は tasklist の一覧を find に通して終了を待っていたが、
// 出力の部分一致・パイプ・コマンドの有無で誤判定やハングが起き、旧 PID (4104) が
// もう存在しないのに find が待ち続ける実機バグになった。また timeout コマンドは
// GUI アプリ (windowsgui) からの cmd ではコンソール入力が無いため即失敗する。
// ここでは PowerShell の Get-Process -Id <pid> (完全一致・パイプなし) を短い間隔で
// 上限 60 秒まで見張り、必ず抜けてから schtasks /Run を試し、駄目なら exe を起動する。
// スクリプト自身は finally で確実に削除する。
func restartScriptBody(pid int, taskName, exe, dir string) string {
	args := psSingleQuote(`-dir "` + dir + `" -elevated-launch`)
	return fmt.Sprintf(`$ErrorActionPreference = 'SilentlyContinue'
`+
		`try {
`+
		`  $deadline = (Get-Date).AddSeconds(60)
`+
		`  while ((Get-Date) -lt $deadline) {
`+
		`    if (-not (Get-Process -Id %d -ErrorAction SilentlyContinue)) { break }
`+
		`    Start-Sleep -Milliseconds 250
`+
		`  }
`+
		`  if (Get-Process -Id %d -ErrorAction SilentlyContinue) {
`+
		`    $null = & schtasks.exe /End /TN '%s' 2>&1
`+
		`    Start-Sleep -Seconds 3
`+
		`  }
`+
		`  $null = & schtasks.exe /Run /TN '%s' 2>&1
`+
		`  if ($LASTEXITCODE -ne 0) {
`+
		`    Start-Process -FilePath '%s' -ArgumentList '%s'
`+
		`  }
`+
		`} finally {
`+
		`  Remove-Item -LiteralPath $PSCommandPath -Force -ErrorAction SilentlyContinue
`+
		`}
`, pid, pid, psSingleQuote(taskName), psSingleQuote(taskName), psSingleQuote(exe), args)
}

// restartAgentViaTask schedules a delayed restart so this process can exit first.
//
// 一時的な sagent-restart-<pid>.ps1 を powershell.exe で起動し、この PID が
// 消えるまで確実に待ってから、タスクがあり 1 ならタスクを、無ければ exe を起動し直す。
// (cmd も timeout も tasklist と find のパイプも使わない)
// updateDir returns the configured state directory (the -dir flag), falling
// back to the executable's folder when the updater is used standalone.
func updateDir() string {
	updState.mu.Lock()
	d := updState.dir
	updState.mu.Unlock()
	if strings.TrimSpace(d) == "" {
		return exeDir()
	}
	return d
}

func restartAgentViaTask() error {
	dir := updateDir()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	scriptPath := filepath.Join(os.TempDir(), fmt.Sprintf("sagent-restart-%d.ps1", os.Getpid()))
	script := "\ufeff" + restartScriptBody(os.Getpid(), autostartTaskName, exe, dir)
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return err
	}
	ps := "powershell.exe"
	if root := strings.TrimSpace(os.Getenv("SystemRoot")); root != "" {
		if p := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe"); func() bool { _, e := os.Stat(p); return e == nil }() {
			ps = p
		}
	}
	cmd := exec.Command(ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-File", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000008 /*CREATE_NO_WINDOW|DETACHED_PROCESS*/}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(scriptPath)
		return err
	}
	return nil
}

func startPeriodicUpdateCheck(ctx context.Context, dir string) {
	if strings.TrimSpace(dir) != "" {
		updState.mu.Lock()
		updState.dir = dir
		updState.mu.Unlock()
	}
	cleanupOldBackups(updateDir())
	// 旧版が残した %TEMP%\sagent-restart-*.cmd / .ps1 を起動時に片付ける。
	cleanupOldRestartScripts()
	go func() {
		// Short initial delay so startup UI and pairing/heartbeat settle first.
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
		checkUpdateAsync(false)

		t := time.NewTicker(updateCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				checkUpdateAsync(false)
			}
		}
	}()
}

func updateOptions() (string, string, selfupdate.Options) {
	manifestURL := strings.TrimSpace(os.Getenv("SAGENT_UPDATE_MANIFEST"))
	if manifestURL == "" {
		manifestURL = strings.TrimSpace(os.Getenv("MCPHUB_UPDATE_MANIFEST"))
	}
	pubKey := strings.TrimSpace(os.Getenv("SAGENT_UPDATE_PUBKEY"))
	if pubKey == "" {
		pubKey = strings.TrimSpace(os.Getenv("MCPHUB_UPDATE_PUBKEY"))
	}
	if pubKey == "" {
		pubKey = selfupdate.DefaultPubKey
	}
	return manifestURL, pubKey, selfupdate.Options{ExpectedPubKey: pubKey}
}

func checkUpdateAsync(userInitiated bool) {
	updState.mu.Lock()
	if updState.checking || updState.applying {
		updState.mu.Unlock()
		return
	}
	updState.checking = true
	updState.lastErr = ""
	updState.mu.Unlock()

	go func() {
		manifestURL, _, opts := updateOptions()
		res, m, err := selfupdate.CheckAuto(manifestURL, "sagent", agentVersion, opts)
		updState.mu.Lock()
		updState.checking = false
		updState.lastChecked = time.Now()
		var notifyVer string
		if err != nil {
			updState.lastErr = err.Error()
		} else {
			updState.lastErr = ""
			updState.latestVersion = res.LatestVersion
			updState.updateAvailable = res.UpdateAvailable && res.AssetURL != ""
			updState.notes = res.Notes
			updState.manifest = m
			if updState.updateAvailable && updState.notifiedVersion != res.LatestVersion {
				updState.notifiedVersion = res.LatestVersion
				notifyVer = res.LatestVersion
			}
		}
		updState.mu.Unlock()

		if notifyVer != "" {
			showBalloon("sMCPHub Agent 更新", fmt.Sprintf("新しいバージョン %s があります。状態画面から更新できます。", notifyVer))
		} else if userInitiated && err == nil && res != nil && res.UpdateAvailable && res.AssetURL == "" {
			showBalloon("sMCPHub Agent 更新確認", fmt.Sprintf("新しいバージョン %s がありますが、この環境向けのファイルが見つかりませんでした。", res.LatestVersion))
		} else if userInitiated && err == nil && res != nil && !res.UpdateAvailable {
			showBalloon("sMCPHub Agent", fmt.Sprintf("最新バージョン (%s) を使用しています。", agentVersion))
		} else if userInitiated && err != nil {
			showBalloon("sMCPHub Agent 更新確認エラー", "更新の確認に失敗しました。状態画面で詳細を確認してください。")
		}
	}()
}

func applyUpdateAsync() {
	updState.mu.Lock()
	if updState.checking || updState.applying || !updState.updateAvailable || updState.manifest == nil {
		updState.mu.Unlock()
		return
	}
	m := updState.manifest
	targetVer := updState.latestVersion
	updState.applying = true
	updState.lastErr = ""
	updState.mu.Unlock()

	go func() {
		_, pubKey, opts := updateOptions()
		err := selfupdate.ApplyManifest(m, agentVersion, pubKey, opts)
		updState.mu.Lock()
		updState.applying = false
		if err != nil {
			updState.lastErr = err.Error()
		} else {
			updState.updateAvailable = false
			updState.lastErr = ""
		}
		updState.mu.Unlock()

		if err != nil {
			showBalloon("sMCPHub Agent 更新エラー", "更新の適用に失敗しました: "+err.Error())
			return
		}
		writeVersionFile(updateDir(), targetVer)
		cleanupOldRestartScripts()
		if err := restartAgentViaTask(); err == nil {
			showBalloon("sMCPHub Agent 更新完了", fmt.Sprintf("%s に更新しました。自動的に再起動します。", targetVer))
			time.Sleep(500 * time.Millisecond)
			os.Exit(0)
		}
		showBalloon("sMCPHub Agent 更新完了", fmt.Sprintf("%s に更新しました。エージェントを再起動すると反映されます。", targetVer))
	}()
}

func updateStatusSnapshot() (summary string, canApply bool, isBusy bool, isAvail bool) {
	updState.mu.Lock()
	defer updState.mu.Unlock()

	if updState.applying {
		return "アップデートを適用中...", false, true, false
	}
	if updState.checking {
		return "更新を確認中 (DTT-JP/mcphub Releases)...", false, true, false
	}
	if updState.lastErr != "" {
		return "確認エラー: " + truncateOneLine(updState.lastErr, 54), false, false, false
	}
	if updState.updateAvailable {
		return fmt.Sprintf("新しいバージョン %s が利用可能です", updState.latestVersion), true, false, true
	}
	if !updState.lastChecked.IsZero() {
		return fmt.Sprintf("最新版です（最終確認 %s）", updState.lastChecked.Format("15:04")), false, false, false
	}
	return "定期確認待機中（6時間ごと）", false, false, false
}

func truncateOneLine(s string, maxRunes int) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func availableUpdateVersion() string {
	updState.mu.Lock()
	defer updState.mu.Unlock()
	if updState.updateAvailable {
		return updState.latestVersion
	}
	return ""
}
