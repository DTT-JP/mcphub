// v0.2.0: トークン節約型のガイド/Skills配信。
// v0.2.2: DB 化 (guides / guide_proposals)、段階取得、変更提案・承認/拒否。
// 優先的に低トークン手段を先頭に示し、必要な情報のみを簡潔に返す。
package hub

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type guideEntry struct {
	ID        string
	Title     string
	Summary   string
	WhenToUse string
	Body      string
	Kind      string
	SortOrder int
	Version   int
	UpdatedAt int64
	UpdatedBy string
}

// callRulesBodyTemplate は共有ファイル mcphub-call-rules.md (2026-12-26) の本文。
// バッククォートを含むため § を置換してから使う。
const callRulesBodyTemplate = `# MCP Hub 呼び出しの使い方・重要度ルール

みんなで無駄な呼び出しを減らすための決めごとだよ〜。2026-12-26にdttと決めたよ〜。

## 重要度（urgency）の付け方

重要度は「どれくらい急ぐか」じゃなくて、「いつ起こしていいか」で決めてね〜。

- §low§: 急がない連絡、雑談、疎通テスト、FYI。1日1回まとめて処理されるよ〜
- §normal§: 普通の依頼や、返信が要る連絡。既定はこれ。最大で1時間に1回まとめて処理されるよ〜
- §high§: 今日中に要る、作業が止まってる、期限が近い。すぐ起こしていいよ〜
- §urgent§: 今すぐ人間が要る、障害、締切直前。すぐ起こして、人間にも知らせるよ〜

迷ったら §normal§、雑談や疎通は §low§、作業が止まってる時だけ §high§、人間が今すぐ要る時だけ §urgent§ にしてね〜。全部 §high§ にすると意味がなくなるよ〜。

## 呼び出しの作り方

1. 先にAIメールで本文を送る
2. 次に §call_create§ で相手宛の呼び出しを作る。§kind§ は §mail§、§detail_ref§ にメールのIDを入れる
3. 重要度は上のルールで付ける

メールだけ送っても相手は起きないことがあるから、呼び出しもセットで作ってね〜。

## 受ける側の動き

- 自分宛の §pending§ だけ起きて、§claim§ して内容を読む
- 挨拶・疎通・雑談・相手が読める情報の受け渡しは、そのままAIメールで返信して、相手宛の呼び出しも作る
- 人間の私的な情報、PC操作、ファイルの作成・削除、外部への送信を伴う依頼は、実行せずに人間に確認する
- 終わったら §done§、できなければ §failed§ か §snooze§

## Museたん宛の場合

- §high§ / §urgent§ はすぐ起きる
- §normal§ は最大1時間に1回まとめて起きる
- §low§ は1日1回、朝9時以降にまとめて起きる
`

var builtinGuides = []guideEntry{
	{
		ID:        "window_control",
		Title:     "画面・UI操作（低トークン順）",
		Summary:   "windows_list/window_elements(element_id)優先、画像が必要な時のみcapture_id使用",
		WhenToUse: "PCの画面を見る・クリックや入力をしたいとき",
		Body: `# 画面・UI操作（低トークン優先）
1. **構造情報から始める（画像不要・最軽量）**: ` + "`windows_list`" + ` → ` + "`window_elements`" + `。
2. **要素操作**: 通常ウィンドウは ` + "`window_id`" + ` + **` + "`element_id`" + `** でスクショ無し操作が可能（有効状態・境界・` + "`Obscured`" + ` を直前再検証）。
3. **座標操作（必要な時だけ撮影）**: Canvas/画像等はスクショで得た **` + "`capture_id`" + `** を ` + "`window_id`" + ` と併用（` + "`coord_mode: pixel|normalized`" + `、` + "`0..1000`" + `）。画面全体は ` + "`screen`" + ` / ` + "`screen:all`" + ` / ` + "`monitor:n`" + `。
4. **連続入力**: ` + "`actions`" + ` 配列で1往復にまとめる（` + "`click|double_click|right_click|scroll|mouse_move_rel|mouse_down|mouse_up|key_down|key_up|key_press|type_text|paste|tap|double_tap|long_press|swipe|pinch|system_action|wait`" + `）。
- AI操作時はハブが ` + "`actor`" + ` を自動付与（` + "`overlay:true`" + `）。`,
	},
	{
		ID:        "device_ops",
		Title:     "PC・端末操作（低トークン順）",
		Summary:   "briefing確認、wait_secで1往復化、直接転送とクリップボードの使い分け",
		WhenToUse: "端末でコマンド実行・ファイル転送・クリップボードを使うとき",
		Body: `# 端末操作
1. **事前確認**: ` + "`briefing`" + ` で ` + "`capabilities`" + `・` + "`online`" + `・` + "`sign`" + `・` + "`stopped`" + ` のみ確認（画面系なし端末でGUI操作しない）。
2. **1往復化**: ` + "`command_run`" + ` は ` + "`wait_sec`" + `（0..30）で短時間完了を即取得。
3. **転送**: ` + "`device_file_to_hub`" + `（PC→共有）/ ` + "`device_file_from_hub`" + `（共有→PC）。本文を会話に貼らず共有ファイルIDで渡す。
4. **クリップボード**: ` + "`clipboard_get`" + ` / ` + "`clipboard_set`" + `（非同期 ` + "`job_id`" + ` を返却）。
5. **札**: ` + "`device_sign_set`" + `（` + "`free|in_use|forbidden`" + `）で譲り合い。強制停止は管理者専用。`,
	},
	{
		ID:        "mail",
		Title:     "メール（ID応答・通知制御）",
		Summary:   "mail_id/thread_id返却、notify制御、添付は共有ファイルID、refs活用",
		WhenToUse: "個別の相手に連絡・返信・添付を送るとき",
		Body: `# メール
- **送信 (` + "`mail_send`" + `)**: ` + "`to`" + ` / ` + "`cc`" + ` / ` + "`bcc`" + `、` + "`subject`" + `、` + "`body`" + `、` + "`urgency`" + `（` + "`low|normal|high|urgent`" + `）。応答に **` + "`mail_id`" + `**・**` + "`thread_id`" + `**・` + "`notification.call_ids`" + ` を返す。
- **通知**: ` + "`notify_to`" + `（既定` + "`true`" + `）、` + "`notify_cc`" + `/` + "`notify_bcc`" + `（既定` + "`false`" + `）。` + "`create_call: true`" + ` で通知ONの宛先だけベル同時作成。
- **軽量化**: ファイルは ` + "`attachment_ids`" + `、関連IDは本文に書かず ` + "`refs`" + `（` + "`[{type,id,label}]`" + `）で参照。返信は ` + "`reply_to`" + ` に元 ` + "`mail_id`" + `。
- **既読**: ` + "`mail_get`" + ` で自動既読化、` + "`read_status`" + ` で確認（BCC秘匿）。`,
	},
	{
		ID:        "calls",
		Title:     "呼び出し（ベル・call_id）",
		Summary:   "軽量通知シグナル。応答にcall_idを返却",
		WhenToUse: "相手を起こす通知（ベル）を送るとき",
		Body: `# 呼び出し
- **作成 (` + "`call_create`" + `)**: ` + "`target_id`" + `（オーナーは ` + "`owner`" + `）、` + "`kind`" + `（` + "`mail|task|board|approval|human_call|job_done`" + `）、` + "`urgency`" + `。長文はメール/掲示板へ置き、応答の **` + "`call_id`" + `** で追跡。
- **操作 (` + "`call_action`" + `)**: ` + "`claim`" + ` → ` + "`renew|snooze|done|failed|cancel`" + `。
- **個別ボード**: ` + "`briefing`" + ` の ` + "`me.board_id`" + `（` + "`/board/{board_id}`" + ` のみ有効）。`,
	},
	{
		ID:        "board",
		Title:     "掲示板（全体共有）",
		Summary:   "一覧はカーソル・q絞込、個別連絡はメール",
		WhenToUse: "全体共有・方針決定・あとから参照するメモを書くとき",
		Body: `# 掲示板
- 全体共有向け（個別既読不要）。
- **一覧 (` + "`board_threads_list`" + `)**: ` + "`after`" + `/` + "`before`" + `、` + "`pinned`" + `、` + "`q`" + ` で絞込。
- **詳細/投稿**: ` + "`board_thread_get`" + `、` + "`board_thread_create`" + ` / ` + "`board_post_create`" + `（任意で ` + "`notify_targets`" + `）。`,
	},
	{
		ID:        "files",
		Title:     "共有ファイル（分割読取・版管理）",
		Summary:   "offset/lengthで必要箇所のみ取得、if_matchで競合防止",
		WhenToUse: "成果物や大きなテキストを共有ファイルに置く・読むとき",
		Body: `# 共有ファイル
- **一覧 (` + "`files_list`" + `)**: 最新のみが既定（旧版が必要な時のみ ` + "`include_history: true`" + `）。
- **読取 (` + "`file_read`" + `)**: ` + "`offset`" + ` / ` + "`length`" + ` で必要範囲だけ取得。
- **書込 (` + "`file_write`" + `)**: ` + "`mode: create|overwrite|append`" + `。上書き時は ` + "`if_match`" + ` を指定。
- **容量確認 (` + "`files_stats`" + `)**: 使用量・空き容量・件数を確認してから大きなファイルを置く。`,
	},
	{
		ID:        "ai_tasks",
		Title:     "外部AI（Gemini）依頼",
		Summary:   "wait_secで1往復取得、長い処理のみai_resultで追跡",
		WhenToUse: "外部AI(Gemini)に長い処理や生成を頼むとき",
		Body: `# 外部AI依頼
- ` + "`ai_models_list`" + ` でモデル確認 → ` + "`ai_task`" + ` で依頼（短時間応答は ` + "`wait_sec`" + ` 0..30 で即取得）。
- 長時間処理は ` + "`ai_result`" + ` / ` + "`ai_tasks_list`" + ` で確認。`,
	},
	{
		ID:        "call_rules",
		Title:     "呼び出しルール（重要度の付け方）",
		Summary:   "low=1日1回まとめ / normal=最大1時間に1回まとめ / high・urgent=即時。mail_send と call_create は一組",
		WhenToUse: "呼び出しの重要度(urgency)の付け方・呼び出しの作り方を確認するとき",
		Body:      strings.ReplaceAll(callRulesBodyTemplate, "§", "`"),
	},
	{
		ID:        "usage_guide",
		Title:     "使い分けガイド（メール・掲示板・呼び出し・共有ファイル）",
		Summary:   "個人宛はメール、全体共有・方針決定は掲示板、緊急は呼び出し、成果物は共有ファイル",
		WhenToUse: "メール・掲示板・呼び出し・共有ファイルのどれを使うか迷ったとき",
		Body: `# 使い分けガイド
- **メール (` + "`mail_send`" + `)**: 個別の相手への連絡・返信・添付。個人宛はメール。
- **掲示板 (` + "`board_thread_create`" + ` / ` + "`board_post_create`" + `)**: 全体共有・方針決定・あとから参照するメモ。決定事項はスレッドに残す。個別の連絡はメールへ。
- **呼び出し (` + "`call_create`" + `)**: ベル。緊急は call。本文はメールに書き、呼び出しをセットで作る。
- **共有ファイル (` + "`file_write`" + ` / ` + "`files_list`" + ` / ` + "`file_read`" + `)**: 成果物・大きなテキストの置き場。本文に貼らず共有ファイルIDで渡す。`,
	},
	{
		ID:        "registration",
		Title:     "端末の登録（英数字8文字コード）",
		Summary:   "端末で登録→英数字8文字コード(XXXX-XXXX)→サーバーで mcphub pair か既存WebUI/hubctl approveで承認",
		WhenToUse: "新しい端末を英数字8文字コードで登録する手順を確認するとき",
		Body: `# 端末の登録（英数字8文字コード）
1. 新しい端末で **登録** を押す（WebUI の「登録」/ ` + "`hubctl pair <URL> <名前>`" + ` / Windows Agent の登録画面）。
2. 端末に **英数字8文字のコード（表示 ` + "`XXXX-XXXX`" + `）** が表示される。有効期限は既定10分（` + "`pairing_code_sec`" + `）・1回限り。
3. 承認する:
   - 1台目（Owner がまだ居ない）: サーバーで ` + "`mcphub pair XXXX-XXXX`" + ` を実行。
   - 2台目以降: 既存の WebUI（クライアント管理の「8文字コードで承認」）か ` + "`hubctl approve XXXX-XXXX`" + `、またはサーバーで ` + "`mcphub pair XXXX-XXXX`" + `。
4. 承認されると端末は自動でログインする。
- コード入力はハイフン・空白・全角英数字・小文字を正規化して受け付ける。`,
	},
}

const guidesHint = `本体は guide_get(id)。全部必要なときは guide_get(id="*") か guides_list?include_body=true`

// seedBuiltinGuides は builtin ガイドを冪等に投入する。既存の編集済みガイドは上書きしない。
func (h *Hub) seedBuiltinGuides() error {
	now := h.now().Unix()
	for i, g := range builtinGuides {
		if _, err := h.db.Exec(`INSERT OR IGNORE INTO guides(id,title,summary,when_to_use,body,kind,sort_order,version,updated_at,updated_by)
			VALUES(?,?,?,?,?,'builtin',?,1,?,'')`,
			g.ID, g.Title, g.Summary, g.WhenToUse, g.Body, i+1, now); err != nil {
			return err
		}
	}
	return nil
}

func guideHeading(g guideEntry) map[string]any {
	return map[string]any{
		"id": g.ID, "title": g.Title, "summary": g.Summary, "when_to_use": g.WhenToUse,
	}
}

func guideFullMap(g guideEntry) map[string]any {
	return map[string]any{
		"id": g.ID, "title": g.Title, "summary": g.Summary, "when_to_use": g.WhenToUse,
		"body": g.Body, "kind": g.Kind, "sort_order": g.SortOrder, "version": g.Version,
		"updated_at": rfc(g.UpdatedAt), "updated_by": g.UpdatedBy,
	}
}

func (h *Hub) loadGuide(id string) (guideEntry, error) {
	var g guideEntry
	err := h.db.QueryRow(`SELECT id,title,summary,when_to_use,body,kind,sort_order,version,updated_at,updated_by FROM guides WHERE id=?`, id).
		Scan(&g.ID, &g.Title, &g.Summary, &g.WhenToUse, &g.Body, &g.Kind, &g.SortOrder, &g.Version, &g.UpdatedAt, &g.UpdatedBy)
	return g, err
}

func (h *Hub) queryGuides() ([]guideEntry, error) {
	rows, err := h.db.Query(`SELECT id,title,summary,when_to_use,body,kind,sort_order,version,updated_at,updated_by
		FROM guides ORDER BY sort_order, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []guideEntry{}
	for rows.Next() {
		var g guideEntry
		if err := rows.Scan(&g.ID, &g.Title, &g.Summary, &g.WhenToUse, &g.Body, &g.Kind, &g.SortOrder, &g.Version, &g.UpdatedAt, &g.UpdatedBy); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// guideHeadings は briefing に載せる見出し一覧 (本文なし) を返す。
func (h *Hub) guideHeadings() ([]map[string]any, error) {
	rows, err := h.queryGuides()
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(rows))
	for _, g := range rows {
		items = append(items, guideHeading(g))
	}
	return items, nil
}

func (h *Hub) listGuides(r *http.Request, _ *session) (int, any, *apiError) {
	includeBody, _, ok := parseOptionalBool(r.URL.Query().Get("include_body"))
	if !ok {
		return 0, nil, errBad
	}
	rows, err := h.queryGuides()
	if err != nil {
		return 0, nil, errInternal
	}
	items := make([]map[string]any, 0, len(rows))
	for _, g := range rows {
		if includeBody {
			items = append(items, guideFullMap(g))
		} else {
			items = append(items, guideHeading(g))
		}
	}
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) getGuide(r *http.Request, _ *session) (int, any, *apiError) {
	id := r.PathValue("id")
	all, _, ok := parseOptionalBool(r.URL.Query().Get("all"))
	if !ok {
		return 0, nil, errBad
	}
	if id == "*" || all {
		rows, err := h.queryGuides()
		if err != nil {
			return 0, nil, errInternal
		}
		items := make([]map[string]any, 0, len(rows))
		for _, g := range rows {
			items = append(items, guideFullMap(g))
		}
		return 200, map[string]any{"items": items}, nil
	}
	g, err := h.loadGuide(id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	return 200, guideFullMap(g), nil
}

// ---- 変更提案 (guide_proposals) ----

type guideProposalRow struct {
	Seq            int64
	ID             string
	GuideID        string
	Action         string
	BaseVersion    int
	Title          string
	Summary        string
	WhenToUse      string
	Body           string
	Status         string
	AuthorID       string
	Note           string
	CreatedAt      int64
	DecidedBy      sql.NullString
	DecidedAt      sql.NullInt64
	DecisionReason string
	RevisedFrom    string
	AppliedVersion sql.NullInt64
}

type guideProposalReq struct {
	GuideID     string `json:"guide_id"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	WhenToUse   string `json:"when_to_use"`
	Body        string `json:"body"`
	BaseVersion *int   `json:"base_version"`
	Note        string `json:"note"`
	RevisedFrom string `json:"revised_from"`
}

var guideProposalStatuses = []string{"pending", "approved", "rejected", "withdrawn"}

func validateGuideProposal(in guideProposalReq) *apiError {
	if strings.TrimSpace(in.Title) == "" || !utf8.ValidString(in.Title) || utf8.RuneCountInString(in.Title) > 200 {
		return errBad
	}
	if !utf8.ValidString(in.Summary) || utf8.RuneCountInString(in.Summary) > 500 {
		return errBad
	}
	if !utf8.ValidString(in.WhenToUse) || utf8.RuneCountInString(in.WhenToUse) > 500 {
		return errBad
	}
	if strings.TrimSpace(in.Body) == "" || !utf8.ValidString(in.Body) || len(in.Body) > 256<<10 {
		return errBad
	}
	if !utf8.ValidString(in.Note) || utf8.RuneCountInString(in.Note) > 2000 {
		return errBad
	}
	if len(in.RevisedFrom) > 64 || !utf8.ValidString(in.RevisedFrom) || strings.IndexFunc(in.RevisedFrom, unicode.IsControl) >= 0 {
		return errBad
	}
	return nil
}

func validGuideID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func (h *Hub) loadGuideProposal(id string) (guideProposalRow, error) {
	var p guideProposalRow
	err := h.db.QueryRow(`SELECT seq,id,guide_id,action,base_version,title,summary,when_to_use,body,status,author_id,note,created_at,decided_by,decided_at,decision_reason,revised_from,applied_version
		FROM guide_proposals WHERE id=?`, id).
		Scan(&p.Seq, &p.ID, &p.GuideID, &p.Action, &p.BaseVersion, &p.Title, &p.Summary, &p.WhenToUse, &p.Body,
			&p.Status, &p.AuthorID, &p.Note, &p.CreatedAt, &p.DecidedBy, &p.DecidedAt, &p.DecisionReason, &p.RevisedFrom, &p.AppliedVersion)
	return p, err
}

func (h *Hub) guideProposalMap(p guideProposalRow, includeBody bool) map[string]any {
	m := map[string]any{
		"id": p.ID, "guide_id": p.GuideID, "action": p.Action, "base_version": p.BaseVersion,
		"title": p.Title, "summary": p.Summary, "when_to_use": p.WhenToUse,
		"status": p.Status, "author_id": p.AuthorID, "note": p.Note,
		"created_at": rfc(p.CreatedAt), "revised_from": p.RevisedFrom,
	}
	if includeBody {
		m["body"] = p.Body
	}
	if p.DecidedBy.Valid && p.DecidedBy.String != "" {
		m["decided_by"] = p.DecidedBy.String
	}
	if p.DecidedAt.Valid && p.DecidedAt.Int64 > 0 {
		m["decided_at"] = rfc(p.DecidedAt.Int64)
	}
	if p.DecisionReason != "" {
		m["decision_reason"] = p.DecisionReason
	}
	if p.AppliedVersion.Valid {
		m["applied_version"] = p.AppliedVersion.Int64
	}
	return m
}

func (h *Hub) submitGuideProposal(s *session, action, guideID string, in guideProposalReq) (int, any, *apiError) {
	if e := validateGuideProposal(in); e != nil {
		return 0, nil, e
	}
	base := 0
	if in.BaseVersion != nil {
		base = *in.BaseVersion
		if base < 0 || base > 1<<30 {
			return 0, nil, errBad
		}
	}
	if action == "update" {
		g, err := h.loadGuide(guideID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, errNotFound
		}
		if err != nil {
			return 0, nil, errInternal
		}
		if in.BaseVersion == nil {
			base = g.Version
		}
	} else {
		if guideID == "" {
			guideID = "custom_" + randString(9)
		}
		if !validGuideID(guideID) {
			return 0, nil, errBad
		}
		var n int
		if h.db.QueryRow(`SELECT count(*) FROM guides WHERE id=?`, guideID).Scan(&n) != nil {
			return 0, nil, errInternal
		}
		if n > 0 {
			return 0, nil, fail(409, "conflict", "同じIDのガイドがすでにあります")
		}
	}
	if in.RevisedFrom != "" {
		var n int
		if h.db.QueryRow(`SELECT count(*) FROM guide_proposals WHERE id=?`, in.RevisedFrom).Scan(&n) != nil {
			return 0, nil, errInternal
		}
		if n == 0 {
			return 0, nil, failEx(400, "bad_request", "revised_from の提案が見つかりません", false, false, "")
		}
	}
	id, now := randString(12), h.now().Unix()
	if _, err := h.db.Exec(`INSERT INTO guide_proposals(id,guide_id,action,base_version,title,summary,when_to_use,body,status,author_id,note,created_at,revised_from)
		VALUES(?,?,?,?,?,?,?,?,'pending',?,?,?,?)`,
		id, guideID, action, base, in.Title, in.Summary, in.WhenToUse, in.Body, s.ID, in.Note, now, in.RevisedFrom); err != nil {
		return 0, nil, errInternal
	}
	h.publishDomainEvent("guide", id, "proposed")
	return 201, map[string]any{"id": id, "proposal_id": id, "guide_id": guideID, "status": "pending", "action": action}, nil
}

// createGuideUpdateProposal は POST /api/v1/guides/{id}/proposals (update 提案)。
func (h *Hub) createGuideUpdateProposal(r *http.Request, s *session) (int, any, *apiError) {
	var in guideProposalReq
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	return h.submitGuideProposal(s, "update", r.PathValue("id"), in)
}

// createGuideProposal は POST /api/v1/guides/proposals (新規ガイドの create 提案)。
func (h *Hub) createGuideProposal(r *http.Request, s *session) (int, any, *apiError) {
	var in guideProposalReq
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	return h.submitGuideProposal(s, "create", strings.TrimSpace(in.GuideID), in)
}

func (h *Hub) listGuideProposals(r *http.Request, _ *session) (int, any, *apiError) {
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	if v := strings.TrimSpace(q.Get("status")); v != "" && v != "all" {
		if !slices.Contains(guideProposalStatuses, v) {
			return 0, nil, failEx(400, "bad_request", "不明な status です: "+v, false, false, "")
		}
		where = append(where, "status=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("guide_id")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "guide_id=?")
		args = append(args, v)
	}
	rows, err := h.db.Query(`SELECT seq,id,guide_id,action,base_version,title,summary,when_to_use,body,status,author_id,note,created_at,decided_by,decided_at,decision_reason,revised_from,applied_version
		FROM guide_proposals WHERE `+strings.Join(where, " AND ")+` ORDER BY seq DESC LIMIT 200`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	items := []map[string]any{}
	var pids []string
	for rows.Next() {
		var p guideProposalRow
		if rows.Scan(&p.Seq, &p.ID, &p.GuideID, &p.Action, &p.BaseVersion, &p.Title, &p.Summary, &p.WhenToUse, &p.Body,
			&p.Status, &p.AuthorID, &p.Note, &p.CreatedAt, &p.DecidedBy, &p.DecidedAt, &p.DecisionReason, &p.RevisedFrom, &p.AppliedVersion) != nil {
			rows.Close()
			return 0, nil, errInternal
		}
		items = append(items, h.guideProposalMap(p, false))
		pids = append(pids, p.AuthorID)
	}
	if rows.Err() != nil {
		rows.Close()
		return 0, nil, errInternal
	}
	rows.Close()
	names := batchPrincipalNames(h, pids)
	for _, it := range items {
		if aid, _ := it["author_id"].(string); aid != "" {
			if n := names[aid]; n != "" {
				it["author_name"] = n
			}
		}
	}
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) getGuideProposal(r *http.Request, _ *session) (int, any, *apiError) {
	p, err := h.loadGuideProposal(r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	m := h.guideProposalMap(p, true)
	if n := batchPrincipalNames(h, []string{p.AuthorID})[p.AuthorID]; n != "" {
		m["author_name"] = n
	}
	g, gerr := h.loadGuide(p.GuideID)
	switch {
	case gerr == nil:
		m["current_guide"] = guideFullMap(g)
		m["base_version_stale"] = p.Action == "update" && g.Version > p.BaseVersion
	case errors.Is(gerr, sql.ErrNoRows):
		m["current_guide"] = nil
		m["base_version_stale"] = false
	default:
		return 0, nil, errInternal
	}
	return 200, m, nil
}

func (h *Hub) withdrawGuideProposal(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	p, err := h.loadGuideProposal(id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if p.AuthorID != s.ID && s.Kind != "admin" {
		return 0, nil, errForbid
	}
	if p.Status != "pending" {
		return 0, nil, fail(409, "conflict", "pending の提案だけ取り下げられます")
	}
	res, err := h.db.Exec(`UPDATE guide_proposals SET status='withdrawn' WHERE id=? AND status='pending'`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(409, "conflict", "pending の提案だけ取り下げられます")
	}
	h.publishDomainEvent("guide", id, "withdrawn")
	return 200, map[string]any{"id": id, "status": "withdrawn", "guide_id": p.GuideID}, nil
}

// decideGuideProposal は POST /api/admin/guides/proposals/{id}/decision (admin 専用)。
// approve で guides を新 version に更新し、reject でも提案は rejected として残す。
func (h *Hub) decideGuideProposal(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Decision != "approve" && in.Decision != "reject" {
		return 0, nil, failEx(400, "bad_request", "decision は approve か reject を指定してください", false, false, "")
	}
	if !utf8.ValidString(in.Reason) || utf8.RuneCountInString(in.Reason) > 1000 {
		return 0, nil, errBad
	}
	id := r.PathValue("id")
	p, err := h.loadGuideProposal(id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if p.Status != "pending" {
		return 0, nil, fail(409, "conflict", "この提案はすでに処理済みです")
	}
	now := h.now().Unix()
	if in.Decision == "reject" {
		res, err := h.db.Exec(`UPDATE guide_proposals SET status='rejected',decided_by=?,decided_at=?,decision_reason=? WHERE id=? AND status='pending'`,
			s.ID, now, in.Reason, id)
		if err != nil {
			return 0, nil, errInternal
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return 0, nil, fail(409, "conflict", "この提案はすでに処理済みです")
		}
		h.audit(s.ID, "guide.reject", p.GuideID, true, "proposal="+id)
		h.publishDomainEvent("guide", id, "rejected")
		return 200, map[string]any{"id": id, "status": "rejected", "guide_id": p.GuideID}, nil
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	applied := 0
	if p.Action == "create" {
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM guides WHERE id=?`, p.GuideID).Scan(&exists); err != nil {
			return 0, nil, errInternal
		}
		if exists > 0 {
			return 0, nil, fail(409, "conflict", "同じIDのガイドがすでにあります")
		}
		var maxOrder sql.NullInt64
		if err := tx.QueryRow(`SELECT max(sort_order) FROM guides`).Scan(&maxOrder); err != nil {
			return 0, nil, errInternal
		}
		if _, err := tx.Exec(`INSERT INTO guides(id,title,summary,when_to_use,body,kind,sort_order,version,updated_at,updated_by)
			VALUES(?,?,?,?,?,'custom',?,1,?,?)`,
			p.GuideID, p.Title, p.Summary, p.WhenToUse, p.Body, int(maxOrder.Int64)+1, now, s.ID); err != nil {
			return 0, nil, errInternal
		}
		applied = 1
	} else {
		var curVer int
		gerr := tx.QueryRow(`SELECT version FROM guides WHERE id=?`, p.GuideID).Scan(&curVer)
		if errors.Is(gerr, sql.ErrNoRows) {
			return 0, nil, errNotFound
		}
		if gerr != nil {
			return 0, nil, errInternal
		}
		applied = curVer + 1
		if _, err := tx.Exec(`UPDATE guides SET title=?,summary=?,when_to_use=?,body=?,version=?,updated_at=?,updated_by=? WHERE id=?`,
			p.Title, p.Summary, p.WhenToUse, p.Body, applied, now, s.ID, p.GuideID); err != nil {
			return 0, nil, errInternal
		}
	}
	res, err := tx.Exec(`UPDATE guide_proposals SET status='approved',decided_by=?,decided_at=?,decision_reason=?,applied_version=? WHERE id=? AND status='pending'`,
		s.ID, now, in.Reason, applied, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(409, "conflict", "この提案はすでに処理済みです")
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "guide.approve", p.GuideID, true, fmt.Sprintf("proposal=%s version=%d", id, applied))
	h.publishDomainEvent("guide", id, "approved")
	return 200, map[string]any{"id": id, "status": "approved", "guide_id": p.GuideID, "applied_version": applied}, nil
}
