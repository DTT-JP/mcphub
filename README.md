# MCP Hub 完成版セット

MCP Hub(サーバー) + hubctl(操作クライアント) + Windows エージェント のソースとビルド済みバイナリです。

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
- `deploy/` … systemd / Windows の install.ps1・uninstall.ps1・Inno Setup
- `dist/` … ビルド済みバイナリと SHA256SUMS.txt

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
- MCP `subscriptions/listen`(2026-07-28 準拠の SSE 購読。keepalive・同時接続上限・権限付き通知)
- OAuth Client ID Metadata Documents(CIMD。SSRF 対策つき)
- 共有ファイル ⇔ PC の直接転送(`file_push` / `file_pull`、`/agent/v1/jobs/{id}/content` でストリーム)
- Windows エージェント一式(`cmd/mcphub-agent` + `deploy/windows/`)
- セキュリティ監査の修正と回帰テスト(`SECURITY_AUDIT.md`)
