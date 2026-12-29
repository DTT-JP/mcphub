// MCP 2026-07-28 の resources/*（resources/list, resources/read, resources/templates/list）。
// subscriptions/listen が通知するリソース（mcphub://mail / files / board / jobs/{id}）と
// テンプレート（jobs / files / guides / devices / ai/models）を、呼び出し元の権限の範囲だけで読めるようにする。
package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

type mcpResource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type mcpResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type mcpFailure struct {
	code int
	msg  string
}

var (
	mcpNotFound  = &mcpFailure{-32002, "resource not found"}
	mcpBadParams = &mcpFailure{-32602, "invalid params"}
	mcpInternal  = &mcpFailure{-32603, "internal error"}
)

// mcpResourceTemplates は resources/templates/list が返すテンプレート定義。
// 引数名は completion/complete（#74）の候補補完と対応する。
var mcpResourceTemplates = []mcpResourceTemplate{
	{URITemplate: "mcphub://jobs/{id}", Name: "job", Title: "ジョブ", Description: "自分が依頼したジョブの状態と出力", MimeType: "application/json"},
	{URITemplate: "mcphub://files/{file_id}", Name: "file", Title: "共有ファイル", Description: "読める共有ファイルのメタ情報", MimeType: "application/json"},
	{URITemplate: "mcphub://guides/{guide_id}", Name: "guide", Title: "使い方ガイド", Description: "使い方ガイドの本文", MimeType: "text/markdown"},
	{URITemplate: "mcphub://devices/{device_id}", Name: "device", Title: "端末", Description: "端末の状態・表札・ケイパビリティ", MimeType: "application/json"},
	{URITemplate: "mcphub://ai/models/{model}", Name: "model", Title: "外部AIモデル", Description: "外部AI（Gemini）モデルの情報", MimeType: "application/json"},
}

func (h *Hub) mcpResourceTemplatesList() map[string]any {
	return map[string]any{"resourceTemplates": mcpResourceTemplates}
}

// mcpResourcesList は呼び出し元が実際に読める具体リソースだけを一覧へ載せる。
// 権限のない系統は一覧にも出さない（存在を漏らさない）。
func (h *Hub) mcpResourcesList(s *session) map[string]any {
	res := []mcpResource{}
	if !h.Active(s.Principal) {
		return map[string]any{"resources": res}
	}
	if h.decide(s.Principal, Access{Permission: "mail.use"}) == Allow {
		res = append(res, mcpResource{
			URI: resMail, Name: "mail", Title: "メール受信箱",
			Description: "自分宛のメール一覧（直近50件・JSON）", MimeType: "application/json",
		})
	}
	if h.decide(s.Principal, Access{Permission: "file.read"}) == Allow {
		res = append(res, mcpResource{
			URI: resFiles, Name: "files", Title: "共有ファイル一覧",
			Description: "共有ファイルの一覧（最新版・JSON）", MimeType: "application/json",
		})
	}
	res = append(res, mcpResource{
		URI: resBoard, Name: "board", Title: "掲示板",
		Description: "掲示板スレッド一覧（JSON）", MimeType: "application/json",
	})
	// 自分が依頼したジョブは mcphub://jobs/{id} として読める（最大50件）。
	rows, err := h.db.Query(`SELECT id,kind,state,coalesce(detail,''),created_at FROM jobs
		WHERE requester_id=? ORDER BY created_at DESC LIMIT 50`, s.ID)
	if err == nil {
		for rows.Next() {
			var id, kind, state, detail string
			var at int64
			if rows.Scan(&id, &kind, &state, &detail, &at) != nil {
				continue
			}
			desc := "状態: " + state + " / 種類: " + kind
			if detail != "" {
				desc += " / " + excerptText(oneLine(detail), 80)
			}
			res = append(res, mcpResource{
				URI: resJobsPfx + url.PathEscape(id), Name: "job:" + id, Title: "ジョブ " + id,
				Description: desc, MimeType: "application/json",
			})
		}
		rows.Close()
	}
	return map[string]any{"resources": res}
}

// mcpInvokeREST は resources/read の内部で既存の REST ハンドラを同じ認証で通す。
func mcpInvokeREST(api http.Handler, r *http.Request, method, path string) (int, []byte) {
	req, err := http.NewRequestWithContext(r.Context(), method, path, nil)
	if err != nil {
		return 400, nil
	}
	for _, k := range []string{"Authorization", "CF-Connecting-IP"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	req.RemoteAddr = r.RemoteAddr
	w := &recorder{head: http.Header{}, status: 200}
	api.ServeHTTP(w, req)
	return w.status, w.body.Bytes()
}

func jsonResourceContent(uri, mime, text string) map[string]any {
	return map[string]any{"contents": []any{map[string]any{
		"uri": uri, "mimeType": mime, "text": text,
	}}}
}

// mcpResourceRead は URI を解いて、権限を確認したうえで内容を返す。
// 存在しない・権限がない場合は同じ -32002 を返し、権限外リソースの存在を漏らさない。
func (h *Hub) mcpResourceRead(api http.Handler, r *http.Request, s *session, uri string) (map[string]any, *mcpFailure) {
	if uri == "" || len(uri) > 512 {
		return nil, mcpBadParams
	}
	if !h.Active(s.Principal) {
		return nil, mcpNotFound
	}
	switch {
	case uri == resMail:
		if h.decide(s.Principal, Access{Permission: "mail.use"}) != Allow {
			return nil, mcpNotFound
		}
		status, body := mcpInvokeREST(api, r, "GET", "/api/v1/mail")
		if status >= 400 {
			return nil, resourceRESTFailure(status)
		}
		return jsonResourceContent(uri, "application/json", string(body)), nil
	case uri == resFiles:
		if h.decide(s.Principal, Access{Permission: "file.read"}) != Allow {
			return nil, mcpNotFound
		}
		status, body := mcpInvokeREST(api, r, "GET", "/api/v1/files")
		if status >= 400 {
			return nil, resourceRESTFailure(status)
		}
		return jsonResourceContent(uri, "application/json", string(body)), nil
	case uri == resBoard:
		status, body := mcpInvokeREST(api, r, "GET", "/api/v1/board/threads")
		if status >= 400 {
			return nil, resourceRESTFailure(status)
		}
		return jsonResourceContent(uri, "application/json", string(body)), nil
	case strings.HasPrefix(uri, resJobsPfx):
		id := strings.TrimPrefix(uri, resJobsPfx)
		if !validResourceArg(id) {
			return nil, mcpBadParams
		}
		var requester string
		if h.db.QueryRow(`SELECT requester_id FROM jobs WHERE id=?`, id).Scan(&requester) != nil {
			return nil, mcpNotFound
		}
		if requester != s.ID && s.Kind != "admin" {
			return nil, mcpNotFound
		}
		status, body := mcpInvokeREST(api, r, "GET", "/api/v1/jobs/"+url.PathEscape(id))
		if status >= 400 {
			return nil, resourceRESTFailure(status)
		}
		return jsonResourceContent(uri, "application/json", string(body)), nil
	case strings.HasPrefix(uri, "mcphub://files/"):
		return h.mcpReadFileTemplate(s, uri, strings.TrimPrefix(uri, "mcphub://files/"))
	case strings.HasPrefix(uri, "mcphub://guides/"):
		return h.mcpReadGuideTemplate(uri, strings.TrimPrefix(uri, "mcphub://guides/"))
	case strings.HasPrefix(uri, "mcphub://devices/"):
		return h.mcpReadDeviceTemplate(s, uri, strings.TrimPrefix(uri, "mcphub://devices/"))
	case strings.HasPrefix(uri, "mcphub://ai/models/"):
		return h.mcpReadModelTemplate(s, uri, strings.TrimPrefix(uri, "mcphub://ai/models/"))
	}
	return nil, mcpBadParams
}

func resourceRESTFailure(status int) *mcpFailure {
	if status >= 500 {
		return mcpInternal
	}
	return mcpNotFound
}

// validResourceArg はテンプレート引数として安全な1語（スラッシュ・クエリ・制御文字なし）かを確認する。
func validResourceArg(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	if strings.ContainsAny(v, "/?#& \t\r\n") {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func (h *Hub) mcpReadFileTemplate(s *session, uri, id string) (map[string]any, *mcpFailure) {
	if !validResourceArg(id) {
		return nil, mcpBadParams
	}
	u, e := h.readable(id, s)
	if e != nil {
		return nil, mcpNotFound
	}
	var ver int64
	var isLatest bool
	var logical string
	_ = h.db.QueryRow(`SELECT coalesce(version,1),coalesce(is_latest,1),coalesce(logical_id,id) FROM files WHERE id=?`, id).Scan(&ver, &isLatest, &logical)
	meta := map[string]any{
		"id": u.ID, "owner_id": u.Owner, "name": u.Name, "size": u.Size, "sha256": u.SHA,
		"created_at": rfc(u.Create), "complete": u.Complete, "logical_id": logical, "version": ver, "is_latest": isLatest,
	}
	b, _ := json.Marshal(meta)
	return jsonResourceContent(uri, "application/json", string(b)), nil
}

func (h *Hub) mcpReadGuideTemplate(uri, id string) (map[string]any, *mcpFailure) {
	if !validResourceArg(id) {
		return nil, mcpBadParams
	}
	g, err := h.loadGuide(id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, mcpNotFound
	}
	if err != nil {
		return nil, mcpInternal
	}
	return map[string]any{"contents": []any{map[string]any{
		"uri": uri, "mimeType": "text/markdown", "text": g.Body,
	}}}, nil
}

func (h *Hub) mcpReadDeviceTemplate(s *session, uri, id string) (map[string]any, *mcpFailure) {
	if !validResourceArg(id) {
		return nil, mcpBadParams
	}
	if h.decide(s.Principal, Access{Permission: "device.view", DeviceID: id}) != Allow {
		return nil, mcpNotFound
	}
	all, err := h.loadDeviceRecords()
	if err != nil {
		return nil, mcpInternal
	}
	var rec *deviceRecord
	for i := range all {
		if all[i].ID == id {
			rec = &all[i]
			break
		}
	}
	if rec == nil {
		return nil, mcpNotFound
	}
	items := h.deviceItems([]deviceRecord{*rec}, s.Principal)
	if len(items) == 0 {
		return nil, mcpNotFound
	}
	b, _ := json.Marshal(items[0])
	return jsonResourceContent(uri, "application/json", string(b)), nil
}

func (h *Hub) mcpReadModelTemplate(s *session, uri, id string) (map[string]any, *mcpFailure) {
	if !validResourceArg(id) {
		return nil, mcpBadParams
	}
	if h.decide(s.Principal, Access{Permission: "ai.invoke"}) != Allow {
		return nil, mcpNotFound
	}
	info := h.aiModelMetadata(id)
	if info == nil {
		return nil, mcpNotFound
	}
	b, _ := json.Marshal(info)
	return jsonResourceContent(uri, "application/json", string(b)), nil
}

// aiModelMetadata は既定・代替・取得済みキャッシュからモデル情報を1件返す（外部 API は呼ばない）。
func (h *Hub) aiModelMetadata(id string) map[string]any {
	thinking := false
	found := false
	isDefault := id == h.GeminiModel
	isFallback := false
	for _, f := range h.GeminiFallbackModels {
		if f == id {
			isFallback = true
		}
	}
	h.aiMu.Lock()
	for _, m := range h.aiModelsCache {
		if m.ID == id {
			thinking = m.Thinking
			found = true
			break
		}
	}
	h.aiMu.Unlock()
	if !found && !isDefault && !isFallback {
		return nil
	}
	return map[string]any{
		"id": id, "default": isDefault, "fallback": isFallback, "thinking": thinking,
	}
}
