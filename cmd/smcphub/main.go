package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/BurntSushi/toml"

	"mcphub/internal/hub"
	"mcphub/internal/selfupdate"
)

type config struct {
	Listen               string   `toml:"listen"`
	PublicURL            string   `toml:"public_url"`
	DataDir              string   `toml:"data_dir"`
	WebClientURL         string   `toml:"web_client_url"`
	GeminiModel          string   `toml:"gemini_model"`
	GeminiFallbackModels []string `toml:"gemini_fallback_models"`
}

const hubVersion = hub.Version

// selfUpdateComponent は GitHub Releases を引くときのコンポーネント名。
// "mcphub" は Suzume チャンネル対象外 (安定版の旧 mcphub を見てしまう) なので "smcphub"。
const selfUpdateComponent = "smcphub"

// サービス名。smcphub.service だけを操作し、旧 mcphub.service には絶対に触らない
// (存在すれば警告のみ)。
const (
	serviceName       = "smcphub"
	legacyServiceName = "mcphub"
)

// serviceUnitDirs は systemd のユニットファイルを探すディレクトリ (テストで差し替える)。
var serviceUnitDirs = []string{"/etc/systemd/system", "/run/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"}

// serviceActive は systemctl が使える環境で name.service が active かを返す。
func serviceActive(name string) bool {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	return exec.Command("systemctl", "is-active", "--quiet", name).Run() == nil
}

// serviceUnitExists は name.service のユニットファイルがあるかを返す。
func serviceUnitExists(name string) bool {
	for _, d := range serviceUnitDirs {
		if _, err := os.Stat(filepath.Join(d, name+".service")); err == nil {
			return true
		}
	}
	return false
}

// updateCheck / updateApply / stdinIsTTY are indirections so tests can exercise
// runSelfUpdate against an httptest release server.
var (
	updateCheck         = selfupdate.CheckAuto
	updateApply         = selfupdate.ApplyManifest
	stdinIsTTY          = func() bool { return isTTY(os.Stdin) }
	updateAPIBase       = ""    // tests: httptest base URL
	updateAllowLoopback = false // tests: allow http://127.0.0.1
)

// versionLine is what `smcphub --version` / `smcphub version` prints. The binary
// names itself smcphub (not mcphub) to match shubctl and the rest of SuzumeMCP.
func versionLine() string {
	return "smcphub v" + hubVersion
}

func usageText() string {
	return `使い方: smcphub [-config hub.toml] [サブコマンド]

サブコマンド:
  (なし)     MCP Hub サーバーを起動
  status     設定・data_dir・サービス状態を表示
  doctor     書込可否・ポート・版の簡易診断を実行
  version    バージョンを表示
  update     最新版へ更新 (--check / --yes / --manifest / --pubkey)
  pair <8文字> 端末に表示された英数字 8 文字コード (XXXX-XXXX) をローカルで承認
             1台目 (Owner 不在) なら name="owner" の管理者を作成し Owner 権限を付与
  recover    緊急用: 全クライアント・端末・セッションを無効化 (以後は端末の登録 → pair で再登録)
  help       このヘルプを表示`
}

// firstEnv は env の中から最初の空でない値を返す (SMCPHUB_* を先に見て、旧 MCPHUB_* にも対応)。
func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func resolveConfigPath(flagVal string, explicitlySet bool) string {
	if explicitlySet {
		return flagVal
	}
	// Suzume 版は SMCPHUB_CONFIG だけを見る (旧 mcphub の MCPHUB_CONFIG を拾って
	// 古いサーバーの設定を読まないようにする)。
	if env := strings.TrimSpace(os.Getenv("SMCPHUB_CONFIG")); env != "" {
		return env
	}
	if _, err := os.Stat(flagVal); err == nil {
		return flagVal
	}
	if _, err := os.Stat("hub.toml"); err == nil {
		return "hub.toml"
	}
	return flagVal
}

func formatDBOpenError(cfgPath, dataDir string, err error) string {
	return fmt.Sprintf(`データベースを開けませんでした: %v
設定ファイル: %s
data_dir: %s

確認・対処:
  1. 稼働中サービスの状態確認: systemctl status smcphub
  2. 一般ユーザーから管理する場合: shubctl status
  3. サービスユーザーで実行する場合: sudo -u smcphub smcphub -config %s status
  4. 権限エラー (SQLITE_CANTOPEN) の場合、data_dir の所有者と書込権限を確認してください。`, err, cfgPath, dataDir, cfgPath)
}

func runStatus(cfgPath string) error {
	fmt.Println(versionLine())
	fmt.Printf("設定ファイル: %s\n", cfgPath)
	var c config
	if _, err := toml.DecodeFile(cfgPath, &c); err != nil {
		fmt.Printf("設定読み込み: 失敗 (%v)\n", err)
		return err
	}
	fmt.Printf("待受: %s\n", c.Listen)
	fmt.Printf("public_url: %s\n", c.PublicURL)
	fmt.Printf("data_dir: %s\n", c.DataDir)
	dbPath := filepath.Join(c.DataDir, "smcphub.db")
	if fi, err := os.Stat(dbPath); err == nil {
		fmt.Printf("DB: %s (%d bytes)\n", dbPath, fi.Size())
	} else {
		fmt.Printf("DB: %s (未確認: %v)\n", dbPath, err)
	}
	if _, err := exec.LookPath("systemctl"); err == nil {
		active := serviceActive(serviceName)
		state := "inactive"
		if active {
			state = "active"
		}
		fmt.Printf("サービス (%s.service): %s\n", serviceName, state)
		// 旧 mcphub.service には触らない (別サービス)。存在するなら警告だけ出す。
		if serviceUnitExists(legacyServiceName) {
			fmt.Printf("警告: 旧 %s.service が存在しますが、別サービスとして無視します (停止・再起動しません)。\n", legacyServiceName)
		}
	}
	return nil
}

// checkDataDirWritable verifies that data_dir is usable. Normal startup creates
// it with os.MkdirAll(c.DataDir, 0o700) before opening the database, so when
// data_dir (or some of its parents) does not exist yet the nearest existing
// directory is probed instead of failing with ENOENT. Nothing is created.
func checkDataDirWritable(dataDir string) error {
	probe := filepath.Clean(dataDir)
	for {
		fi, err := os.Stat(probe)
		if err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("%s はディレクトリではありません", probe)
			}
			break
		}
		if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return err
		}
		probe = parent
	}
	f, err := os.CreateTemp(probe, ".mcphub-doctor-*")
	if err != nil {
		return fmt.Errorf("ディレクトリ %s に書き込めません: %w", probe, err)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

func runDoctor(cfgPath string) error {
	fmt.Printf("smcphub doctor (v%s)\n", hubVersion)
	ok := true
	var c config
	if _, err := toml.DecodeFile(cfgPath, &c); err != nil {
		fmt.Printf("[NG] 設定ファイル (%s): %v\n", cfgPath, err)
		return fmt.Errorf("診断に失敗しました")
	}
	fmt.Printf("[OK] 設定ファイル: %s\n", cfgPath)

	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		fmt.Printf("[NG] listen 形式が不正: %s\n", c.Listen)
		ok = false
	} else if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		fmt.Printf("[NG] listen はループバックにしてください: %s\n", c.Listen)
		ok = false
	} else {
		fmt.Printf("[OK] listen: %s (port %s)\n", c.Listen, port)
	}

	if c.DataDir == "" {
		fmt.Println("[NG] data_dir が空です")
		ok = false
	} else if err := checkDataDirWritable(c.DataDir); err != nil {
		fmt.Printf("[NG] data_dir 書込不可 (%s): %v\n", c.DataDir, err)
		ok = false
	} else {
		fmt.Printf("[OK] data_dir 書込可: %s\n", c.DataDir)
	}

	if !ok {
		return fmt.Errorf("診断で問題が見つかりました")
	}
	fmt.Println("診断完了: 問題は見つかりませんでした。")
	return nil
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version":
			fmt.Println(versionLine())
			return
		case "help", "-h", "--help":
			fmt.Println(usageText())
			return
		case "update":
			if err := runSelfUpdate(os.Args[2:]); err != nil {
				log.Fatal(err)
			}
			return
		}
	}

	path := flag.String("config", "/etc/smcphub/hub.toml", "hub.toml のパス")
	flag.Parse()
	explicitCfg := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicitCfg = true
		}
	})
	cfgPath := resolveConfigPath(*path, explicitCfg)

	cmd := flag.Arg(0)
	switch cmd {
	case "help":
		fmt.Println(usageText())
		return
	case "version":
		fmt.Println(versionLine())
		return
	case "update":
		if err := runSelfUpdate(flag.Args()[1:]); err != nil {
			log.Fatal(err)
		}
		return
	case "status":
		if err := runStatus(cfgPath); err != nil {
			log.Fatal(err)
		}
		return
	case "doctor":
		if err := runDoctor(cfgPath); err != nil {
			log.Fatal(err)
		}
		return
	case "":
		// 続行して設定読み込み・DB オープン
	case "pair":
		if err := runPair(cfgPath, flag.Args()[1:], os.Stdin, isTTY(os.Stdin), os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	case "recover":
		// 続行して設定読み込み・DB オープン
	default:
		fmt.Fprintln(os.Stderr, usageText())
		os.Exit(1)
	}

	var c config
	if _, err := toml.DecodeFile(cfgPath, &c); err != nil {
		log.Fatalf("設定ファイル (%s) を読めません: %v", cfgPath, err)
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		log.Fatal("listen は 127.0.0.1 などのループバックにしてください")
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		log.Fatal(formatDBOpenError(cfgPath, c.DataDir, err))
	}
	h, err := hub.Open(filepath.Join(c.DataDir, "smcphub.db"))
	if err != nil {
		log.Fatal(formatDBOpenError(cfgPath, c.DataDir, err))
	}
	defer h.Close()

	if cmd != "" {
		switch cmd {
		case "recover":
			if err := h.Recover(); err != nil {
				log.Fatal(err)
			}
			fmt.Println(recoverGuideText())
		}
		return
	}

	h.PublicURL = strings.TrimRight(c.PublicURL, "/")
	h.WebClientURL = strings.TrimRight(c.WebClientURL, "/")
	h.GeminiKey, h.GeminiModel = os.Getenv("GEMINI_API_KEY"), c.GeminiModel
	h.GeminiFallbackModels = c.GeminiFallbackModels
	go func() {
		for {
			h.Cleanup()
			time.Sleep(time.Hour)
		}
	}()
	srv := &http.Server{Addr: c.Listen, Handler: h.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 64 << 10}
	go func() { // 停止時は購読ストリームを丁寧に閉じてから落とす
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		h.ShutdownSubscribers("server_shutdown")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()
	log.Printf("listening on %s", c.Listen)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func isTTY(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func updateVersionMarker(version string) {
	const versionFile = "/etc/smcphub/VERSION"
	if _, err := os.Stat("/etc/smcphub"); err != nil {
		return
	}
	v := strings.TrimSpace(version)
	if v != "" && !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if v != "" {
		_ = os.WriteFile(versionFile, []byte(v+"\n"), 0o644)
	}
}

// restartSmcphubIfActive restarts smcphub.service when it is active. 旧
// mcphub.service は別サービスなので絶対に操作しない (存在すれば警告のみ)。
func restartSmcphubIfActive() {
	if os.Geteuid() != 0 {
		fmt.Println("再起動コマンド: sudo systemctl restart smcphub")
		return
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		fmt.Println("systemd が見つかりません。手動で smcphub を再起動してください。")
		return
	}
	if !serviceActive(serviceName) {
		if serviceUnitExists(legacyServiceName) {
			fmt.Printf("警告: 旧 %s.service は存在しますが、別サービスなので操作しません (停止・再起動しません)。smcphub の起動: sudo systemctl start smcphub\n", legacyServiceName)
			return
		}
		fmt.Println("smcphub サービスは停止中です。起動コマンド: sudo systemctl start smcphub")
		return
	}
	if err := exec.Command("systemctl", "restart", serviceName).Run(); err != nil {
		fmt.Printf("警告: サービスの再起動に失敗しました (%v)。手動で確認してください: sudo systemctl status smcphub\n", err)
		return
	}
	time.Sleep(500 * time.Millisecond)
	if !serviceActive(serviceName) {
		fmt.Println("警告: 再起動後に smcphub が active になっていません。ログを確認してください: journalctl -u smcphub -n 50 --no-pager")
		return
	}
	fmt.Println("smcphub サービスを再起動しました。")
}

func runSelfUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	manifestURL := fs.String("manifest", firstEnv("SMCPHUB_UPDATE_MANIFEST", "MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	checkOnly := fs.Bool("check", false, "確認のみ（更新は適用しない）")
	yes := fs.Bool("yes", false, "確認を省略して適用")
	pubKey := fs.String("pubkey", firstEnv("SMCPHUB_UPDATE_PUBKEY", "MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*checkOnly {
		exePath, err := os.Executable()
		if err != nil {
			return err
		}
		if err := selfupdate.CheckWritable(exePath); err != nil {
			return fmt.Errorf("書き込み権限がありません: %w\n`sudo smcphub update` で実行してください（または `sudo bash shub.sh update`）", err)
		}
	}
	effectivePub := strings.TrimSpace(*pubKey)
	if effectivePub == "" {
		effectivePub = selfupdate.DefaultPubKey
	}
	opts := selfupdate.Options{ExpectedPubKey: effectivePub, GitHubAPIBase: updateAPIBase, AllowLoopback: updateAllowLoopback}
	res, m, err := updateCheck(*manifestURL, selfUpdateComponent, hubVersion, opts)
	if err != nil {
		return err
	}
	fmt.Printf("現在: v%s / 最新: %s (%s)\n取得元: %s\n", res.CurrentVersion, res.LatestVersion, res.Platform, res.Source)
	if !res.UpdateAvailable {
		fmt.Println("すでに最新版です。")
		return nil
	}
	if res.Notes != "" {
		fmt.Printf("リリースノート: %s\n", res.Notes)
	}
	if res.AssetURL == "" {
		return fmt.Errorf("この環境 (%s) 向けのリリースファイルが見つかりません", res.Platform)
	}
	if *checkOnly {
		return nil
	}
	if !*yes {
		if !stdinIsTTY() {
			return fmt.Errorf("非対話モードで適用するには --yes を付けて再実行してください")
		}
		fmt.Print("更新を適用しますか？ [y/N]: ")
		ans, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		ans = strings.ToLower(strings.TrimSpace(ans))
		if ans != "y" && ans != "yes" {
			fmt.Println("中止しました。")
			return nil
		}
	}
	if effectivePub == "" {
		fmt.Fprintln(os.Stderr, "警告: Ed25519 公開鍵 (--pubkey / SMCPHUB_UPDATE_PUBKEY) が未指定のため、HTTPS と SHA-256 のみで検証します。")
	}
	if err := updateApply(m, hubVersion, effectivePub, opts); err != nil {
		return err
	}
	updateVersionMarker(res.LatestVersion)
	fmt.Printf("%s に更新しました。\n", res.LatestVersion)
	restartSmcphubIfActive()
	return nil
}
