# セキュリティ監査レポート (2026-12-26)

対象: `internal/hub/*.go`、`cmd/mcphub`、`cmd/hubctl`、`cmd/mcphub-agent`(Windows エージェント)、新規追加の
subscriptions/listen・CIMD・直接転送。
方法: コードレビュー + 回帰テスト(`go test ./...`、`go vet ./...` は Linux/Windows 両方で警告ゼロ)。

## 1. 監査チェック項目と結果

| 項目 | 結果 |
|---|---|
| 認証・認可バイパス(AI鍵で /api/admin 拒否、持ち主の reauth、/api と /mcp が同じ権限チェック) | 確認済み(既存テスト + 追加テスト)。AI 鍵・端末トークンは /api/admin で常に 403 |
| OAuth トークン使い捨て・再利用で全失効・PKCE S256 | 確認済み(TestOAuthCORSAndAI)。PKCE challenge の文字種検証を追加 |
| Disabled / 緊急停止 / 表札禁止 の優先順位 | 確認済み。承認時に依頼者の停止を再確認する修正を追加 |
| 添付ファイル閲覧の例外と拒否/停止の優先 | 修正・テスト追加(§2-1) |
| パストラバーサル、共有ファイルID検証、Windows 8.3/末尾ドット/空白/symlink/junction/ADS/予約名 | Hub: 予約名・制御文字・長さを追加。エージェント: GetFinalPathNameByHandleW で実パス照合 + リンク等拒否(§2-4, §3) |
| 空でないフォルダ削除禁止、if_match 競合 | 確認済み・テスト追加(TestFileOps*) |
| Range ヘッダ異常値、upload 放置削除・容量上限 | 標準 `http.ServeContent` に委譲(Range/416/If-Range)。放置削除・容量上限は既存 + テスト。テスト範囲の異常値扱いも追加 |
| SSRF(CIMD / 外部AI URL) | CIMD: 多層防御で実装(§3)。Gemini は固定ホスト + モデル名 regex |
| CORS / Origin 検証 / Open Redirect in /authorize | 許可オリジンのみ ACAO、/mcp は Origin 不一致 403、/authorize の転送先は固定 WebClientURL(リクエスト id は乱数)。リダイレクトは登録値と一致のみ |
| セキュリティヘッダ | 追加(§2-10) |
| リクエストサイズ上限・Slowloris タイムアウト | 確認 + MaxHeaderBytes 追加、直接転送の専用タイムアウト |
| SQL プレースホルダ | 確認済み(すべて ? バインド、文字列連結は固定句のみ) |
| ログ/監査にトークン・本文・入力文字・APIキーを出さない | 確認済み(監査はメタのみ)。エージェントのログ・エラーにもトークンなし |
| タイミング攻撃(subtle.ConstantTimeCompare) | poll_secret ハッシュ、board_id、PKCE 比較で使用。トークンは SHA-256 検索 |
| 同時 claim 1件のみ / unknown 自動再実行なし / goroutine リーク | 確認済み。購読ストリームは切断・TTL・停止・無効化で必ず解除(TestSubscriptions*) |
| レート制限 | 確認。バケット上限を追加(§2-11) |
| Idempotency-Key 暗号化保存 | 確認済み(テスト済み)。端末の /agent 要求は対象外に修正(§2-9) |
| パス権限比較の大文字小文字(Windows) | 修正(§2-4) |

## 2. 発見して修正した問題(重大度・箇所・修正・テスト)

### 2-1【中】添付を受け取った相手が共有ファイル一覧に出せなかった(仕様の例外と不整合)
- 箇所: `internal/hub/files.go` `listFiles`
- 内容: ダウンロード(`readable`/`received`)は「添付受け取りなら file.read なしで可」だったが、一覧が `file.read` 必須で 403 になり、受け取った相手が ID を既知でも一覧から辿れなかった。さらに例外の実装で、行を開いたまま `received()` の別クエリを発行して DB 接続1本でデッドロックする問題があった(実装中に発見)。
- 修正: file.read が無い場合は「自分が添付として受け取ったファイル」だけを一覧に返す(行はいったん全部読んで閉じてから `received()` で判定)。明示拒否・緊急停止・無効化は `received()` が拒否。受け取っていなければ従来どおり 403。REST/MCP(`files_list`/`file_read`)/直接転送(`file_pull`)で一貫。
- テスト: `TestAttachmentReadRules`、`TestAttachmentPullAndMCPTransferTools`(受け取り前 403/404、受け取り後 一覧/Range/全体/MCP OK、受け取っていない AI は不可、再添付不可、外部AI送信不可、deny/緊急停止/無効化で拒否)

### 2-2【中〜高】承認の瞬間に依頼者が緊急停止・無効化されていても許可できてしまう
- 箇所: `internal/hub/approvals.go` `decideApproval`
- 内容: 保留中の承認(特に共有ファイル削除)を許可すると、依頼者が停止・無効化・明示拒否の状態でも削除が実行され得た。ジョブは dispatch 時に再評価されるが、ファイル削除は承認処理が直接 `removeFile` を呼ぶため抜け道だった。
- 修正: 許可の直前に依頼者の `Active`(無効化・全体/主体停止)と、ファイル削除なら `file.delete` の判定(`decide`)を再確認し、拒否状態なら 409 を返して承認を保留のままにする。
- テスト: `TestApprovalRechecksRequester`

### 2-3【中】`listFiles` の受取例外で DB デッドロック(接続1本)
- 箇所: `internal/hub/files.go`
- 修正: 上記 2-1 の実装で解消。テストで再発しないことを確認。

### 2-4【中】Windows パスの大文字小文字・予約名
- 箇所: `internal/hub/authz.go` `match`、`internal/hub/jobs.go` `devicePath`
- 内容: 権限のパス比較で allow だけ大文字小文字を区別しており、Windows の実ファイル(区別しない)と照合がずれる可能性があった。Hub の `devicePath` は予約名(CON/PRN/AUX/NUL/COM1..9/LPT1..9)や制御文字を拒否していなかった(エージェント側では別途拒否)。
- 修正: パス比較を全面的に大文字小文字無視に統一。`devicePath` に予約名(拡張子付き・末尾空白付き含む)・制御文字・4096 文字上限を追加(多層防御)。
- テスト: `TestPathFoldAndWindowsNames`、`TestTransferPermissions`

### 2-5【低〜中】PC への file_write の If-Match を未検証
- 箇所: `internal/hub/jobs.go` `deviceFile`
- 修正: 空(新規作成のみ)または 64 桁 hex の SHA-256 だけを受け付ける。大文字は小文字化。
- テスト: `TestDirectPushAndPull`(不正な If-Match で 400)

### 2-6【低】入力長の上限が無い項目
- 箇所: `jobs.go`(command/cwd/window_id/capture_id)、`sign.go`(reason)、`calls.go`(detail_ref)、`mail.go`(subject/body/宛先/添付)、`admin.go`(主体名)、`pairing.go`(端末名)
- 修正: それぞれ上限を追加。メール関連は settings(`mail_*`)で管理者が調整可能。
- テスト: `TestSnoozeAndMailLimits`、`TestPairingPendingCap`、`TestSecurityHeadersAndCORS`(本文 1MiB 超)

### 2-7【低】snooze で呼び出しを期限より先へ隠せた
- 箇所: `internal/hub/calls.go` `actCall`(snooze)
- 修正: `not_before` が呼び出しの `expires_at` 以降なら 400。
- テスト: `TestSnoozeAndMailLimits`

### 2-8【低】ペアリング承認待ちの無制限蓄積
- 箇所: `internal/hub/pairing.go` `startPairing`
- 修正: 期限切れを掃除したうえで `pairing_pending_max` を超える新規を 429。名前の長さ・制御文字を検証。
- テスト: `TestPairingPendingCap`

### 2-9【低】Idempotency-Key が端末(/agent)の要求にも効き得た
- 箇所: `internal/hub/idempotency.go`
- 修正: 端末トークン・`/agent/` 配下は対象外(events や heartbeat をキャッシュしない)。
- テスト: `TestIdempotencySkippedForAgent`

### 2-10【低】セキュリティヘッダが無かった
- 箇所: `internal/hub/api.go`
- 修正: 全応答に `X-Content-Type-Options: nosniff`、`X-Frame-Options: DENY`、`Referrer-Policy: no-referrer`、`Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`、`Permissions-Policy`、`Cross-Origin-Resource-Policy: same-origin` を付与(ミドルウェア)。
- テスト: `TestSecurityHeadersAndCORS`

### 2-11【低】レート制限バケット / clientIP
- 箇所: `internal/hub/api.go`、`store.go`、`calls.go`(board)
- 修正: `CF-Connecting-IP` を `net.ParseIP` で検証・正規化してからキーにする(任意文字列をキーにしない)。バケット数が 65536 を超えたら入れ替え。Cleanup で CIMD キャッシュもクリア。
- テスト: `TestClientIPNormalized`

### 2-12【低】OAuth の細部
- 箇所: `internal/hub/oauth.go`
- 修正: PKCE challenge の文字種(43 文字の base64url)検証、state 512 文字上限、client_id 長上限、`/token` の `resource` 一致検証(invalid_target)、`/token` に `Pragma: no-cache`(`Cache-Control: no-store` は入口のレート制限処理で付与)、`clientPrincipal` の主体名衝突(client_id 先頭6文字が URL では `https:` で衝突)を SHA-256 先頭8桁に変更、`oauth_client_max` 上限チェック。

### 2-13【高(新機能)】OAuth CIMD の SSRF
- 箇所: `internal/hub/cimd.go`
- 対策(すべて実装・テスト):
  - URL: https のみ / 443 ポートのみ / ユーザー情報・クエリ・フラグメント・バックスラッシュなし / パス必須 / `.`・`..`・エンコードされたドットや `/` を拒否 / 制御文字・空白なし / ASCII ホストのみ / 2048 文字以内
  - DNS 解決後に **すべての** IP を検査し、公開ユニキャスト以外(127/8, 10/8, 172.16/12, 192.168/16, 169.254/16(クラウドメタデータ 169.254.169.254 を含む), 100.64/10, 0/8, 224/4, 240/4, ::1, ::, ::ffff:0:0/96, 64:ff9b::/96, fc00::/7, fe80::/10, ff00::/8, 2001:db8::/32 など)を1つでも含めば接続しない。**検証した IP にだけ接続**(DNS リバインディング対策)
  - リダイレクトは最大 `cimd_max_redirects` 回、各回の URL を再検証し、接続時の IP 検査も再度行う。プロキシ環境変数は使わない
  - タイムアウト `cimd_timeout_sec`、応答上限 `cimd_max_bytes`、同時取得 `cimd_max_concurrent`、Content-Type は JSON のみ
  - 文書検証: `client_id` と URL の完全一致(単純比較)、`client_name` 必須、`redirect_uris` の妥当性と完全一致、共有秘密(client_secret 等)を含む文書は拒否、`token_endpoint_auth_method` は none のみ
  - キャッシュは正しい文書のみ、`cimd_cache_sec` と Cache-Control を尊重、no-store は保存しない
- テスト: `TestCIMDValidation`、`TestCIMDFlow`、`TestCIMDSSRF`(ループバック/メタデータ宛ては接続すら試みない)、`TestCIMDRealHTTPSAndRedirect`(実 TLS・リダイレクト先の内部アドレス拒否・リダイレクト上限・サイズ上限・非JSON拒否)

### 2-14【情報】MCP subscriptions/listen の安全策(新機能)
- 箇所: `internal/hub/subscriptions.go`、`mcp.go`
- 対策: 認証済み AI トークンのみ / Origin 検証 / レート制限 / 購読できる URI を許可リストで限定し**購読時と配信時に権限を再確認** / 通知は URI のみ(本文・秘密を流さない) / 同時接続の上限と TTL / keepalive コメント行 / 切断でクリーンアップ / 無効化・停止でストリームを閉じる / 未対応・権限のない URI は acknowledged に載せない
- テスト: `TestSubscriptionsListen`、`TestSubscriptionsLimitsAndShutdown`、`TestListenKeepaliveAndErrors`

### 2-15【情報】共有ファイル⇔PC の直接転送の安全策(新機能)
- 箇所: `internal/hub/transfer.go`、`jobs.go`、`api.go`
- 対策: 端末トークン必須 + ジョブの device_id/running 確認 / 権限の再確認(停止・権限変更を反映) / サイズ上限(ContentLength と実受信の両方) / Hub 自身が SHA-256 を計算しエージェントの報告と照合 / 一時ファイル + 二重受信拒否 / 失敗・取消・放置で一時ファイル削除 / 秘密情報を含まない
- テスト: `TestDirectPushAndPull`、`TestTransferSizeLimitAndCancel`、`TestTransferPermissions`

### 2-16【情報】Windows エージェントの安全策(新機能)
- 箇所: `cmd/mcphub-agent/*`
- 対策: パス構文の厳格拒否(予約名・末尾ドット/空白・ADS・`..`・制御文字・ワイルドカード) + `GetFinalPathNameByHandleW` による実パス照合(`path_mismatch`)/ `if_match` 空は新規作成のみ(O_EXCL)、上書きは一時ファイル + 置換 / 空でないフォルダは削除拒否 / `elevated=false` は explorer.exe のトークンの複製で起動し、失敗時は昇格せず `elevation_failed` / Job Object で子プロセスごと停止 / DPAPI(`CRYPTPROTECT_LOCAL_MACHINE`)でトークン暗号化、ログ・エラーにトークンなし / capture_id・stale_capture・obscured・secure_desktop / 停止・オフラインで画面操作停止
- テスト(Linux、共通ロジック): `path_test.go`、`fileops_test.go`(シンボリックリンクを ジャンクション/リンク相当として検証)、`agent_test.go`(HTTP 偽 Hub とのペアリング・heartbeat・poll・events・cancel・push/pull・停止・オフライン)

## 3. 既存実装の確認で問題なしと判断した点
- 所有者セッション変更は毎回本人鍵署名、閲覧は 5 分(`reauth_valid_sec`)、チャレンジは一回限り
- AI トークン・端末トークンは `/api/admin` に到達できない(`wrap` の admin 判定)
- MCP の道具は内部で REST を通るため拒否結果は同一
- OAuth 認可コード・更新トークンは一回限り、更新トークン再利用で当該クライアントの全トークン失効
- 同時 claim は条件付き UPDATE 1 回のため成功 1 件のみ
- `unknown` の自動再実行なし
- `Idempotency-Key` の応答は要求者のトークン由来の鍵で AES-GCM 暗号化保存
- 監査ログ・エラーメッセージに本文・入力文字・トークン・API キーは出ない

## 4. 残存リスク・実機でしか確認できない事項
- **Windows 実機での動作は未確認**: トレイ、PrintWindow/BitBlt の見た目、DPI/マルチモニタ、SendInput、CreateProcessWithTokenW、UAC/ロック画面検出、DPAPI、タスクスケジューラ、install.ps1 / Inno Setup
- **WGC(Windows.Graphics.Capture)は本実装済み (Issue #75) だが実機動作は未確認**: CGO なしの syscall (combase.dll / d3d11.dll) で実装し、不支持・拒否・失敗・タイムアウト時は GDI (PrintWindow/BitBlt) に自動フォールバックする。Linux CI はクロスビルドと選択/フォールバックの単体テストまで。Windows 実機での撮影結果・重なり・ライブ fps の確認が残る
- エージェントのテストは Linux のシンボリックリンクでリンク・ジャンクション相当を検証した。Windows の 8.3 短縮名・ジャンクション・ハードリンク・代替データストリームの実挙動は実機確認が必要(`GetFinalPathNameByHandleW` で解決して不一致なら拒否する設計)
- 直接転送は中断後の再開(レジューム)に未対応(失敗したら最初から)。1 GiB 以上の転送は `transfer_max_bytes` で制御
- 購読・レート制限・CIMD キャッシュはプロセス内メモリ(Hub は単一プロセス前提。複数プロセスにする場合は共有ストアが必要)
- CIMD 取得は Hub から外向き HTTPS が必要(Cloudflare Tunnel 側の制限は実環境で確認)
- `Host` ヘッダによる厳密な宛先検証は行っていない(127.0.0.1 待受 + Cloudflare Tunnel 前提、Host 検証は Cloudflare 側で実施)
- 承認の `decideOAuth` でクライアント上限超過(429)になった場合、その OAuth リクエストは消費される(再試行が必要)
- 実 Cloudflare Tunnel での SSE keepalive・ロングポーリングの実効性、実 Gemini API、実 MCP クライアントでの挙動は未確認
