# はじめに読むガイド (MCP Hub 完成版)

この ZIP は、MCP Hub(サーバー)と Windows エージェント(PC側)の**ビルド済みバイナリとソース一式**です。
まずこのファイルを上から読めば、導入までたどり着けます。

## 0. いちばん簡単な導入 (ビルド不要・2ステップ)

クライアント側でビルドする必要はありません。ビルドはすべて GitHub Actions が行い、
Release に一式を添付しています → https://github.com/DTT-JP/mcphub/releases/latest

### ① Hub (サーバー / Ubuntu などの VPS)

ドメインを Cloudflare Tunnel で `http://127.0.0.1:8080` に向けてから、サーバーで **root** として実行します。ふだんは単体スクリプト (`install.sh` / `update.sh` / `remove.sh`) を使います。

```bash
# 新規インストール (未導入のときだけ)
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/install.sh | sudo bash
# 更新
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/update.sh | sudo bash
# 削除 (設定とデータも消すなら --purge)
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/remove.sh | sudo bash
```

- 未導入なら `install.sh`、導入済みなら `update.sh` / `remove.sh`。導入済みで `install.sh` を実行しても**何も書き換えず**「MCP Hub はもう入っています。更新は `sudo bash update.sh`、削除は `sudo bash remove.sh` です。」と案内して終わります (`--force` のときだけ上書き)。
- 未導入で `update.sh` は「まだ入っていません。導入は `sudo bash install.sh` です。」で exit 1、`remove.sh` は同じ案内で exit 0 (何も変更しません)。
- 未導入のときは、公開URL (`https://...`) などを聞かれるので答えるだけ。バイナリの取得と **Ed25519 署名検証 (`SHA256SUMS.txt.sig`・固定の公開鍵) → SHA-256 検証**、`/etc/mcphub/hub.toml` と `/etc/mcphub/env` の作成、`mcphub` ユーザーと systemd の登録、起動まで自動です。
- 更新は両バイナリの取得 → **Ed25519 署名検証 → SHA-256 検証** → サービス停止 → バックアップ (バイナリ + DB + 設定、`/var/backups/mcphub/<日時>` 700) → 置換 → ユニット再生成 → 再起動 → 起動確認 (失敗時はバイナリと DB・設定を元の所有者・権限で戻す) → VERSION 更新。`--check` で確認だけ、`--version v0.1.3` (または `0.1.3`) で版指定、`--force` で同じ版の入れ直し。手動の復元手順は README の「更新のバックアップと復元」にあります。
- 署名なし・署名や一覧・バイナリの改ざん・検証手段なし (OpenSSL 3.0 未満など) のときは、何も入れ替えず exit 1 で終わります。
- 削除はサービス停止・無効化、ユニットとバイナリを削除。既定では設定とデータを残し (消すか確認)、`--purge` ですべて削除します。
- インストール完了メッセージに、**英数字 8 文字コード**での端末登録手順を表示します: 端末の WebUI で「登録」を押すか `hubctl pair <URL> <名前>` を実行してコードを表示 → サーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml pair XXXX-XXXX`。
- 壊れたときの緊急修復は `hub.sh` のレスキューメニューです (`1` 状態診断 / `2` サービス再起動 / `3` バイナリ再配置 / `4` 権限・所有者の修復 / `5` 設定の作り直し / `6` systemd ユニット再生成 / `7` インストール / `8` 最新へ更新 / `9` アンインストール / `0`・`q` で終了):

```bash
curl -fsSL https://raw.githubusercontent.com/DTT-JP/mcphub/main/scripts/hub.sh | sudo bash
```

- 旧スクリプト (`hub-install.sh` / `hub-update.sh` / `hub-uninstall.sh`) は新しいスクリプトへ取り次ぐ互換用ラッパーとして残しています。

### ② Windows エージェント (PC)

1. Release ページ (https://github.com/DTT-JP/mcphub/releases/latest) から **`mcphub-agent-setup.exe`** をダウンロードしてダブルクリック。
2. UAC (管理者権限) の確認が出たら「はい」。
3. ウィザードで「インストール先」→「タスク」(タスクスケジューラ登録・ACL 強化・hubctl.exe を入れるか) →
   「Hub の URL」と「この PC の名前」を入力してインストール。
4. 最後の画面で **「端末の登録 (ペアリング) を今すぐ始める」** にチェックが入ったまま「完了」。
   黒い画面に **8文字のコード** が出たら、Hub に登録済みの端末から承認します:

   ```bash
   hubctl approve XXXXXXXX
   ```

   （従来の `hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'` でも同じ。`hubctl` を引数なしで開く対話画面の「2 PC」→ `a` でも承認できます）

   承認されると、エージェントがそのまま起動します (通知領域にアイコン)。
- **更新**は、スタートメニューの「MCP Hub Agent」→ **「MCP Hub Agent を更新」** をクリックするだけ
  (または管理者 PowerShell で `powershell -ExecutionPolicy Bypass -File "C:\Program Files\MCPHubAgent\update.ps1"`)。
  最新リリースと比べて、SHA-256 を確認してから入れ替え、起動しなければ自動で元に戻します。
  `-Check` で確認だけ、`-Version v0.1.1` で版の指定もできます。`config.json` と `token.dat` はそのまま残ります。
- アンインストールは Windows の「設定 > アプリ」(またはコントロールパネルの「プログラムと機能」) から。
  保存された端末トークン (`token.dat`) と設定 (`config.json`) を残すか消すか聞かれます。
- すでにインストール済みの PC で **`mcphub-agent-setup.exe` をもう一度開くと、最初にメンテナンス画面** が出ます:
  - **更新 / 修復（おすすめ）**: 既存のインストール先でプログラムだけ入れ替え。`config.json`・`token.dat`・ACL はそのまま、再ペアリングもせず、`MCPHubAgent` タスクを再起動します。
  - **設定を変更（再構成 / 再ペアリング）**: Hub の URL・PC 名・タスク・ACL・hubctl の有無を変更（既存の値が入った状態で始まります。最後の画面で「端末の登録を今すぐ始める」を選べます）。
  - **アンインストール**: 既存のアンインストーラーを起動して、何も変更せずセットアップを終えます。

> 手動でじっくり入れたい場合は、下の「3. Hub の導入」「4. Windows エージェントの導入」の手順でも同じように入れられます。

## 1. この ZIP の中身

| 場所 | 内容 |
|---|---|
| `START_HERE.md` | このファイル。導入ガイド |
| `README.md` | 全体の構成と読む順番 |
| `IMPLEMENTATION.md` | 実装状況・決めごと・未確認事項 |
| `SECURITY_AUDIT.md` | セキュリティ監査の結果(見つけた問題と修正・テスト) |
| `docs/SPEC.md` ほか `docs/` | 仕様(正)。`docs/AGENT.md` はHub⇔エージェントの取り決め |
| `api/openapi.yaml` | HTTP API の一覧 |
| `db/schema.sql` | SQLite の表定義(起動時に自動適用) |
| `config/settings.json` | 時間・上限などの設定値の定義(管理者が API で変更できる) |
| `config/hub.toml.example` | 起動設定の見本(待受・公開URL・データ置き場) |
| `cmd/mcphub` | Hub 本体のソース |
| `cmd/hubctl` | 操作クライアント(持ち主用 CLI)のソース |
| `cmd/mcphub-agent` | Windows エージェントのソース |
| `internal/hub` | Hub の処理(認証・権限・呼び出し・メール・共有ファイル・MCP・OAuth 等) |
| `deploy/` | systemd ユニット、Windows のインストーラー(`deploy/windows/`: Inno Setup の `.iss`・`install.ps1`・`uninstall.ps1`・`pair.ps1`・`update.ps1`) |
| `scripts/` | 単体ライフサイクルスクリプト `install.sh` / `update.sh` / `remove.sh` ＋ 緊急修復・レスキューメニューの `hub.sh`（install/update/remove/configure/status の共通関数もここ）＋ 旧 `hub-install.sh` / `hub-update.sh` / `hub-uninstall.sh`（互換用ラッパー） |
| `dist/` | **ビルド済みバイナリ**と `SHA256SUMS.txt` |

`dist/` の中身:

| ファイル | 用途 |
|---|---|
| `dist/linux-amd64/mcphub` | Hub 本体(Linux x86_64、CGO不要) |
| `dist/linux-amd64/hubctl` | 持ち主用 CLI(Linux) |
| `dist/windows-amd64/hubctl.exe` | 持ち主用 CLI(Windows) |
| `dist/windows-amd64/mcphub-agent.exe` | Windows エージェント |
| `dist/SHA256SUMS.txt` | 上記の SHA-256 |

## 2. おすすめの読む順番
1. `START_HERE.md`(このファイル)
2. `docs/SPEC.md` … 仕様の正
3. `docs/AGENT.md` … エージェントとの取り決め
4. `IMPLEMENTATION.md` … いま何ができて、何が実機確認待ちか
5. `SECURITY_AUDIT.md` … 何を守っているか

## 3. Hub の導入(手動・5ステップ / Oracle Cloud などの Ubuntu)

前提: ドメインを Cloudflare Tunnel で `127.0.0.1:8080` に向けておく(Hub は 127.0.0.1 だけで待ち受けます)。

```bash
# 1) 専用ユーザーを作る
sudo useradd --system --no-create-home mcphub

# 2) バイナリと設定を置く
sudo install -m 755 dist/linux-amd64/mcphub /usr/local/bin/mcphub
sudo install -m 755 dist/linux-amd64/hubctl /usr/local/bin/hubctl
sudo install -D -m 644 config/hub.toml.example /etc/mcphub/hub.toml
sudo nano /etc/mcphub/hub.toml     # public_url / web_client_url / data_dir を書き換える
sudo mkdir -p /etc/mcphub && sudo touch /etc/mcphub/env && sudo chmod 600 /etc/mcphub/env
#   外部AI(Gemini)を使う場合だけ: echo 'GEMINI_API_KEY=...' | sudo tee /etc/mcphub/env

# 3) サービスを登録して起動
sudo cp deploy/mcphub.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now mcphub

# 4) 最初のクライアント(自分のPC)を登録する（1台目も2台目以降も英数字 8 文字コード XXXX-XXXX）
hubctl pair https://hub.example.com my-pc   # 鍵を作ってコード(XXXX-XXXX)を表示。2回PINを聞かれる(6文字以上)
sudo -u mcphub mcphub -config /etc/mcphub/hub.toml pair XXXX-XXXX   # 1台目を承認 (name="owner" の管理者を自動作成)

# 5) 動作確認
hubctl GET /api/admin/settings
```

- 2台目以降も同じく `hubctl pair https://hub.example.com phone` → 表示された `XXXX-XXXX` を、既存の端末で `hubctl approve XXXX-XXXX`（または WebUI の「8文字コードで承認」）で承認。
- 全部の鍵をなくしたら、サーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml recover`。
- 持ち主の変更操作(GET以外)は毎回 PIN を聞きます。閲覧は最後の本人確認から5分有効です。
- 持ち主の `/api/v1` は、権限の付与がなければ拒否されます(例: 共有ファイルを使うなら自分に `file.read` などを付与)。

## 4. Windows エージェントの導入(手動・3ステップ)

> 管理者 PowerShell で作業します。ふつうは上の「0. いちばん簡単な導入 ②」の `mcphub-agent-setup.exe` で済みます。

```powershell
# 1) インストール(Program Files に配置・ACL を管理者だけに・ログオン時起動のタスクを登録)
cd dist\windows-amd64
# インストーラー(install.ps1 と mcphub-agent.exe を同じフォルダに置いて実行)
powershell -ExecutionPolicy Bypass -File ..\..\deploy\windows\install.ps1

# 2) 端末を登録する(1回だけ)
& "C:\Program Files\MCPHubAgent\mcphub-agent.exe" -pair https://hub.example.com

# 3) 表示された 8 文字のコードを持ち主が承認する(登録済みの hubctl から)
hubctl approve XXXXXXXX
#   (従来の hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}' でも同じ)
```

- 登録が終わるとタスクスケジューラ `MCPHubAgent` が「最上位の特権」で常駐します(通知領域にアイコン)。
- アイコンの右クリック →「停止(画面操作を止める)」「終了」。停止中は Hub に `stopped: true` が伝わり、依頼は止まります。
- 端末トークンは DPAPI(このPCの管理者のみ復号可)で `token.dat` に暗号化保存。ログにも出しません。
- アンインストール: `powershell -ExecutionPolicy Bypass -File deploy\windows\uninstall.ps1`(`-PurgeToken` でトークンも削除)。
- `mcphub-agent-setup.exe` は Release に添付済みです。自分で作る場合は `deploy/windows/mcphub-agent.iss` を `ISCC.exe` でコンパイルします (GitHub Actions の `build-installer` ジョブが毎回同じことをしています)。

## 4.5 hubctl の使い方（対話画面 TUI ＋ 非対話コマンド）

`hubctl` は1つのバイナリにまとまっています。用途に合わせて2つの使い方ができます。

### 対話画面（TUI）
端末（TTY）で引数なしの `hubctl`（または `hubctl tui`）を実行すると、8つのタブの画面が開きます。

| タブ | できること | 主なキー |
|---|---|---|
| 1 概要 | クライアント・PC・AI・承認待ち・緊急停止の件数 | `r` 更新 |
| 2 PC | Windows PC の一覧 | `e`/`Enter` 有効⇔無効, `a` ペアリング承認, `x`/`Delete` 完全抹消 |
| 3 AI | AI 主体の一覧 | `n` 追加, `t` トークン発行, `e` 有効⇔無効, `x`/`Delete` 完全抹消 |
| 4 権限 | AI/持ち主の権限をチェックボックスで編集 | `Space` 切替, `p` プリセット, `s` 保存（ETag自動）, `[` `]` 対象切替 |
| 5 承認待ち | 承認待ちの依頼 | `a` 許可, `d` 拒否（`y/n` 確認あり） |
| 6 端末 | 登録済みクライアント | `x`/`Delete` 削除（`y/n` 確認あり、最後の1台は不可） |
| 7 緊急停止 | 停止の一覧・追加・解除 | `n` 追加, `d`/`Enter` 解除（`y/n` 確認あり） |
| 8 監査ログ | 最近の操作履歴 | `r` 更新 |

- 共通キー: `↑↓`/`jk` 移動、`Tab`/`Shift+Tab`/`←→`/`1〜8` タブ切替、`Enter`/`Space` 操作、`?` 日本語ヘルプ、`q` 終了、`Esc` ダイアログを閉じる。
- 無効化・抹消・クライアント削除・承認の拒否/許可・緊急停止は `y/n` の確認が出ます。
- 初回や本人確認では画面内で PIN を聞きます（`*` で隠れます）。
- 文字化けするときは Windows のコンソールで先に `chcp 65001` を実行してください。

### 非対話コマンド（スクリプト・パイプ向け）
```bash
hubctl status                                 # 状態のまとめ
hubctl approve <コード>                       # PC のペアリングを承認
hubctl devices                                # PC の一覧
hubctl device disable|enable <ID|名前>        # 一時停止 / 再開
hubctl device rm <ID|名前>                    # PC を完全に抹消（トークン・権限・登録情報も削除）
hubctl ai                                     # AI の一覧
hubctl ai add <名前> / hubctl ai token <ID|名前> [ラベル] / hubctl ai rm <ID|名前>
hubctl grants <ID|名前>                       # いまの権限
hubctl grant <ID|名前> <プリセット|権限,...> [--replace]   # 権限を付与（ETag自動）
hubctl approvals / hubctl allow <ID> / hubctl deny <ID>
hubctl audit [件数]                           # 監査ログ（新しい順）
hubctl stops / hubctl stop <all|ID|名前|権限名> [理由] / hubctl resume <停止ID>
hubctl clients / hubctl client rm <ID|名前>  # クライアントの一覧 / 削除（最後の1台は不可）
hubctl help                                   # 日本語ヘルプ（コマンドの一覧・プリセット展開表）
```

- `<ID|名前>` はどちらでも指定できます（名前は大文字小文字を無視。同じ名前が複数あるときは候補の ID を表示します）。
- 権限プリセット: `pc-view`（device.view, screen.view）/ `pc-full`（device.view, screen.view, input.control, cmd.run, file.read, file.write, file.delete）/ `files`（file.read, file.write, file.delete）/ `mail`（mail.use）/ `none`（全部外す）/ `all`（全11種）
- 既定は既存の権限に追加（マージ）、`--replace` で置き換え。`hubctl grant <名前> none` は全削除。
- `hubctl pair <URL> <名前>` が端末登録、`hubctl approve <コード>` が既存の端末からの承認です（`hubctl register` は `pair` の非推奨別名）。従来の `upload` / `download` / `push` / `pull` と生 API（`hubctl GET|POST|PUT|DELETE|PATCH /api/... [JSON] [If-Match]`）もそのまま使えます。

## 5. よくあるつまずき Q&A

**Q. `hubctl` が 401 になる**
A. トークン期限切れか、鍵が失効しています。`hubctl GET ...` を打ち直すと自動で再ログインします(最初の1回だけ PIN)。

**Q. 403 `reauth_required` が出る**
A. 閲覧の有効期限(5分)が切れています。`hubctl` は自動で本人確認(PIN)をやり直します。他のクライアントは `POST /api/v1/auth/reauth` を呼んでください。

**Q. AI から PC や共有ファイルの操作が 403 / 404 になる**
A. 権限の付与がありません。`hubctl grants <AIの名前>` で確認し、`hubctl grant <AIの名前> pc-view` のように付与します（生APIなら `PUT /api/admin/principals/{id}/grants`、If-Match 必須）。PCを隠す設定 (`device.view`) がない場合も 404 になります。

**Q. PIN を忘れた / client.json をなくした**
A. PIN は保存されていません。サーバー上で `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml recover` を実行して全クライアントを失効させ、端末の `client.json`（Windows: `%AppData%\mcphub\client.json`、Linux: `~/.config/mcphub/client.json`）を削除してから `hubctl pair <URL> <名前>` で新しい英数字 8 文字コード (XXXX-XXXX) を表示し、サーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml pair XXXX-XXXX` を実行して登録し直します（既存のクライアントは失効します）。

**Q. メールの添付ファイルを読めないと言われた**
A. 仕様として、**添付を受け取った相手は `file.read` 権限がなくてもその添付ファイルを一覧・ダウンロード・閲覧(Range)できます**(REST でも MCP でも直接転送でも同じ)。ただし 明示の拒否(deny)・緊急停止・無効化 は常に優先します。受け取っただけのファイルを別の相手へ添付し直す/外部AIへ送るには `file.read` が必要です。

**Q. メールを送るために何が必要?**
A. AI は初期値で `mail.use` があります。持ち主は自分に `mail.use` を付与してください。

**Q. 承認待ちのままで進まない**
A. 緊急停止・委ねられた承認が理由です。`hubctl approvals` で確認し `hubctl allow <ID>`（または `hubctl deny <ID>`）で裁ちます。対話画面なら「5 承認待ち」タブの `a`/`d` です。

**Q. OAuth のログインで「invalid_client」になる**
A. 外部AIクライアントは OAuth の Client ID Metadata Document(HTTPS の URL を client_id にする方式)または `/register` の登録が必要です。CIMD の URL は `https://` で 443 ポート、パス必須。内部アドレスへは Hub がアクセスしません。

**Q. AI が `/api/admin` を叩けない**
A. 仕様どおり固定です(AI の鍵では管理APIは常に 403)。

**Q. エージェントが `elevation_failed` を返す**
A. `elevated=false` のコマンドはサインイン中のシェルのトークンで起動します。explorer.exe が見つからない・拒否された場合は昇格せず失敗します(安全のため)。`elevated=true` は `cmd.admin` 権限と持ち主の承認が必要です。

**Q. `path_mismatch` が返る**
A. 指定パスがリンク・ジャンクション・8.3短縮名・予約名・末尾ドット/空白・代替データストリームだった場合に拒否します。実ファイルのパスをそのまま指定してください。

**Q. 共有ファイルの大容量アップロードが途中で切れる**
A. Cloudflare の約100秒制限により `complete` が切れることがあります。同じ `complete` を再送すれば続きから確定できます。

**Q. 直接転送(file_push / file_pull)がタイムアウトする**
A. settings の `transfer_max_bytes`(既定1GiB)と `transfer_timeout_sec`(既定1800秒)を確認してください。`hubctl push` / `hubctl pull` は完了まで待ちます。

## 6. 困ったときの確認コマンド
```bash
hubctl status                            # クライアント・PC・AI・停止・承認待ちのまとめ
hubctl approvals                         # 承認待ち
hubctl stops                             # 緊急停止の一覧
hubctl audit 30                          # 監査ログ(新しい順30件。トークン・本文は残していません)
hubctl devices                           # PC一覧(有効/無効)
hubctl clients                           # 登録済みクライアント
hubctl GET /api/admin/audit              # 従来の生API呼び出しも同じ
```
