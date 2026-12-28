package hub

// publishDomainEvent は全ドメイン共通の最小ペイロード {id, state, at} を
// 購読中の管理者 SSE (/api/admin/events) へ配信する。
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
