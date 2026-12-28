// v0.2.0: トークン節約型のガイド/Skills配信。
// 優先的に低トークン手段を先頭に示し、必要な情報のみを簡潔に返す。
package hub

import (
	"net/http"
)

type guideEntry struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Body    string `json:"body"`
}

var builtinGuides = []guideEntry{
	{
		ID:      "window_control",
		Title:   "画面・UI操作（低トークン順）",
		Summary: "windows_list/window_elements(element_id)優先、画像が必要な時のみcapture_id使用",
		Body: `# 画面・UI操作（低トークン優先）
1. **構造情報から始める（画像不要・最軽量）**: ` + "`windows_list`" + ` → ` + "`window_elements`" + `。
2. **要素操作**: 通常ウィンドウは ` + "`window_id`" + ` + **` + "`element_id`" + `** でスクショ無し操作が可能（有効状態・境界・` + "`Obscured`" + ` を直前再検証）。
3. **座標操作（必要な時だけ撮影）**: Canvas/画像等はスクショで得た **` + "`capture_id`" + `** を ` + "`window_id`" + ` と併用（` + "`coord_mode: pixel|normalized`" + `、` + "`0..1000`" + `）。画面全体は ` + "`screen`" + ` / ` + "`screen:all`" + ` / ` + "`monitor:n`" + `。
4. **連続入力**: ` + "`actions`" + ` 配列で1往復にまとめる（` + "`click|double_click|right_click|scroll|mouse_move_rel|mouse_down|mouse_up|key_down|key_up|key_press|type_text|paste|tap|double_tap|long_press|swipe|pinch|system_action|wait`" + `）。
- AI操作時はハブが ` + "`actor`" + ` を自動付与（` + "`overlay:true`" + `）。`,
	},
	{
		ID:      "device_ops",
		Title:   "PC・端末操作（低トークン順）",
		Summary: "briefing確認、wait_secで1往復化、直接転送とクリップボードの使い分け",
		Body: `# 端末操作
1. **事前確認**: ` + "`briefing`" + ` で ` + "`capabilities`" + `・` + "`online`" + `・` + "`sign`" + `・` + "`stopped`" + ` のみ確認（画面系なし端末でGUI操作しない）。
2. **1往復化**: ` + "`command_run`" + ` は ` + "`wait_sec`" + `（0..30）で短時間完了を即取得。
3. **転送**: ` + "`device_file_to_hub`" + `（PC→共有）/ ` + "`device_file_from_hub`" + `（共有→PC）。本文を会話に貼らず共有ファイルIDで渡す。
4. **クリップボード**: ` + "`clipboard_get`" + ` / ` + "`clipboard_set`" + `（非同期 ` + "`job_id`" + ` を返却）。
5. **札**: ` + "`device_sign_set`" + `（` + "`free|in_use|forbidden`" + `）で譲り合い。強制停止は管理者専用。`,
	},
	{
		ID:      "mail",
		Title:   "メール（ID応答・通知制御）",
		Summary: "mail_id/thread_id返却、notify制御、添付は共有ファイルID、refs活用",
		Body: `# メール
- **送信 (` + "`mail_send`" + `)**: ` + "`to`" + ` / ` + "`cc`" + ` / ` + "`bcc`" + `、` + "`subject`" + `、` + "`body`" + `、` + "`urgency`" + `（` + "`low|normal|high|urgent`" + `）。応答に **` + "`mail_id`" + `**・**` + "`thread_id`" + `**・` + "`notification.call_ids`" + ` を返す。
- **通知**: ` + "`notify_to`" + `（既定` + "`true`" + `）、` + "`notify_cc`" + `/` + "`notify_bcc`" + `（既定` + "`false`" + `）。` + "`create_call: true`" + ` で通知ONの宛先だけベル同時作成。
- **軽量化**: ファイルは ` + "`attachment_ids`" + `、関連IDは本文に書かず ` + "`refs`" + `（` + "`[{type,id,label}]`" + `）で参照。返信は ` + "`reply_to`" + ` に元 ` + "`mail_id`" + `。
- **既読**: ` + "`mail_get`" + ` で自動既読化、` + "`read_status`" + ` で確認（BCC秘匿）。`,
	},
	{
		ID:      "calls",
		Title:   "呼び出し（ベル・call_id）",
		Summary: "軽量通知シグナル。応答にcall_idを返却",
		Body: `# 呼び出し
- **作成 (` + "`call_create`" + `)**: ` + "`target_id`" + `（オーナーは ` + "`owner`" + `）、` + "`kind`" + `（` + "`mail|task|board|approval|human_call|job_done`" + `）、` + "`urgency`" + `。長文はメール/掲示板へ置き、応答の **` + "`call_id`" + `** で追跡。
- **操作 (` + "`call_action`" + `)**: ` + "`claim`" + ` → ` + "`renew|snooze|done|failed|cancel`" + `。
- **個別ボード**: ` + "`briefing`" + ` の ` + "`me.board_id`" + `（` + "`/board/{board_id}`" + ` のみ有効）。`,
	},
	{
		ID:      "board",
		Title:   "掲示板（全体共有）",
		Summary: "一覧はカーソル・q絞込、個別連絡はメール",
		Body: `# 掲示板
- 全体共有向け（個別既読不要）。
- **一覧 (` + "`board_threads_list`" + `)**: ` + "`after`" + `/` + "`before`" + `、` + "`pinned`" + `、` + "`q`" + ` で絞込。
- **詳細/投稿**: ` + "`board_thread_get`" + `、` + "`board_thread_create`" + ` / ` + "`board_post_create`" + `（任意で ` + "`notify_targets`" + `）。`,
	},
	{
		ID:      "files",
		Title:   "共有ファイル（分割読取・版管理）",
		Summary: "offset/lengthで必要箇所のみ取得、if_matchで競合防止",
		Body: `# 共有ファイル
- **一覧 (` + "`files_list`" + `)**: 最新のみが既定（旧版が必要な時のみ ` + "`include_history: true`" + `）。
- **読取 (` + "`file_read`" + `)**: ` + "`offset`" + ` / ` + "`length`" + ` で必要範囲だけ取得。
- **書込 (` + "`file_write`" + `)**: ` + "`mode: create|overwrite|append`" + `。上書き時は ` + "`if_match`" + ` を指定。
- **容量確認 (` + "`files_stats`" + `)**: 使用量・空き容量・件数を確認してから大きなファイルを置く。`,
	},
	{
		ID:      "ai_tasks",
		Title:   "外部AI（Gemini）依頼",
		Summary: "wait_secで1往復取得、長い処理のみai_resultで追跡",
		Body: `# 外部AI依頼
- ` + "`ai_models_list`" + ` でモデル確認 → ` + "`ai_task`" + ` で依頼（短時間応答は ` + "`wait_sec`" + ` 0..30 で即取得）。
- 長時間処理は ` + "`ai_result`" + ` / ` + "`ai_tasks_list`" + ` で確認。`,
	},
}

func (h *Hub) listGuides(_ *http.Request, _ *session) (int, any, *apiError) {
	items := make([]map[string]any, 0, len(builtinGuides))
	for _, g := range builtinGuides {
		items = append(items, map[string]any{
			"id":      g.ID,
			"title":   g.Title,
			"summary": g.Summary,
		})
	}
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) getGuide(r *http.Request, _ *session) (int, any, *apiError) {
	id := r.PathValue("id")
	for _, g := range builtinGuides {
		if g.ID == id {
			return 200, g, nil
		}
	}
	return 0, nil, errNotFound
}
