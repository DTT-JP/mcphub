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
	return os.WriteFile(path, b, 0o644)
}

func main() {
	dir := flag.String("dir", exeDir(), "設定とトークンを置くフォルダ")
	pair := flag.String("pair", "", "Hub の URL。端末を登録して終了する")
	name := flag.String("name", "", "端末の名前(省略時はホスト名)")
	unpair := flag.Bool("unpair", false, "保存した端末トークンを消す")
	version := flag.Bool("version", false, "バージョンを表示")
	consoleMode := flag.Bool("console", false, "コンソールで実行する (ペアリング画面などの GUI を使わない)")
	flag.Parse()
	if *version {
		cliPrint("mcphub-agent "+agentVersion, *consoleMode)
		return
	}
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
	// 常駐
	lg := newFileLogger(*dir)
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		lg.Println("config.json がありません。先に mcphub-agent.exe -pair <URL> で登録してください")
		cliPrint("設定がありません。先に `mcphub-agent.exe -pair https://...` で端末を登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
	}
	token, err := store.load()
	if err != nil {
		lg.Println("端末トークンがありません。先に -pair で登録してください")
		cliPrint("端末トークンがありません。先に `mcphub-agent.exe -pair <URL>` で端末を登録してください。", *consoleMode)
		time.Sleep(3 * time.Second)
		os.Exit(2)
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
