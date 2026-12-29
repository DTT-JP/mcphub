package main

// Legacy /api/v1 client pairing (kept only so the historical agent unit tests
// compile). sagent's runtime registers devices exclusively via Suzume Node
// Protocol v0.2 (snpPairDevice in main.go).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

func pairDevice(ctx context.Context, base, name, cfgPath string, store tokenStore) {
	c := newClient(base, "")
	p, err := c.startPairing(ctx, name)
	if err != nil {
		log.Fatalf("登録を始められません: %v", err)
	}
	fmt.Printf("\n    %s\n\n", p.Code)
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
			continue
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
			return
		default:
			log.Fatalf("登録できませんでした: %s", st.Status)
		}
	}
	log.Fatal("承認待ちの時間切れです。やり直してください")
}

var _ = http.MethodGet
