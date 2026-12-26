package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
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
	Listen       string `toml:"listen"`
	PublicURL    string `toml:"public_url"`
	DataDir      string `toml:"data_dir"`
	WebClientURL string `toml:"web_client_url"`
	BoardID      string `toml:"board_id"`
	GeminiModel  string `toml:"gemini_model"`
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
	if h.BoardID, err = boardID(c); err != nil {
		log.Fatal(err)
	}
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
	log.Fatal(srv.ListenAndServe())
}

// boardID は設定が空なら初回に生成して data_dir に保存する。
func boardID(c config) (string, error) {
	if c.BoardID != "" {
		return c.BoardID, nil
	}
	path := filepath.Join(c.DataDir, "board_id")
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(b)
	return id, os.WriteFile(path, []byte(id), 0o600)
}
