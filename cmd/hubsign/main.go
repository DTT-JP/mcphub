// hubsign は MCPHub のリリースアセット向け Ed25519 署名・鍵生成ツール（外部依存なし）。
//
// 鍵ペア生成 (手元で1回だけ実行し、秘密鍵を GitHub Secrets MCPHUB_RELEASE_SIGNING_KEY へ登録):
//   go run ./cmd/hubsign -genkey
//
// リリース署名 (CI で実行し、各ファイルに <file>.sig を出力):
//   go run ./cmd/hubsign -sign -key-env MCPHUB_RELEASE_SIGNING_KEY release/mcphub release/hubctl ...
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
)

func main() {
	genkey := flag.Bool("genkey", false, "新しい Ed25519 鍵ペアを生成して hex で表示")
	sign := flag.Bool("sign", false, "指定ファイルに <file>.sig (hex Ed25519 署名) を生成")
	keyEnv := flag.String("key-env", "MCPHUB_RELEASE_SIGNING_KEY", "秘密鍵 (hex) を読む環境変数名")
	flag.Parse()

	switch {
	case *genkey:
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			log.Fatalf("鍵生成に失敗しました: %v", err)
		}
		fmt.Printf("PUBLIC_KEY_HEX=%s\n", hex.EncodeToString(pub))
		fmt.Printf("PRIVATE_KEY_HEX=%s\n", hex.EncodeToString(priv.Seed()))
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, "1. PRIVATE_KEY_HEX は GitHub Secrets の MCPHUB_RELEASE_SIGNING_KEY に登録し、安全に保管してください。")
		fmt.Fprintln(os.Stderr, "2. PUBLIC_KEY_HEX は internal/selfupdate/selfupdate.go の DefaultPubKey に埋め込んでください。")

	case *sign:
		files := flag.Args()
		if len(files) == 0 {
			log.Fatal("署名するファイルを1つ以上指定してください")
		}
		rawHex := strings.TrimSpace(os.Getenv(*keyEnv))
		if rawHex == "" {
			log.Fatalf("環境変数 %s が未設定です", *keyEnv)
		}
		keyBytes, err := hex.DecodeString(rawHex)
		if err != nil {
			log.Fatalf("秘密鍵の hex デコードに失敗しました: %v", err)
		}
		var priv ed25519.PrivateKey
		switch len(keyBytes) {
		case ed25519.SeedSize: // 32 bytes
			priv = ed25519.NewKeyFromSeed(keyBytes)
		case ed25519.PrivateKeySize: // 64 bytes
			priv = ed25519.PrivateKey(keyBytes)
		default:
			log.Fatalf("秘密鍵長が不正です: %d bytes (32 または 64 を期待)", len(keyBytes))
		}
		for _, p := range files {
			data, err := os.ReadFile(p)
			if err != nil {
				log.Fatalf("読み込み失敗 %s: %v", p, err)
			}
			sig := ed25519.Sign(priv, data)
			sigPath := p + ".sig"
			if err := os.WriteFile(sigPath, []byte(hex.EncodeToString(sig)+"\n"), 0o644); err != nil {
				log.Fatalf("署名書き出し失敗 %s: %v", sigPath, err)
			}
			fmt.Printf("SIGNED %s -> %s\n", p, sigPath)
		}

	default:
		flag.Usage()
		os.Exit(2)
	}
}
