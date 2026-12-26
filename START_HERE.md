# はじめに読むガイド (MCP Hub 完成版)

この ZIP は、MCP Hub(サーバー)と Windows エージェント(PC側)の**ビルド済みバイナリとソース一式**です。
まずこのファイルを上から読めば、導入までたどり着けます。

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
| `deploy/` | systemd ユニット、Windows のインストーラー(`deploy/windows/`) |
| `dist/` | **ビルド済みバイナリ**と `SHA256SUMS.txt` |
| `current/` | 初期の参考コード(互換性なし・動かさなくてよい) |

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

## 3. Hub の導入(5ステップ / Oracle Cloud などの Ubuntu)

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

# 4) 最初のクライアント(自分のPC)を登録する
sudo -u mcphub mcphub -config /etc/mcphub/hub.toml bootstrap   # 表示されたコードを控える
hubctl register https://hub.example.com <コード> my-pc         # 2回PINを聞かれる(6文字以上)

# 5) 動作確認
hubctl GET /api/admin/settings
```

- 2台目以降のクライアントは `hubctl pair https://hub.example.com phone` → 表示された承認コマンドを登録済み端末で実行。
- 全部の鍵をなくしたら、サーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml recover`。
- 持ち主の変更操作(GET以外)は毎回 PIN を聞きます。閲覧は最後の本人確認から5分有効です。
- 持ち主の `/api/v1` は、権限の付与がなければ拒否されます(例: 共有ファイルを使うなら自分に `file.read` などを付与)。

## 4. Windows エージェントの導入(3ステップ)

> 管理者 PowerShell で作業します。

```powershell
# 1) インストール(Program Files に配置・ACL を管理者だけに・ログオン時起動のタスクを登録)
cd dist\windows-amd64
# インストーラー(install.ps1 と mcphub-agent.exe を同じフォルダに置いて実行)
powershell -ExecutionPolicy Bypass -File ..\..\deploy\windows\install.ps1

# 2) 端末を登録する(1回だけ)
& "C:\Program Files\MCPHubAgent\mcphub-agent.exe" -pair https://hub.example.com

# 3) 表示された 8 文字のコードを持ち主が承認する(登録済みの hubctl から)
hubctl POST /api/admin/pairing/approve '{"code":"XXXXXXXX"}'
```

- 登録が終わるとタスクスケジューラ `MCPHubAgent` が「最上位の特権」で常駐します(通知領域にアイコン)。
- アイコンの右クリック →「停止(画面操作を止める)」「終了」。停止中は Hub に `stopped: true` が伝わり、依頼は止まります。
- 端末トークンは DPAPI(このPCの管理者のみ復号可)で `token.dat` に暗号化保存。ログにも出しません。
- アンインストール: `powershell -ExecutionPolicy Bypass -File deploy\windows\uninstall.ps1`(`-PurgeToken` でトークンも削除)。
- Inno Setup を使う場合は `deploy/windows/mcphub-agent.iss` を `ISCC.exe` でコンパイルすると `mcphub-agent-setup.exe` が作れます。

## 5. よくあるつまずき Q&A

**Q. `hubctl` が 401 になる**
A. トークン期限切れか、鍵が失効しています。`hubctl GET ...` を打ち直すと自動で再ログインします(最初の1回だけ PIN)。

**Q. 403 `reauth_required` が出る**
A. 閲覧の有効期限(5分)が切れています。`hubctl` は自動で本人確認(PIN)をやり直します。他のクライアントは `POST /api/v1/auth/reauth` を呼んでください。

**Q. AI から PC や共有ファイルの操作が 403 / 404 になる**
A. 権限の付与がありません。`GET /api/admin/principals/{id}/grants` で確認し、`PUT .../grants`(If-Match 必須)で付与します。PCを隠す設定 (`device.view`) がない場合も 404 になります。

**Q. メールの添付ファイルを読めないと言われた**
A. 仕様として、**添付を受け取った相手は `file.read` 権限がなくてもその添付ファイルを一覧・ダウンロード・閲覧(Range)できます**(REST でも MCP でも直接転送でも同じ)。ただし 明示の拒否(deny)・緊急停止・無効化 は常に優先します。受け取っただけのファイルを別の相手へ添付し直す/外部AIへ送るには `file.read` が必要です。

**Q. メールを送るために何が必要?**
A. AI は初期値で `mail.use` があります。持ち主は自分に `mail.use` を付与してください。

**Q. 承認待ちのままで進まない**
A. 緊急停止・委ねられた承認が理由です。`hubctl GET /api/admin/approvals` で確認し `POST /api/admin/approvals/{id} '{"decision":"allow"}'`(または `valid_for_sec` 付き)で許可します。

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
hubctl GET /api/admin/audit              # 監査ログ(トークン・本文は残していません)
hubctl GET /api/admin/stops              # 緊急停止の一覧
hubctl GET /api/admin/approvals          # 承認待ち
hubctl GET /api/v1/devices               # PC一覧(表札つき)
```
