// 外部AI(Gemini API の generateContent)。APIキーは環境変数で渡し、DBやログに残さない。
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const geminiURL = "https://generativelanguage.googleapis.com/v1beta/models/"

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func (h *Hub) createAITask(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Prompt, Model string
		Files         []string `json:"file_ids"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	switch h.Authorize(Access{Permission: "ai.invoke"}, s.Principal) {
	case Deny:
		return 0, nil, errForbid
	case NeedApproval:
		return 0, nil, fail(403, "approval_required", "外部AIの呼び出しは承認に未対応です")
	}
	if in.Model == "" {
		in.Model = h.GeminiModel
	}
	if h.GeminiKey == "" || in.Model == "" {
		return 0, nil, fail(503, "not_configured", "GEMINI_API_KEY かモデルが未設定です")
	}
	if in.Prompt == "" || !modelName.MatchString(in.Model) {
		return 0, nil, errBad
	}
	parts := []any{map[string]any{"text": in.Prompt}}
	var total int64
	for _, id := range in.Files {
		if !h.may(s, "file.read") {
			return 0, nil, errNotFound
		}
		u, e := h.readable(id, s)
		if e != nil {
			return 0, nil, e
		}
		if total += u.Size; total > h.setting("ai_file_max_bytes") {
			return 0, nil, fail(413, "too_large", "添付が大きすぎます")
		}
		data, err := os.ReadFile(h.filePath(id))
		if err != nil {
			return 0, nil, errInternal
		}
		kind, _, _ := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(u.Name)))
		switch {
		case strings.HasPrefix(kind, "image/") || strings.HasPrefix(kind, "audio/") || strings.HasPrefix(kind, "video/") || kind == "application/pdf":
			parts = append(parts, map[string]any{"inline_data": map[string]any{"mime_type": kind, "data": data}})
		case utf8.Valid(data):
			parts = append(parts, map[string]any{"text": "--- " + u.Name + " ---\n" + string(data)})
		default:
			return 0, nil, fail(415, "unsupported_file", "この形式は送れません: "+u.Name)
		}
	}
	body, err := json.Marshal(map[string]any{"contents": []any{map[string]any{"parts": parts}}})
	if err != nil {
		return 0, nil, errInternal
	}
	id := randString(16)
	res, err := h.db.Exec(`INSERT INTO ai_tasks(id,requester_id,state,request,created_at) SELECT ?,?,'running',?,?
		WHERE (SELECT count(*) FROM ai_tasks WHERE state='running')<?`, id, s.ID, in.Model, h.now().Unix(), h.setting("ai_concurrency"))
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(429, "busy", "実行中の依頼が上限です")
	}
	h.audit(s.ID, "ai.invoke", id, true, in.Model)
	go h.runAI(id, in.Model, body, h.seconds("ai_task_timeout_sec"))
	return 202, map[string]any{"task_id": id}, nil
}

func (h *Hub) callGemini(model string, body []byte, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", h.geminiBase+model+":generateContent", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("x-goog-api-key", h.GeminiKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errors.New("Gemini APIに接続できません")
	}
	defer res.Body.Close()
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct{ Text string }
			}
		}
		Error struct{ Message string }
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&out); err != nil {
		return "", errors.New("Gemini APIの応答が不正です")
	}
	if res.StatusCode != 200 {
		return "", errors.New(res.Status + " " + out.Error.Message)
	}
	var text strings.Builder
	for _, c := range out.Candidates {
		for _, p := range c.Content.Parts {
			text.WriteString(p.Text)
		}
		break
	}
	if text.Len() == 0 {
		return "", errors.New("本文のない応答です")
	}
	return text.String(), nil
}

func (h *Hub) runAI(id, model string, body []byte, timeout time.Duration) {
	text, err := h.callGemini(model, body, timeout)
	state := "succeeded"
	if err != nil {
		state, text = "failed", err.Error()
	}
	h.db.Exec(`UPDATE ai_tasks SET state=?,result=? WHERE id=?`, state, text, id)
}

func (h *Hub) getAITask(r *http.Request, s *session) (int, any, *apiError) {
	var requester, state, result string
	id := r.PathValue("id")
	err := h.db.QueryRow(`SELECT requester_id,state,coalesce(result,'') FROM ai_tasks WHERE id=?`, id).Scan(&requester, &state, &result)
	if err != nil || (requester != s.ID && s.Kind != "admin") {
		return 0, nil, errNotFound
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	out := map[string]any{"task_id": id, "state": state}
	if state == "succeeded" {
		out["result"] = result
	} else if state == "failed" {
		out["error"] = result
	}
	return 200, out, nil
}
