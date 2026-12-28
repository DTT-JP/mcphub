package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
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
	NotifyDriver         string   `toml:"notify_driver"`
	NotifyFrom           string   `toml:"notify_from"`
	SMTPHost             string   `toml:"smtp_host"`
	SMTPPort             int      `toml:"smtp_port"`
	SMTPUser             string   `toml:"smtp_user"`
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("mcphub v" + hubVersion)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "update" {
		if err := runSelfUpdate(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	path := flag.String("config", "/etc/mcphub/hub.toml", "hub.toml のパス")
	flag.Parse()
	var c config
	if _, err := toml.DecodeFile(*path, &c); err != nil {
		log.Fatal(err)
	}
	host, _, err := net.SplitHostPort(c.Listen)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		log.Fatal("listen は 127.0.0.1 などのループバックにしてください")
	}
	if err := os.MkdirAll(c.DataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	h, err := hub.Open(filepath.Join(c.DataDir, "mcphub.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer h.Close()
	if cmd := flag.Arg(0); cmd != "" {
		var code string
		switch cmd {
		case "bootstrap":
			code, err = h.NewBootstrapCode()
		case "recover":
			code, err = h.Recover()
		default:
			log.Fatal("使い方: mcphub [-config hub.toml] [bootstrap|recover|version|update]")
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(code)
		return
	}
	h.PublicURL = strings.TrimRight(c.PublicURL, "/")
	h.WebClientURL = strings.TrimRight(c.WebClientURL, "/")
	h.GeminiKey, h.GeminiModel = os.Getenv("GEMINI_API_KEY"), c.GeminiModel
	h.GeminiFallbackModels = c.GeminiFallbackModels
	h.NotifyDriver = strings.TrimSpace(strings.ToLower(c.NotifyDriver))
	h.NotifyFrom = strings.TrimSpace(c.NotifyFrom)
	h.ResendAPIKey = os.Getenv("RESEND_API_KEY")
	h.SMTPHost = strings.TrimSpace(c.SMTPHost)
	h.SMTPPort = c.SMTPPort
	if h.SMTPPort <= 0 {
		h.SMTPPort = 587
	}
	h.SMTPUser = c.SMTPUser
	h.SMTPPass = os.Getenv("SMTP_PASS")
	go func() {
		for {
			h.Cleanup()
			time.Sleep(time.Hour)
		}
	}()
	go func() {
		for {
			time.Sleep(time.Minute)
			h.SweepReminders()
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


const hubVersion = "0.2.1"

func runSelfUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	manifestURL := fs.String("manifest", os.Getenv("MCPHUB_UPDATE_MANIFEST"), "更新マニフェストの HTTPS URL (省略時は DTT-JP/mcphub Releases)")
	checkOnly := fs.Bool("check", false, "確認のみ（更新は適用しない）")
	yes := fs.Bool("yes", false, "確認を省略して適用")
	pubKey := fs.String("pubkey", os.Getenv("MCPHUB_UPDATE_PUBKEY"), "Ed25519 公開鍵 (hex、任意)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	effectivePub := strings.TrimSpace(*pubKey)
	if effectivePub == "" {
		effectivePub = selfupdate.DefaultPubKey
	}
	opts := selfupdate.Options{ExpectedPubKey: effectivePub}
	res, m, err := selfupdate.CheckAuto(*manifestURL, "mcphub", hubVersion, opts)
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
		return fmt.Errorf("適用するには --yes を付けて再実行してください")
	}
	if effectivePub == "" {
		fmt.Fprintln(os.Stderr, "警告: Ed25519 公開鍵 (--pubkey / MCPHUB_UPDATE_PUBKEY) が未指定のため、HTTPS と SHA-256 のみで検証します。")
	}
	if err := selfupdate.ApplyManifest(m, hubVersion, effectivePub, opts); err != nil {
		return err
	}
	fmt.Printf("%s に更新しました。サービスを再起動してください。\n", res.LatestVersion)
	return nil
}
