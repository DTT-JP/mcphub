// MCP Hub の Windows エージェント。
//
//	sagent.exe -pair https://hub.example.com   … 端末を登録(表示されたコードを持ち主が承認)
//	sagent.exe                                  … 常駐(トレイアイコン、状態ウィンドウ、停止ボタン)
//	sagent.exe -unpair                          … 保存した端末トークンを消す
//	sagent.exe -version                         … バージョンを表示
//
// Windows 版は -H=windowsgui でビルドする (黒いコンソール窓を出さない)。
// -pair はネイティブの Win32 ペアリング画面を開き、-version / -unpair / -console は
// リダイレクト先または親コンソールに書き、どちらも無ければダイアログで見せる。
//
// 認証は端末トークン(Authorization: Bearer)。トークンは DPAPI で暗号化して保存し、ログに出さない。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mcphub/internal/selfupdate"
)

type config struct {
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}

func exeDir() string {
	p, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(p)
}

func validHubURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" {
		return "", errors.New("URL が不正です")
	}
	host := u.Hostname()
	loop := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && loop) {
		return "", errors.New("https:// の URL を指定してください(テスト用は http://127.0.0.1 だけ)")
	}
	return strings.TrimRight(raw, "/"), nil
}

func loadConfig(path string) (config, error) {
	var c config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, errors.New("config.json が読めません")
	}
	return c, nil
}

func saveConfig(path string, c config) error {
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeSecretFile(path, b)
}

func main() {
	dir := flag.String("dir", exeDir(), "設定とトークンを置くフォルダ")
	pair := flag.String("pair", "", "Hub の URL。端末を登録して終了する")
	name := flag.String("name", "", "端末の名前(省略時はホスト名)")
	unpair := flag.Bool("unpair", false, "保存した端末トークンを消す")
	version := flag.Bool("version", false, "バージョンを表示")
	consoleMode := flag.Bool("console", false, "コンソールで実行する (ペアリング画面などの GUI を使わない)")
	doUpdate := flag.Bool("update", false, "DTT-JP/mcphub Releases から最新版へ自己更新する")
	checkUpdate := flag.Bool("check-update", false, "DTT-JP/mcphub Releases で更新の有無だけ確認する")
	elevatedAction := flag.String("elevated", "", "昇格ヘルパーとして実行する管理アクション (register-task / unregister-task / restart)")
	elevatedLaunch := flag.Bool("elevated-launch", false, "内部用: 自動昇格再起動済みマーカー")
	manifestURL := flag.String("manifest", firstEnv("SAGENT_UPDATE_MANIFEST", "MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	pubKey := flag.String("pubkey", firstEnv("SAGENT_UPDATE_PUBKEY", "MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	flag.Parse()
	if *version {
		cliPrint("sagent "+agentVersion, *consoleMode)
		return
	}
	if *elevatedAction != "" {
		os.Exit(handleElevatedAction(*dir, *elevatedAction))
	}
	if *checkUpdate || *doUpdate {
		// CLI と GUI/常駐で署名検証ポリシーを揃える (未指定なら DefaultPubKey)。
		effectivePub := strings.TrimSpace(*pubKey)
		if effectivePub == "" {
			effectivePub = selfupdate.DefaultPubKey
		}
		opts := selfupdate.Options{ExpectedPubKey: effectivePub}
		res, m, err := selfupdate.CheckAuto(*manifestURL, "sagent", agentVersion, opts)
		if err != nil {
			cliPrint("更新確認に失敗しました: "+err.Error(), *consoleMode)
			os.Exit(1)
		}
		msg := fmt.Sprintf("現在: %s / 最新: %s (%s)\n取得元: %s", res.CurrentVersion, res.LatestVersion, res.Platform, res.Source)
		if !res.UpdateAvailable {
			cliPrint(msg+"\nすでに最新版です。", *consoleMode)
			return
		}
		if *checkUpdate {
			cliPrint(msg+"\n更新があります。`sagent.exe -update` で適用できます。", *consoleMode)
			return
		}
		if err := selfupdate.ApplyManifest(m, agentVersion, effectivePub, opts); err != nil {
			cliPrint("更新の適用に失敗しました: "+err.Error(), *consoleMode)
			os.Exit(1)
		}
		cliPrint(fmt.Sprintf("%s へ更新しました。エージェントを再起動してください。", res.LatestVersion), *consoleMode)
		return
	}
	// 非昇格かつ ACL でフォルダ・設定ファイルを読めない／書けない場合は自動で UAC 昇格再起動する (#10)
	// (-pair / -unpair は config.json / snp_state.json を書くため書込可否も調べる)
	if !*consoleMode && !*elevatedLaunch && !isProcessElevated() {
		needWrite := *pair != "" || *unpair
		if !canReadDirOrConfig(*dir) || (needWrite && !canWriteDir(*dir)) {
			extra := []string{"-elevated-launch"}
			if *pair != "" {
				extra = append(extra, "-pair", quoteWinArg(*pair))
			}
			if *name != "" {
				extra = append(extra, "-name", quoteWinArg(*name))
			}
			if *unpair {
				extra = append(extra, "-unpair")
			}
			if err := relaunchElevated(*dir, extra...); err != nil {
				showErrorDialog("sMCPHub Agent", "管理者権限での起動がキャンセルされました。必要な場合は再度起動してください。")
			}
			return
		}
	}
	hardenStateFiles(*dir)
	cfgPath := filepath.Join(*dir, "config.json")
	store := tokenStore{path: filepath.Join(*dir, "token.dat"), seal: dpapiSeal, open: dpapiOpen}
	if *unpair {
		_ = store.remove()
		_ = os.Remove(snpStatePath(*dir))
		_ = os.Remove(cfgPath)
		stopRunningAgent()
		cliPrint("端末の登録情報 (SNP state) と設定 (config.json) を消しました", *consoleMode)
		return
	}
	if *pair != "" {
		base, err := validHubURL(*pair)
		if err != nil {
			if *consoleMode {
				cliPrint(err.Error(), true)
			} else {
				showErrorDialog("sMCPHub Agent", err.Error())
			}
			os.Exit(1)
		}
		n := *name
		if n == "" {
			n, _ = os.Hostname()
		}
		if n == "" {
			n = "windows-pc"
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if !*consoleMode {
			// 画面付き (-H=windowsgui) はネイティブの SNP ペアリング画面を開く。
			if ok, code := runPairGUI(ctx, base, n, cfgPath, *dir); ok {
				stop()
				os.Exit(code)
			}
		}
		pairSNPDevice(ctx, base, n, cfgPath, *dir)
		return
	}
	// 常駐: 多重起動を防ぎ、既起動なら状態画面を前面に出す
	// (更新後の再起動 -elevated-launch は旧プロセスの終了を最大 30 秒待つ)
	if !acquireSingleInstanceFor(*elevatedLaunch) {
		return
	}
	lg := newFileLogger(*dir)
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		lg.Println("config.json がありません。端末の登録が必要です。")
		if !*consoleMode && runInitialPairPrompt(*dir, cfg.URL, cfg.Name) {
			return
		}
		cliPrint("まだ端末が登録されていません。スタートメニューから「sMCPHub Agent」を起動するか、管理者権限で `sagent.exe -pair https://...` を実行して登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
	st, err := loadSNPState(*dir)
	if err != nil {
		lg.Println("SNP の登録情報がありません。端末の再登録が必要です。", err)
		if !*consoleMode && runInitialPairPrompt(*dir, cfg.URL, cfg.Name,
			"SNP の登録情報 (snp_state.json) が見つかりません。旧版 (token.dat) で登録済みの場合も、SNP で使い続けるには端末の再登録が必要です。Hub URL と端末名を確認して「登録画面を開く」を押してください。") {
			return
		}
		cliPrint("端末が未登録です。旧版で登録済みの場合も再登録が必要です。管理者権限で `sagent.exe -pair <URL>` を実行して SNP v0.2 で登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
	if !*consoleMode && isProcessElevated() {
		// 自動起動タスクの登録確認 (MessageBox) は常駐 (RunSNP) をブロックしないよう
		// 別 goroutine で行う (v0.3.0-Suzume.7)。
		go ensureAutostartTask(*dir)
	}
	agent := newAgent(nil, newBackend(lg), lg)
	sess, err := newSNPSession(agent, st, lg, *dir)
	if err != nil {
		lg.Println("SNP 初期化失敗:", err)
		if !*consoleMode {
			showErrorDialog("sMCPHub Agent", "SNP の初期化に失敗しました。端末の再登録が必要な場合があります:\n"+err.Error())
		}
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	quit := func() { stop() }
	pcName := cfg.Name
	if pcName == "" {
		pcName, _ = os.Hostname()
	}
	shutdownTray := startTray(agent, trayInfo{Dir: *dir, HubURL: cfg.URL, PCName: pcName}, quit)
	startPeriodicUpdateCheck(ctx, *dir)
	lg.Println("started", agentVersion)
	revoked := false
	if err := agent.RunSNP(ctx, sess); err != nil && ctx.Err() == nil {
		lg.Println("stopped:", err)
		var apiErr *snpAPIError
		if errors.As(err, &apiErr) && apiErr.Obj.Code == "AUT201" {
			revoked = true
			if !*consoleMode {
				showBalloon("sMCPHub Agent", "この端末は Hub 側で失効しました。再登録が必要です。")
			}
		}
	}
	if shutdownTray != nil {
		shutdownTray()
		time.Sleep(150 * time.Millisecond) // トレイアイコンを片付けてから終わる
	}
	if revoked && !*consoleMode {
		// 失効後は設定ダイアログから再登録へ誘導する。
		runInitialPairPrompt(*dir, cfg.URL, cfg.Name,
			"この端末は Hub 側で失効しました (AUT201)。端末の再登録が必要です。Hub URL と端末名を確認して「登録画面を開く」を押してください。")
	}
	lg.Println("exit")
}

// firstEnv returns the first non-empty environment value among names.
func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func newFileLogger(dir string) *log.Logger {
	path := filepath.Join(dir, "agent.log")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		// 新規作成時はフォルダの Users:(RX) を継承しないよう、ACL を設定した
		// 空ファイルを先に作る。失敗しても下の OpenFile で作成を試みる。
		_ = writeSecretFile(path, nil)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return log.New(os.Stderr, "", log.LstdFlags)
	}
	return log.New(f, "", log.LstdFlags)
}

// pairSNPDevice performs Suzume Node Protocol v0.2 pairing in console mode:
// discovery + signed_bundle verification (fail closed), POST /pair (TOFU
// server_key), Crockford confirmation code, reveal, and wait for owner
// approval. Errors are printed with cliPrint and exit non-zero (no silent
// log.Fatalf in the GUI binary).
func pairSNPDevice(ctx context.Context, base, name, cfgPath, dir string) {
	fail := func(msg string) {
		cliPrint(msg, true)
		os.Exit(1)
	}
	if _, _, err := snpDiscover(ctx, base, nil); err != nil {
		fail(fmt.Sprintf("Hub の signed_bundle を検証できません (fail closed): %v", err))
	}
	st, err := snpPair(ctx, base, name, dir, func(msg string) { cliPrint(msg, true) }, nil)
	if err != nil {
		fail(fmt.Sprintf("SNP 登録に失敗: %v", err))
	}
	if err := saveConfig(cfgPath, config{URL: base, Name: name}); err != nil {
		fail("config.json を書けません: " + err.Error())
	}
	if err := saveSNPState(dir, st); err != nil {
		fail("snp_state.json を書けません: " + err.Error())
	}
	cliPrint("登録しました (node_id="+st.NodeID+")。sagent.exe を起動してください。", true)
}
