// v0.2.1: 参照IDを一括で人間向けラベルへ解決するリゾルバ (H4) と、
// 各一覧の enrichment で使う共通ヘルパ。すべて IN (...) のバッチクエリで N+1 を避ける。
package hub

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type refKey struct {
	Type string
	ID   string
}

type resolvedRef struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Exists bool   `json:"exists"`
	Label  string `json:"label,omitempty"`
	Sub    string `json:"sub,omitempty"`
	Route  string `json:"route,omitempty"`
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func uniqueNonEmpty(ids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func stringArgs(ids []string) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func normRefType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "mail", "email":
		return "mail"
	case "call":
		return "call"
	case "board", "board_thread", "thread":
		return "board_thread"
	case "board_post", "post":
		return "board_post"
	case "file", "shared_file":
		return "file"
	case "approval":
		return "approval"
	case "stop":
		return "stop"
	case "job":
		return "job"
	case "screen_log", "screen_logs":
		return "screen_log"
	case "device":
		return "device"
	case "principal", "human", "ai", "other_principal":
		return "principal"
	case "client":
		return "client"
	case "oauth_client":
		return "oauth_client"
	case "token":
		return "token"
	case "ai_task":
		return "ai_task"
	case "activity":
		return "activity"
	default:
		return strings.ToLower(strings.TrimSpace(t))
	}
}

func missingRefLabel(t string) string {
	switch normRefType(t) {
	case "mail":
		return "削除されたメール"
	case "call":
		return "削除された呼び出し"
	case "board_thread":
		return "削除されたスレッド"
	case "board_post":
		return "削除された投稿"
	case "file":
		return "削除されたファイル"
	case "approval":
		return "削除された承認"
	case "stop":
		return "解除済みの緊急停止"
	case "job":
		return "削除されたジョブ"
	case "screen_log":
		return "削除された画面ログ"
	case "principal":
		return "存在しない主体"
	case "device":
		return "存在しない端末"
	case "client":
		return "削除されたクライアント"
	case "oauth_client":
		return "削除されたOAuthクライアント"
	case "token":
		return "失効または削除されたトークン"
	case "ai_task":
		return "削除されたAIタスク"
	case "activity":
		return "削除された確認項目"
	default:
		return ""
	}
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func humanSize(n int64) string {
	switch {
	case n < 1024:
		return strconv.FormatInt(n, 10) + " B"
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.1f GB", float64(n)/(1024*1024*1024))
	}
}

func parseStringList(raw string) []string {
	out := []string{}
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	if out == nil {
		out = []string{}
	}
	return out
}

type resolvedRefMap map[refKey]resolvedRef

// resolveRefKeys は (type,id) の組を種別ごとに IN クエリ1回で解決する。
// 結果は normRefType(type) をキーにした map で返す。
func (h *Hub) resolveRefKeys(keys []refKey) resolvedRefMap {
	out := resolvedRefMap{}
	byType := map[string][]string{}
	for _, k := range keys {
		if k.ID == "" {
			continue
		}
		t := normRefType(k.Type)
		kk := refKey{t, k.ID}
		if _, ok := out[kk]; ok {
			continue
		}
		out[kk] = resolvedRef{Type: t, ID: k.ID}
		byType[t] = append(byType[t], k.ID)
	}
	for t, ids := range byType {
		ids = uniqueNonEmpty(ids)
		if len(ids) == 0 {
			continue
		}
		h.resolveRefTypeInto(t, ids, out)
	}
	for kk, r := range out {
		if !r.Exists && r.Label == "" {
			r.Label = missingRefLabel(kk.Type)
			out[kk] = r
		}
	}
	return out
}

func (h *Hub) resolveRefTypeInto(t string, ids []string, out map[refKey]resolvedRef) {
	ph := placeholders(len(ids))
	args := stringArgs(ids)
	switch t {
	case "principal", "device":
		rows, err := h.db.Query(`SELECT id,name,kind FROM principals WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, name, kind string
			if rows.Scan(&id, &name, &kind) != nil {
				continue
			}
			rt := "principal"
			if kind == "device" {
				rt = "device"
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, name, kind
			if rt == "device" {
				r.Route = "/devices?device=" + id
				r.Type = "device"
			} else {
				r.Route = "/principals?principal=" + id
				r.Type = "principal"
			}
			out[k] = r
		}
		rows.Close()
	case "mail":
		rows, err := h.db.Query(`SELECT id,coalesce(subject,''),coalesce(body,'') FROM mail WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, subject, body string
			if rows.Scan(&id, &subject, &body) != nil {
				continue
			}
			label := strings.TrimSpace(subject)
			if label == "" {
				label = "(件名なしメール)"
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, label, excerptText(oneLine(body), 60)
			r.Route = "/comms?tab=mail&mail=" + id
			out[k] = r
		}
		rows.Close()
	case "call":
		rows, err := h.db.Query(`SELECT id,kind,urgency,state,coalesce(detail_ref,'') FROM calls WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, kind, urgency, state, detailRef string
			if rows.Scan(&id, &kind, &urgency, &state, &detailRef) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, "呼び出し ("+kind+"/"+urgency+")", excerptText(oneLine(detailRef), 80)
			if r.Sub == "" {
				r.Sub = "状態: " + state
			}
			r.Route = "/comms?tab=calls&call=" + id
			out[k] = r
		}
		rows.Close()
	case "board_thread":
		rows, err := h.db.Query(`SELECT id,title FROM board_threads WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, title string
			if rows.Scan(&id, &title) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, title, "掲示板スレッド"
			r.Route = "/comms?tab=board&thread=" + id
			out[k] = r
		}
		rows.Close()
	case "board_post":
		rows, err := h.db.Query(`SELECT p.id,p.body,p.thread_id,coalesce(t.title,'') FROM board_posts p
			LEFT JOIN board_threads t ON t.id=p.thread_id WHERE p.id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, body, threadID, title string
			if rows.Scan(&id, &body, &threadID, &title) != nil {
				continue
			}
			label := strings.TrimSpace(title)
			if label == "" {
				label = "掲示板投稿"
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, label, excerptText(oneLine(body), 80)
			r.Route = "/comms?tab=board&thread=" + threadID + "&post=" + id
			out[k] = r
		}
		rows.Close()
	case "file":
		rows, err := h.db.Query(`SELECT id,name,size,coalesce(version,1) FROM files WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, name string
			var size int64
			var ver int
			if rows.Scan(&id, &name, &size, &ver) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, name, humanSize(size)+" / v"+strconv.Itoa(ver)
			r.Route = "/files?file=" + id
			out[k] = r
		}
		rows.Close()
	case "approval":
		rows, err := h.db.Query(`SELECT id,summary,permission,state FROM approvals WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, summary, perm, state string
			if rows.Scan(&id, &summary, &perm, &state) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, summary, strings.TrimSpace(perm+" ("+state+")")
			r.Route = "/approvals?approval=" + id
			out[k] = r
		}
		rows.Close()
	case "stop":
		rows, err := h.db.Query(`SELECT id,scope,coalesce(target,''),coalesce(reason,'') FROM stops WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, scope, target, reason string
			if rows.Scan(&id, &scope, &target, &reason) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, "緊急停止("+scope+")", strings.TrimSpace(target+" "+reason)
			r.Route = "/stops?stop=" + id
			out[k] = r
		}
		rows.Close()
	case "job":
		rows, err := h.db.Query(`SELECT id,device_id,kind,state,args,coalesce(detail,'') FROM jobs WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, dev, kind, state, argsRaw, detailRaw string
			if rows.Scan(&id, &dev, &kind, &state, &argsRaw, &detailRaw) != nil {
				continue
			}
			_, summary, _ := describeJobPayloadDetail(kind, argsRaw, detailRaw)
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, excerptText(summary, 80), "状態: "+state
			r.Route = "/devices?device=" + dev + "&job=" + id
			out[k] = r
		}
		rows.Close()
	case "screen_log":
		rows, err := h.db.Query(`SELECT id,action,window_id FROM screen_logs WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, action, win string
			if rows.Scan(&id, &action, &win) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, action, win
			r.Route = "/screen-logs?log=" + id
			out[k] = r
		}
		rows.Close()
	case "ai_task":
		rows, err := h.db.Query(`SELECT id,state,coalesce(request,'') FROM ai_tasks WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, state, model string
			if rows.Scan(&id, &state, &model) != nil {
				continue
			}
			label := "AIタスク"
			if model != "" {
				label = "AIタスク (" + model + ")"
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, label, "状態: "+state
			r.Route = "/ai?task=" + id
			out[k] = r
		}
		rows.Close()
	case "activity":
		rows, err := h.db.Query(`SELECT id,kind,summary FROM activity WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, kind, summary string
			if rows.Scan(&id, &kind, &summary) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, excerptText(oneLine(summary), 80), kind
			r.Route = "/activity?activity=" + id
			out[k] = r
		}
		rows.Close()
	case "client":
		rows, err := h.db.Query(`SELECT id,name FROM clients WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, name string
			if rows.Scan(&id, &name) != nil {
				continue
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, name, "クライアント"
			r.Route = "/clients"
			out[k] = r
		}
		rows.Close()
	case "oauth_client":
		rows, err := h.db.Query(`SELECT id,coalesce(name,'') FROM oauth_clients WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, name string
			if rows.Scan(&id, &name) != nil {
				continue
			}
			if name == "" {
				name = id
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, name, "OAuthクライアント"
			r.Route = "/clients"
			out[k] = r
		}
		rows.Close()
	case "token":
		rows, err := h.db.Query(`SELECT id,coalesce(label,''),type FROM tokens WHERE id IN(`+ph+`)`, args...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, label, typ string
			if rows.Scan(&id, &label, &typ) != nil {
				continue
			}
			if label == "" {
				label = "トークン (" + typ + ")"
			}
			k := refKey{t, id}
			r := out[k]
			r.Exists, r.Label, r.Sub = true, label, typ
			out[k] = r
		}
		rows.Close()
	}
}

func (m resolvedRefMap) lookup(typ, id string) (resolvedRef, bool) {
	r, ok := m[refKey{normRefType(typ), id}]
	return r, ok
}

// resolveAutoRefs は ID だけ分かっている対象 (監査ログの target など) を
// 種別ごとの IN クエリで順に照合して解決する。見つからない ID は結果に含めない。
func (h *Hub) resolveAutoRefs(ids []string) map[string]resolvedRef {
	out := map[string]resolvedRef{}
	rem := uniqueNonEmpty(ids)
	if len(rem) == 0 {
		return out
	}
	consume := func(found map[string]resolvedRef) {
		for id, r := range found {
			out[id] = r
		}
		next := rem[:0]
		for _, id := range rem {
			if _, ok := out[id]; !ok {
				next = append(next, id)
			}
		}
		rem = append([]string{}, next...)
	}
	// principals (device は device 種別として返す)
	if len(rem) > 0 {
		found := map[string]resolvedRef{}
		rows, err := h.db.Query(`SELECT id,name,kind FROM principals WHERE id IN(`+placeholders(len(rem))+`)`, stringArgs(rem)...)
		if err == nil {
			for rows.Next() {
				var id, name, kind string
				if rows.Scan(&id, &name, &kind) != nil {
					continue
				}
				r := resolvedRef{Type: "principal", ID: id, Exists: true, Label: name, Sub: kind, Route: "/principals?principal=" + id}
				if kind == "device" {
					r.Type, r.Route = "device", "/devices?device="+id
				}
				found[id] = r
			}
			rows.Close()
		}
		consume(found)
	}
	// 種別ごとに IN クエリ1回で照合し、見つかったものから rem を減らしていく。
	probeSimple := func(typ, query string, build func(id, a, b string) (label, sub, route string)) {
		if len(rem) == 0 {
			return
		}
		found := map[string]resolvedRef{}
		rows, err := h.db.Query(query, stringArgs(rem)...)
		if err != nil {
			return
		}
		for rows.Next() {
			var id, a, b string
			if rows.Scan(&id, &a, &b) != nil {
				continue
			}
			label, sub, route := build(id, a, b)
			if strings.TrimSpace(label) == "" {
				label = missingRefLabel(typ)
			}
			found[id] = resolvedRef{Type: typ, ID: id, Exists: true, Label: label, Sub: sub, Route: route}
		}
		rows.Close()
		consume(found)
	}
	probeSimple("mail", `SELECT id,coalesce(subject,''),coalesce(body,'') FROM mail WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, subject, body string) (string, string, string) {
			if strings.TrimSpace(subject) == "" {
				subject = "(件名なしメール)"
			}
			return subject, excerptText(oneLine(body), 60), "/comms?tab=mail&mail=" + id
		})
	probeSimple("call", `SELECT id,kind,urgency FROM calls WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, kind, urgency string) (string, string, string) {
			return "呼び出し (" + kind + "/" + urgency + ")", "", "/comms?tab=calls&call=" + id
		})
	probeSimple("approval", `SELECT id,summary,coalesce(permission,'') FROM approvals WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, summary, perm string) (string, string, string) {
			return summary, perm, "/approvals?approval=" + id
		})
	probeSimple("stop", `SELECT id,scope,coalesce(reason,'') FROM stops WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, scope, reason string) (string, string, string) {
			return "緊急停止(" + scope + ")", reason, "/stops?stop=" + id
		})
	probeSimple("job", `SELECT id,kind,state FROM jobs WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, kind, state string) (string, string, string) {
			return "ジョブ (" + kind + ")", "状態: " + state, "/devices?job=" + id
		})
	probeSimple("file", `SELECT id,name,sha256 FROM files WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, name, sha string) (string, string, string) {
			return name, "", "/files?file=" + id
		})
	probeSimple("board_thread", `SELECT id,title,creator_id FROM board_threads WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, title, creator string) (string, string, string) {
			return title, "掲示板スレッド", "/comms?tab=board&thread=" + id
		})
	probeSimple("board_post", `SELECT id,thread_id,body FROM board_posts WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, threadID, body string) (string, string, string) {
			return excerptText(oneLine(body), 60), "掲示板投稿", "/comms?tab=board&thread=" + threadID + "&post=" + id
		})
	probeSimple("screen_log", `SELECT id,action,window_id FROM screen_logs WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, action, win string) (string, string, string) {
			return action, win, "/screen-logs?log=" + id
		})
	probeSimple("ai_task", `SELECT id,state,coalesce(request,'') FROM ai_tasks WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, state, model string) (string, string, string) {
			return "AIタスク (" + model + ")", "状態: " + state, "/ai?task=" + id
		})
	probeSimple("activity", `SELECT id,kind,summary FROM activity WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, kind, summary string) (string, string, string) {
			return excerptText(oneLine(summary), 80), kind, "/activity?activity=" + id
		})
	probeSimple("client", `SELECT id,name,principal_id FROM clients WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, name, pid string) (string, string, string) {
			return name, "クライアント", "/clients"
		})
	probeSimple("oauth_client", `SELECT id,coalesce(name,''),redirect_uris FROM oauth_clients WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, name, _ string) (string, string, string) {
			if name == "" {
				name = id
			}
			return name, "OAuthクライアント", "/clients"
		})
	probeSimple("token", `SELECT id,coalesce(label,''),type FROM tokens WHERE id IN(`+placeholders(len(rem))+`)`,
		func(id, label, typ string) (string, string, string) {
			if label == "" {
				label = "トークン (" + typ + ")"
			}
			return label, typ, ""
		})
	return out
}

// ---- ジョブ引数の人が読める要約 (承認待ちプレビュー・ジョブ一覧・参照ラベルで共用) ----

type jobArgsFile struct {
	Args map[string]any `json:"args"`
}

// jobDetail は jobs.detail に保存する非秘密の表示用メタデータ (#24/#33 共用)。
type jobDetail struct {
	Command        string `json:"command,omitempty"`
	PayloadSummary string `json:"payload_summary,omitempty"`
	ActionDetail   any    `json:"action_detail,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Elevated       bool   `json:"elevated,omitempty"`
	WindowID       string `json:"window_id,omitempty"`
	WindowTitle    string `json:"window_title,omitempty"`
	App            string `json:"app,omitempty"`
}

func formatWindowLabel(windowID, title, app string) string {
	switch windowID {
	case "screen":
		return "主モニタ全体"
	case "screen:all":
		return "全モニタ"
	}
	if rest, ok := strings.CutPrefix(windowID, "monitor:"); ok && rest != "" {
		return "モニタ " + rest
	}
	title = strings.TrimSpace(title)
	app = strings.TrimSpace(app)
	if title != "" {
		if app != "" {
			return title + "（" + app + "） #" + windowID
		}
		return title + " #" + windowID
	}
	if windowID == "" {
		return ""
	}
	return "ウィンドウID " + windowID
}

// applyWindowLabelToSummary は承認 summary にウィンドウ表記を補う (#33)。
// すでに #ID があればそのまま。タイトル未取得時の「ウィンドウID <id>」表記は、
// 読み出し時にタイトルが分かったら「タイトル（アプリ名） #ID」へ置き換える。
func applyWindowLabelToSummary(summary, windowID, title, app string) string {
	if summary == "" || windowID == "" {
		return summary
	}
	title, app = strings.TrimSpace(title), strings.TrimSpace(app)
	if strings.Contains(summary, "#"+windowID) {
		return summary
	}
	placeholder := "(" + formatWindowLabel(windowID, "", "") + ")"
	if placeholder != "()" && strings.Contains(summary, placeholder) {
		if title == "" && app == "" {
			return summary
		}
		return strings.Replace(summary, placeholder, "("+formatWindowLabel(windowID, title, app)+")", 1)
	}
	if strings.Contains(summary, "ウィンドウID") || strings.Contains(summary, "モニタ") {
		return summary
	}
	return summary + " (" + formatWindowLabel(windowID, title, app) + ")"
}

func parseJobDetail(raw string) (jobDetail, bool) {
	if strings.TrimSpace(raw) == "" {
		return jobDetail{}, false
	}
	var d jobDetail
	if json.Unmarshal([]byte(raw), &d) != nil {
		return jobDetail{}, false
	}
	return d, d.Command != "" || d.PayloadSummary != "" || d.ActionDetail != nil ||
		d.Cwd != "" || d.Elevated || d.WindowID != "" || d.WindowTitle != "" || d.App != ""
}

func buildJobDetailJSON(kind, rawArgs, windowTitle, app string) string {
	cmd, ps, detail := describeJobPayload(kind, rawArgs)
	args := parseJobArgs(rawArgs)
	d := jobDetail{
		Command:        cmd,
		PayloadSummary: redactPayloadSummary(ps),
		ActionDetail:   redactDetailValue(detail),
		Cwd:            jsonStr(args, "cwd"),
		WindowID:       jsonStr(args, "window_id"),
		WindowTitle:    strings.TrimSpace(windowTitle),
		App:            strings.TrimSpace(app),
	}
	if el, ok := args["elevated"].(bool); ok && el {
		d.Elevated = true
	}
	b, err := json.Marshal(d)
	if err != nil {
		return ""
	}
	return string(b)
}

var quotedTextPattern = regexp.MustCompile(`text="(?:\\.|[^"\\])*"`)

// redactPayloadSummary は表示用要約に含まれる入力文字 (text="...") を伏せる。
// 入力文字やクリップボード本文を jobs.detail・監査・activity に残さない (SECURITY_AUDIT.md)。
func redactPayloadSummary(summary string) string {
	if summary == "" || !strings.Contains(summary, "text=") {
		return summary
	}
	return quotedTextPattern.ReplaceAllString(summary, `text="[省略]"`)
}

// redactDetailValue は表示用メタのうち、本文・入力文字に当たる値を伏せる。
// command 文字列はジョブ詳細 (jobs.detail) のために残すが、text は文字数だけにする。
func redactDetailValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if k == "text" {
				if s, ok := val.(string); ok {
					out[k] = fmt.Sprintf("(%d文字・省略)", utf8.RuneCountInString(s))
				} else {
					out[k] = "[省略]"
				}
				continue
			}
			out[k] = redactDetailValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = redactDetailValue(val)
		}
		return out
	default:
		return v
	}
}

func describeJobPayloadDetail(kind, rawArgs, rawDetail string) (command, payloadSummary string, actionDetail any) {
	if d, ok := parseJobDetail(rawDetail); ok {
		ps := d.PayloadSummary
		if ps == "" {
			ps = jobKindLabel(kind)
		}
		return d.Command, ps, d.ActionDetail
	}
	return describeJobPayload(kind, rawArgs)
}

func applyJobPayloadDetail(m map[string]any, kind, rawArgs, rawDetail string) {
	if d, ok := parseJobDetail(rawDetail); ok {
		if d.Command != "" {
			m["command"] = d.Command
		}
		if d.PayloadSummary != "" {
			m["payload_summary"] = d.PayloadSummary
		} else {
			m["payload_summary"] = jobKindLabel(kind)
		}
		if d.ActionDetail != nil {
			m["action_detail"] = d.ActionDetail
		}
		if d.Cwd != "" {
			m["cwd"] = d.Cwd
		}
		if d.Elevated || kind == "command" {
			m["elevated"] = d.Elevated
		}
		if d.WindowID != "" {
			m["window_id"] = d.WindowID
		}
		if d.WindowTitle != "" {
			m["window_title"] = d.WindowTitle
		}
		if d.App != "" {
			m["app"] = d.App
		}
		return
	}
	applyJobPayload(m, kind, rawArgs)
}

func parseJobArgs(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var j jobArgsFile
	if json.Unmarshal([]byte(raw), &j) != nil || j.Args == nil {
		return map[string]any{}
	}
	return j.Args
}

func jsonStr(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		switch x := v.(type) {
		case string:
			return x
		case float64:
			if x == float64(int64(x)) {
				return strconv.FormatInt(int64(x), 10)
			}
			return strconv.FormatFloat(x, 'f', -1, 64)
		}
	}
	return ""
}

func jsonStrList(m map[string]any, key string) []string {
	v, ok := m[key]
	if !ok {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func clipText(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "…"
}

// describeActionItem は window_input の actions[] や単体 action の引数を1行で要約する。
func describeActionItem(m map[string]any) string {
	act := jsonStr(m, "action")
	if act == "" {
		act = jsonStr(m, "type")
	}
	if act == "" {
		act = "input"
	}
	var f []string
	if k := jsonStr(m, "key"); k != "" {
		f = append(f, "key="+k)
	}
	if ks := jsonStrList(m, "keys"); len(ks) > 0 {
		f = append(f, "keys="+strings.Join(ks, "+"))
	}
	if t := jsonStr(m, "text"); t != "" {
		f = append(f, "text="+strconv.Quote(clipText(oneLine(t), 40)))
	}
	if at, ok := m["at"].(map[string]any); ok {
		f = append(f, "at=("+jsonStr(at, "x")+","+jsonStr(at, "y")+")")
	}
	if to, ok := m["to"].(map[string]any); ok {
		f = append(f, "to=("+jsonStr(to, "x")+","+jsonStr(to, "y")+")")
	}
	for _, k := range []string{"x", "y", "dx", "dy", "delta_x", "delta_y", "ms", "duration_ms", "button", "name", "amount"} {
		if v, ok := m[k]; ok && v != nil {
			if s := jsonStr(m, k); s != "" {
				f = append(f, k+"="+s)
			}
		}
	}
	if len(f) == 0 {
		return act
	}
	return act + "(" + strings.Join(f, ", ") + ")"
}

func sanitizeActionDetail(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k == "actor" || k == "data" {
			continue // 実行者情報は server 側で別途確定済み、data は file_write の base64 本文
		}
		switch x := v.(type) {
		case string:
			out[k] = clipText(x, 4000)
		case []any:
			arr := make([]any, 0, len(x))
			for _, e := range x {
				if em, ok := e.(map[string]any); ok {
					cp := make(map[string]any, len(em))
					for ek, ev := range em {
						if es, ok := ev.(string); ok {
							cp[ek] = clipText(es, 1000)
						} else {
							cp[ek] = ev
						}
					}
					arr = append(arr, cp)
				} else {
					arr = append(arr, e)
				}
			}
			out[k] = arr
		default:
			out[k] = v
		}
	}
	return out
}

// describeJobPayload は jobs.args (jobArgs JSON) から、人間が読める
// command / payload_summary / action_detail を作る。秘密値は含まれない
// (DB に入っているのはコマンド文字列か入力アクションだけ)。
func describeJobPayload(kind, rawArgs string) (command, payloadSummary string, actionDetail any) {
	args := parseJobArgs(rawArgs)
	if len(args) == 0 {
		return "", jobKindLabel(kind), nil
	}
	switch kind {
	case "command":
		cmd := jsonStr(args, "command")
		cwd := jsonStr(args, "cwd")
		elevated, _ := args["elevated"].(bool)
		command = cmd
		s := "コマンド実行"
		if elevated {
			s = "管理者コマンド実行"
		}
		if cwd != "" {
			s += " (cwd: " + oneLine(cwd) + ")"
		}
		detail := map[string]any{"kind": "command", "command": cmd}
		if cwd != "" {
			detail["cwd"] = cwd
		}
		if elevated {
			detail["elevated"] = true
		}
		return command, s, detail
	case "input", "window_state":
		detail := sanitizeActionDetail(args)
		win := jsonStr(args, "window_id")
		if arr, ok := args["actions"].([]any); ok && len(arr) > 0 {
			parts := make([]string, 0, len(arr))
			for _, e := range arr {
				if em, ok := e.(map[string]any); ok {
					parts = append(parts, describeActionItem(em))
				}
			}
			s := fmt.Sprintf("%d件の入力アクション: %s", len(arr), strings.Join(parts, " → "))
			if win != "" && kind == "input" {
				s = "window " + win + ": " + s
			}
			return "", clipText(s, 600), detail
		}
		s := describeActionItem(args)
		if win != "" {
			s = "window " + win + ": " + s
		}
		return "", clipText(s, 600), detail
	case "windows":
		return "", "ウィンドウ一覧", detailOrNil(args)
	case "screenshot":
		return "", "画面撮影: " + jsonStr(args, "window_id"), detailOrNil(args)
	case "window_elements":
		return "", "UI要素ツリー取得: " + jsonStr(args, "window_id"), detailOrNil(args)
	case "clipboard_get":
		return "", "クリップボード取得", detailOrNil(args)
	case "clipboard_set":
		txt := jsonStr(args, "text")
		d := map[string]any{"text": clipText(txt, 2000)}
		return "", fmt.Sprintf("クリップボード設定 (%d文字)", utf8.RuneCountInString(txt)), d
	case "file_read", "file_delete":
		p := jsonStr(args, "path")
		label := "ファイル読取: "
		if kind == "file_delete" {
			label = "ファイル削除: "
		}
		return "", label + p, map[string]any{"path": p}
	case "file_write":
		p := jsonStr(args, "path")
		return "", "ファイル書込: " + p, map[string]any{"path": p, "if_match": jsonStr(args, "if_match")}
	case "file_push", "file_pull":
		return "", "ファイル転送: " + jsonStr(args, "path") + " " + jsonStr(args, "name"), map[string]any{"path": jsonStr(args, "path"), "name": jsonStr(args, "name"), "file_id": jsonStr(args, "file_id")}
	default:
		return "", jobKindLabel(kind), detailOrNil(args)
	}
}

func detailOrNil(args map[string]any) any {
	if len(args) == 0 {
		return nil
	}
	return sanitizeActionDetail(args)
}

// applyJobPayload はジョブ/承認の map に command / payload_summary / action_detail / cwd / elevated を付ける。
func applyJobPayload(m map[string]any, kind, rawArgs string) {
	cmd, ps, detail := describeJobPayload(kind, rawArgs)
	if cmd != "" {
		m["command"] = cmd
	}
	if ps != "" {
		m["payload_summary"] = ps
	}
	if detail != nil {
		m["action_detail"] = detail
	}
	args := parseJobArgs(rawArgs)
	if len(args) > 0 {
		if cwd := jsonStr(args, "cwd"); cwd != "" {
			m["cwd"] = cwd
		}
		if el, ok := args["elevated"].(bool); ok {
			m["elevated"] = el
		}
	}
}

func jobKindLabel(kind string) string {
	switch kind {
	case "command":
		return "コマンド実行"
	case "input":
		return "画面入力"
	case "window_state":
		return "ウィンドウ操作"
	case "screenshot":
		return "画面撮影"
	case "windows":
		return "ウィンドウ一覧"
	case "file_read":
		return "ファイル読取"
	case "file_write":
		return "ファイル書込"
	case "file_delete":
		return "ファイル削除"
	case "file_push", "file_pull":
		return "ファイル転送"
	case "clipboard_get":
		return "クリップボード取得"
	case "clipboard_set":
		return "クリップボード設定"
	case "window_elements":
		return "UI要素ツリー取得"
	default:
		return kind
	}
}

// parseCallDetailRef は呼び出しの detail_ref (mail:<id> / board:<thread>/<post> /
// remind:<callid> / 承認ID / 生のID / 自由文) から参照キーを取り出す。
func parseCallDetailRef(kind, detailRef string) []refKey {
	s := strings.TrimSpace(detailRef)
	if s == "" {
		return nil
	}
	if t, rest, ok := strings.Cut(s, ":"); ok && !strings.ContainsAny(t, " /") {
		switch t {
		case "mail":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"mail", rest}}
			}
		case "board":
			thread, post, isPost := strings.Cut(rest, "/")
			var keys []refKey
			if thread != "" && !strings.ContainsAny(thread, " ") {
				keys = append(keys, refKey{"board_thread", thread})
			}
			if isPost && post != "" && !strings.ContainsAny(post, " ") {
				keys = append(keys, refKey{"board_post", post})
			}
			return keys
		case "remind":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"call", rest}}
			}
		case "approval":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"approval", rest}}
			}
		case "job":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"job", rest}}
			}
		case "stop":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"stop", rest}}
			}
		case "file":
			if rest != "" && !strings.ContainsAny(rest, " /") {
				return []refKey{{"file", rest}}
			}
		}
	}
	// 自由文ではなく不透明なID1語なら、呼び出し種別から推定して照合する
	if strings.ContainsAny(s, " \t\n/") || utf8.RuneCountInString(s) > 128 {
		return nil
	}
	switch kind {
	case "approval":
		return []refKey{{"approval", s}}
	case "mail":
		return []refKey{{"mail", s}}
	case "board":
		return []refKey{{"board_thread", s}}
	}
	return []refKey{{"auto", s}}
}

func (h *Hub) resolveCallDetailRefs(kind, detailRef string) []resolvedRef {
	keys := parseCallDetailRef(kind, detailRef)
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 && keys[0].Type == "auto" {
		m := h.resolveAutoRefs([]string{keys[0].ID})
		if r, ok := m[keys[0].ID]; ok {
			return []resolvedRef{r}
		}
		return nil
	}
	m := h.resolveRefKeys(keys)
	out := make([]resolvedRef, 0, len(keys))
	for _, k := range keys {
		if r, ok := m.lookup(k.Type, k.ID); ok {
			out = append(out, r)
		}
	}
	return out
}

func refTargetObject(r resolvedRef) map[string]any {
	return map[string]any{"type": r.Type, "id": r.ID, "route": r.Route, "exists": r.Exists}
}

func batchPrincipalNames(h *Hub, ids []string) map[string]string {
	out := map[string]string{}
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return out
	}
	rows, err := h.db.Query(`SELECT id,name FROM principals WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...)
	if err != nil {
		return out
	}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	rows.Close()
	return out
}

func batchPrincipalKinds(h *Hub, ids []string) map[string][2]string {
	out := map[string][2]string{}
	ids = uniqueNonEmpty(ids)
	if len(ids) == 0 {
		return out
	}
	rows, err := h.db.Query(`SELECT id,name,kind FROM principals WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...)
	if err != nil {
		return out
	}
	for rows.Next() {
		var id, name, kind string
		if rows.Scan(&id, &name, &kind) == nil {
			out[id] = [2]string{name, kind}
		}
	}
	rows.Close()
	return out
}

// isReadOnlyAuditAction は閲覧系 (読み取り専用) の監査アクションか判定する。
// 監査 DB への記録は残しつつ、SSE への配信と UI の既定表示からは外す。
func isReadOnlyAuditAction(action string) bool {
	switch action {
	case "admin.badges", "admin.overview", "admin.dashboard", "admin.settings.read",
		"admin.events.open", "admin.audit.action-types", "admin.pairing.pending",
		"admin.screen.logs", "admin.screen.image", "admin.files.download":
		return true
	}
	if strings.HasPrefix(action, "admin.") {
		return strings.HasSuffix(action, ".list") || strings.HasSuffix(action, ".read")
	}
	return false
}
