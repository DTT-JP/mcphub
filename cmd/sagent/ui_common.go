package main

import (
	"fmt"
	"time"
)

// Windows の GUI (トレイ・状態ウィンドウ・ペアリング画面) で使う文言と判定のうち、
// OS に依存しない部分。Linux 上のテストでも同じ判定を通る。

// エージェントの状態 (トレイアイコンの色・状態ウィンドウの表示に対応)
const (
	statusKeyOnline  = "online"
	statusKeyPaused  = "paused"
	statusKeyOffline = "offline"
)

// trayInfo は状態ウィンドウに出す情報 (main で config.json から渡す)。
type trayInfo struct {
	Dir    string
	HubURL string
	PCName string
}

// agentStatusKey はエージェントの状態を返す。
//   - paused : 一時停止中 (ローカル停止 or Hub からの停止指示)
//   - online : 稼働中 (Hub と一定時間内に通信できている)
//   - offline: 切断・再接続中 (Hub と一定時間つながらない)
func (a *Agent) agentStatusKey() (key, label string, last time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	last = a.lastContact
	stopped := a.localStop || a.hubStop
	limit := time.Duration(a.settings.OfflineStopSec) * time.Second
	if limit <= 0 {
		limit = 30 * time.Second
	}
	now := a.now()
	switch {
	case stopped:
		return statusKeyPaused, "一時停止中", last
	case now.Sub(last) <= limit:
		return statusKeyOnline, "稼働中（オンライン）", last
	default:
		return statusKeyOffline, "切断・再接続中", last
	}
}

// statusToggleLabel は「一時停止 / 再開」ボタンの文言を今の状態から決める。
func statusToggleLabel(stopped bool) string {
	if stopped {
		return "再開する"
	}
	return "一時停止する"
}

// approveCommand は持ち主が SNP の端末登録を承認するコマンド文字列。
// SNP の確認コードは pairing_id とセットで `shubctl snp approve` に渡す。
func approveCommand(pairingID, code string) string {
	if pairingID == "" {
		return "shubctl snp approve <pairing_id> <code>"
	}
	return "shubctl snp approve " + pairingID + " " + code
}

// pairStatusLine はペアリング画面の状態表示の文言。
func pairStatusWaiting() string  { return "承認を待っています…" }
func pairStatusApproved() string { return "接続しました！常駐を開始します…" }
func pairStatusExpired() string {
	return "登録の有効期限が切れました。やり直してください"
}

func pairStatusFailed(reason string) string {
	if reason == "" {
		return "登録できませんでした。やり直してください"
	}
	return "登録できませんでした: " + reason
}

// trayStateTip はトレイアイコンのツールチップに出す文言。
func trayStateTip(label string) string {
	if label == "" {
		return "sMCPHub Agent"
	}
	return "sMCPHub Agent — " + label
}

// formatContactTime は最終通信時刻の表示文字列。
func formatContactTime(last, now time.Time) string {
	if last.IsZero() {
		return "最終通信: —"
	}
	ago := now.Sub(last)
	if ago < 0 {
		ago = 0
	}
	var rel string
	switch {
	case ago < 2*time.Second:
		rel = "たった今"
	case ago < time.Minute:
		rel = fmt.Sprintf("%d秒前", int(ago.Seconds()))
	case ago < time.Hour:
		rel = fmt.Sprintf("%d分前", int(ago.Minutes()))
	default:
		rel = fmt.Sprintf("%d時間前", int(ago.Hours()))
	}
	return "最終通信: " + last.Format("15:04:05") + " (" + rel + ")"
}

// statusInfoLines は状態ウィンドウに出す情報行。
func statusInfoLines(hubURL, pcName string) (hub, pc, ver string) {
	if hubURL == "" {
		hubURL = "—"
	}
	if pcName == "" {
		pcName = "—"
	}
	return "Hub の URL:  " + hubURL, "PC の名前:   " + pcName, "バージョン:  " + agentVersion
}
