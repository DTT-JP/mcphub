package hub

// publishDomainEvent は全ドメイン共通の最小ペイロード {id, state, at} を
// 購読中の管理者 SSE (/api/admin/events) へ配信する。
// v0.2.2 #39: mail / call / board / file / approval / stop / sign / pairing /
// principal / settings / ai_task / guide / session / transfer。
// 詳細はクライアントが該当 GET を1回呼んで取得する。
func (h *Hub) publishDomainEvent(kind, id, state string) {
	if h == nil || kind == "" {
		return
	}
	h.publishTypedEvent(kind, map[string]any{
		"id":    id,
		"state": state,
		"at":    rfc(h.now().Unix()),
	})
}
