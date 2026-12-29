# 実装状況 (2026-12-26 完成版)

## 手順1(認証・権限・監査・設定API)
- 済: ペアリングによる端末登録（英数字 8 文字コード、1台目は mcphub pair で Owner 自動作成）、2本の鍵によるログインとロック解除、クライアント管理、ペアリング、主体、トークン、権限、緊急停止、設定、監査、レート制限、Idempotency-Key、PC一覧、表札、参照用CLI(cmd/hubctl)
- 済: ペアリング承認待ちの上限(`pairing_pending_max`)、主体名の検証
- 済: 承認の瞬間に依頼者が停止・無効なら許可しない(緊急停止を優先)

## 手順2(Windows エージェント) — 今回実装
- 済: `cmd/mcphub-agent`(windows/amd64)。build tag で OS 固有部分(`*_windows.go`)と共通ロジックを分離し、共通ロジック・パス検証・プロトコル・安全性は Linux のユニットテストで検証
- 済: ペアリング(-pair URL → コード表示 → 承認待ち → poll_secret で端末トークン取得)、トークンは DPAPI(`CRYPTPROTECT_LOCAL_MACHINE`)で暗号化保存、ログに出さない
- 済: トレイアイコン(Shell_NotifyIconW)と「停止/再開」「終了」。停止中は heartbeat の stopped=true。heartbeat 応答の stopped=true、または一定時間 Hub とつながらないときは画面操作を止める
- 済: heartbeat(`agent_offline_stop_sec` の 1/3 間隔、CPU/メモリ/version/stopped)、poll(25秒ロングポーリング)、events(seq 1〜、state/stdout/stderr/exit_code)、cancel でプロセスツリーごと停止(Job Object)
- 済: 全 kind: `windows`(EnumWindows/プロセス/矩形/前面/最小化/昇格/モニタ/DPI)、`screenshot`(既定 WGC: Windows Graphics Capture を WinRT/D3D11 の COM を syscall で直接呼んで本実装。Windows 10 1903 未満・IsSupported=false・アクセス拒否・初期化失敗・最初のフレームのタイムアウト時は PrintWindow→BitBlt に自動フォールバック。最小化は復元、capture_id 発行、`capture_mode`(wgc|gdi) と `capture_fallback_reason` を応答 JSON に返す。`capture_mode` 引数 (auto|wgc|gdi) と環境変数 `MCPHUB_AGENT_CAPTURE_MODE` で方式を選べる。screen:all は WGC の1項目にできないため常に GDI。WGC が3回連続で失敗したら60秒休止して GDI を使う)、`input`(Per-Monitor DPI Aware v2、capture_id 照合→stale_capture、重なり→obscured、UAC/ロック画面→secure_desktop、SendInput で click/double/right/middle/move/drag/scroll/keys/text)、`window_state`(focus/minimize/maximize/restore/move/resize/close)、`command`(elevated=false は explorer.exe のトークンを複製し CreateProcessWithTokenW。失敗時は昇格せず elevation_failed。elevated=true のみ管理者。タイムアウト・出力ストリーム・Job Object)、`file_read`/`file_write`/`file_delete`/`file_push`/`file_pull`
- 済: ファイル操作の安全確認: `GetFinalPathNameByHandleW` で実パスを解決して大文字小文字を除いて一致しなければ `path_mismatch`(リンク・ジャンクション・8.3形式を拒否)。予約名・末尾ドット/空白・ADS(`:`)・`..`・制御文字・ワイルドカードは最初から拒否。`file_write` は if_match 空なら新規作成のみ、あれば SHA-256 一致時のみアトミック置換。`file_delete` は空でないフォルダを削除しない
- 済: `deploy/windows/install.ps1`(管理者確認→Program Files 配置→ACL を管理者/SYSTEM のみ→タスクスケジューラ「最上位の特権」ログオン時起動)、`uninstall.ps1`、`mcphub-agent.iss`(Inno Setup)
- 未確認(実機 Windows が必要): WGC 本実装の実機動作(Linux CI はクロスビルドとフォールバック/選択ロジックの単体テストまで。Windows 実機での WGC 撮影結果・重なり・ライブ fps、PrintWindow/BitBlt の見た目、DPI/マルチモニタ、トレイの見た目、DPAPI の実機動作、CreateProcessWithTokenW の実機動作、UAC/ロック画面検出

## 手順3(呼び出し・メール・表札)
- 済: 作成、claim/renew/done/failed/snooze/cancel、lease切れと期限切れ、メール送受信、公開ボード、表札
- 同時claimで成功が1件だけになることをテスト済み
- snooze は呼び出しの期限より先へは延期できない
- 持ち主が呼び出しやメールを使うには、自分に call.create と mail.use を付与する
- 公開ボードは GET /board/{board_id}。board_id は data_dir/board_id に自動生成される
- 呼び出しとメールの宛先は "owner" でも指定できる
- 一覧の after は作成順なので、pendingに戻った呼び出しは after=0 か公開ボードで確認する
- 済: メールの上限(`mail_subject_max_chars`, `mail_body_max_bytes`, `mail_recipients_max`, `mail_attachments_max`)

## 手順4(共有ファイル)
- 済: 分割アップロード、再開、SHA-256照合、Rangeダウンロード、一覧、削除、メール添付、容量上限、放置分の削除
- 101MBの分割・再開・照合をテスト済み
- `GET /api/v1/uploads/{id}` を追加(再開で受け取り済みの番号を知るため)
- 設定を追加: upload_part_timeout_sec(初期600)、upload_expire_hours(初期48)、shared_storage_max_bytes
- 権限は全体の file.read / file.write / file.delete。PCやフォルダを指定した付与は共有ファイルに効かない
- 添付を受け取っても、ダウンロードには受信者の file.read が必要 → **現在は違います(下の「添付ファイル」参照)**
- 削除が「承認必須」になる相手は、承認機能ができたら 403 approval_required → 承認待ち(202)を返す
- complete は全体を読んで照合する。大きいファイルは Cloudflare の約100秒の制限を超える可能性があり、その場合は同じ complete を再送する
- 使い方: `./hubctl upload <ファイル> [upload_id]`、`./hubctl download <ファイルID> <保存先>`

### 添付ファイル(配布を受け取った相手が読める規則)
- **メールの添付として受け取った相手(AI/持ち主)は、`file.read` がなくてもその添付ファイルを一覧(`GET /api/v1/files`)・ダウンロード(`GET /api/v1/files/{id}`、Range 含む)・MCP の `file_read`/`files_list`・直接転送(`file_pull`)で読める。**
- ただし **明示の拒否(deny)・緊急停止(kill switch、全般/主体/権限 file.read)・無効化(disabled)** は常に優先して拒否する。
- 受け取っただけのファイルを **別の相手へ添付し直す(mail の attachment_ids)** ことと **外部AIへ送る(`ai/tasks` の file_ids)** ことには、引き続き `file.read` が必要。
- 受け取っていない他の AI には、ID を推測しても見えない(一覧は 403、直接取得は 404)。
- 回帰テスト: `internal/hub/attachment_rules_test.go`(REST・MCP・Range・再添付・外部AI・deny・緊急停止・無効化・直接転送)

### 共有ファイル ⇔ PC の直接転送 — 今回実装
- 済: `POST /api/v1/devices/{id}/file-push` `{path, name?}` → 202 `{job_id,…}`(権限: device.view + file.write(共有) + file.read(PCのパス))
- 済: `POST /api/v1/devices/{id}/file-pull` `{file_id, path, if_match?}` → 202(権限: device.view + file.write(PCのパス) + 共有ファイルが読めること=file.read または添付の受け取り)
- 済: `PUT /agent/v1/jobs/{id}/content`(file_push の本文)・`GET /agent/v1/jobs/{id}/content`(file_pull の本文)。JSON/base64 を通さない生のストリーム。端末トークン + ジョブの device_id/running 確認 + 権限の再確認 + サイズ上限(`transfer_max_bytes`)+ SHA-256・サイズ照合
- 済: Hub は受信した本文の SHA-256 を独自に計算し、エージェントの報告と一致したときだけ共有ファイルとして確定(file_push)。不一致・本文なしは failed
- 済: `cmd/hubctl push <PCのID> <PCのパス> [共有名]` / `hubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]`
- 済: MCP ツール `device_file_push` / `device_file_pull` を追加(REST と同じ権限チェックを通る)
- 済: 一時ファイルは `data/files/xfer-*`。終了・キャンセル・放置で削除
- 取り決めは docs/AGENT.md

## 承認・PC操作のHub側・OAuth・CORS・手順5(MCP)・外部AI
- 済: 承認一覧と許可/拒否(今回だけ、または valid_for_sec の間)、承認待ちは持ち主への呼び出しになる
- 済: ウィンドウ一覧、撮影、入力、ウィンドウ操作、コマンド、PCのファイル、ジョブの取得と中止、`/agent/v1`(取り決めは docs/AGENT.md)
- 済: OAuth(/register、/authorize、/token、PKCE S256、更新トークンの使い捨て、再利用で全失効)、CORS
- 済: `/mcp`(2026-07-28版と、initialize を使う以前の版)。道具はRESTを内部で呼ぶので拒否結果は同じ
- 済: Gemini API(generateContent)。モデルは hub.toml の gemini_model、キーは /etc/mcphub/env
- 済: セキュリティヘッダー(X-Content-Type-Options, X-Frame-Options, Referrer-Policy, CSP, Permissions-Policy, CORP)、本文サイズ上限、Slowloris 用タイムアウト(ReadHeaderTimeout 等)、`clientIP` の IP 検証

### OAuth Client ID Metadata Documents (CIMD) — 今回実装
- 済: `/.well-known/oauth-authorization-server` に `client_id_metadata_document_supported: true`
- 済: `/authorize` の `client_id` が URL 形式なら HTTPS でメタデータ JSON を取得して検証(クライアント登録不要)
- 済 検証: `https` のみ / ポートは 443 だけ / ユーザー情報・クエリ・フラグメント・`.`,`..`・エンコードされたドットや `/`・制御文字なし / パス必須 / ホストは ASCII ラベルのみ / 長さ 2048 以下
- 済 SSRF 対策: 接続前に DNS 解決し、公開ユニキャスト以外(127/8, 10/8, 172.16/12, 192.168/16, 169.254/16=クラウドメタデータ, 100.64/10, 0/8, 224/4, 240/4, ::1, ::, ::ffff:0:0/96, fc00::/7, fe80::/10, 64:ff9b::/96, 2001:db8::/32 など)をすべて拒否。検証した IP にだけ接続(DNS リバインディング対策)
- 済: リダイレクトは `cimd_max_redirects`(既定2)まで、各回で URL を再検証し接続時にも IP を検証。プロキシ環境変数は使わない
- 済: タイムアウト `cimd_timeout_sec`(既定5)、応答サイズ `cimd_max_bytes`(既定64KiB)、同時取得 `cimd_max_concurrent`、Content-Type は application/json か +json
- 済 文書検証: `client_id` が URL と完全一致、`client_name` 必須(≤200文字)、`redirect_uris` 1〜10(https かループバック、フラグメント/ユーザー情報なし)、`token_endpoint_auth_method` は none のみ、共有秘密(client_secret 等)があれば拒否、grant_types/response_types の整合
- 済: `/authorize` の `redirect_uri` は文書内の値と完全一致のみ
- 済: キャッシュは `cimd_cache_sec`(既定600、Cache-Control max-age を尊重、no-store は保存しない)。不正な文書・エラーはキャッシュしない
- 済: 初めて許可されたときに `oauth_clients` と AI 主体を作る(主体名は `oauth:<名前> <client_idのsha256先頭8桁>` で衝突しない)

### MCP subscriptions/listen (2026-07-28) — 今回実装
- 済: `POST /mcp` の `subscriptions/listen` は SSE(`text/event-stream`, `X-Accel-Buffering: no`)で応答。最初に必ず `notifications/subscriptions/acknowledged`(`params._meta.io.modelcontextprotocol/subscriptionId` に JSON-RPC id)を送る
- 済: 購読できるリソース URI(権限を確認し、権限のない URI は acknowledged に出さない)
  - `mcphub://calls` … 自分宛の呼び出しの作成・状態変化(有効な主体)
  - `mcphub://mail` … 自分宛のメール受信(`mail.use` が許可)
  - `mcphub://files` … 共有ファイルの確定・削除(`file.read` が許可)
  - `mcphub://jobs/{job_id}` … 自分のジョブの状態変化(承認の可否・完了・中止・不明を含む)
- 済: 通知は `notifications/resources/updated` で URI だけ(本文や秘密は流さない)。配信のたびに権限を再確認し、無効化・停止された購読者はストリームを閉じる
- 済: `toolsListChanged: true` は honor する(道具一覧は固定なので通知は来ない)。未対応の種類は acknowledged から省く。何も honor できなければ空の acknowledged のあと丁寧に閉じる
- 済: keepalive は `mcp_listen_keepalive_sec`(既定15秒)ごとに SSE コメント行(`:\n\n`)。Cloudflare Tunnel の約100秒の無通信切断を避ける
- 済: 同時接続の上限 `mcp_listen_max_total`(既定64)/ `mcp_listen_max_per_principal`(既定4)。超えたら 429 + JSON-RPC error
- 済: 最大寿命 `mcp_listen_ttl_sec`(既定1800秒)で `notifications/cancelled` + `subscriptions/listen` の完了結果(resultType: complete)を送って閉じる。Hub 停止時(`ShutdownSubscribers`)、無効化時も同様
- 済: クライアントが SSE を切ったら(HTTP のキャンセル)購読を解除して後始末
- 済: `server/discover` の capabilities に `resources: {subscribe: true}` を追加
- 注意: MCP の入口は AI トークンのみ(管理 API は持ち主専用のまま)

## ビルド
    go mod tidy
    go test ./...
    go vet ./...
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/linux-amd64/mcphub ./cmd/mcphub
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o dist/linux-amd64/hubctl ./cmd/hubctl
    CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/windows-amd64/hubctl.exe ./cmd/hubctl
    CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o dist/windows-amd64/mcphub-agent.exe ./cmd/mcphub-agent

## 導入
    sudo useradd --system --no-create-home mcphub
    sudo install -m 755 dist/linux-amd64/mcphub /usr/local/bin/
    sudo install -D -m 640 config/hub.toml.example /etc/mcphub/hub.toml   # 編集する
    sudo cp deploy/mcphub.service /etc/systemd/system/
    sudo systemctl daemon-reload && sudo systemctl enable --now mcphub

## クライアントの登録と操作
    ./hubctl pair https://mcp.dttjp.com wsl      # コード(XXXX-XXXX)を表示(10分有効)
    sudo -u mcphub mcphub -config /etc/mcphub/hub.toml pair XXXX-XXXX   # 1台目を承認(owner 自動作成)
    ./hubctl GET /api/admin/settings
    ./hubctl pair https://mcp.dttjp.com phone    # 2台目以降は表示されたコードを既存の端末で hubctl approve
    ./hubctl push <PCのID> <PCのパス> [共有名]     # PC → Hub(直接転送)
    ./hubctl pull <PCのID> <ファイルID> <PCのパス> [上書き前のsha256]  # Hub → PC

全部なくした場合はサーバーで `sudo -u mcphub mcphub -config /etc/mcphub/hub.toml recover`。
手順1の以前の版で作ったDBは使えないので削除する。

## 追加した設定キー(config/settings.json)
| キー | 既定 | 範囲 | 用途 |
|---|---|---|---|
| mcp_listen_keepalive_sec | 15 | 5〜120 | SSE keepalive 間隔(秒) |
| mcp_listen_max_total | 64 | 1〜1024 | 全体の同時購読数 |
| mcp_listen_max_per_principal | 4 | 1〜64 | 1主体あたりの同時購読数 |
| mcp_listen_ttl_sec | 1800 | 60〜86400 | 購読ストリームの最大寿命(秒) |
| cimd_timeout_sec | 5 | 1〜15 | CIMD 取得のタイムアウト(秒) |
| cimd_max_bytes | 65536 | 1024〜262144 | CIMD 文書の最大バイト数 |
| cimd_cache_sec | 600 | 0〜86400 | CIMD キャッシュの上限(秒) |
| cimd_max_redirects | 2 | 0〜5 | CIMD 取得のリダイレクト上限 |
| cimd_max_concurrent | 4 | 1〜32 | CIMD 同時取得の上限 |
| transfer_max_bytes | 1073741824 | 1MiB〜10GiB | 直接転送の最大サイズ |
| transfer_timeout_sec | 1800 | 60〜7200 | 直接転送の受信タイムアウト(秒) |
| pairing_pending_max | 128 | 10〜5000 | 承認待ちのペアリングの上限 |
| mail_body_max_bytes | 65536 | 1024〜1MiB | メール本文の上限 |
| mail_subject_max_chars | 998 | 1〜4096 | メール件名の上限 |
| mail_recipients_max | 50 | 1〜500 | 宛先数の上限 |
| mail_attachments_max | 20 | 1〜200 | 添付数の上限 |

## 決定事項
- 持ち主は1人。パスワードは使わず、クライアント鍵と本人鍵の両方で認証する
- 閲覧は本人確認から5分、変更は毎回本人確認
- 持ち主の /api/v1 は、権限の付与がなければ拒否
- 権限はパスが深い指定を優先。同じ深さなら 拒否 > 承認必須 > 許可。パスの比較は Windows に合わせて大文字小文字を無視
- file.delete がある範囲のAIの削除は承認不要。指定がない範囲は file.write があれば承認必須
- 子のパスで file.write を拒否していれば、親の file.delete があっても削除不可(安全側)
- file.write の緊急停止は削除も止める
- 主体は無効化できる(持ち主は不可)
- Idempotency-Key の応答は暗号化して保存する(端末の /agent と /api/v1/auth は対象外)
- ペアリングで同じ名前がある場合は拒否
- 表札の「禁止」は他のAIを止める(出したAIと持ち主は操作できる)
- 添付を受け取った相手は file.read がなくても読める(明示の拒否・緊急停止・無効化は優先。再添付と外部AI送信は file.read 必須)
- OAuth の CIMD クライアントは初回許可時に AI 主体を1つ作る(既存 AI との紐づけは引き続き未実装)

## 回答済み
- 宛先に "owner" と書けるようにする
- 持ち主はメール送信や claim のたびに本人確認(変更は毎回)のままでよい
- 「配布を受け取った相手は読めるようにしておいて」は、メール等で添付を受け取った AI が file.read なしでもその添付を読める(権限エラーで躓かない)という意味(2026-12-26 明確化)。REST/MCP/直接転送で一貫させ回帰テストを追加

## 質問 3 点への現在の挙動
1. OAuth で許可した AI は、クライアントごとに新しい AI を1つ作り、権限は初期値(mail.use のみ)。既存の AI を選んで紐づける形にはしていない。主体名は `oauth:<client_name> <client_idのsha256先頭8桁>`。
2. 緊急停止では、実行中のコマンドも中止させる(cancel をエージェントへ送り、Job Object で子プロセスごと停止)。直接転送の本文取得も拒否する。仕様6の「つながらなければ継続」は通信切れの場合と解釈している。
3. OAuth の許可画面の URL は `web_client_url + "/oauth?request_id=..."` のまま。

## 未確認(実機が必要なもの)
- Windows 実機での: トレイアイコンの表示・右クリックメニュー、PrintWindow/BitBlt の撮影結果と見た目、DPI/マルチモニタの座標、SendInput(キー・文字・ドラッグ・スクロール)、CreateProcessWithTokenW による通常権限起動、UAC/ロック画面の検出、DPAPI の暗号化保存、タスクスケジューラ登録、install.ps1/uninstall.ps1/Inno Setup
- WGC(Windows.Graphics.Capture)本実装の実機での動作確認(コンパイル・クロスビルド・選択/フォールバックの単体テストは Linux CI で確認済み。Windows 実機での撮影結果・重なり耐性・ライブ fps は未確認)
- 実際の MCP クライアントでの subscriptions/listen(テストは httptest の SSE クライアントと curl 相当)
- 実際の OAuth CIMD クライアントでの認可(DNS/HTTPS の実取得は自己署名証明書のテストサーバーで検証)
- 実際の Gemini API、実際の Cloudflare Tunnel(keepalive の実効性は実環境で確認)
