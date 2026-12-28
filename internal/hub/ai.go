// 外部AI(Gemini API の generateContent)。APIキーは環境変数で渡し、DBやログに残さない。
package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const geminiURL = "https://generativelanguage.googleapis.com/v1beta/models/"

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

var thinkingLevels = []string{"minimal", "low", "medium", "high"}

type aiModelInfo struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Thinking bool   `json:"thinking"`
}

func (h *Hub) modelsEndpoint() string {
	base := strings.TrimSuffix(h.geminiBase, "/")
	return base
}

func (h *Hub) fetchGeminiModels(ctx context.Context) ([]aiModelInfo, error) {
	if h.GeminiKey == "" {
		return nil, errors.New("GEMINI_API_KEY が未設定です")
	}
	h.aiMu.Lock()
	if len(h.aiModelsCache) > 0 && h.now().Sub(h.aiModelsAt) < h.seconds("ai_models_cache_sec") {
		cp := make([]aiModelInfo, len(h.aiModelsCache))
		copy(cp, h.aiModelsCache)
		h.aiMu.Unlock()
		return cp, nil
	}
	h.aiMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.modelsEndpoint(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", h.GeminiKey)
	client := &http.Client{Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Gemini モデル一覧に接続できません")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("Gemini モデル一覧の取得に失敗しました (%d)", res.StatusCode)
	}
	var out struct {
		Models []struct {
			Name                       string   `json:"name"`
			DisplayName                string   `json:"displayName"`
			SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
			Thinking                   bool     `json:"thinking"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&out); err != nil {
		return nil, errors.New("Gemini モデル一覧の応答が不正です")
	}
	list := []aiModelInfo{}
	for _, m := range out.Models {
		if !slices.Contains(m.SupportedGenerationMethods, "generateContent") {
			continue
		}
		id := strings.TrimPrefix(m.Name, "models/")
		if !modelName.MatchString(id) {
			continue
		}
		list = append(list, aiModelInfo{
			ID:       id,
			Name:     m.DisplayName,
			Thinking: m.Thinking,
		})
	}
	h.aiMu.Lock()
	h.aiModelsCache = list
	h.aiModelsAt = h.now()
	h.aiMu.Unlock()
	return list, nil
}

func (h *Hub) listAIModels(r *http.Request, s *session) (int, any, *apiError) {
	if h.Authorize(Access{Permission: "ai.invoke"}, s.Principal) != Allow {
		return 0, nil, errForbid
	}
	if h.GeminiKey == "" {
		return 0, nil, fail(503, "not_configured", "GEMINI_API_KEY が未設定です")
	}
	models, err := h.fetchGeminiModels(r.Context())
	if err != nil {
		return 0, nil, fail(502, "upstream_error", err.Error())
	}
	return 200, map[string]any{"default_model": h.GeminiModel, "fallback_models": h.GeminiFallbackModels, "items": models}, nil
}

func (h *Hub) modelSupportsThinking(models []aiModelInfo, id string) bool {
	for _, m := range models {
		if m.ID == id {
			return m.Thinking
		}
	}
	return false
}

func (h *Hub) createAITask(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Prompt         string   `json:"prompt"`
		Model          string   `json:"model"`
		Purpose        string   `json:"purpose"`
		ThinkingLevel  string   `json:"thinking_level"`
		ThinkingBudget *int64   `json:"thinking_budget"`
		Files          []string `json:"file_ids"`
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
	if utf8.RuneCountInString(in.Purpose) > 200 || strings.IndexFunc(in.Purpose, unicode.IsControl) >= 0 {
		return 0, nil, errBad
	}
	if len(in.Files) > 20 {
		return 0, nil, fail(400, "bad_request", "添付ファイルが多すぎます (最大20件)")
	}
	if in.ThinkingLevel != "" && !slices.Contains(thinkingLevels, strings.ToLower(in.ThinkingLevel)) {
		return 0, nil, errBad
	}
	if in.ThinkingBudget != nil && (*in.ThinkingBudget < 0 || *in.ThinkingBudget > 65536) {
		return 0, nil, errBad
	}
	parts := []any{map[string]any{"text": in.Prompt}}
	if len(in.Files) > 0 && !h.may(s, "file.read") {
		return 0, nil, errNotFound
	}
	files := slices.Clone(in.Files)
	slices.Sort(files)
	files = slices.Compact(files)
	var total int64
	for _, id := range files {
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
	candidates := []string{in.Model}
	for _, fb := range h.GeminiFallbackModels {
		if fb != "" && fb != in.Model && modelName.MatchString(fb) && !slices.Contains(candidates, fb) {
			candidates = append(candidates, fb)
		}
	}
	id := randString(16)
	now := h.now().Unix()
	cutoff := h.now().Add(-24 * time.Hour).Unix()
	budget := h.setting("ai_daily_token_budget")
	reserve := h.setting("ai_reserve_tokens_per_task")
	maxConc := h.setting("ai_concurrency")
	if budget > 0 && reserve > budget {
		reserve = budget
	}
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if budget > 0 {
		var used int64
		if err := tx.QueryRow(`SELECT coalesce(sum(total_tokens),0) FROM ai_token_usage WHERE principal_id=? AND at>?`,
			s.ID, cutoff).Scan(&used); err != nil {
			return 0, nil, errInternal
		}
		if used+reserve > budget {
			_ = tx.Rollback()
			h.audit(s.ID, "ai.invoke", "", false, "budget_exceeded")
			return 0, nil, fail(429, "budget_exceeded", "外部AIのトークン予算上限に達しました")
		}
	}
	res, err := tx.Exec(`INSERT INTO ai_tasks(id,requester_id,state,request,created_at) SELECT ?,?,'running',?,?
		WHERE (SELECT count(*) FROM ai_tasks WHERE state='running')<?`, id, s.ID, in.Model, now, maxConc)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, fail(429, "busy", "実行中の依頼が上限です")
	}
	if budget > 0 && reserve > 0 {
		if _, err := tx.Exec(`INSERT INTO ai_token_usage(principal_id,model,total_tokens,at) VALUES(?,?,?,?)`,
			s.ID, "reserved:"+id, reserve, now); err != nil {
			return 0, nil, errInternal
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, errInternal
	}
	thinkLabel := strings.ToLower(in.ThinkingLevel)
	if in.ThinkingBudget != nil {
		thinkLabel = fmt.Sprintf("budget=%d", *in.ThinkingBudget)
	}
	h.audit(s.ID, "ai.invoke", id, true, fmt.Sprintf("model=%s think=%s purpose=%s", in.Model, thinkLabel, in.Purpose))
	h.publishDomainEvent("ai_task", id, "running")
	go h.runAI(id, s.ID, candidates, parts, strings.ToLower(in.ThinkingLevel), in.ThinkingBudget, h.seconds("ai_task_timeout_sec"))
	return 202, map[string]any{"task_id": id, "model": in.Model}, nil
}

type geminiUsage struct {
	PromptTokens     int64
	CandidatesTokens int64
	ThoughtsTokens   int64
	TotalTokens      int64
}

func (h *Hub) callGemini(ctx context.Context, model string, body []byte) (string, geminiUsage, error) {
	var usage geminiUsage
	req, err := http.NewRequestWithContext(ctx, "POST", h.geminiBase+model+":generateContent", bytes.NewReader(body))
	if err != nil {
		return "", usage, err
	}
	req.Header.Set("x-goog-api-key", h.GeminiKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", usage, errors.New("Gemini APIに接続できません")
	}
	defer res.Body.Close()
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct{ Text string }
			}
		}
		UsageMetadata struct {
			PromptTokenCount     int64 `json:"promptTokenCount"`
			CandidatesTokenCount int64 `json:"candidatesTokenCount"`
			ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
			TotalTokenCount      int64 `json:"totalTokenCount"`
		} `json:"usageMetadata"`
		Error struct{ Message string }
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&out); err != nil {
		return "", usage, errors.New("Gemini APIの応答が不正です")
	}
	usage = geminiUsage{
		PromptTokens:     out.UsageMetadata.PromptTokenCount,
		CandidatesTokens: out.UsageMetadata.CandidatesTokenCount,
		ThoughtsTokens:   out.UsageMetadata.ThoughtsTokenCount,
		TotalTokens:      out.UsageMetadata.TotalTokenCount,
	}
	if res.StatusCode != 200 {
		return "", usage, errors.New(res.Status + " " + out.Error.Message)
	}
	var text strings.Builder
	for _, c := range out.Candidates {
		for _, p := range c.Content.Parts {
			text.WriteString(p.Text)
		}
		break
	}
	if text.Len() == 0 {
		return "", usage, errors.New("本文のない応答です")
	}
	return text.String(), usage, nil
}

func (h *Hub) runAI(id, requester string, candidates []string, parts []any, thinkLevel string, thinkBudget *int64, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	h.aiMu.Lock()
	h.aiCancels[id] = cancel
	h.aiMu.Unlock()
	defer func() {
		_, _ = h.db.Exec(`DELETE FROM ai_token_usage WHERE principal_id=? AND model=?`, requester, "reserved:"+id)
		h.aiMu.Lock()
		delete(h.aiCancels, id)
		h.aiMu.Unlock()
		cancel()
	}()

	var models []aiModelInfo
	if thinkLevel != "" || thinkBudget != nil {
		models, _ = h.fetchGeminiModels(ctx)
	}

	var text string
	var usage geminiUsage
	var usedModel string
	var lastErr error
	for _, model := range candidates {
		payload := map[string]any{"contents": []any{map[string]any{"parts": parts}}}
		if (thinkLevel != "" || thinkBudget != nil) && h.modelSupportsThinking(models, model) {
			tc := map[string]any{}
			if thinkLevel != "" {
				tc["thinkingLevel"] = thinkLevel
			}
			if thinkBudget != nil {
				tc["thinkingBudget"] = *thinkBudget
			}
			payload["generationConfig"] = map[string]any{"thinkingConfig": tc}
		}
		body, err := json.Marshal(payload)
		if err != nil {
			lastErr = err
			continue
		}
		text, usage, lastErr = h.callGemini(ctx, model, body)
		usedModel = model
		if usage.TotalTokens > 0 {
			h.db.Exec(`INSERT INTO ai_token_usage(principal_id,model,total_tokens,at) VALUES(?,?,?,?)`,
				requester, model, usage.TotalTokens, h.now().Unix())
		}
		if lastErr == nil || ctx.Err() != nil {
			break
		}
	}

	state := "succeeded"
	if ctx.Err() == context.Canceled {
		state, text = "cancelled", "管理者により中止されました"
	} else if lastErr != nil {
		state, text = "failed", lastErr.Error()
	}
	h.db.Exec(`UPDATE ai_tasks SET state=?,result=?,request=? WHERE id=? AND state='running'`, state, text, usedModel, id)
	h.audit(requester, "ai.complete", id, state == "succeeded",
		fmt.Sprintf("model=%s state=%s tokens=%d", usedModel, state, usage.TotalTokens))
	h.publishDomainEvent("ai_task", id, state)
}

func (h *Hub) cancelAITask(id string) bool {
	h.aiMu.Lock()
	cancel, ok := h.aiCancels[id]
	h.aiMu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (h *Hub) getAITask(r *http.Request, s *session) (int, any, *apiError) {
	var requester, state, result, model string
	id := r.PathValue("id")
	err := h.db.QueryRow(`SELECT requester_id,state,coalesce(request,''),coalesce(result,'') FROM ai_tasks WHERE id=?`, id).Scan(&requester, &state, &model, &result)
	if err != nil || (requester != s.ID && s.Kind != "admin") {
		return 0, nil, errNotFound
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	out := map[string]any{"task_id": id, "state": state, "model": model}
	if state == "succeeded" {
		out["result"] = result
	} else if state == "failed" || state == "cancelled" {
		out["error"] = result
	}
	return 200, out, nil
}

func (h *Hub) listAITasks(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	if !h.Active(s.Principal) {
		return 0, nil, errForbid
	}
	q := r.URL.Query()
	where := []string{"requester_id=?"}
	args := []any{s.ID}
	p.applyCursorWhere("rowid", "created_at", &where, &args)
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		if !slices.Contains([]string{"running", "succeeded", "failed", "cancelled"}, v) {
			return 0, nil, failEx(400, "bad_request", "不明な status です: "+v, false, false, "")
		}
		where = append(where, "state=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("model")); v != "" {
		where = append(where, "request=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(id LIKE ? ESCAPE '\' OR coalesce(request,'') LIKE ? ESCAPE '\' OR coalesce(result,'') LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT rowid,id,state,coalesce(request,''),created_at FROM ai_tasks WHERE `+
		strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("rowid")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	seqs := []int64{}
	for rows.Next() {
		var rid, created int64
		var id, state, model string
		if rows.Scan(&rid, &id, &state, &model, &created) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"cursor": encodeCursor(rid), "id": id, "task_id": id, "state": state, "model": model, "created_at": rfc(created),
		})
		seqs = append(seqs, rid)
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
		seqs = seqs[:p.Limit]
	}
	var minSeq, maxSeq int64
	for _, sq := range seqs {
		if minSeq == 0 || sq < minSeq {
			minSeq = sq
		}
		if sq > maxSeq {
			maxSeq = sq
		}
	}
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}
