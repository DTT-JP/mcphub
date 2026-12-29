# openapi.yaml で type: object としている本文の定義 (?は省略可)

## リクエスト
- auth/bootstrap → 410 Gone {code: "bootstrap_removed", message, hint}（廃止。端末の『登録』で英数字8文字コードを発行し、サーバーで `mcphub pair <8文字>` または既存の WebUI / `hubctl approve <8文字>` で承認する）
- auth/challenge {client_id, count?: 1..32} → {challenge, challenges: [...]} (v0.2.1: count 省略/0 は1枚。各チャレンジは独立の単発使い捨て)
- auth/login {client_id} → {token, expires_at}
- auth/reauth (本文なし) → {valid_until}
- pairing {name, kind: device} または {name, kind: client, client_key, user_key} → {id, code: "XXXX-XXXX", poll_secret}（コードは crypto/rand 一様の英数字8文字。表示は XXXX-XXXX、入力はハイフン・空白・全角英数字・小文字を正規化）
- pairing/approve {code}（英数字8文字。ハイフン・空白・全角・小文字は正規化。1台目は name="owner" の admin 主体を自動作成し Owner 権限を強制付与してから紐づける）
- admin/principals/{id} PUT {disabled: true|false}
- admin/principals/{id} DELETE (本文なし) → 204。主体を完全に削除(端末の抹消。トークン・権限・表札・登録情報も消す。管理者は 403)
- principals {name, kind: ai|device}
- tokens {label, expires_in_sec?} → {id, token}
- approvals/{id} {decision: allow|deny, valid_for_sec?}
- stops {scope: all|principal|device|permission, target?, reason?}
- oauth/requests/{id} {decision: allow|deny}
- mail {to: [id], subject, body, attachment_ids?, reply_to?, urgency?}
- sign {state: free|in_use|forbidden, reason?, ttl_sec?}
- window state {action: focus|minimize|maximize|restore|move|resize|close, x?, y?, width?, height?}
- window input {capture_id, action: move|click|double_click|drag|scroll|keys|text|paste|type_keys, button?, at?, to?, delta_x?, delta_y?, keys?, text?, delay_ms?, restore_clipboard?} (paste=クリップボード経由の Ctrl+V、type_keys=ASCII を仮想キー+Shift で 1 文字ずつ)
- uploads {name, size, sha256} → {upload_id, part_size}
- uploads/complete {sha256}
- ai/tasks {prompt, file_ids?, model?}
- heartbeat {version, stopped, cpu, mem_used, mem_total} → {stopped, hub_version, min_agent_version, settings}
- jobs events {seq, state?, stream?: stdout|stderr, data?, exit_code?}
- poll → {jobs: [{id, kind, args}], cancel: [job_id]}
- admin/settings PUT {キー: 値}(変えるキーだけ)
- devices/{id}/file-push {path, name?} → 202 {job_id, state, approval_id?}
- devices/{id}/file-pull {file_id, path, if_match?} → 202 {job_id, state, approval_id?}
- MCP subscriptions/listen {params: {_meta: {io.modelcontextprotocol/protocolVersion: "2026-07-28", ...}, notifications: {toolsListChanged?, resourceSubscriptions?: ["mcphub://mail"|"mcphub://files"|"mcphub://jobs/{id}"]}}} → SSE(text/event-stream)。最初の data は notifications/subscriptions/acknowledged、以後 notifications/resources/updated {uri}。サーバー主導の終了は notifications/cancelled + result {resultType: complete}
- OAuth /authorize の client_id は登録済み ID のほか、HTTPS の URL(Client ID Metadata Document)も可。`client_id_metadata_document_supported: true` を /.well-known/oauth-authorization-server で告知
- MCP completion/complete: ref/resource のテンプレート引数 `mcphub://jobs/{id}`(id=自分のジョブID), `mcphub://files/{file_id}`(読める共有ファイルID), `mcphub://guides/{guide_id}`(ガイドID), `mcphub://devices/{device_id}`(device.view で見える端末ID), `mcphub://ai/models/{model}`(ai.invoke 許可時のモデルID) に前方一致（大小無視）で候補を返す。ref/prompt は引数 goal のみ受け付け候補なし。権限外のIDは返さず、未知の ref/引数は -32602。応答は {completion:{values(最大100), total, hasMore}}
- MCP リスト結果のキャッシュヒント (2026-07-28 の ttlMs/cacheScope): 固定の server/discover・tools/list・resources/templates/list は ttlMs=3600000/cacheScope=public、prompts/list は ttlMs=300000/public（ガイド変更時は prompts/list_changed 通知）、動的な resources/list は ttlMs=5000/private。resources/read・prompts/get・tools/call など個別データとアクション結果には ttlMs を付けない
- MCP tools/list: 各ツールに title・JSON Schema 2020-12 ($schema, 各引数の description/enum/minimum/maximum, window_input.actions や at/to、mail_send.refs のネスト構造)・annotations(readOnlyHint/destructiveHint/idempotentHint/openWorldHint)・outputSchema を付与。tools/call は従来の content(text/image) を保ったまま、outputSchema を持つツールで structuredContent(JSON オブジェクト) も返す（file_read はバイナリのため outputSchema なし）
- MCP resources: resources/list は呼び出し元が読める具体リソースだけを返す (`mcphub://mail` mail.use / `mcphub://files` file.read / `mcphub://board` 有効な主体 / 自分の `mcphub://jobs/{id}`)。resources/templates/list は `mcphub://jobs/{id}`・`mcphub://files/{file_id}`・`mcphub://guides/{guide_id}`・`mcphub://devices/{device_id}`・`mcphub://ai/models/{model}`。resources/read は権限外・不存在とも -32002 を返す
- MCP prompts: prompts/list は guides の name/title/description(summary+when_to_use)/arguments(goal 任意) のみ（body なし）を返す。prompts/get {name, arguments?:{goal?}} は本文を messages[{role:"user", content:{type:"text", text}}] で返し、goal があれば本文末尾に `## 目的` として付く。未知 name は -32602。server/discover と initialize の capabilities に prompts{listChanged:true}、subscriptions/listen で promptsListChanged を購読した接続へガイド提案承認時に notifications/prompts/list_changed を送る

## 一覧の応答
{items: [...], next_after: 123}

## v0.2.1 の追加 (すべて加算的・後方互換)
- 一覧 enrichment: /api/admin/activity (`ref_label`, `ref_sub`, `ref_target`, `ref_route`, `reviewed_by_name`)、/api/admin/audit (`actor_name`, `actor_kind`, `target_type`, `target_label`, `target_route`, `read`)、/api/admin/screen/logs (`actor_name`, `device_name`, `action_detail`, `payload_summary`)、/api/admin/mail (`refs[].resolved_label`, `refs[].sub`, `reply_to_subject`, `thread_subject`)、/api/admin/approvals (`file_id`, `job_id`, `requester_name`, `device_name`, `file_name`, `decided_by_name`, `command`, `payload_summary`, `action_detail`, `valid_until`)、/api/v1/board/threads & 詳細 (`creator_name`, `posts[].author_name`)、/api/admin/jobs (`requester_name`, `device_name`, `command`, `payload_summary`, `action_detail`, `cwd`, `elevated`)、/api/admin/ai/tasks (`requester_name`)、/api/admin/principals (`online`, `last_seen_at`, `wake_policy`, `wake_detail`, `notify_email`, `notify_enabled`, `os`, `display`, `capabilities`),/api/v1/devices (`sign`, `warning`, `online`, `stopped`, `last_seen_at`, `os`, `display`, `capabilities`)
- 単体取得 (署名付き admin): /api/admin/approvals/{id}, /api/admin/activity/{id}, /api/admin/screen/logs/{id}, /api/admin/jobs/{id}, /api/admin/files/{id} (メタ), /api/admin/principals/{id}, /api/admin/ai/tasks/{id}, /api/admin/board/threads/{id}
- GET /api/admin/dashboard → {counts, active_stops, pending_approvals(上位5・enrich済), devices(enrich済), pending_pairings, recent_audit(最新6・閲覧系の read=true は除外・enrich済)}
- GET /api/admin/audit/action-types → {items: [action, ...]} (監査表に存在する action の一意一覧)
- GET /api/admin/events (SSE): event: audit (従来どおり id: <audit seq> + Last-Event-ID 再送。閲覧系 admin.*.list / admin.*.read / admin.badges / admin.overview / admin.dashboard / admin.settings.read / admin.events.open / admin.audit.action-types 等は DB には記録するが配信しない)、event: activity (要注意 activity を activity.seq ではなく専用イベントで配信。audit seq と混ぜない)、event: badges (GET /api/admin/badges と同じ6項目のスナップショット。接続直後にも1回送る)、event: job (ジョブ作成/状態更新/完了)、event: screen_log (画面ログ記録時)。audit 以外には id を付けない
- ライブ画面監視: POST /api/v1/devices/{id}/windows/{window_id}/screenshot?live=1 (または本文 {"live": true})。管理者セッションのみ有効で、screen_logs への画像保存と毎フレームの監査ログを省き、監査は `live_screenshot_audit_sec` (既定30秒) ごとに `screenshot.live` を1回だけ記録。認証・署名・device.view/screen.view 権限・停止確認は通常の撮影と同一。承認必須の権限なら承認待ちを作らず 403 approval_required。管理者以外が live=1 を付けても通常撮影として全件記録。管理者セッションの live 要求は専用レートバケット (`live_screenshot_rate_per_sec`=10/s, `live_screenshot_burst`=20) を使い、通常バケットを圧迫しない (匿名・AI等の制限は従来どおり)
- 設定キー追加: `live_screenshot_rate_per_sec` (既定10, 1..100), `live_screenshot_burst` (既定20, 1..200), `live_screenshot_audit_sec` (既定30, 5..300)

## v0.2.2 の追加 (すべて加算的・後方互換)
- 公開 GET `/api/v1/meta` (認証不要・GET のみ。他メソッド 405): `{name, version, api_version, min_hubctl_version, min_webui_version, min_agent_version, time}`
- `/api/v1/briefing` に `hub_version` を追加
- heartbeat 応答に `hub_version` と `min_agent_version` を追加
- 端末 enrichment: `/api/v1/devices`・`/api/admin/principals`・`/api/admin/principals/{id}`・`/api/admin/dashboard` の device に `agent_version`, `cpu`, `mem_used`, `mem_total` を追加 (heartbeat 受信後)
- 版の出どころを `internal/hub.Version` に統一 (mcphub / hubctl / MCP initialize / meta)。`hubctl version --all` で Hub / hubctl / 各 Agent の版と互換下限を比較表示
- スクリーンショット: `format` (png|jpeg)・`quality` (1..100)・`max_width` (320..3840)・`binary` (true/false) をクエリまたは本文に追加。live の既定は JPEG・`live_screenshot_quality` (70)・`live_screenshot_max_width` (1280)。`binary=true` または `Accept: image/*` で生バイナリ + `X-Mcphub-*` ヘッダ (Capture-Id / Width / Height / Rect-X / Rect-Y / Rect-Width / Rect-Height / Window-Title / App)
- エージェントの撮影方式 (#75): 既定は WGC (Windows Graphics Capture) で、使えない・失敗したときは従来の GDI (PrintWindow/BitBlt) に自動フォールバック。エージェントの screenshot 応答 JSON に追加フィールド `capture_mode` (`wgc` | `gdi`) と `capture_fallback_reason` (WGC を試して GDI に落ちた理由の短いコード。例: `wgc_unsupported` / `wgc_timeout` / `wgc_denied`) が付く (空なら省略)。通常撮影では Hub の JSON 応答 (と MCP screenshot のメタ) にもそのまま乗る。live のバイナリ送信では `X-Mcphub-Capture-Mode` ヘッダで送る (現時点の Hub の live 応答はこのヘッダを転送しない)。方式はジョブ引数 `capture_mode` (`auto` | `wgc` | `gdi`) またはエージェントの環境変数 `MCPHUB_AGENT_CAPTURE_MODE` で固定できる。`screen:all` は WGC では撮れないため常に GDI
- 設定キー追加: `live_screenshot_quality` (既定70, 1..100), `live_screenshot_max_width` (既定1280, 320..3840), `screenshot_jpeg_quality` (既定80, 1..100)。`GET /api/admin/settings` の各キーに `title` / `description` / `unit` / `category` / `deprecated` メタを付与 (全80キー)
- 共有ファイル統計: `GET /api/v1/files/stats` と `GET /api/admin/files/stats` (`limit_bytes`, `used_bytes`, `free_bytes`, `file_count`, `version_count`, `upload_pending_count`, `upload_pending_bytes`, `by_owner`, `updated_at`)
- 掲示板未読: `POST /api/v1/board/threads/{id}/read`、`DELETE /api/admin/board/posts/{id}`、`/api/v1/briefing` と badges に `unread_threads`
- #41 メールフォルダ: `GET /api/admin/mail?box=inbox|sent|others|all|unread` (Owner=s.ID 基準。box 省略は従来どおり全件。既存 `from` / `to` / `thread_id` / `ai_to_ai` / `q` は維持)。一覧に `read_by_owner` (`mail_recipients.read_at` の有無) / `thread_count` / `has_attachments` を追加 (`to_names` / `cc_names` / `bcc_names` は既存 enrich)。管理者が開いても既読状態は変えない。`/api/admin/badges` と SSE badges に `unread_mail_owner` を追加。`DELETE /api/admin/mail/{id}` を追加 (SSE `mail` deleted を配信)
- #37 ガイド DB 化: `guides` / `guide_proposals` テーブルを追加し、`Open()` で builtin 10 件 (既存7 + `call_rules` + `usage_guide` + `registration`) を冪等 seed (編集済みの既存ガイドは上書きしない)。`GET /api/v1/briefing` に `guides` 見出し (`id,title,summary,when_to_use`) と `guides_hint` を追加。`GET /api/v1/guides` は既定見出しのみ + `include_body=true` で全本文一括。`GET /api/v1/guides/{id}` は `id=*` または `all=true` で全ガイド `{items:[...]}`。提案 API: `POST /api/v1/guides/{id}/proposals` (update) / `POST /api/v1/guides/proposals` (create: `{guide_id?, title, summary, when_to_use, body, base_version, note, revised_from?}`) / `GET /api/v1/guides/proposals?status=&guide_id=` / `GET /api/v1/guides/proposals/{id}` (`current_guide` と `base_version_stale` 付き) / `POST /api/v1/guides/proposals/{id}/withdraw` (提案者または Owner、pending のみ) / `POST /api/admin/guides/proposals/{id}/decision` (`{decision: approve|reject, reason?}`、admin のみ)。approve で guides を新 version 更新 + audit `guide.approve` + SSE `guide`。reject でも提案は残り、`revised_from` 付きで再提出できる。MCP ツール `guide_propose` / `guide_proposals_list` / `guide_proposal_get` を追加、`guide_get` は `all` 対応、`guides_list` は `include_body` 対応
- #25 統合監査ログ: `GET /api/admin/logs` (admin・署名付き)。audit と screen_logs (スクショ・画面入力・`action='command'` のコマンド実行) を時系列 (新しい順) にマージして返す。既存の `/api/admin/audit`・`/api/admin/screen/logs` は互換のため残す。
  - クエリ: `kind=all|op|command|mail|call|board|file|approval|stop|security|admin`、`result=` (ok/fail または allow/deny)、`actor=` (ID または名前)、`q=`、`limit=` (既定 50、上限は `list_limit_max`)、`before=` (複合カーソル: 時刻 + source + seq、`lcur_…`)、`include_read=1` (既定は閲覧ノイズ read=true を除外)
  - 各行の共通形: `id` (`audit:<seq>` または画面ログ ID) / `at` / `source` (`audit|op`) / `kind` / `summary` / `actor_id` / `actor_name` / `actor_kind` / `device_id` / `device_name` / `window_id` / `window_title` / `ref` (`{type,id,exists,label,sub,route}` または null) / `allowed` / `read` / `detail` (`{text,action,target,command,cwd,elevated,exit_code,job_state,payload_summary,action_detail,app,capture_id,…}`) / `image` (`{url,mime,width,height}` または null。本体は含めず `GET /api/admin/screen/logs/{id}/image` を参照) ほか `cursor` / `seq` / `action` / `target` / `job_id` / `window_label` / `app` / `has_image`
  - 応答: `{items, order: "desc", has_more, next_before, limit, kind, include_read}`。`jobs.detail` (command/cwd/elevated/window) と `screen_logs.window_title`/`app` で enrichment
  - コマンド実行の記録: `recordCommandLog` が `screen_logs` に `action='command'`・`job_id`・`detail` (`command` / `cwd` / `elevated`) を1行記録 (ジョブ提出時。監査・activity の記録と同じく非 quiet 経路)
- #39 型付き SSE イベント全ドメイン拡張: `event: mail | call | board | file | approval | stop | sign | pairing | principal | settings | ai_task | guide | session | transfer` を追加。ペイロードは最小限 `{id, state, at}` で、詳細はクライアントが該当 GET を1回呼ぶ。サーバーは heartbeat ごとに `reauth_until` を検証して切断する
