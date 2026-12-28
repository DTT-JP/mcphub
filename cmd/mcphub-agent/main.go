// MCP Hub の Windows エージェント。
//
//	mcphub-agent.exe -pair https://hub.example.com   … 端末を登録(表示されたコードを持ち主が承認)
//	mcphub-agent.exe                                  … 常駐(トレイアイコン、状態ウィンドウ、停止ボタン)
//	mcphub-agent.exe -unpair                          … 保存した端末トークンを消す
//	mcphub-agent.exe -version                         … バージョンを表示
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
	manifestURL := flag.String("manifest", os.Getenv("MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	pubKey := flag.String("pubkey", os.Getenv("MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	flag.Parse()
	if *version {
		cliPrint("mcphub-agent "+agentVersion, *consoleMode)
		return
	}
	if *elevatedAction != "" {
		os.Exit(handleElevatedAction(*dir, *elevatedAction))
	}
	if *checkUpdate || *doUpdate {
		opts := selfupdate.Options{ExpectedPubKey: strings.TrimSpace(*pubKey)}
		res, m, err := selfupdate.CheckAuto(*manifestURL, "mcphub-agent", agentVersion, opts)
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
			cliPrint(msg+"\n更新があります。`mcphub-agent.exe -update` で適用できます。", *consoleMode)
			return
		}
		if err := selfupdate.ApplyManifest(m, agentVersion, strings.TrimSpace(*pubKey), opts); err != nil {
			cliPrint("更新の適用に失敗しました: "+err.Error(), *consoleMode)
			os.Exit(1)
		}
		cliPrint(fmt.Sprintf("%s へ更新しました。エージェントを再起動してください。", res.LatestVersion), *consoleMode)
		return
	}
	// 非昇格かつ ACL でフォルダ・設定ファイルを読めない場合は自動で UAC 昇格再起動する (#10)
	if !*consoleMode && !*elevatedLaunch && !isProcessElevated() && !canReadDirOrConfig(*dir) {
		extra := []string{"-elevated-launch"}
		if *pair != "" {
			extra = append(extra, "-pair", `"`+strings.ReplaceAll(*pair, `"`, `\"`)+`"`)
		}
		if *name != "" {
			extra = append(extra, "-name", `"`+strings.ReplaceAll(*name, `"`, `\"`)+`"`)
		}
		if *unpair {
			extra = append(extra, "-unpair")
		}
		if err := relaunchElevated(*dir, extra...); err != nil {
			showErrorDialog("MCP Hub Agent", "管理者権限での起動がキャンセルされました。必要な場合は再度起動してください。")
		}
		return
	}
	// 旧版が作成した config.json / token.dat / agent.log が Users 読取可のまま
	// 残っていれば制限し直す (Codex P1: PR #46)。昇格時のみ実際に変更する。
	hardenStateFiles(*dir)
	cfgPath := filepath.Join(*dir, "config.json")
	store := tokenStore{path: filepath.Join(*dir, "token.dat"), seal: dpapiSeal, open: dpapiOpen}
	if *unpair {
		if err := store.remove(); err != nil {
			log.Fatal("トークンを消せません")
		}
		cliPrint("端末トークンを消しました", *consoleMode)
		return
	}
	if *pair != "" {
		base, err := validHubURL(*pair)
		if err != nil {
			showErrorDialog("MCP Hub Agent", err.Error())
			log.Fatal(err)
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
			// Windows ではネイティブの Win32 ペアリング画面を出す (黒いコンソールを開かない)
			if handled, code := runPairGUI(ctx, base, n, cfgPath, *dir, store); handled {
				if code != 0 {
					os.Exit(code)
				}
				return
			}
		}
		if *consoleMode {
			prepareStdout(true)
		}
		pairDevice(ctx, base, n, cfgPath, store)
		return
	}
	// 常駐: 多重起動を防ぎ、既起動なら状態画面を前面に出す
	if !acquireSingleInstance() {
		return
	}
	lg := newFileLogger(*dir)
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		lg.Println("config.json がありません。端末の登録が必要です。")
		if !*consoleMode && runInitialPairPrompt(*dir, cfg.URL, cfg.Name) {
			return
		}
		cliPrint("まだ端末が登録されていません。スタートメニューから「MCP Hub Agent」を起動するか、管理者権限で `mcphub-agent.exe -pair https://...` を実行して登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
	token, err := store.load()
	if err != nil {
		lg.Println("端末トークンがありません。端末の再登録が必要です。")
		if !*consoleMode && runInitialPairPrompt(*dir, cfg.URL, cfg.Name) {
			return
		}
		cliPrint("端末トークンがありません。スタートメニューから「MCP Hub Agent」を起動するか、管理者権限で `mcphub-agent.exe -pair <URL>` を実行して登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
	if !*consoleMode && isProcessElevated() {
		ensureAutostartTask(*dir)
	}
	c := newClient(cfg.URL, token)
	agent := newAgent(c, newBackend(lg), lg)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	quit := func() { stop() }
	pcName := cfg.Name
	if pcName == "" {
		pcName, _ = os.Hostname()
	}
	shutdownTray := startTray(agent, trayInfo{Dir: *dir, HubURL: cfg.URL, PCName: pcName}, quit)
	startPeriodicUpdateCheck(ctx)
	lg.Println("started", agentVersion)
	if err := agent.Run(ctx); err != nil && ctx.Err() == nil {
		lg.Println("stopped:", err)
	}
	if shutdownTray != nil {
		shutdownTray()
		time.Sleep(150 * time.Millisecond) // トレイアイコンを片付けてから終わる
	}
	lg.Println("exit")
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

// pairDevice は端末の登録を行う (コンソール版)。表示されたコードを持ち主が hubctl で承認するとトークンがもらえる。
func pairDevice(ctx context.Context, base, name, cfgPath string, store tokenStore) {
	c := newClient(base, "")
	p, err := c.startPairing(ctx, name)
	if err != nil {
		log.Fatalf("登録を始められません: %v", err)
	}
	fmt.Println("この端末を MCP Hub に登録します。")
	fmt.Println("持ち主は次のコードを承認してください(10分以内):")
	fmt.Printf("\n    %s\n\n", p.Code)
	fmt.Printf("承認コマンド: %s\n", approveCommand(p.Code))
	fmt.Printf("(旧来の REST: hubctl POST /api/admin/pairing/approve '{\"code\":\"%s\"}')\n\n", p.Code)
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
				log.Fatal("登録の有効期限が切れました。やり直してください")
			}
			continue // 一時的な通信エラーは待つ
		}
		switch st.Status {
		case "pending":
			continue
		case "approved":
			if st.Token == "" {
				log.Fatal("トークンを受け取れませんでした")
			}
			if err := saveConfig(cfgPath, config{URL: base, Name: name}); err != nil {
				log.Fatal("config.json を書けません")
			}
			if err := store.save(st.Token); err != nil {
				log.Fatal(err)
			}
			fmt.Println("登録しました。mcphub-agent.exe を起動してください(タスクスケジューラに登録済みなら自動で動きます)。")
			return
		default:
			log.Fatalf("登録できませんでした: %s", st.Status)
		}
	}
	log.Fatal("承認待ちの時間切れです。やり直してください")
}
