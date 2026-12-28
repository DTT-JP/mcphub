# MCP Hub 完成版セット

MCP Hub(サーバー) + hubctl(操作クライアント) + Windows エージェント のソースとビルド済みバイナリです。

## いちばん簡単な導入 (ビルド不要・2ステップ)

ビルドは GitHub Actions がすべて行い、Release に一式を添付します → https://github.com/DTT-JP/mcphub/releases/latest

**① Hub (サーバー / VPS)** — root で実行します。ふだんは単体スクリプト `install.sh` / `update.sh` / `remove.sh` を使います:

```bash
# 新規インストール (未導入のときだけ。導入済みなら何も書き換えず update.sh / remove.sh を案内)
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/install.sh | sudo bash
# 更新
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/update.sh | sudo bash
# 削除 (設定とデータも消すなら --purge)
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/remove.sh | sudo bash
```

- 未導入なら `install.sh`、導入済みなら `update.sh` / `remove.sh` です。導入済みで `install.sh` を実行しても何も書き換えず、「更新は `sudo bash update.sh`、削除は `sudo bash remove.sh`」と案内して終わります (上書き再インストールは `install.sh --force`)。
- `update.sh` は両バイナリ (mcphub / hubctl) の取得 → **Ed25519 署名検証 (`SHA256SUMS.txt.sig`・固定の公開鍵) → SHA-256 検証** → サービス停止 → バックアップ (バイナリ + DB + 設定) → 置換 → ユニット再生成 → `systemctl restart mcphub` → 起動確認 (失敗時はバイナリと DB・設定を元に戻す) → VERSION 更新。`update --check` で確認だけ、`--version v0.1.3` (または `--version 0.1.3`) で版指定、`--force` で同じ版の入れ直し。未導入なら「導入は `sudo bash install.sh` です。」で exit 1。
- 署名は Linux の `install.sh` / `update.sh` (`hub.sh`) と Windows の `update.ps1` の両方で、固定の Ed25519 公開鍵 (`internal/selfupdate/selfupdate.go` の `DefaultPubKey`) を使って検証します。**署名なし・署名の改ざん・一覧やバイナリの改ざん・検証手段なし** (OpenSSL 3.0 未満など) のときは、何も入れ替えず exit 1 で終わります。タグのリリースでは署名鍵 (GitHub Secrets `MCPHUB_RELEASE_SIGNING_KEY`) が無ければ CI が失敗します。
- `remove.sh` はサービス停止・無効化、ユニットとバイナリを削除。既定では設定 (`/etc/mcphub`) とデータ置き場を残し (消すか確認します)、`--purge` で両方と `mcphub` ユーザーも削除。未導入なら何も変更せず exit 0。
- 壊れたときの緊急修復は `hub.sh` のレスキューメニューです (導入済みなら自動でメニュー: `1` 状態診断 / `2` サービス再起動 / `3` バイナリ再配置 / `4` 権限・所有者の修復 / `5` 設定の作り直し / `6` systemd ユニット再生成 / `7` インストール / `8` 最新へ更新 / `9` アンインストール / `0`・`q` 終了)。直接コマンドも指定できます: `… | sudo bash -s -- status` / `configure` / `update` / `remove` / `install`:

```bash
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub.sh | sudo bash
```

- インストール完了メッセージに、端末を英数字 8 文字コードで登録する手順を表示します (端末の WebUI の「登録」か `hubctl pair <URL> <名前>` でコードを表示 → サーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml pair XXXX-XXXX`)。
- 旧 `hub-install.sh` / `hub-update.sh` / `hub-uninstall.sh` は `install.sh` / `update.sh` / `remove.sh` へ取り次ぐ互換用ラッパーとして残しています。

**② Windows エージェント (PC)** — Release の **`mcphub-agent-setup.exe`** をダウンロードしてダブルクリックするだけ:

1. UAC (管理者権限) → インストール先 → タスク (タスクスケジューラ登録 / ACL 強化 / hubctl.exe も入れる) → Hub の URL と PC の名前を入力
2. 最後の画面で「端末の登録 (ペアリング) を今すぐ始める」にチェックが入ったまま「完了」→ 8文字のコードを表示
3. Hub に登録済みの端末から承認: `hubctl approve XXXXXXXX`（従来の `hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'` でも同じ。`hubctl` を引数なしで起動するTUIの「2 PC」→ `a` でも承認できます）

更新はスタートメニューの「MCP Hub Agent」→「MCP Hub Agent を更新」(`update.ps1`: 版の比較・Ed25519 署名検証 (`SHA256SUMS.txt.sig`)・SHA-256 照合・バックアップ・起動しなければ自動で元に戻す。`config.json`/`token.dat` は保持)。

## 更新のバックアップと復元

`update.sh` (`hub.sh update`) は、更新の前にサービスを止めて停止を確認してから、次の内容を `/var/backups/mcphub/<日時>/` (root のみ読める `700`) に保存します。

- バイナリ: `mcphub` / `hubctl` (置き換え前のもの)
- データベース: 設定の `data_dir` (`/etc/mcphub/hub.toml` の `data_dir`、既定は `/var/lib/mcphub`) にある `mcphub.db` と、あれば `mcphub.db-wal` / `mcphub.db-shm`
- 設定: `/etc/mcphub/hub.toml` と `/etc/mcphub/env`
- 戻すときに使う所有者・権限の控え: `backup.meta`

動き:

- **バックアップに失敗したとき**は、何も入れ替えずに元のサービスを再開して `exit 1` で終わります。
- **新しいバイナリで起動しなかったとき**は、サービスを止めて、バックアップからバイナリと DB・設定を元の所有者と権限で戻し、前の版で起動し直します (成功しても失敗しても `exit 1` とメッセージでバックアップ先を表示)。
- ふつうに更新できたときもバックアップは残ります (古いバックアップの自動削除はしません)。

手動で元に戻すとき (バックアップが `/var/backups/mcphub/20261228-100000`、データ置き場が `/var/lib/mcphub` の場合):

```bash
sudo systemctl stop mcphub
# バイナリを戻す
sudo cp -p /var/backups/mcphub/20261228-100000/mcphub /usr/local/bin/mcphub
sudo cp -p /var/backups/mcphub/20261228-100000/hubctl  /usr/local/bin/hubctl
# DB を戻す (バックアップにある -wal / -shm も一緒に。無い -wal/-shm は消す)
ls /var/backups/mcphub/20261228-100000/mcphub.db*
sudo cp -p /var/backups/mcphub/20261228-100000/mcphub.db /var/lib/mcphub/mcphub.db
sudo cp -p /var/backups/mcphub/20261228-100000/mcphub.db-wal /var/lib/mcphub/ 2>/dev/null || sudo rm -f /var/lib/mcphub/mcphub.db-wal
sudo cp -p /var/backups/mcphub/20261228-100000/mcphub.db-shm /var/lib/mcphub/ 2>/dev/null || sudo rm -f /var/lib/mcphub/mcphub.db-shm
sudo chown mcphub:mcphub /var/lib/mcphub/mcphub.db*
# 設定と env を戻す
sudo cp -p /var/backups/mcphub/20261228-100000/hub.toml /etc/mcphub/hub.toml
sudo cp -p /var/backups/mcphub/20261228-100000/env     /etc/mcphub/env
sudo systemctl start mcphub
sudo systemctl status mcphub --no-pager
```

戻したあとは `backup.meta` の権限・所有者 (`uid|gid|mode`) と `stat` の値を見比べれば、権限まで戻ったか確かめられます。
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

## 構成
- `cmd/mcphub` … Hub 本体(Linux/amd64、CGO 不要、SQLite は modernc.org/sqlite)
- `cmd/hubctl` … 持ち主用ツール（1つに統合: 対話画面TUI・日本語ヘルプ `hubctl help`・非対話サブコマンド `status` / `approve` / `devices` / `device disable|enable|rm` / `ai add|token|rm` / `grants` / `grant` / `approvals` / `allow` / `deny` / `audit` / `stops` / `stop` / `resume` / `clients` / `client rm` と、端末登録の `pair`（旧 `register` は非推奨別名） / `upload` / `download` / `push` / `pull` / 任意の METHOD 呼び出し）
- `cmd/mcphub-agent` … Windows エージェント(windows/amd64。OS 固有部分は `*_windows.go`、共通ロジックは Linux でもテスト)
- `internal/hub` … Hub の実装(認証・権限・呼び出し・メール・共有ファイル・承認・ジョブ・MCP・OAuth/CIMD・購読)
- `deploy/` … systemd / Windows の install.ps1・uninstall.ps1・pair.ps1・Inno Setup (mcphub-agent.iss)
- `scripts/` … 単体ライフサイクルスクリプト `install.sh` / `update.sh` / `remove.sh` ＋ 緊急修復・レスキューメニューの `hub.sh`（install/update/remove/configure/status の共通関数もここ）＋ 旧 `hub-install.sh` / `hub-update.sh` / `hub-uninstall.sh`（新しいスクリプトへ取り次ぐ互換用ラッパー）
- `dist/` … ビルド済みバイナリと SHA256SUMS.txt
- `.github/workflows/ci.yml` … テスト → 4バイナリのビルド → `mcphub-agent-setup.exe` を windows-latest でビルド → v* タグで Release 公開

## ビルド(Go 1.26.12)
```bash
go mod tidy
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -o dist/linux-amd64/mcphub        ./cmd/mcphub
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -o dist/linux-amd64/hubctl        ./cmd/hubctl
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/windows-amd64/hubctl.exe  ./cmd/hubctl
# mcphub-agent.exe は GUI 版 (アイコン・バージョン情報は go-winres で rsrc_windows_amd64.syso に生成)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H=windowsgui" -o dist/windows-amd64/mcphub-agent.exe ./cmd/mcphub-agent
(cd dist && sha256sum linux-amd64/* windows-amd64/* > SHA256SUMS.txt)
```

## 今回の追加分(概要)
- **mcphub-agent v0.1.5: Windows UX と実機入力/スクリーンショットの修正**
  - マウス入力の絶対座標修正 (`MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK` で仮想デスクトップを 0..65535 に正規化。マルチモニタの負の原点も対応): クリック/ドラッグのたびにカーソルが画面右下へ吹き飛んでいた不具合を修正
  - ドラッグを押下→16 ステップ (各 8ms 待ち) →解除の順に送るように (Windows 11 ペイント等で 0ms のドラッグが無視される問題)
  - `window_input` に `action: "paste"` (クリップボード経由の Ctrl+V。MS-IME や Electron で文字が分割される問題向け。`restore_clipboard` で貼り付け後に元のクリップボードへ戻す) と `action: "type_keys"` (ASCII を仮想キー+Shift で 1 文字ずつ送る。`delay_ms` 0..200、既定 15ms) を追加
  - スクリーンショットの画素取得を修正 (トップダウン 32bit の DIB セクションで複写、`SRCCOPY | CAPTUREBLT`、PrintWindow が失敗または真っ黒な GPU 描画ウィンドウ (Edge/Chrome/Electron) はデスクトップ DC から BitBlt にフォールバック、エラーに原因を表示)
  - `mcphub-agent.exe` を `-H=windowsgui` でビルドし、ネイティブ Win32 の **ペアリング画面** (`-pair`、8 文字コードを大きく表示・コピーボタン・承認待ち自動更新・承認後に常駐を自動起動) と**状態ウィンドウ** (トレイ左クリック/右クリック「状態を開く」、稼働中/一時停止中/切断・再接続中、Hub URL・PC名・版・最終通信、一時停止/再開・更新を確認・ログを開く・終了。×で閉じても常駐は続く) を追加
  - 多サイズのオリジナルアイコン (16/32/48/64/128/256px × online/paused/offline の 3 色) を作成し、トレイアイコンが状態で自動的に切り替わる。`mcphub-agent-setup.exe` にも `SetupIconFile` を設定し、インストール後のペアリングはコンソールを使わず直接ネイティブ画面を起動
  - `hub.sh`: メニュー入力の空白/CR を無視し `q`/`Q`/`exit` でも終了。旧 `bootstrap` は廃止として終了コード 1 で断り、英数字 8 文字コード (`hubctl pair` → サーバーで `mcphub pair`) の登録手順を案内
- **hubctl v0.1.4: TUI＋非対話CLI＋日本語ヘルプ**（1つのバイナリに統合）
  - 端末で引数なしの `hubctl` で対話画面（TUI）が開く: 概要 / PC / AI / 権限（チェックボックス＋プリセット、ETag自動）/ 承認待ち / 端末 / 緊急停止 / 監査ログの8タブ、`?` で日本語ヘルプ、抹消・無効化・削除・否認・緊急停止は `y/n` 確認
  - 非対話コマンド: `hubctl status` / `approve <コード>` / `devices` / `device disable|enable|rm <ID|名前>` / `ai` / `ai add|token|rm` / `grants` / `grant <ID|名前> <プリセット|権限,...> [--replace]`（ETag自動で If-Match）/ `approvals` / `allow|deny <ID>` / `audit [件数]` / `stops` / `stop` / `resume` / `clients` / `client rm` / `help` / `version`
  - 名前か ID のどちらでも指定可（同名が複数なら候補 ID を表示）。権限プリセット: `pc-view` / `pc-full` / `files` / `mail` / `none` / `all`
  - 既存の生 API 呼び出し（`hubctl GET|POST|PUT|DELETE|PATCH /api/... [JSON] [If-Match]`）と `upload` / `download` / `push` / `pull` は従来どおり（`pair` は英数字 8 文字コードの登録、`register` は `pair` の非推奨別名）
- **端末の完全抹消 API**: `DELETE /api/admin/principals/{id}`（トークン・権限・表札・ペアリング情報もまとめて削除。管理者は 403。履歴の監査/メール/呼び出し/ジョブは残す）。`hubctl device rm` / `hubctl ai rm` と TUI の `x`/`Delete` から使えます
- **`mcphub-agent-setup.exe` のメンテナンス画面**: すでにインストール済みの PC で起動すると「更新 / 修復（おすすめ）」「設定を変更（再構成 / 再ペアリング）」「アンインストール」を選べます。更新は既存のインストール先と config.json・token.dat・ACL を残したまま入れ替え、タスクを再起動します（新しい PC では従来どおりの新規インストール）
- Hub の管理ツールを `scripts/hub.sh` 1本に統合（未導入ならインストール／導入済みなら安全な番号メニュー。SHA-256 照合・バックアップ・自動ロールバック付き）。旧 `hub-install.sh`・`hub-update.sh`・`hub-uninstall.sh` は互換ラッパー
- Windows 用 GUI インストーラー `mcphub-agent-setup.exe` (Inno Setup。管理者権限・インストール先選択・URL/PC名入力・ペアリング・アンインストーラー) と更新ツール `update.ps1`
- 画面全体のスクリーンショット (`screenshot` の `window_id` に `screen` / `screen:all` / `monitor:<n>`。UAC/ロック画面では従来どおり拒否)
- MCP `subscriptions/listen`(2026-07-28 準拠の SSE 購読。keepalive・同時接続上限・権限付き通知)
- OAuth Client ID Metadata Documents(CIMD。SSRF 対策つき)
- 共有ファイル ⇔ PC の直接転送(`file_push` / `file_pull`、`/agent/v1/jobs/{id}/content` でストリーム)
- Windows エージェント一式(`cmd/mcphub-agent` + `deploy/windows/`)
- セキュリティ監査の修正と回帰テスト(`SECURITY_AUDIT.md`)
