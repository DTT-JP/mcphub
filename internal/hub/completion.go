// MCP 2026-07-28 の completion/complete（候補補完）。
// ref/prompt（guides のプロンプト引数）と ref/resource（resource template の引数）に対して、
// 呼び出し元の権限の範囲で見える候補だけを返す。権限外のIDは絶対に返さない。
package hub

import (
	"database/sql"
	"errors"
	"sort"
	"strings"
)

const maxCompletionValues = 100

// resourceTemplateArg は各 resource template が受け取る引数名（1テンプレート1引数）。
var resourceTemplateArg = map[string]string{
	"mcphub://jobs/{id}":           "id",
	"mcphub://files/{file_id}":     "file_id",
	"mcphub://guides/{guide_id}":   "guide_id",
	"mcphub://devices/{device_id}": "device_id",
	"mcphub://ai/models/{model}":   "model",
}

// mcpComplete は completion/complete の本体。
func (h *Hub) mcpComplete(s *session, refType, refName, refURI, argName, argValue string) (map[string]any, *mcpFailure) {
	empty := func() map[string]any {
		return map[string]any{"completion": map[string]any{"values": []string{}, "total": 0, "hasMore": false}}
	}
	if refType != "ref/prompt" && refType != "ref/resource" {
		return nil, mcpBadParams
	}
	if argName == "" {
		return nil, mcpBadParams
	}
	if !h.Active(s.Principal) {
		return empty(), nil
	}

	var candidates []string
	switch refType {
	case "ref/prompt":
		if !validGuideID(refName) {
			return nil, mcpBadParams
		}
		if _, err := h.loadGuide(refName); errors.Is(err, sql.ErrNoRows) {
			return nil, mcpBadParams
		} else if err != nil {
			return nil, mcpInternal
		}
		// guides のプロンプト引数は goal だけ。自由文なので候補は無い。
		if argName != "goal" {
			return nil, mcpBadParams
		}
		return empty(), nil
	case "ref/resource":
		wantArg, ok := resourceTemplateArg[refURI]
		if !ok || argName != wantArg {
			return nil, mcpBadParams
		}
		switch wantArg {
		case "id":
			candidates = h.completionJobIDs(s)
		case "file_id":
			candidates = h.completionFileIDs(s)
		case "guide_id":
			candidates = h.completionGuideIDs()
		case "device_id":
			candidates = h.completionDeviceIDs(s)
		case "model":
			candidates = h.completionModelIDs(s)
		}
	}

	vals, total := filterCompletion(candidates, argValue)
	hasMore := total > len(vals)
	return map[string]any{"completion": map[string]any{
		"values":  vals,
		"total":   total,
		"hasMore": hasMore,
	}}, nil
}

// filterCompletion は大文字小文字を無視した前方一致で絞り、最大100件に切り詰める。
// total は切り詰める前の一致件数。
func filterCompletion(candidates []string, prefix string) ([]string, int) {
	pref := strings.ToLower(strings.TrimSpace(prefix))
	matched := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if pref == "" || strings.HasPrefix(strings.ToLower(c), pref) {
			matched = append(matched, c)
		}
	}
	total := len(matched)
	if len(matched) > maxCompletionValues {
		matched = matched[:maxCompletionValues]
	}
	if matched == nil {
		matched = []string{}
	}
	return matched, total
}

// completionJobIDs は自分が依頼したジョブID（新しい順・最大500件）。他人のジョブは返さない。
func (h *Hub) completionJobIDs(s *session) []string {
	rows, err := h.db.Query(`SELECT id FROM jobs WHERE requester_id=? ORDER BY created_at DESC, id DESC LIMIT 500`, s.ID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// completionFileIDs は呼び出し元が読める共有ファイルID（最新版・新しい順）。
// file.read が許可なら全ファイル、そうでなければ自分が添付を受け取ったファイルだけ。
func (h *Hub) completionFileIDs(s *session) []string {
	out := []string{}
	if h.decide(s.Principal, Access{Permission: "file.read"}) == Allow {
		rows, err := h.db.Query(`SELECT id FROM files WHERE complete=1 AND coalesce(is_latest,1)=1 ORDER BY created_at DESC, id DESC LIMIT 500`)
		if err != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				out = append(out, id)
			}
		}
		return out
	}
	// file.read なし: 添付を受け取った相手だけ（received と同じく停止・拒否も効かせる）。
	// DB は接続1本なので、rows を閉じてから received を確認する。
	rows, err := h.db.Query(`SELECT DISTINCT f.id FROM mail_attachments a
		JOIN mail_recipients r ON r.mail_id=a.mail_id
		JOIN files f ON f.id=a.file_id
		WHERE r.principal_id=? AND f.complete=1 AND coalesce(f.is_latest,1)=1
		ORDER BY f.created_at DESC, f.id DESC LIMIT 500`, s.ID)
	if err != nil {
		return out
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if h.received(s.Principal, id) {
			out = append(out, id)
		}
	}
	return out
}

// completionGuideIDs は guides のID（表示順）。
func (h *Hub) completionGuideIDs() []string {
	rows, err := h.queryGuides()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(rows))
	for _, g := range rows {
		out = append(out, g.ID)
	}
	return out
}

// completionDeviceIDs は device.view で見える端末IDだけを返す。
func (h *Hub) completionDeviceIDs(s *session) []string {
	records, err := h.loadDeviceRecords()
	if err != nil {
		return nil
	}
	out := []string{}
	for _, d := range records {
		if h.decide(s.Principal, Access{Permission: "device.view", DeviceID: d.ID}) == Allow {
			out = append(out, d.ID)
		}
	}
	return out
}

// completionModelIDs は ai.invoke が許可されているときだけ、設定済み・取得済みのモデルIDを返す。
// 外部APIは呼ばない。
func (h *Hub) completionModelIDs(s *session) []string {
	if h.decide(s.Principal, Access{Permission: "ai.invoke"}) != Allow {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	add(h.GeminiModel)
	for _, m := range h.GeminiFallbackModels {
		add(m)
	}
	h.aiMu.Lock()
	cached := make([]string, 0, len(h.aiModelsCache))
	for _, m := range h.aiModelsCache {
		cached = append(cached, m.ID)
	}
	h.aiMu.Unlock()
	sort.Strings(cached)
	for _, id := range cached {
		add(id)
	}
	return out
}
