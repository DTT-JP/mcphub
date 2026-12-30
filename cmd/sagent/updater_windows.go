//go:build windows

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"mcphub/internal/selfupdate"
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

// restartAgentViaTask schedules a delayed restart so this process can exit first.
//
// 旧実装の `timeout /T 2 /NOBREAK` は、GUI アプリ (windowsgui) から起動した cmd には
// コンソール入力が無いため「Input redirection is not supported」で即座に失敗し、
// 待たずに schtasks /Run を呼んでしまっていた。タスクは複数起動を禁止 (IgnoreNew)
// しているので、旧プロセスがまだ動いている間の /Run は無視され、終了後は
// エージェントが上がらないままになる。ここでは一時的な .cmd で、この PID が
// 消えるまで確実に待ってから、タスクがあり 1 ならタスクを、無ければ exe を起動し直す。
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
	scriptPath := filepath.Join(os.TempDir(), fmt.Sprintf("sagent-restart-%d.cmd", os.Getpid()))
	pid := os.Getpid()
	script := fmt.Sprintf("@echo off\r\n"+
		"for /L %%%%i in (1,1,120) do (\r\n"+
		"  tasklist /FI \"PID eq %d\" /NH 2>NUL | find \"%d\" >NUL\r\n"+
		"  if errorlevel 1 goto run\r\n"+
		"  ping -n 2 127.0.0.1 >NUL\r\n"+
		")\r\n"+
		":run\r\n"+
		"schtasks /Run /TN %s >NUL 2>&1\r\n"+
		"if errorlevel 1 start \"\" \"%s\" -dir \"%s\" -elevated-launch\r\n"+
		"del \"%%%%~f0\" >NUL 2>&1\r\n",
		pid, pid, autostartTaskName, exe, dir)
	if err := os.WriteFile(scriptPath, []byte(script), 0o600); err != nil {
		return err
	}
	cmd := exec.Command("cmd.exe", "/C", scriptPath)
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
