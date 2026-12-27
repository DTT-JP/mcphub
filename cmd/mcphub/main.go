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
)

type config struct {
	Listen               string   `toml:"listen"`
	PublicURL            string   `toml:"public_url"`
	DataDir              string   `toml:"data_dir"`
	WebClientURL         string   `toml:"web_client_url"`
	BoardID              string   `toml:"board_id"`
	GeminiModel          string   `toml:"gemini_model"`
	GeminiFallbackModels []string `toml:"gemini_fallback_models"`
	NotifyDriver         string   `toml:"notify_driver"`
	NotifyFrom           string   `toml:"notify_from"`
	SMTPHost             string   `toml:"smtp_host"`
	SMTPPort             int      `toml:"smtp_port"`
	SMTPUser             string   `toml:"smtp_user"`
}

func main() {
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
			log.Fatal("使い方: mcphub [-config hub.toml] [bootstrap|recover]")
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
	if h.BoardID, err = boardID(c); err != nil {
		log.Fatal(err)
	}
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
	log.Fatal(srv.ListenAndServe())
}

// boardID は hub.toml で明示された場合のみグローバル公開ボードを有効化する。
// 空の場合は無効とし、各主体ごとの個別 board_id を使用する。
func boardID(c config) (string, error) {
	return strings.TrimSpace(c.BoardID), nil
}
