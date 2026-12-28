// v0.2.2 #40: hubctl TUI の 14 タブ化で追加した画面 (操作 / メール / 呼び出し / 掲示板 /
// 共有ファイル / ブリーフィング・ガイド / 設定・端末・セッション) の読み込み・キー操作・表示。
package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// tuiRefreshInterval は自動更新 (短周期) の間隔。
var tuiRefreshInterval = 10 * time.Second

type tickMsg time.Time

func tickCmd() tea.Cmd {
	return tea.Tick(tuiRefreshInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

type detailMsg struct {
	title string
	lines []string
	err   error
}

type detailState struct {
	title  string
	lines  []string
	scroll int
}

type mailRow struct {
	ID             string `json:"id"`
	CreatedAt      string `json:"created_at"`
	FromID         string `json:"from_id"`
	FromName       string `json:"from_name"`
	Subject        string `json:"subject"`
	Excerpt        string `json:"excerpt"`
	ReadByOwner    bool   `json:"read_by_owner"`
	ThreadCount    int    `json:"thread_count"`
	HasAttachments bool   `json:"has_attachments"`
}

type opsData struct{ rows []logRow }
type mailData struct {
	box  string
	rows []mailRow
}
type callsData struct{ rows []map[string]any }
type boardData struct{ rows []map[string]any }
type filesData struct {
	rows  []map[string]any
	stats map[string]any
}
type guidesData struct {
	briefing map[string]any
	guides   []map[string]any
	pending  int
}
type settingsData struct {
	metas    map[string]settingMeta
	keys     []string
	sessions []map[string]any
	clients  []ClientInfo
}

// ---- 読み込み ----

func loadOpsRows(st *state) ([]logRow, error) {
	var all []logRow
	for _, kind := range []string{"op", "command"} {
		b, _, err := st.api("GET", "/api/admin/logs?kind="+kind+"&limit=100", nil)
		if err != nil {
			return nil, err
		}
		var page logPage
		if json.Unmarshal(b, &page) != nil {
			return nil, fmt.Errorf("統合ログの応答を読めません")
		}
		all = append(all, page.Items...)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].At != all[j].At {
			return all[i].At > all[j].At
		}
		return all[i].Seq > all[j].Seq
	})
	return all, nil
}

var mailBoxes = []string{"inbox", "sent", "others", "all", "unread"}

func mailBoxLabel(box string) string {
	switch box {
	case "inbox":
		return "受信箱"
	case "sent":
		return "送信済み"
	case "others":
		return "その他"
	case "all":
		return "すべて"
	case "unread":
		return "未読"
	}
	return box
}

func nextMailBox(cur string) string {
	for i, b := range mailBoxes {
		if b == cur {
			return mailBoxes[(i+1)%len(mailBoxes)]
		}
	}
	return "inbox"
}

func loadMailRows(st *state, box string) ([]mailRow, error) {
	if box == "" {
		box = "inbox"
	}
	b, _, err := st.api("GET", "/api/admin/mail?box="+url.QueryEscape(box)+"&limit=100", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Items []mailRow `json:"items"`
	}
	if json.Unmarshal(b, &out) != nil {
		return nil, fmt.Errorf("メール一覧の応答を読めません")
	}
	return out.Items, nil
}

func loadTabData(st *state, scr screenID, mailBox string, settingsView int) (any, error) {
	switch scr {
	case scrOps:
		rows, err := loadOpsRows(st)
		if err != nil {
			return nil, err
		}
		return opsData{rows: rows}, nil
	case scrMail:
		rows, err := loadMailRows(st, mailBox)
		if err != nil {
			return nil, err
		}
		if mailBox == "" {
			mailBox = "inbox"
		}
		return mailData{box: mailBox, rows: rows}, nil
	case scrCalls:
		items, _, err := st.adminCalls("?limit=100")
		if err != nil {
			return nil, err
		}
		return callsData{rows: items}, nil
	case scrBoard:
		b, _, err := st.api("GET", "/api/v1/board/threads?limit=100", nil)
		if err != nil {
			return nil, err
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return nil, fmt.Errorf("掲示板の応答を読めません")
		}
		return boardData{rows: out.Items}, nil
	case scrFiles:
		b, _, err := st.api("GET", "/api/admin/files", nil)
		if err != nil {
			return nil, err
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return nil, fmt.Errorf("共有ファイルの応答を読めません")
		}
		stats := map[string]any{}
		if sb, _, serr := st.api("GET", "/api/admin/files/stats", nil); serr == nil {
			_ = json.Unmarshal(sb, &stats)
		}
		return filesData{rows: out.Items, stats: stats}, nil
	case scrGuides:
		d := guidesData{}
		if bb, _, err := st.api("GET", "/api/v1/briefing", nil); err == nil {
			_ = json.Unmarshal(bb, &d.briefing)
		}
		b, _, err := st.api("GET", "/api/v1/guides", nil)
		if err != nil {
			return nil, err
		}
		var out struct {
			Items []map[string]any `json:"items"`
		}
		if json.Unmarshal(b, &out) != nil {
			return nil, fmt.Errorf("ガイドの応答を読めません")
		}
		d.guides = out.Items
		if pb, _, err := st.api("GET", "/api/v1/guides/proposals?status=pending", nil); err == nil {
			var po struct {
				Items []map[string]any `json:"items"`
			}
			if json.Unmarshal(pb, &po) == nil {
				d.pending = len(po.Items)
			}
		}
		return d, nil
	case scrSettings:
		metas, _, err := st.getSettingsMap()
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(metas))
		for k := range metas {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		d := settingsData{metas: metas, keys: keys}
		if sb, _, err := st.api("GET", "/api/admin/sessions", nil); err == nil {
			var so struct {
				Items []map[string]any `json:"items"`
			}
			if json.Unmarshal(sb, &so) == nil {
				d.sessions = so.Items
			}
		}
		if cs, err := st.listClients(); err == nil {
			d.clients = cs
		}
		return d, nil
	}
	return nil, nil
}

func (m *tuiModel) applyTabData(data any) {
	switch d := data.(type) {
	case opsData:
		m.ops = d.rows
	case mailData:
		m.mails = d.rows
		m.mailBox = d.box
	case callsData:
		m.calls = d.rows
	case boardData:
		m.threads = d.rows
	case filesData:
		m.files = d.rows
		m.fileStats = d.stats
	case guidesData:
		m.briefing = d.briefing
		m.guides = d.guides
		m.pendingProposals = d.pending
	case settingsData:
		m.settings = d.metas
		m.settingKeys = d.keys
		m.sessions = d.sessions
		if d.clients != nil {
			m.clients = d.clients
		}
	}
}

// ---- 詳細オーバーレイ ----

func (m *tuiModel) keyDetail(_ tea.KeyMsg, k string) (tea.Model, tea.Cmd) {
	return detailKeyHandler(m, k)
}

func (m *tuiModel) detailLines(w, avail int) []string {
	d := m.detail
	viewH := avail - 2
	if viewH < 1 {
		viewH = 1
	}
	maxScroll := len(d.lines) - viewH
	if maxScroll < 0 {
		maxScroll = 0
	}
	if d.scroll > maxScroll {
		d.scroll = maxScroll
	}
	if d.scroll < 0 {
		d.scroll = 0
	}
	end := d.scroll + viewH
	if end > len(d.lines) {
		end = len(d.lines)
	}
	lines := []string{styleTitle.Render(truncateWidth(" 詳細: "+d.title, w))}
	for i := d.scroll; i < end; i++ {
		lines = append(lines, truncateWidth(d.lines[i], w))
	}
	hint := " Esc/Enter 閉じる  ↑↓ スクロール"
	if len(d.lines) > viewH {
		hint += fmt.Sprintf("  (%d-%d / %d行)", d.scroll+1, end, len(d.lines))
	}
	lines = append(lines, styleDim.Render(truncateWidth(hint, w)))
	return lines
}

func detailKeyHandler(m *tuiModel, k string) (tea.Model, tea.Cmd) {
	d := m.detail
	switch k {
	case "esc", "enter", "q":
		m.detail = nil
	case "up", "k":
		d.scroll--
	case "down", "j":
		d.scroll++
	case "pgdown", " ":
		d.scroll += pageLen(m.height)
	case "pgup":
		d.scroll -= pageLen(m.height)
	}
	if d.scroll < 0 {
		d.scroll = 0
	}
	return m, nil
}

// ---- キー操作 (追加タブ) ----

func (m *tuiModel) keyOps(k string) (tea.Model, tea.Cmd) {
	if k != "enter" {
		return m, nil
	}
	if len(m.ops) == 0 {
		return m, nil
	}
	it := m.ops[m.cursor[scrOps]]
	m.detail = &detailState{title: "PC 操作 " + it.ID, lines: logRowDetailLines(it)}
	return m, nil
}

func (m *tuiModel) keyMail(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "b", "B":
		m.mailBox = nextMailBox(m.mailBox)
		m.loading = true
		m.status = "読み込み中..."
		m.statusErr = false
		return m, loadCmd(m.st, scrMail, m.grantTargetID, m.mailBox, m.settingsView)
	case "u":
		m.mailBox = "unread"
		m.loading = true
		return m, loadCmd(m.st, scrMail, m.grantTargetID, m.mailBox, m.settingsView)
	case "enter":
		if len(m.mails) == 0 {
			return m, nil
		}
		row := m.mails[m.cursor[scrMail]]
		id := row.ID
		st := m.st
		m.loading = true
		return m, func() tea.Msg {
			b, _, err := st.api("GET", "/api/admin/mail/"+url.PathEscape(id), nil)
			if err != nil {
				return detailMsg{err: err}
			}
			var v map[string]any
			if json.Unmarshal(b, &v) != nil {
				return detailMsg{title: "メール " + id, lines: []string{string(b)}}
			}
			return detailMsg{title: "メール " + id, lines: mailDetailLines(v)}
		}
	}
	return m, nil
}

func mailDetailLines(v map[string]any) []string {
	lines := []string{
		"件名: " + orDash(strField(v, "subject")),
		"差出人: " + orDash(firstNonEmpty(strField(v, "from_name"), strField(v, "from_id"))),
		"日時: " + fmtTime(strField(v, "created_at")) + "   緊急度: " + orDash(strField(v, "urgency")),
		"スレッド: " + orDash(strField(v, "thread_id")),
	}
	for _, key := range []string{"to_names", "cc_names", "bcc_names"} {
		if arr, ok := v[key].([]any); ok && len(arr) > 0 {
			parts := make([]string, 0, len(arr))
			for _, x := range arr {
				parts = append(parts, fmt.Sprint(x))
			}
			lines = append(lines, key+": "+strings.Join(parts, ", "))
		}
	}
	if att, ok := v["attachment_ids"].([]any); ok && len(att) > 0 {
		parts := make([]string, 0, len(att))
		for _, x := range att {
			parts = append(parts, fmt.Sprint(x))
		}
		lines = append(lines, "添付: "+strings.Join(parts, ", "))
	}
	lines = append(lines, strings.Repeat("─", 60))
	for _, l := range strings.Split(strField(v, "body"), "\n") {
		lines = append(lines, l)
	}
	return lines
}

func (m *tuiModel) keyCalls(k string) (tea.Model, tea.Cmd) {
	if len(m.calls) == 0 {
		return m, nil
	}
	it := m.calls[m.cursor[scrCalls]]
	switch k {
	case "enter":
		m.detail = &detailState{title: "呼び出し " + strField(it, "id"), lines: callDetailLines(it)}
	case "x", "delete":
		id := strField(it, "id")
		m.confirm = &confirmState{
			title:   "呼び出しを取消",
			message: "呼び出し " + id + " (" + orDash(strField(it, "kind")) + ") を取り消しますか？",
			action:  "call.cancel", id: id, name: id, done: "呼び出しを取消しました: " + id,
		}
	}
	return m, nil
}

func callDetailLines(it map[string]any) []string {
	return []string{
		"ID: " + strField(it, "id"),
		"状態: " + callStateLabel(strField(it, "state")) + "   緊急度: " + orDash(strField(it, "urgency")),
		"種類: " + callTypeLabel(strField(it, "kind")),
		"依頼元: " + orDash(firstNonEmpty(strField(it, "creator_name"), strField(it, "creator_id"))),
		"宛先: " + orDash(firstNonEmpty(strField(it, "target_name"), strField(it, "target_id"))),
		"参照: " + orDash(firstNonEmpty(strField(it, "detail_ref_label"), strField(it, "detail_ref"))),
		"更新: " + fmtTime(strField(it, "updated_at")) + "   期限: " + fmtTime(strField(it, "expires_at")),
	}
}

func (m *tuiModel) keyBoard(k string) (tea.Model, tea.Cmd) {
	if k != "enter" || len(m.threads) == 0 {
		return m, nil
	}
	it := m.threads[m.cursor[scrBoard]]
	id := strField(it, "id")
	st := m.st
	m.loading = true
	return m, func() tea.Msg {
		b, _, err := st.api("GET", "/api/admin/board/threads/"+url.PathEscape(id), nil)
		if err != nil {
			return detailMsg{err: err}
		}
		var v struct {
			Thread map[string]any   `json:"thread"`
			Posts  []map[string]any `json:"posts"`
		}
		if json.Unmarshal(b, &v) != nil {
			return detailMsg{title: "スレッド " + id, lines: []string{string(b)}}
		}
		lines := []string{"スレッド: " + orDash(strField(v.Thread, "title"))}
		lines = append(lines, "作成者: "+orDash(firstNonEmpty(strField(v.Thread, "creator_name"), strField(v.Thread, "creator_id")))+"   更新: "+fmtTime(strField(v.Thread, "updated_at")))
		lines = append(lines, strings.Repeat("─", 60))
		for _, p := range v.Posts {
			author := firstNonEmpty(strField(p, "author_name"), strField(p, "author_id"))
			lines = append(lines, fmt.Sprintf("[%s] %s (%s)", fmtTime(strField(p, "created_at")), orDash(author), strField(p, "id")))
			for _, l := range strings.Split(strField(p, "body"), "\n") {
				lines = append(lines, "  "+l)
			}
			lines = append(lines, "")
		}
		return detailMsg{title: "スレッド " + id, lines: lines}
	}
}

func (m *tuiModel) keyFiles(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "s", "S":
		if len(m.fileStats) == 0 {
			return m, nil
		}
		m.detail = &detailState{title: "共有ファイル容量", lines: fileStatsLines(m.fileStats)}
		return m, nil
	}
	if k != "enter" || len(m.files) == 0 {
		return m, nil
	}
	it := m.files[m.cursor[scrFiles]]
	id := strField(it, "id")
	st := m.st
	m.loading = true
	return m, func() tea.Msg {
		b, _, err := st.api("GET", "/api/admin/files/"+url.PathEscape(id), nil)
		if err != nil {
			return detailMsg{err: err}
		}
		var v map[string]any
		if json.Unmarshal(b, &v) != nil {
			return detailMsg{title: "ファイル " + id, lines: []string{string(b)}}
		}
		lines := []string{
			"ID: " + strField(v, "id"),
			"名前: " + orDash(strField(v, "name")),
			"サイズ: " + humanBytes(int64Field(v, "size")),
			"所有者: " + orDash(firstNonEmpty(strField(v, "owner_name"), strField(v, "owner_id"))),
			"版: " + fmt.Sprintf("%d", intField(v, "version")),
			"作成: " + fmtTime(strField(v, "created_at")),
			"SHA-256: " + orDash(strField(v, "sha256")),
			"取得: hubctl files get " + id + " -o <保存先>",
		}
		return detailMsg{title: "ファイル " + id, lines: lines}
	}
}

func int64Field(m map[string]any, k string) int64 {
	if v, ok := m[k].(float64); ok {
		return int64(v)
	}
	return 0
}

func fileStatsLines(st map[string]any) []string {
	used, limit := int64Field(st, "used_bytes"), int64Field(st, "limit_bytes")
	pct := 0.0
	if limit > 0 {
		pct = float64(used) * 100 / float64(limit)
	}
	return []string{
		fmt.Sprintf("使用: %s / 上限 %s (%.1f%%)", humanBytes(used), humanBytes(limit), pct),
		"空き: " + humanBytes(int64Field(st, "free_bytes")),
		fmt.Sprintf("ファイル %d 件 / 全 %d 版 / アップロード中 %d 件 (%s)",
			int64Field(st, "file_count"), int64Field(st, "version_count"), int64Field(st, "upload_pending_count"), humanBytes(int64Field(st, "upload_pending_bytes"))),
		"",
		"詳細は CLI: hubctl files stats",
	}
}

func (m *tuiModel) keyAudit(k string) (tea.Model, tea.Cmd) {
	if k != "enter" || len(m.audit) == 0 {
		return m, nil
	}
	e := m.audit[m.cursor[scrAudit]]
	lines := []string{
		"ID: audit:" + strconv.FormatInt(e.Seq, 10),
		"時刻: " + fmtTime(e.At),
		"動作: " + e.Action + " (" + actionLabel(e.Action) + ")",
		"結果: " + map[bool]string{true: "OK", false: "拒否"}[e.Allowed],
		"実行者: " + actorLabel(m.principals, e.ActorID),
		"対象: " + orDash(e.Target),
		"",
		"詳細:",
	}
	lines = append(lines, wrapWidth(orDash(e.Detail), m.width-6)...)
	return m, func() tea.Msg {
		return detailMsg{title: "監査ログ audit:" + strconv.FormatInt(e.Seq, 10), lines: lines}
	}
}

func (m *tuiModel) keyGuides(k string) (tea.Model, tea.Cmd) {
	st := m.st
	switch k {
	case "enter":
		if len(m.guides) == 0 {
			return m, nil
		}
		g := m.guides[m.cursor[scrGuides]]
		id := strField(g, "id")
		m.loading = true
		return m, func() tea.Msg {
			b, _, err := st.api("GET", "/api/v1/guides/"+url.PathEscape(id), nil)
			if err != nil {
				return detailMsg{err: err}
			}
			var v map[string]any
			if json.Unmarshal(b, &v) != nil {
				return detailMsg{title: "ガイド " + id, lines: []string{string(b)}}
			}
			lines := []string{
				"#" + orDash(strField(v, "title")) + " (" + id + " v" + fmt.Sprintf("%d", intField(v, "version")) + ")",
				"概要: " + orDash(strField(v, "summary")),
				strings.Repeat("─", 60),
			}
			lines = append(lines, strings.Split(strField(v, "body"), "\n")...)
			return detailMsg{title: "ガイド " + id, lines: lines}
		}
	case "p", "P":
		m.loading = true
		return m, func() tea.Msg {
			b, _, err := st.api("GET", "/api/v1/guides/proposals?status=pending", nil)
			if err != nil {
				return detailMsg{err: err}
			}
			var v struct {
				Items []map[string]any `json:"items"`
			}
			if json.Unmarshal(b, &v) != nil {
				return detailMsg{title: "ガイド変更提案", lines: []string{string(b)}}
			}
			lines := []string{}
			if len(v.Items) == 0 {
				lines = append(lines, "承認待ちのガイド変更提案はありません。")
			}
			for _, p := range v.Items {
				lines = append(lines, fmt.Sprintf("%s — %s / %s (ガイド %s) 提案者: %s",
					strField(p, "id"), orDash(strField(p, "action")), orDash(strField(p, "status")), orDash(strField(p, "guide_id")),
					orDash(firstNonEmpty(strField(p, "author_name"), strField(p, "author_id")))))
				lines = append(lines, "  タイトル: "+orDash(strField(p, "title")))
				if note := strField(p, "note"); note != "" {
					lines = append(lines, "  メモ: "+note)
				}
				lines = append(lines, "  CLI: hubctl guide approve "+strField(p, "id")+"  /  reject "+strField(p, "id"))
				lines = append(lines, "")
			}
			return detailMsg{title: "ガイド変更提案 (承認待ち)", lines: lines}
		}
	}
	return m, nil
}

var settingsViewNames = []string{"設定", "端末", "セッション"}

func (m *tuiModel) keySettings(k string) (tea.Model, tea.Cmd) {
	switch k {
	case "v", "V", "b", "B":
		m.settingsView = (m.settingsView + 1) % len(settingsViewNames)
		m.cursor[scrSettings] = 0
		m.loading = true
		m.status = "読み込み中..."
		m.statusErr = false
		return m, loadCmd(m.st, scrSettings, m.grantTargetID, m.mailBox, m.settingsView)
	case "enter":
		if m.settingsView != 0 || len(m.settingKeys) == 0 {
			return m, nil
		}
		key := m.settingKeys[m.cursor[scrSettings]]
		if meta, ok := m.settings[key]; ok {
			lines := []string{
				"キー: " + key,
				"名前: " + orDash(meta.Title),
				"現在値: " + settingValueText(meta),
				fmt.Sprintf("既定: %d   範囲: %d〜%d", meta.Default, meta.Min, meta.Max),
				"分類: " + orDash(meta.Category),
				"",
				"説明: " + orDash(meta.Description),
				"",
				"変更: hubctl setting " + key + " <値>",
			}
			m.detail = &detailState{title: "設定 " + key, lines: lines}
		}
	case "x", "delete":
		switch m.settingsView {
		case 1:
			if len(m.clients) == 0 {
				return m, nil
			}
			c := m.clients[m.cursor[scrSettings]]
			m.confirm = &confirmState{
				title:   "クライアントを削除",
				message: "クライアント「" + c.Name + "」(" + c.ID + ") を削除しますか？\nこのクライアントからは Hub にログインできなくなります。",
				action:  "client.delete", id: c.ID, name: c.Name, done: c.Name + " を削除しました",
			}
		case 2:
			if len(m.sessions) == 0 {
				return m, nil
			}
			s := m.sessions[m.cursor[scrSettings]]
			id := strField(s, "id")
			m.confirm = &confirmState{
				title:   "セッションを失効",
				message: "セッション " + id + " を失効させますか？\nこのセッションはすぐにログアウトされます。",
				action:  "session.delete", id: id, name: id, done: "セッションを失効させました: " + id,
			}
		}
	}
	return m, nil
}

// ---- 表示 ----

func (m *tuiModel) opsLines(w, avail int) []string {
	rows := make([][]string, len(m.ops))
	for i, it := range m.ops {
		win := firstNonEmpty(it.WindowLabel, it.WindowTitle, it.WindowID)
		rows[i] = []string{
			fmtTime(it.At), logKindJP[it.Kind], logRowWho(it), logRowDevice(it),
			truncateWidth(orDash(win), 18), truncateWidth(orDash(logRowSummary(it)), 44),
		}
	}
	return renderList(w, fmt.Sprintf("PC 操作・コマンド実行ログ — %d 件", len(m.ops)),
		[]string{"時刻", "分類", "実行者", "PC", "ウィンドウ", "内容 (コマンド全文)"}, rows, m.cursor[scrOps], avail,
		"PC 操作ログはまだありません。")
}

func (m *tuiModel) mailLines(w, avail int) []string {
	rows := make([][]string, len(m.mails))
	for i, it := range m.mails {
		mark := " "
		if !it.ReadByOwner && (m.mailBox == "inbox" || m.mailBox == "unread") {
			mark = "●"
		}
		rows[i] = []string{mark, it.ID, fmtTime(it.CreatedAt), orDash(firstNonEmpty(it.FromName, it.FromID)), truncateWidth(orDash(it.Subject), 46)}
	}
	return renderList(w, fmt.Sprintf("メール [%s] — %d 件   (b でフォルダ切替)", mailBoxLabel(m.mailBox), len(m.mails)),
		[]string{"", "ID", "日時", "差出人", "件名"}, rows, m.cursor[scrMail], avail, "このフォルダにメールはありません。")
}

func (m *tuiModel) callsLines(w, avail int) []string {
	rows := make([][]string, len(m.calls))
	for i, it := range m.calls {
		rows[i] = []string{strField(it, "id"), callStateLabel(strField(it, "state")), orDash(strField(it, "urgency")),
			truncateWidth(orDash(strField(it, "creator_name")), 12), truncateWidth(orDash(strField(it, "target_name")), 12),
			callTypeLabel(strField(it, "kind")), truncateWidth(orDash(firstNonEmpty(strField(it, "detail_ref_label"), strField(it, "detail_ref"))), 24)}
	}
	return renderList(w, fmt.Sprintf("呼び出し — %d 件", len(m.calls)),
		[]string{"ID", "状態", "緊急度", "依頼元", "宛先", "種類", "参照"}, rows, m.cursor[scrCalls], avail, "呼び出しはありません。")
}

func (m *tuiModel) boardLines(w, avail int) []string {
	rows := make([][]string, len(m.threads))
	for i, it := range m.threads {
		id, title, creator, state, updated, posts := boardThreadLines(it)
		rows[i] = []string{id, state, fmt.Sprintf("%d", posts), truncateWidth(orDash(creator), 14), updated, truncateWidth(title, 40)}
	}
	return renderList(w, fmt.Sprintf("掲示板スレッド — %d 件", len(m.threads)),
		[]string{"ID", "状態", "投稿", "作成者", "更新", "タイトル"}, rows, m.cursor[scrBoard], avail, "スレッドはまだありません。")
}

func (m *tuiModel) filesLines(w, avail int) []string {
	title := fmt.Sprintf("共有ファイル — %d 件", len(m.files))
	if len(m.fileStats) > 0 {
		used, limit := int64Field(m.fileStats, "used_bytes"), int64Field(m.fileStats, "limit_bytes")
		pct := 0.0
		if limit > 0 {
			pct = float64(used) * 100 / float64(limit)
		}
		title += fmt.Sprintf("   使用 %s / %s (%.1f%%)  (s で容量詳細)", humanBytes(used), humanBytes(limit), pct)
	}
	rows := make([][]string, len(m.files))
	for i, it := range m.files {
		ver := fmt.Sprintf("v%d", intField(it, "version"))
		if latest, ok := it["is_latest"].(bool); ok && !latest {
			ver += "(旧)"
		}
		rows[i] = []string{strField(it, "id"), truncateWidth(orDash(strField(it, "name")), 30), humanBytes(int64Field(it, "size")), ver,
			truncateWidth(orDash(firstNonEmpty(strField(it, "owner_name"), strField(it, "owner_id"))), 14), fmtTime(strField(it, "created_at"))}
	}
	return renderList(w, title, []string{"ID", "名前", "サイズ", "版", "所有者", "作成"}, rows, m.cursor[scrFiles], avail, "共有ファイルはありません。")
}

func (m *tuiModel) guidesLines(w, avail int) []string {
	head := []string{}
	if len(m.briefing) > 0 {
		b := m.briefing
		head = append(head, styleTitle.Render(" ブリーフィング"))
		head = append(head, truncateWidth(fmt.Sprintf("  未読メール %v / 呼び出し %v / スレッド %v / 緊急停止 %v / PC %d 台 / 承認待ち %d 件",
			b["unread_mail"], b["unread_calls"], b["unread_threads"], lenAny(b["active_stops"]), lenAny(b["devices"]), len(m.approvals)), w))
		if v := strField(b, "hub_version"); v != "" {
			head[len(head)-1] += " / Hub v" + strings.TrimPrefix(v, "v")
		}
		head = append(head, styleDim.Render(fmt.Sprintf("  ガイド %d 件 / 承認待ちの変更提案 %d 件  (Enter で読む, p で提案一覧)", len(m.guides), m.pendingProposals)))
		head = append(head, "")
	}
	rows := make([][]string, len(m.guides))
	for i, g := range m.guides {
		rows[i] = []string{orDash(strField(g, "id")), orDash(strField(g, "title")), truncateWidth(orDash(strField(g, "summary")), 44)}
	}
	rest := avail - len(head)
	if rest < 4 {
		rest = 4
	}
	list := renderList(w, "使い方ガイド", []string{"ID", "タイトル", "概要"}, rows, m.cursor[scrGuides], rest, "ガイドはありません。")
	return append(head, list...)
}

func lenAny(v any) int {
	if a, ok := v.([]any); ok {
		return len(a)
	}
	return 0
}

func (m *tuiModel) settingsLines(w, avail int) []string {
	head := styleTitle.Render(truncateWidth(fmt.Sprintf(" 設定・端末・セッション — [%d/%d %s]   (v で切替)",
		m.settingsView+1, len(settingsViewNames), settingsViewNames[m.settingsView]), w))
	switch m.settingsView {
	case 1:
		rows := make([][]string, len(m.clients))
		for i, c := range m.clients {
			rows[i] = []string{c.ID, c.Name, fmtTime(c.CreatedAt)}
		}
		list := renderList(w, fmt.Sprintf("端末 (hubctl クライアント) — %d 台   (x/Delete で削除)", len(m.clients)),
			[]string{"ID", "名前", "登録"}, rows, m.cursor[scrSettings], avail-1, "クライアントは登録されていません。")
		return append([]string{head}, list...)
	case 2:
		names := map[string]string{}
		for _, p := range m.principals {
			names[p.ID] = p.Name
		}
		rows := make([][]string, len(m.sessions))
		for i, it := range m.sessions {
			rows[i] = []string{strField(it, "id"), orDash(firstNonEmpty(names[strField(it, "principal_id")], strField(it, "principal_id"))),
				orDash(strField(it, "label")), orDash(strField(it, "client_id")), fmtTime(strField(it, "created_at")), fmtTime(strField(it, "expires_at"))}
		}
		list := renderList(w, fmt.Sprintf("有効なセッション — %d 件   (x/Delete で失効)", len(m.sessions)),
			[]string{"ID", "主体", "ラベル", "クライアント", "作成", "期限"}, rows, m.cursor[scrSettings], avail-1, "有効なセッションはありません。")
		return append([]string{head}, list...)
	default:
		rows := make([][]string, len(m.settingKeys))
		for i, k := range m.settingKeys {
			meta := m.settings[k]
			rows[i] = []string{k, orDash(meta.Title), settingValueText(meta), fmt.Sprintf("%d〜%d", meta.Min, meta.Max), orDash(meta.Category)}
		}
		list := renderList(w, fmt.Sprintf("設定 — %d 件   (Enter で説明, 変更は hubctl setting <キー> <値>)", len(m.settingKeys)),
			[]string{"キー", "名前", "現在値", "範囲", "分類"}, rows, m.cursor[scrSettings], avail-1, "設定がありません。")
		return append([]string{head}, list...)
	}
}

// logRowDetailLines は統合ログ1行の詳細 (コマンド全文・cwd・elevated・終了コード・監査 detail 全文) を作る。
func logRowDetailLines(it logRow) []string {
	lines := []string{
		"ID: " + it.ID + "   source: " + sourceLabel(it.Source) + " (" + it.Source + ")",
		"時刻: " + fmtTime(it.At),
		"種別: " + logKindJP[it.Kind] + " (" + it.Kind + ")   結果: " + logRowResult(it),
		"実行者: " + logRowWho(it) + " (" + orDash(it.ActorID) + ", " + orDash(it.ActorKind) + ")",
		"PC: " + orDash(firstNonEmpty(it.DeviceName, it.DeviceID)) + " (" + orDash(it.DeviceID) + ")",
	}
	if it.WindowID != "" || it.WindowTitle != "" || it.WindowLabel != "" {
		lines = append(lines, "ウィンドウ: "+orDash(firstNonEmpty(it.WindowLabel, it.WindowTitle, it.WindowID))+"  (#"+orDash(it.WindowID)+")")
	}
	if it.Action != "" {
		lines = append(lines, "action: "+it.Action)
	}
	if it.Read {
		lines = append(lines, "閲覧系: はい (既定の一覧では非表示)")
	}
	lines = append(lines, "要約: "+orDash(it.Summary))
	if it.Detail != nil {
		d := it.Detail
		if c, _ := d["command"].(string); c != "" {
			lines = append(lines, "コマンド全文: "+c)
		}
		if cwd, _ := d["cwd"].(string); cwd != "" {
			lines = append(lines, "cwd: "+cwd)
		}
		if el, ok := d["elevated"].(bool); ok && el {
			lines = append(lines, "管理者実行: はい")
		}
		if ec, ok := d["exit_code"].(float64); ok {
			lines = append(lines, fmt.Sprintf("終了コード: %d", int(ec)))
		}
		for _, k := range []string{"job_state", "payload_summary", "app", "capture_id", "text"} {
			if v, _ := d[k].(string); v != "" {
				lines = append(lines, k+": "+v)
			}
		}
		if ad, ok := d["action_detail"]; ok && ad != nil {
			if b, err := json.Marshal(ad); err == nil {
				lines = append(lines, "action_detail: "+string(b))
			}
		}
	}
	if it.JobID != "" {
		lines = append(lines, "ジョブ: "+it.JobID+"  (CLI: hubctl job "+it.JobID+")")
	}
	if it.Image != nil {
		if u, _ := it.Image["url"].(string); u != "" {
			lines = append(lines, "画像: "+u)
			lines = append(lines, "  (画像は必要なときだけ取得: hubctl screen image "+it.ID+")")
		}
	}
	return lines
}

// screenGuideText は追加タブの下部ガイド行。
func screenGuideText(scr screenID) string {
	switch scr {
	case scrOps:
		return "↑↓/jk 移動  Enter 詳細(コマンド全文)  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrMail:
		return "↑↓/jk 移動  Enter 本文  b フォルダ切替  u 未読  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrCalls:
		return "↑↓/jk 移動  Enter 詳細  x 取消  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrBoard:
		return "↑↓/jk 移動  Enter スレッドを読む  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrFiles:
		return "↑↓/jk 移動  Enter 詳細  s 容量  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrGuides:
		return "↑↓/jk 移動  Enter ガイドを読む  p 変更提案  r 更新  Tab 切替  ? ヘルプ  q 終了"
	case scrSettings:
		return "↑↓/jk 移動  Enter 説明  v 設定/端末/セッション切替  x 削除/失効  r 更新  Tab 切替  ? ヘルプ  q 終了"
	}
	return ""
}

// screenHelp は ? ヘルプの先頭に出す「いまの画面」の説明 (日本語)。
func screenHelp(scr screenID) string {
	switch scr {
	case scrStatus:
		return "概要: クライアント・PC・AI・緊急停止・承認待ちの件数を見ます。数字は自動で更新されます。"
	case scrDevices:
		return "PC: Windows PC の一覧（Agent版つき）。\n  e/Enter 有効⇔無効   a ペアリングコード承認   x/Delete 抹消（完全削除）"
	case scrOps:
		return "操作: PC 操作ログ（スクショ・画面入力）とコマンド実行ログを時系列で表示。\n  Enter で詳細（コマンド全文・cwd・elevated・終了コード・action_detail）を開きます。"
	case scrAI:
		return "AI: AI の一覧。n 追加 / t トークン発行 / e 有効⇔無効 / x 抹消。"
	case scrMail:
		return "メール: 受信箱・送信済みなどの一覧。\n  b でフォルダ切替（受信箱→送信済み→その他→すべて→未読）、u で未読、Enter で本文を表示。"
	case scrCalls:
		return "呼び出し: 公開ボードの呼び出し一覧。Enter で詳細、x で取消。"
	case scrBoard:
		return "掲示板: スレッド一覧。Enter でスレッドと投稿を読みます。"
	case scrFiles:
		return "共有ファイル: 一覧と使用量。Enter で詳細、s で容量の内訳。取得は CLI の hubctl files get <ID>。"
	case scrGrants:
		return "権限: AI・持ち主の権限をチェックボックスで編集。Space 切替 / p プリセット / s 保存 / [ ] 対象切替。"
	case scrApprovals:
		return "承認待ち: a 許可 / d 拒否（y/n 確認あり）。"
	case scrStops:
		return "緊急停止: n 追加 / d・Enter 解除（y/n 確認あり）。"
	case scrAudit:
		return "監査ログ: 監査 action の履歴（新しい順）。Enter で詳細全文。統合ログは「操作」タブと CLI hubctl logs。"
	case scrGuides:
		return "ブリーフィング・ガイド: ブリーフィングの要約と使い方ガイド。\n  Enter でガイド本文、p で承認待ちの変更提案を表示。"
	case scrSettings:
		return "設定・端末・セッション: v で 設定→端末→セッション を切替。\n  設定: Enter で説明（変更は hubctl setting <キー> <値>）。端末: x でクライアント削除。セッション: x で失効。"
	}
	return ""
}
