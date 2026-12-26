# MCP Hub (最小版)

MCP: https://mcp.dttjp.com/mcp / 管理画面: https://mcp.dttjp.com/admin

## 導入 (Debian)
E2.Micro は mcphub-linux-amd64、A1 は mcphub-linux-arm64 を使います。

```sh
sudo cp mcphub-linux-amd64 /usr/local/bin/mcphub
sudo chmod 755 /usr/local/bin/mcphub
sudo cp deploy/mcphub.service /etc/systemd/system/
sudo install -m 600 /dev/null /etc/mcphub.env
sudo nano /etc/mcphub.env
```

/etc/mcphub.env の中身 (パスワードは12文字以上の長いものに):

```
HUB_URL=https://mcp.dttjp.com
HUB_ADDR=127.0.0.1:8080
HUB_ADMIN_PASSWORD=ここを変える
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now mcphub
curl -i http://127.0.0.1:8080/admin
```

## Cloudflare Tunnel
dttjp.com の DNS が Cloudflare にあることが前提です。
ダッシュボードで Tunnel を作り、表示される手順で cloudflared を VPS に入れて、
公開ホスト名 `mcp.dttjp.com` の転送先を `http://localhost:8080` にします。ポート開放は不要です。
AI からの接続がブロックされる場合は、このホスト名のボット対策を確認してください。

## 接続
- Muse: チャットで URL を伝えてカスタムコネクタを作り、管理画面で発行したトークンを専用の入力欄に入れる
- Dots / Gemini Tasks: URL を登録して OAuth を選ぶ。許可画面で管理パスワードを入力する

`ping` で読み取り、`write_note` で書き込みを確認し、管理画面のログを見ます。

## ソースからビルド
```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o mcphub-linux-amd64 .
```

## 端末の追加 (Windows)
1. 管理画面の「端末を追加」で名前を入れ、表示された `dev_` トークンを控える
2. `hub-agent.exe` と `install.ps1` のあるフォルダに `agent.json` を作る
   `{"url":"https://mcp.dttjp.com","token":"dev_..."}`
3. 管理者の PowerShell で `powershell -ExecutionPolicy Bypass -File .\install.ps1`

緊急停止は管理画面で端末を「無効にする」。実行中の操作まで止めるには `Stop-ScheduledTask HubAgent`。
ログは `C:\Program Files\HubAgent\agent.log` です。

## 端末の追加 (Linux / Termux)
対応する `hub-agent-*` と `agent.json` を同じフォルダに置いて実行します(コマンドとファイル操作のみ)。
Termux でうまく動かない場合は `pkg install golang` のあと `go build ./agent` してください。
