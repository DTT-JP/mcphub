package hub

// settingMeta は GET /api/admin/settings で各設定値に付与する表示用メタ情報。
type settingMeta struct {
	Title       string
	Description string
	Unit        string
	Category    string
	Deprecated  bool
}

// settingsMeta は config/settings.json の全 80 キーに対する日本語メタ情報。
var settingsMeta = map[string]settingMeta{
	// 認証・セッション
	"challenge_sec": {
		Title:       "署名チャレンジ有効期間",
		Description: "ログイン・管理者署名に使うワンタイムチャレンジの有効秒数。",
		Unit:        "秒",
		Category:    "auth",
	},
	"admin_session_sec": {
		Title:       "管理者セッション有効期間",
		Description: "管理者 WebUI ログインセッションの有効秒数。",
		Unit:        "秒",
		Category:    "auth",
	},
	"ai_token_max_sec": {
		Title:       "AI トークン最大有効期間",
		Description: "AI 主体向けトークン発行時に指定できる最大有効秒数。",
		Unit:        "秒",
		Category:    "auth",
	},
	"reauth_valid_sec": {
		Title:       "再認証の有効期間",
		Description: "重要操作の本人再認証（reauth）が有効な秒数。",
		Unit:        "秒",
		Category:    "auth",
	},
	"bootstrap_code_sec": {
		Title:       "旧ブートストラップコード有効期間（廃止・非推奨）",
		Description: "廃止された旧ブートストラップ登録のコード有効秒数（スキーマ互換のため残した非推奨キー。現在は使用されません）。",
		Unit:        "秒",
		Category:    "auth",
		Deprecated:  true,
	},
	"pairing_code_sec": {
		Title:       "ペアリングコード有効期間",
		Description: "端末・クライアントのペアリング申請コードが有効な秒数。",
		Unit:        "秒",
		Category:    "auth",
	},
	"pairing_pending_max": {
		Title:       "ペアリング承認待ち上限",
		Description: "同時に保持できる未承認ペアリング申請の最大件数。",
		Unit:        "件",
		Category:    "auth",
	},

	// OAuth・CIMD
	"oauth_access_sec": {
		Title:       "OAuth アクセストークン有効期間",
		Description: "OAuth 2.0 アクセストークンの有効秒数。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"oauth_refresh_sec": {
		Title:       "OAuth リフレッシュトークン有効期間",
		Description: "OAuth 2.0 リフレッシュトークンの有効秒数。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"oauth_request_sec": {
		Title:       "OAuth 認可リクエスト有効期間",
		Description: "管理者の承認待ち OAuth 認可リクエストが有効な秒数。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"oauth_code_sec": {
		Title:       "OAuth 認可コード有効期間",
		Description: "トークン交換前の OAuth 認可コードの有効秒数。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"oauth_client_max": {
		Title:       "OAuth クライアント最大登録数",
		Description: "登録できる OAuth クライアントの最大件数。",
		Unit:        "件",
		Category:    "oauth",
	},
	"oauth_unused_client_hours": {
		Title:       "未使用 OAuth クライアント保持時間",
		Description: "一度も承認されなかった動的登録 OAuth クライアントを削除するまでの時間。",
		Unit:        "時間",
		Category:    "oauth",
	},
	"oauth_register_per_min": {
		Title:       "OAuth 動的登録レート上限",
		Description: "同一 IP あたりの OAuth クライアント動的登録（/register）の毎分上限回数。",
		Unit:        "回/分",
		Category:    "oauth",
	},
	"cimd_timeout_sec": {
		Title:       "CIMD 取得タイムアウト",
		Description: "OAuth Client ID Metadata Document の外部取得タイムアウト秒数。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"cimd_max_bytes": {
		Title:       "CIMD 応答最大サイズ",
		Description: "CIMD メタデータ取得で受け入れる応答本文の最大バイト数。",
		Unit:        "バイト",
		Category:    "oauth",
	},
	"cimd_cache_sec": {
		Title:       "CIMD キャッシュ保持期間",
		Description: "取得済み CIMD メタデータをキャッシュする秒数（0 で無効）。",
		Unit:        "秒",
		Category:    "oauth",
	},
	"cimd_max_redirects": {
		Title:       "CIMD 最大リダイレクト回数",
		Description: "CIMD メタデータ取得時に追従する HTTP リダイレクトの最大回数。",
		Unit:        "回",
		Category:    "oauth",
	},
	"cimd_max_concurrent": {
		Title:       "CIMD 最大同時取得数",
		Description: "同時に実行できる CIMD メタデータ取得の最大数。",
		Unit:        "件",
		Category:    "oauth",
	},

	// 呼び出し（ベル）
	"call_lease_sec": {
		Title:       "呼び出しリース期間",
		Description: "claim した呼び出しの排他保持が切れるまでの秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_expire_sec": {
		Title:       "呼び出し最大有効期限",
		Description: "呼び出し作成時に指定できる有効期限の上限秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_expire_low_sec": {
		Title:       "呼び出し既定期限（low）",
		Description: "重要度 low の呼び出しに対する既定の有効期限秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_expire_normal_sec": {
		Title:       "呼び出し既定期限（normal）",
		Description: "重要度 normal の呼び出しに対する既定の有効期限秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_expire_high_sec": {
		Title:       "呼び出し既定期限（high）",
		Description: "重要度 high の呼び出しに対する既定の有効期限秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_expire_urgent_sec": {
		Title:       "呼び出し既定期限（urgent）",
		Description: "重要度 urgent の呼び出しに対する既定の有効期限秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_high_quota_per_window": {
		Title:       "重要度 high 呼び出し上限",
		Description: "判定ウィンドウ内で送信できる high 呼び出しの最大回数（0 で禁止）。",
		Unit:        "回",
		Category:    "calls",
	},
	"call_urgent_quota_per_window": {
		Title:       "重要度 urgent 呼び出し上限",
		Description: "判定ウィンドウ内で送信できる urgent 呼び出しの最大回数（0 で禁止）。",
		Unit:        "回",
		Category:    "calls",
	},
	"call_urgency_window_sec": {
		Title:       "呼び出し重要度クォータ期間",
		Description: "high / urgent 呼び出しの上限回数を集計する時間ウィンドウの秒数。",
		Unit:        "秒",
		Category:    "calls",
	},
	"call_remind_before_sec": {
		Title:       "呼び出し期限前リマインド",
		Description: "期限切れの何秒前に未処理の呼び出しを再通知するか。",
		Unit:        "秒",
		Category:    "calls",
	},

	// 端末・エージェント・ジョブ
	"agent_offline_stop_sec": {
		Title:       "エージェント切断判定時間",
		Description: "エージェントからの応答が途絶えてオフラインと判定する秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"agent_poll_sec": {
		Title:       "エージェントポーリング待機",
		Description: "エージェントのロングポーリング 1 回あたりの待機秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"agent_request_timeout_sec": {
		Title:       "エージェント要求タイムアウト",
		Description: "Hub からエージェントへの操作要求がタイムアウトする秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"job_output_max_bytes": {
		Title:       "ジョブ出力最大サイズ",
		Description: "コマンド実行ジョブの標準出力・標準エラーとして保持する最大バイト数。",
		Unit:        "バイト",
		Category:    "device",
	},
	"job_timeout_default_sec": {
		Title:       "ジョブ既定タイムアウト",
		Description: "timeout_sec 未指定時に適用されるジョブ実行の上限秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"job_timeout_max_sec": {
		Title:       "ジョブ最大タイムアウト",
		Description: "ジョブ作成時に指定できる timeout_sec の上限秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"job_queue_expire_sec": {
		Title:       "ジョブキュー待機期限",
		Description: "queued のままエージェントに引き取られないジョブを失効させる秒数。",
		Unit:        "秒",
		Category:    "device",
	},
	"device_file_max_bytes": {
		Title:       "端末ファイル最大サイズ",
		Description: "端末ファイル読み書き API（および file_read の 1 回長上限）の最大バイト数。",
		Unit:        "バイト",
		Category:    "device",
	},
	"transfer_max_bytes": {
		Title:       "直接転送最大サイズ",
		Description: "PC ⇔ Hub 直接ファイル転送で許可する最大バイト数。",
		Unit:        "バイト",
		Category:    "device",
	},
	"transfer_timeout_sec": {
		Title:       "直接転送タイムアウト",
		Description: "PC ⇔ Hub 直接ファイル転送の読み取り・実行タイムアウト秒数。",
		Unit:        "秒",
		Category:    "device",
	},

	// 画面・スクリーンショット
	"screenshot_max_bytes": {
		Title:       "スクリーンショット最大サイズ",
		Description: "端末から受け付けるスクリーンショット画像の最大バイト数。",
		Unit:        "バイト",
		Category:    "screen",
	},
	"screen_log_retention_days": {
		Title:       "画面操作ログ保持日数",
		Description: "画面操作ログ・保存画像を自動削除するまでの保持日数。",
		Unit:        "日",
		Category:    "screen",
	},
	"screen_log_max_count": {
		Title:       "画面操作ログ最大件数",
		Description: "保持する画面操作ログの上限件数。",
		Unit:        "件",
		Category:    "screen",
	},
	"live_screenshot_rate_per_sec": {
		Title:       "ライブ画面監視レート上限",
		Description: "管理者セッションのライブ画面取得（live=1）の毎秒リクエスト上限。",
		Unit:        "回/秒",
		Category:    "screen",
	},
	"live_screenshot_burst": {
		Title:       "ライブ画面監視バースト上限",
		Description: "管理者セッションのライブ画面取得で許容する瞬間バースト回数。",
		Unit:        "回",
		Category:    "screen",
	},
	"live_screenshot_audit_sec": {
		Title:       "ライブ画面監視の監査間引き",
		Description: "ライブ画面取得の監査ログを同一主体・端末・ウィンドウで間引く間隔秒数。",
		Unit:        "秒",
		Category:    "screen",
	},
	"live_screenshot_quality": {
		Title:       "ライブ画面監視の JPEG 品質",
		Description: "ライブ画面取得（live=1）で JPEG を使うときの既定品質（1〜100、大きいほど高画質）。",
		Unit:        "％",
		Category:    "screen",
	},
	"live_screenshot_max_width": {
		Title:       "ライブ画面監視の最大幅",
		Description: "ライブ画面取得で画像を縮小するときの最大幅（320〜3840）。",
		Unit:        "ピクセル",
		Category:    "screen",
	},
	"screenshot_jpeg_quality": {
		Title:       "スクリーンショット JPEG 品質",
		Description: "通常のスクリーンショットを JPEG で撮るときの既定品質（1〜100、大きいほど高画質）。",
		Unit:        "％",
		Category:    "screen",
	},

	// 共有ファイル・アップロード
	"shared_storage_max_bytes": {
		Title:       "共有ストレージ容量上限",
		Description: "Hub 上の共有ファイル全体の合計サイズ上限バイト数。",
		Unit:        "バイト",
		Category:    "files",
	},
	"upload_part_bytes": {
		Title:       "アップロード分割サイズ",
		Description: "分割アップロードの 1 パートあたりのバイト数。",
		Unit:        "バイト",
		Category:    "files",
	},
	"upload_part_timeout_sec": {
		Title:       "アップロード受信タイムアウト",
		Description: "分割パートや大容量本文受信時の読み取りタイムアウト秒数。",
		Unit:        "秒",
		Category:    "files",
	},
	"upload_expire_hours": {
		Title:       "未完了アップロード保持時間",
		Description: "放置された未完了アップロードと一時ファイルを削除するまでの時間。",
		Unit:        "時間",
		Category:    "files",
	},
	"shared_text_max_bytes": {
		Title:       "共有テキスト最大サイズ",
		Description: "共有テキストファイル直接書込（/files/text）の最大バイト数。",
		Unit:        "バイト",
		Category:    "files",
	},

	// 承認
	"approval_expire_sec": {
		Title:       "承認リクエスト有効期間",
		Description: "保留中の承認リクエストが期限切れになるまでの秒数。",
		Unit:        "秒",
		Category:    "approval",
	},
	"approval_valid_max_sec": {
		Title:       "承認有効期限の上限",
		Description: "承認済み権限を一時許可として有効にできる最大秒数。",
		Unit:        "秒",
		Category:    "approval",
	},

	// メール・掲示板
	"mail_body_max_bytes": {
		Title:       "メール本文最大サイズ",
		Description: "送信できるメール本文の最大バイト数。",
		Unit:        "バイト",
		Category:    "mail",
	},
	"mail_subject_max_chars": {
		Title:       "メール件名最大文字数",
		Description: "送信できるメール件名の最大文字数。",
		Unit:        "文字",
		Category:    "mail",
	},
	"mail_recipients_max": {
		Title:       "メール宛先最大件数",
		Description: "1 通のメールに指定できる宛先（To/CC/BCC）の最大件数。",
		Unit:        "件",
		Category:    "mail",
	},
	"mail_attachments_max": {
		Title:       "メール添付最大件数",
		Description: "1 通のメールに添付できる共有ファイルの最大件数。",
		Unit:        "件",
		Category:    "mail",
	},
	"board_title_max_chars": {
		Title:       "掲示板タイトル最大文字数",
		Description: "掲示板スレッドのタイトルの最大文字数。",
		Unit:        "文字",
		Category:    "board",
	},
	"board_body_max_bytes": {
		Title:       "掲示板本文最大サイズ",
		Description: "掲示板スレッド・返信投稿の本文の最大バイト数。",
		Unit:        "バイト",
		Category:    "board",
	},

	// 外部 AI
	"ai_file_max_bytes": {
		Title:       "外部 AI 添付ファイル最大サイズ",
		Description: "外部 AI 依頼に添付できるファイル 1 件あたりの最大バイト数。",
		Unit:        "バイト",
		Category:    "ai",
	},
	"ai_task_timeout_sec": {
		Title:       "外部 AI 依頼タイムアウト",
		Description: "外部 AI（Gemini）タスクの実行タイムアウト秒数。",
		Unit:        "秒",
		Category:    "ai",
	},
	"ai_concurrency": {
		Title:       "外部 AI 同時実行上限",
		Description: "同時に実行できる外部 AI タスクの最大数。",
		Unit:        "件",
		Category:    "ai",
	},
	"ai_daily_token_budget": {
		Title:       "外部 AI 日次トークン予算",
		Description: "1 日あたりの外部 AI 利用トークン上限（0 で無制限または無効）。",
		Unit:        "トークン",
		Category:    "ai",
	},
	"ai_models_cache_sec": {
		Title:       "外部 AI モデル一覧キャッシュ期間",
		Description: "取得した外部 AI モデル一覧をキャッシュする秒数。",
		Unit:        "秒",
		Category:    "ai",
	},
	"ai_reserve_tokens_per_task": {
		Title:       "外部 AI 予約トークン数",
		Description: "タスク開始時に予算から仮押さえする 1 タスクあたりのトークン数。",
		Unit:        "トークン",
		Category:    "ai",
	},

	// MCP・イベント配信
	"mcp_listen_keepalive_sec": {
		Title:       "MCP 購読キープアライブ間隔",
		Description: "MCP subscriptions/listen の SSE 接続に送るキープアライブ間隔秒数。",
		Unit:        "秒",
		Category:    "mcp",
	},
	"mcp_listen_max_total": {
		Title:       "MCP 購読全体接続上限",
		Description: "Hub 全体で同時に張れる MCP subscriptions/listen 接続の最大数。",
		Unit:        "本",
		Category:    "mcp",
	},
	"mcp_listen_max_per_principal": {
		Title:       "MCP 購読主体別接続上限",
		Description: "1 主体あたり同時に張れる MCP subscriptions/listen 接続の最大数。",
		Unit:        "本",
		Category:    "mcp",
	},
	"mcp_listen_ttl_sec": {
		Title:       "MCP 購読最大接続時間",
		Description: "1 本の MCP subscriptions/listen 接続を維持する最大秒数。",
		Unit:        "秒",
		Category:    "mcp",
	},
	"admin_events_max_total": {
		Title:       "管理者 SSE 最大接続数",
		Description: "同時に張れる /api/admin/events の SSE 接続の最大数。",
		Unit:        "本",
		Category:    "mcp",
	},

	// 保持期間・レート制限・一覧
	"history_retention_hours": {
		Title:       "履歴保持時間",
		Description: "完了済みの呼び出し・ジョブ・AI タスク・承認履歴を保持する時間。",
		Unit:        "時間",
		Category:    "retention",
	},
	"audit_retention_days": {
		Title:       "監査ログ保持日数",
		Description: "監査ログ（audit）を保持する日数。",
		Unit:        "日",
		Category:    "retention",
	},
	"activity_retention_days": {
		Title:       "アクティビティ保持日数",
		Description: "アクティビティログ（activity）を保持する日数。",
		Unit:        "日",
		Category:    "retention",
	},
	"idempotency_hours": {
		Title:       "冪等キー保持時間",
		Description: "Idempotency-Key の結果を保持する時間。",
		Unit:        "時間",
		Category:    "retention",
	},
	"rate_limit_per_sec": {
		Title:       "API レート上限",
		Description: "主体または IP ごとの毎秒リクエスト補充レート。",
		Unit:        "回/秒",
		Category:    "rate_limit",
	},
	"rate_limit_burst": {
		Title:       "API レートバースト上限",
		Description: "主体または IP ごとのトークンバケット上限回数。",
		Unit:        "回",
		Category:    "rate_limit",
	},
	"list_limit_default": {
		Title:       "一覧取得の既定件数",
		Description: "limit 未指定時に一覧 API が返す既定の件数。",
		Unit:        "件",
		Category:    "list",
	},
	"list_limit_max": {
		Title:       "一覧取得の最大件数",
		Description: "一覧 API の limit パラメータで指定できる上限件数。",
		Unit:        "件",
		Category:    "list",
	},
}
