# MCP Hub 完成版セット

MCP Hub(サーバー) + hubctl(操作クライアント) + Windows エージェント のソースとビルド済みバイナリです。

## いちばん簡単な導入 (ビルド不要・2ステップ)

ビルドは GitHub Actions がすべて行い、Release に一式を添付します → https://github.com/DTT-JP/mcphub/releases/latest

**① Hub (サーバー / VPS)** — 1行で取得・検証・設定・systemd登録・起動まで:

```bash
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-install.sh | sudo bash
```

- 設定変更 `… | sudo bash -s -- configure` / 更新 `… -- upgrade` / 状態 `… -- status` /
  登録コード `… -- bootstrap` / アンインストール `… -- uninstall` (設定とデータも消すなら `… -- uninstall --purge`)
- アンインストーラー単体: `curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-uninstall.sh | sudo bash`
- 更新ツール単体: `curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub-update.sh | sudo bash`
  (版の比較・SHA-256 照合・バックアップ・起動しなければ自動で元に戻す。`--check` で確認だけ)
- 表示された登録コードで、自分のPCから `hubctl register https://hub.example.com <登録コード> my-pc`。

**② Windows エージェント (PC)** — Release の **`mcphub-agent-setup.exe`** をダウンロードしてダブルクリックするだけ:

1. UAC (管理者権限) → インストール先 → タスク (タスクスケジューラ登録 / ACL 強化 / hubctl.exe も入れる) → Hub の URL と PC の名前を入力
2. 最後の画面で「端末の登録 (ペアリング) を今すぐ始める」にチェックが入ったまま「完了」→ 8文字のコードを表示
3. Hub に登録済みの端末から承認: `hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'`

更新はスタートメニューの「MCP Hub Agent」→「MCP Hub Agent を更新」(`update.ps1`: 版の比較・SHA-256 照合・バックアップ・起動しなければ自動で元に戻す。`config.json`/`token.dat` は保持)。
アンインストールは Windows の「設定 > アプリ」から (トークンと設定を消すか聞かれます)。

## まず読むもの
1. **START_HERE.md** … 導入ガイド(5ステップ + 3ステップ)とつまずき Q&A
2. docs/SPEC.md … 仕様(正)
3. docs/AGENT.md … Hub とエージェントの取り決め(直接転送・エラーコード含む)
4. api/openapi.yaml と docs/API_BODIES.md … HTTP API
5. db/schema.sql … DB の表
6. config/ … 設定値(settings.json は API で変更可、hub.toml は起動時)
7. IMPLEMENTATION.md … 実装状況・決めごと・未確認事項
8. SECURITY_AUDIT.md … セキュリティ監査の結果
9. current/ … 初期の参考コード(互換性なし。ビルド対象ではない)

## 構成
- `cmd/mcphub` … Hub 本体(Linux/amd64、CGO 不要、SQLite は modernc.org/sqlite)
- `cmd/hubctl` … 持ち主用 CLI(register / pair / upload / download / push / pull / 任意の METHOD 呼び出し)
- `cmd/mcphub-agent` … Windows エージェント(windows/amd64。OS 固有部分は `*_windows.go`、共通ロジックは Linux でもテスト)
- `internal/hub` … Hub の実装(認証・権限・呼び出し・メール・共有ファイル・承認・ジョブ・MCP・OAuth/CIMD・購読)
- `deploy/` … systemd / Windows の install.ps1・uninstall.ps1・pair.ps1・Inno Setup (mcphub-agent.iss)
- `scripts/` … Hub の一括インストーラー hub-install.sh / アンインストーラー hub-uninstall.sh
- `dist/` … ビルド済みバイナリと SHA256SUMS.txt
- `.github/workflows/ci.yml` … テスト → 4バイナリのビルド → `mcphub-agent-setup.exe` を windows-latest でビルド → v* タグで Release 公開

## ビルド(Go 1.25)
```bash
go mod tidy
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -o dist/linux-amd64/mcphub        ./cmd/mcphub
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -o dist/linux-amd64/hubctl        ./cmd/hubctl
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/windows-amd64/hubctl.exe  ./cmd/hubctl
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/windows-amd64/mcphub-agent.exe ./cmd/mcphub-agent
(cd dist && sha256sum linux-amd64/* windows-amd64/* > SHA256SUMS.txt)
```

## 今回の追加分(概要)
- Hub の一括インストーラー/設定/更新/アンインストール (`scripts/hub-install.sh`・`hub-update.sh`・`hub-uninstall.sh`)
- Windows 用 GUI インストーラー `mcphub-agent-setup.exe` (Inno Setup。管理者権限・インストール先選択・URL/PC名入力・ペアリング・アンインストーラー) と更新ツール `update.ps1`
- 画面全体のスクリーンショット (`screenshot` の `window_id` に `screen` / `screen:all` / `monitor:<n>`。UAC/ロック画面では従来どおり拒否)
- MCP `subscriptions/listen`(2026-07-28 準拠の SSE 購読。keepalive・同時接続上限・権限付き通知)
- OAuth Client ID Metadata Documents(CIMD。SSRF 対策つき)
- 共有ファイル ⇔ PC の直接転送(`file_push` / `file_pull`、`/agent/v1/jobs/{id}/content` でストリーム)
- Windows エージェント一式(`cmd/mcphub-agent` + `deploy/windows/`)
- セキュリティ監査の修正と回帰テスト(`SECURITY_AUDIT.md`)
