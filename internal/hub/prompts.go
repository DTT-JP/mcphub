// MCP 2026-07-28 の prompts/list / prompts/get。
// 既存の guides テーブルを単一ソースのまま公開する（二重管理しない）。
// prompts/list は見出し情報だけ（body は含めない）を返し、本文は prompts/get で取得する。
package hub

import (
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"
)

const promptGoalMaxRunes = 4000

func promptDescription(g guideEntry) string {
	summary := strings.TrimSpace(g.Summary)
	when := strings.TrimSpace(g.WhenToUse)
	switch {
	case summary != "" && when != "":
		return summary + "\n使うとき: " + when
	case summary != "":
		return summary
	default:
		return when
	}
}

func (h *Hub) mcpPromptsList() (map[string]any, *mcpFailure) {
	rows, err := h.queryGuides()
	if err != nil {
		return nil, mcpInternal
	}
	items := make([]map[string]any, 0, len(rows))
	for _, g := range rows {
		items = append(items, map[string]any{
			"name":        g.ID,
			"title":       g.Title,
			"description": promptDescription(g),
			"arguments": []any{map[string]any{
				"name":        "goal",
				"description": "このガイドで進めたい目的（任意。指定すると本文の末尾に付きます）",
				"required":    false,
			}},
		})
	}
	return map[string]any{"prompts": items}, nil
}

func (h *Hub) mcpPromptGet(name string, args map[string]any) (map[string]any, *mcpFailure) {
	if !validGuideID(name) {
		return nil, &mcpFailure{-32602, "unknown prompt"}
	}
	g, err := h.loadGuide(name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &mcpFailure{-32602, "unknown prompt"}
	}
	if err != nil {
		return nil, mcpInternal
	}
	text := strings.TrimRight(g.Body, "\n")
	if args != nil {
		if raw, present := args["goal"]; present && raw != nil {
			goal, ok := raw.(string)
			if !ok || !utf8.ValidString(goal) || utf8.RuneCountInString(strings.TrimSpace(goal)) > promptGoalMaxRunes {
				return nil, mcpBadParams
			}
			if goal = strings.TrimSpace(goal); goal != "" {
				text += "\n\n## 目的\n" + goal
			}
		}
	}
	return map[string]any{
		"description": promptDescription(g),
		"messages": []any{map[string]any{
			"role":    "user",
			"content": map[string]any{"type": "text", "text": text},
		}},
	}, nil
}
