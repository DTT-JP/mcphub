// #69: MCP ツール定義の JSON Schema 2020-12・title・annotations・outputSchema を組み立てる。
// ツール本体（mcp.go の tools）は引数名と型の簡潔な定義のまま、ここで説明・enum・範囲・
// ネスト構造を付与し、ツール一覧の inputSchema / outputSchema / annotations に使う。
package hub

import (
	"strings"
)

const jsonSchemaDialect = "https://json-schema.org/draft/2020-12/schema"

// argDocs は引数名ごとの共通スキーマ断片（description・enum・最小最大・配列の制約）。
var argDocs = map[string]map[string]any{
	"id":                map[string]any{"description": "対象のID（ツールごとにガイド・メール・スレッド・ファイル・ジョブ・AI依頼のID）"},
	"device_id":         map[string]any{"description": "対象端末（PC）のID"},
	"window_id":         map[string]any{"description": "対象ウィンドウID。画面全体は screen、全画面は screen:all、モニタは monitor:N"},
	"action":            map[string]any{"description": "実行する操作（ツールごとの enum に従う）"},
	"actions":           map[string]any{"description": "連続入力アクションの配列（1〜100件）。1往復でまとめて実行する", "minItems": 1, "maxItems": 100},
	"at":                map[string]any{"description": "開始点の座標オブジェクト {x, y}（coord_mode に従う）"},
	"to":                map[string]any{"description": "宛先（メールは宛先IDの配列、入力操作は終了点の座標オブジェクト {x, y}）"},
	"x":                 map[string]any{"description": "X座標（coord_mode に従う）"},
	"y":                 map[string]any{"description": "Y座標（coord_mode に従う）"},
	"width":             map[string]any{"description": "幅（ピクセル）", "minimum": 1},
	"height":            map[string]any{"description": "高さ（ピクセル）", "minimum": 1},
	"dx":                map[string]any{"description": "横方向の移動量（ピクセル）"},
	"dy":                map[string]any{"description": "縦方向の移動量（ピクセル）"},
	"delta_x":           map[string]any{"description": "横方向のスクロール量"},
	"delta_y":           map[string]any{"description": "縦方向のスクロール量"},
	"keys":              map[string]any{"description": "キー名の配列（キー操作・同時押し）", "items": map[string]any{"type": "string", "description": "キー名"}},
	"text":              map[string]any{"description": "入力・設定する文字列"},
	"button":            map[string]any{"description": "マウスボタン", "enum": []any{"left", "right", "middle"}},
	"coord_mode":        map[string]any{"description": "座標の基準。pixel=物理ピクセル、normalized=0..1000 の正規化座標", "enum": []any{"pixel", "normalized"}},
	"capture_id":        map[string]any{"description": "screenshot が返した撮影ID（撮影後にウィンドウが動いていないことの確認に使う）"},
	"delay_ms":          map[string]any{"description": "操作の前後の待ち時間（ミリ秒）", "minimum": 0, "maximum": 60000},
	"duration_ms":       map[string]any{"description": "長押し・スワイプ・待機などの時間（ミリ秒）", "minimum": 0, "maximum": 60000},
	"restore_clipboard": map[string]any{"description": "paste 後に元のクリップボードへ戻すか（既定 true）"},
	"summary":           map[string]any{"description": "監査・承認画面に残す短い要約（本文や秘密は書かない）"},
	"reason":            map[string]any{"description": "実行・設定の理由（監査・承認画面に残す）"},
	"order":             map[string]any{"description": "並び順（省略時はツールごとの既定）", "enum": []any{"asc", "desc"}},
	"limit":             map[string]any{"description": "取得件数の上限（1〜200、既定50）", "minimum": 1, "maximum": 200},
	"before":            map[string]any{"description": "このカーソルより前の項目を取得（ページ送り）"},
	"after":             map[string]any{"description": "このカーソルより後の項目を取得（ページ送り）"},
	"q":                 map[string]any{"description": "検索語（200文字まで）"},
	"since":             map[string]any{"description": "この時刻以降（RFC3339）"},
	"until":             map[string]any{"description": "この時刻以前（RFC3339）"},
	"box":               map[string]any{"description": "メールのフォルダ", "enum": []any{"inbox", "sent", "all"}},
	"thread_id":         map[string]any{"description": "メールスレッドID"},
	"unread_only":       map[string]any{"description": "未読のみに絞る"},
	"pinned":            map[string]any{"description": "固定スレッドだけ（true）／固定以外（false）に絞る"},
	"author":            map[string]any{"description": "作成者の主体IDで絞る"},
	"include_body":      map[string]any{"description": "true で全ガイドの本文も含める（トークン消費大）"},
	"all":               map[string]any{"description": "true で全件・全ガイドを対象にする"},
	"include_history":   map[string]any{"description": "true で共有ファイルの旧版も含める"},
	"tag":               map[string]any{"description": "ファイル名・タグの部分一致で絞る"},
	"owner":             map[string]any{"description": "共有ファイルの所有者IDで絞る（\"owner\" 可）"},
	"offset":            map[string]any{"description": "読み取り開始位置（バイト、0始まり）", "minimum": 0},
	"length":            map[string]any{"description": "読み取るバイト数（省略時は device_file_max_bytes）", "minimum": 1, "maximum": 20971520},
	"if_match":          map[string]any{"description": "楽観ロック用の ETag／版（上書き・変更前に確認）"},
	"name":              map[string]any{"description": "名前（ファイル名など）"},
	"content":           map[string]any{"description": "書き込むテキスト内容"},
	"mode":              map[string]any{"description": "書き込みモード。create=新規、overwrite=上書き、append=追記", "enum": []any{"create", "overwrite", "append"}},
	"command":           map[string]any{"description": "端末で実行するコマンド"},
	"cwd":               map[string]any{"description": "作業ディレクトリ（端末内のパス）"},
	"elevated":          map[string]any{"description": "管理者権限で実行する（cmd.admin とオーナー承認が必要）"},
	"timeout_sec":       map[string]any{"description": "ジョブのタイムアウト秒（0 で既定値）", "minimum": 0, "maximum": 864000},
	"wait_sec":          map[string]any{"description": "完了を待つ秒数（0..30。短い処理は1往復で結果を取得）", "minimum": 0, "maximum": 30},
	"state":             map[string]any{"description": "使用中札の状態", "enum": []any{"free", "in_use", "forbidden"}},
	"ttl_sec":           map[string]any{"description": "札の有効秒数（省略時は既定）", "minimum": 0, "maximum": 604800},
	"permission":        map[string]any{"description": "確認する権限名", "enum": []any{"device.view", "screen.view", "input.control", "file.read", "file.write", "file.delete", "cmd.run", "cmd.admin", "mail.use", "ai.invoke"}},
	"path":              map[string]any{"description": "端末内のパス（または check_access の対象パス）"},
	"cc":                map[string]any{"description": "CC の宛先ID一覧"},
	"bcc":               map[string]any{"description": "BCC の宛先ID一覧（受信者には見えない）"},
	"attachment_ids":    map[string]any{"description": "添付する共有ファイルIDの配列", "items": map[string]any{"type": "string", "description": "共有ファイルID"}},
	"refs":              map[string]any{"description": "関連IDの参照配列（[{type,id,label?}]）"},
	"reply_to":          map[string]any{"description": "返信先・関連投稿のID"},
	"subject":           map[string]any{"description": "メールの件名"},
	"body":              map[string]any{"description": "本文（メール・掲示板・ガイドなど）"},
	"status_tag":        map[string]any{"description": "メールの進捗タグ（空でなし）", "enum": []any{"started", "progress", "blocked", "done"}},
	"notify_to":         map[string]any{"description": "To の宛先へ変化を通知するか（既定 true）"},
	"notify_cc":         map[string]any{"description": "CC の宛先へも通知するか（既定 false）"},
	"notify_bcc":        map[string]any{"description": "BCC の宛先へも通知するか（既定 false）"},
	"urgency":           map[string]any{"description": "緊急度", "enum": []any{"low", "normal", "high", "urgent"}},
	"title":             map[string]any{"description": "タイトル"},
	"when_to_use":       map[string]any{"description": "どういうときに使うガイドか"},
	"note":              map[string]any{"description": "提案・変更の補足メモ"},
	"revised_from":      map[string]any{"description": "修正元のガイド提案ID"},
	"base_version":      map[string]any{"description": "提案の基準となるガイドの版", "minimum": 0},
	"guide_id":          map[string]any{"description": "ガイドID（更新提案では更新対象、一覧では絞り込み）"},
	"file_id":           map[string]any{"description": "共有ファイルのID"},
	"file_ids":          map[string]any{"description": "外部AIへ渡す共有ファイルIDの配列", "items": map[string]any{"type": "string", "description": "共有ファイルID"}},
	"prompt":            map[string]any{"description": "外部AIへの依頼文"},
	"purpose":           map[string]any{"description": "依頼の目的・ラベル"},
	"model":             map[string]any{"description": "外部AI（Gemini）のモデルID"},
	"thinking_level":    map[string]any{"description": "思考の深さ", "enum": []any{"minimal", "low", "medium", "high"}},
	"thinking_budget":   map[string]any{"description": "思考トークンの上限（0〜65536）", "minimum": 0, "maximum": 65536},
	"status":            map[string]any{"description": "状態で絞る（ツールごとの enum に従う）"},
}

func pointSchema(desc string) map[string]any {
	return map[string]any{
		"type":        "object",
		"description": desc,
		"properties": map[string]any{
			"x": map[string]any{"type": "integer", "description": "X座標（coord_mode に従う）"},
			"y": map[string]any{"type": "integer", "description": "Y座標（coord_mode に従う）"},
		},
		"required":             []any{"x", "y"},
		"additionalProperties": false,
	}
}

func mailRefItemSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "関連IDの参照1件",
		"properties": map[string]any{
			"type":  map[string]any{"type": "string", "description": "参照の種類", "enum": []any{"file", "device", "mail", "board", "job", "approval", "principal", "other"}},
			"id":    map[string]any{"type": "string", "description": "参照先のID"},
			"label": map[string]any{"type": "string", "description": "表示ラベル（任意）"},
		},
		"required":             []any{"type", "id"},
		"additionalProperties": false,
	}
}

func windowActionItemSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "連続入力 actions の1操作",
		"properties": map[string]any{
			"action":       map[string]any{"type": "string", "description": "操作の種類", "enum": []any{"mouse_move", "click", "double_click", "right_click", "scroll", "mouse_move_rel", "mouse_down", "mouse_up", "key_down", "key_up", "key_press", "type_text", "paste", "tap", "double_tap", "long_press", "swipe", "pinch", "system_action", "wait", "move", "drag", "keys", "text", "type_keys"}},
			"type":         map[string]any{"type": "string", "description": "action の別名"},
			"x":            map[string]any{"type": "integer", "description": "X座標（coord_mode に従う）"},
			"y":            map[string]any{"type": "integer", "description": "Y座標（coord_mode に従う）"},
			"dx":           map[string]any{"type": "integer", "description": "横方向の移動量（ピクセル）"},
			"dy":           map[string]any{"type": "integer", "description": "縦方向の移動量（ピクセル）"},
			"delta_x":      map[string]any{"type": "integer", "description": "横方向のスクロール量"},
			"delta_y":      map[string]any{"type": "integer", "description": "縦方向のスクロール量"},
			"at":           pointSchema("開始点 {x, y}"),
			"to":           pointSchema("終了点 {x, y}"),
			"text":         map[string]any{"type": "string", "description": "入力する文字列（type_text / text）"},
			"keys":         map[string]any{"type": "array", "description": "押すキーの配列", "items": map[string]any{"type": "string", "description": "キー名"}},
			"key":          map[string]any{"type": "string", "description": "単一のキー名"},
			"button":       map[string]any{"type": "string", "description": "マウスボタン", "enum": []any{"left", "right", "middle"}},
			"name":         map[string]any{"type": "string", "description": "system_action の動作名", "enum": []any{"home", "back", "recents", "overview", "volume_up", "volume_down", "power"}},
			"ms":           map[string]any{"type": "integer", "description": "wait の待ち時間（ミリ秒、0〜10000）", "minimum": 0, "maximum": 10000},
			"duration_ms":  map[string]any{"type": "integer", "description": "長押し・スワイプ等の時間（ミリ秒）", "minimum": 0, "maximum": 60000},
			"delay_ms":     map[string]any{"type": "integer", "description": "操作前後の待ち（ミリ秒）", "minimum": 0, "maximum": 60000},
			"element_id":   map[string]any{"type": "string", "description": "UI要素ID（要素操作のとき）"},
			"capture_id":   map[string]any{"type": "string", "description": "撮影ID（座標の基準確認に使う）"},
			"coord_mode":   map[string]any{"type": "string", "description": "座標の基準", "enum": []any{"pixel", "normalized"}},
			"restore_clip": map[string]any{"type": "boolean", "description": "paste 後にクリップボードを戻すか"},
		},
		"required":             []any{"action"},
		"additionalProperties": true,
	}
}

// toolArgOverrides は引数名だけでは意味が決まらないもの（ツール固有の enum やネスト）を上書きする。
var toolArgOverrides = map[string]map[string]map[string]any{
	"guide_get": map[string]map[string]any{
		"id": map[string]any{"description": "ガイドID（\"*\" または all=true で全ガイド）"},
	},
	"guide_propose": map[string]map[string]any{
		"guide_id": map[string]any{"description": "更新するガイドID（省略すると新規ガイド提案）"},
	},
	"guide_proposals_list": map[string]map[string]any{
		"status": map[string]any{"description": "提案の状態で絞る", "enum": []any{"pending", "approved", "rejected", "withdrawn", "all"}},
	},
	"guide_proposal_get": map[string]map[string]any{
		"id": map[string]any{"description": "ガイド変更提案のID"},
	},
	"check_access": map[string]map[string]any{
		"path": map[string]any{"description": "権限を判定する対象パス（任意）"},
	},
	"mail_get": map[string]map[string]any{
		"id": map[string]any{"description": "メールID"},
	},
	"mail_send": map[string]map[string]any{
		"to":   map[string]any{"description": "宛先IDの配列（\"owner\" も可）"},
		"cc":   map[string]any{"description": "CC の宛先IDの配列"},
		"bcc":  map[string]any{"description": "BCC の宛先IDの配列（受信者には見えない）"},
		"refs": map[string]any{"description": "関連IDの参照配列（[{type,id,label?}]）", "items": mailRefItemSchema()},
	},
	"board_thread_get": map[string]map[string]any{
		"id": map[string]any{"description": "掲示板スレッドID"},
	},
	"board_post_create": map[string]map[string]any{
		"id":       map[string]any{"description": "投稿先の掲示板スレッドID"},
		"reply_to": map[string]any{"description": "返信先の投稿ID（任意）"},
	},
	"file_read": map[string]map[string]any{
		"id": map[string]any{"description": "共有ファイルID"},
	},
	"file_delete": map[string]map[string]any{
		"id": map[string]any{"description": "削除する共有ファイルID"},
	},
	"file_write": map[string]map[string]any{
		"name": map[string]any{"description": "作成・上書きする共有ファイル名"},
	},
	"job_get": map[string]map[string]any{
		"id":    map[string]any{"description": "ジョブID"},
		"after": map[string]any{"description": "この出力連番より後の出力を取得"},
	},
	"job_cancel": map[string]map[string]any{
		"id": map[string]any{"description": "中止するジョブID"},
	},
	"window_input": map[string]map[string]any{
		"action": map[string]any{"description": "単発の入力操作", "enum": []any{"move", "click", "double_click", "drag", "scroll", "keys", "text", "paste", "type_keys"}},
		"actions": map[string]any{
			"description": "連続入力アクションの配列（1〜100件）。1往復でまとめて実行する",
			"items":       windowActionItemSchema(),
		},
		"at": pointSchema("ドラッグ等の開始点 {x, y}（coord_mode に従う）"),
		"to": pointSchema("ドラッグ等の終了点 {x, y}（coord_mode に従う）"),
	},
	"window_state": map[string]map[string]any{
		"action": map[string]any{"description": "ウィンドウ操作", "enum": []any{"focus", "minimize", "maximize", "restore", "move", "resize", "close"}},
	},
	"device_file_read": map[string]map[string]any{
		"path": map[string]any{"description": "端末内の読み取るファイルのパス（ドライブ文字: 区切り）"},
	},
	"device_file_write": map[string]map[string]any{
		"path": map[string]any{"description": "端末内の書き込み先パス（ドライブ文字: 区切り）"},
	},
	"device_file_delete": map[string]map[string]any{
		"path": map[string]any{"description": "端末内の削除するファイルのパス（ドライブ文字: 区切り）"},
	},
	"device_file_to_hub": map[string]map[string]any{
		"path": map[string]any{"description": "端末内の元ファイルのパス"},
		"name": map[string]any{"description": "共有ファイル名（省略時は元のファイル名）"},
	},
	"device_file_from_hub": map[string]map[string]any{
		"path": map[string]any{"description": "端末内の保存先パス"},
	},
	"ai_task": map[string]map[string]any{
		"wait_sec": map[string]any{"description": "結果を待つ秒数（0..30。超えたら ai_result で追跡）", "minimum": 0, "maximum": 30},
	},
	"ai_tasks_list": map[string]map[string]any{
		"status": map[string]any{"description": "AI依頼の状態で絞る", "enum": []any{"running", "succeeded", "failed", "cancelled"}},
		"model":  map[string]any{"description": "このモデルIDで絞る"},
	},
	"ai_result": map[string]map[string]any{
		"id": map[string]any{"description": "AI依頼ID"},
	},
}

// toolTitle はツール一覧に出す見出し。
var toolTitle = map[string]string{
	"guides_list":          "使い方ガイド一覧",
	"guide_get":            "ガイド本文取得",
	"guide_propose":        "ガイド変更提案",
	"guide_proposals_list": "ガイド変更提案一覧",
	"guide_proposal_get":   "ガイド変更提案の詳細",
	"briefing":             "状況ブリーフィング",
	"check_access":         "権限・承認・停止の事前判定",
	"directory_list":       "メンバー一覧",
	"mail_list":            "メール一覧",
	"mail_get":             "メール取得",
	"mail_send":            "メール送信",
	"board_threads_list":   "掲示板スレッド一覧",
	"board_thread_get":     "掲示板スレッド詳細",
	"board_thread_create":  "掲示板スレッド作成",
	"board_post_create":    "掲示板へ返信",
	"files_list":           "共有ファイル一覧",
	"file_read":            "共有ファイル読取",
	"file_write":           "共有テキスト書込",
	"file_delete":          "共有ファイル削除",
	"files_stats":          "共有ファイル統計",
	"command_run":          "端末でコマンド実行",
	"job_get":              "ジョブ状態・出力取得",
	"job_cancel":           "ジョブ中止",
	"clipboard_get":        "端末クリップボード取得",
	"clipboard_set":        "端末クリップボード設定",
	"device_sign_set":      "使用中札を設定",
	"windows_list":         "ウィンドウ一覧",
	"window_elements":      "UI要素ツリー取得",
	"screenshot":           "画面・ウィンドウ撮影",
	"window_input":         "ウィンドウ入力操作",
	"window_state":         "ウィンドウ前面化・移動・リサイズ",
	"device_file_read":     "端末のファイル読取",
	"device_file_write":    "端末へテキスト書込",
	"device_file_delete":   "端末のファイル削除",
	"device_file_to_hub":   "PCから共有ファイルへ転送",
	"device_file_from_hub": "共有ファイルからPCへ転送",
	"ai_models_list":       "外部AIモデル一覧",
	"ai_task":              "外部AIに依頼",
	"ai_tasks_list":        "外部AI依頼一覧",
	"ai_result":            "外部AI依頼の結果取得",
}

type toolHints struct {
	readOnly    bool
	destructive bool
	idempotent  bool
	openWorld   bool
}

// toolHintTable は全ツールの annotations（readOnlyHint/destructiveHint/idempotentHint/openWorldHint）。
var toolHintTable = map[string]toolHints{
	"guides_list":          toolHints{readOnly: true, idempotent: true},
	"guide_get":            toolHints{readOnly: true, idempotent: true},
	"guide_propose":        toolHints{idempotent: false},
	"guide_proposals_list": toolHints{readOnly: true, idempotent: true},
	"guide_proposal_get":   toolHints{readOnly: true, idempotent: true},
	"briefing":             toolHints{readOnly: true, idempotent: true},
	"check_access":         toolHints{readOnly: true, idempotent: true},
	"directory_list":       toolHints{readOnly: true, idempotent: true},
	"mail_list":            toolHints{readOnly: true, idempotent: true},
	"mail_get":             toolHints{readOnly: true, idempotent: true},
	"mail_send":            toolHints{idempotent: false},
	"board_threads_list":   toolHints{readOnly: true, idempotent: true},
	"board_thread_get":     toolHints{readOnly: true, idempotent: true},
	"board_thread_create":  toolHints{idempotent: false},
	"board_post_create":    toolHints{idempotent: false},
	"files_list":           toolHints{readOnly: true, idempotent: true},
	"file_read":            toolHints{readOnly: true, idempotent: true},
	"file_write":           toolHints{destructive: true, idempotent: false},
	"file_delete":          toolHints{destructive: true, idempotent: true},
	"files_stats":          toolHints{readOnly: true, idempotent: true},
	"command_run":          toolHints{destructive: true, idempotent: false, openWorld: true},
	"job_get":              toolHints{readOnly: true, idempotent: true},
	"job_cancel":           toolHints{destructive: true, idempotent: true},
	"clipboard_get":        toolHints{readOnly: true, idempotent: true},
	"clipboard_set":        toolHints{idempotent: true},
	"device_sign_set":      toolHints{idempotent: true},
	"windows_list":         toolHints{readOnly: true, idempotent: true},
	"window_elements":      toolHints{readOnly: true, idempotent: true},
	"screenshot":           toolHints{readOnly: true, idempotent: true},
	"window_input":         toolHints{destructive: true, idempotent: false},
	"window_state":         toolHints{destructive: true, idempotent: false},
	"device_file_read":     toolHints{readOnly: true, idempotent: true},
	"device_file_write":    toolHints{destructive: true, idempotent: true},
	"device_file_delete":   toolHints{destructive: true, idempotent: true},
	"device_file_to_hub":   toolHints{idempotent: false},
	"device_file_from_hub": toolHints{destructive: true, idempotent: false},
	"ai_models_list":       toolHints{readOnly: true, idempotent: true, openWorld: true},
	"ai_task":              toolHints{openWorld: true, idempotent: false},
	"ai_tasks_list":        toolHints{readOnly: true, idempotent: true},
	"ai_result":            toolHints{readOnly: true, idempotent: true},
}

func toolAnnotations(name string) map[string]any {
	h, ok := toolHintTable[name]
	if !ok {
		// 未登録は保守的に「変更する可能性があり非冪等」とする
		return map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": false, "openWorldHint": false}
	}
	return map[string]any{
		"readOnlyHint":    h.readOnly,
		"destructiveHint": h.destructive,
		"idempotentHint":  h.idempotent,
		"openWorldHint":   h.openWorld,
	}
}

func mergeSchema(base map[string]any, over map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(over))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

// toolInputSchema は tool の引数定義から JSON Schema 2020-12 を組み立てる。
func toolInputSchema(t tool) map[string]any {
	props := map[string]any{}
	required := []string{}
	overrides := toolArgOverrides[t.name]
	for _, f := range strings.Fields(t.args) {
		name, kind, _ := strings.Cut(f, ":")
		kind, must := strings.CutSuffix(kind, "!")
		var base map[string]any
		switch kind {
		case "s":
			base = map[string]any{"type": "string"}
		case "i":
			base = map[string]any{"type": "integer"}
		case "b":
			base = map[string]any{"type": "boolean"}
		case "a":
			base = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		case "ao":
			base = map[string]any{"type": "array", "items": map[string]any{"type": "object"}}
		case "o":
			base = map[string]any{"type": "object"}
		}
		p := mergeSchema(base, argDocs[name])
		if ov, ok := overrides[name]; ok {
			p = mergeSchema(p, ov)
		}
		props[name] = p
		if must {
			required = append(required, name)
		}
	}
	return map[string]any{
		"$schema":              jsonSchemaDialect,
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

// outputSchema は応答 JSON オブジェクトの形を表す。file_read はバイナリを返すため持たない。
func toolOutputSchema(name string) map[string]any {
	if name == "file_read" {
		return nil
	}
	switch name {
	case "guides_list", "guide_proposals_list", "directory_list", "mail_list", "board_threads_list", "files_list", "ai_tasks_list":
		return map[string]any{
			"$schema":     jsonSchemaDialect,
			"type":        "object",
			"description": "一覧の JSON 応答",
			"properties": map[string]any{
				"items":       map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "一覧の項目"},
				"has_more":    map[string]any{"type": "boolean", "description": "続きのページがあるか"},
				"next_after":  map[string]any{"type": "string", "description": "次のページ用カーソル"},
				"next_before": map[string]any{"type": "string", "description": "前のページ用カーソル"},
			},
			"required":             []any{"items"},
			"additionalProperties": true,
		}
	case "ai_models_list":
		return map[string]any{
			"$schema":     jsonSchemaDialect,
			"type":        "object",
			"description": "外部AIモデル一覧の JSON 応答",
			"properties": map[string]any{
				"default_model":   map[string]any{"type": "string", "description": "既定モデルID"},
				"fallback_models": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "代替モデルID"},
				"items":           map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "利用できるモデル"},
			},
			"required":             []any{"items"},
			"additionalProperties": true,
		}
	case "job_get":
		return map[string]any{
			"$schema":     jsonSchemaDialect,
			"type":        "object",
			"description": "ジョブの状態と出力",
			"properties": map[string]any{
				"job_id":     map[string]any{"type": "string", "description": "ジョブID"},
				"state":      map[string]any{"type": "string", "description": "ジョブの状態"},
				"exit_code":  map[string]any{"type": "integer", "description": "終了コード"},
				"truncated":  map[string]any{"type": "boolean", "description": "出力が切り詰められたか"},
				"output":     map[string]any{"type": "array", "items": map[string]any{"type": "object"}, "description": "出力チャンク"},
				"next_after": map[string]any{"type": "integer", "description": "次の出力取得用の連番"},
			},
			"required":             []any{"job_id", "state"},
			"additionalProperties": true,
		}
	case "check_access":
		return map[string]any{
			"$schema":     jsonSchemaDialect,
			"type":        "object",
			"description": "権限・承認・停止の判定結果",
			"properties": map[string]any{
				"decision":       map[string]any{"type": "string", "description": "判定（allow|deny|approval 等）"},
				"allowed_now":    map[string]any{"type": "boolean", "description": "いま実行できるか"},
				"needs_approval": map[string]any{"type": "boolean", "description": "承認が必要か"},
				"stopped":        map[string]any{"type": "boolean", "description": "停止中か"},
				"reason":         map[string]any{"type": "string", "description": "判定理由"},
			},
			"additionalProperties": true,
		}
	default:
		return map[string]any{
			"$schema":              jsonSchemaDialect,
			"type":                 "object",
			"description":          "ツールの REST 応答（JSON オブジェクト）",
			"additionalProperties": true,
		}
	}
}
