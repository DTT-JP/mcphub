// MCP 2026-07-28 の subscriptions/listen(SSE で変更を通知する長寿命ストリーム)。
// 通知は購読したリソースの URI だけを運び、本文や秘密は絶対に流さない。
// 受け取った側は権限付きの REST で取りに来る。権限は購読時と配信時に確認する。
package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	resMail    = "mcphub://mail"
	resFiles   = "mcphub://files"
	resBoard   = "mcphub://board"
	resJobsPfx = "mcphub://jobs/"
	// 購読者への一覧変化通知 (resources ではなく prompts/list_changed) を表す内部キー
	subPromptsListChanged = "#prompts_list_changed"

	// 1つの接続に溜める通知の上限(溢れたら古い分は塊として1件にまとめる)
	subPendingMax = 64
)

type subFilter struct {
	ToolsListChanged      bool     `json:"toolsListChanged"`
	PromptsListChanged    bool     `json:"promptsListChanged"`
	ResourcesListChanged  bool     `json:"resourcesListChanged"`
	ResourceSubscriptions []string `json:"resourceSubscriptions"`
}

type subscriber struct {
	principal Principal
	prompts   bool
	uris      map[string]bool
	mu        sync.Mutex
	pending   map[string]struct{}
	wake      chan struct{}
	done      chan struct{}
	once      sync.Once
	reason    string
}

func (s *subscriber) add(uri string) {
	s.mu.Lock()
	if len(s.pending) < subPendingMax {
		s.pending[uri] = struct{}{}
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *subscriber) drain() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.pending))
	for uri := range s.pending {
		out = append(out, uri)
	}
	s.pending = map[string]struct{}{}
	return out
}

func (s *subscriber) stop(reason string) {
	s.once.Do(func() {
		s.reason = reason
		close(s.done)
	})
}

// subAllowed は購読・配信してよいリソースかを確認する。監査ログは増やさない。
func (h *Hub) subAllowed(p Principal, uri string) bool {
	if !h.Active(p) {
		return false
	}
	switch {
	case uri == resBoard:
		return true
	case uri == resMail:
		return h.decide(p, Access{Permission: "mail.use"}) == Allow
	case uri == resFiles:
		return h.decide(p, Access{Permission: "file.read"}) == Allow
	case strings.HasPrefix(uri, resJobsPfx):
		id := strings.TrimPrefix(uri, resJobsPfx)
		if id == "" || len(id) > 64 || strings.ContainsAny(id, "/?#&") {
			return false
		}
		var requester string
		if h.db.QueryRow(`SELECT requester_id FROM jobs WHERE id=?`, id).Scan(&requester) != nil {
			return false
		}
		return requester == p.ID
	}
	return false
}

// emit は変更を購読者へ知らせる。to を空にすると、その URI を購読している全員へ。
func (h *Hub) emit(uri string, to ...string) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	for sub := range h.subs {
		if !sub.uris[uri] {
			continue
		}
		if len(to) > 0 && !containsString(to, sub.principal.ID) {
			continue
		}
		sub.add(uri)
	}
}

// emitPromptsListChanged は promptsListChanged を購読した接続へ prompts/list_changed を知らせる。
func (h *Hub) emitPromptsListChanged() {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	for sub := range h.subs {
		if sub.prompts {
			sub.add(subPromptsListChanged)
		}
	}
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// ShutdownSubscribers は全購読ストリームを丁寧に閉じる(Hubの停止時)。
func (h *Hub) ShutdownSubscribers(reason string) {
	h.subMu.Lock()
	list := make([]*subscriber, 0, len(h.subs))
	for sub := range h.subs {
		list = append(list, sub)
	}
	h.subMu.Unlock()
	for _, sub := range list {
		sub.stop(reason)
	}
}

func (h *Hub) subCount() int {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	return len(h.subs)
}

// serveSubscription は subscriptions/listen の SSE ストリームを動かす。
// mcp() から、認証・全体のレート制限・ヘッダー検証を通ったあとに呼ぶ。
func (h *Hub) serveSubscription(w http.ResponseWriter, r *http.Request, s *session, id json.RawMessage, rawFilter json.RawMessage) {
	var f subFilter
	if len(rawFilter) == 0 || string(rawFilter) == "null" || json.Unmarshal(rawFilter, &f) != nil {
		write(w, 200, map[string]any{"jsonrpc": "2.0", "id": id,
			"error": map[string]any{"code": -32602, "message": "invalid params: notifications が必要です"}})
		return
	}
	ack := map[string]any{}
	if f.ToolsListChanged { // 道具一覧は固定だが、要求されたら honor する(変化しないので通知は来ない)
		ack["toolsListChanged"] = true
	}
	if f.PromptsListChanged {
		ack["promptsListChanged"] = true
	}
	uris := map[string]bool{}
	seen := map[string]bool{}
	var subList []string
	for _, u := range f.ResourceSubscriptions {
		if u == "" || len(u) > 512 || seen[u] {
			continue
		}
		seen[u] = true
		if !h.subAllowed(s.Principal, u) {
			continue // 権限のない URI は acknowledged に出さない
		}
		uris[u] = true
		subList = append(subList, u)
	}
	if len(subList) > 0 {
		ack["resourceSubscriptions"] = subList
	}

	sub := &subscriber{principal: s.Principal, prompts: f.PromptsListChanged, uris: uris, pending: map[string]struct{}{},
		wake: make(chan struct{}, 1), done: make(chan struct{})}
	honored := len(ack) > 0
	if honored {
		maxTotal := int(h.setting("mcp_listen_max_total"))
		maxPer := int(h.setting("mcp_listen_max_per_principal"))
		h.subMu.Lock()
		total, per := len(h.subs), 0
		for x := range h.subs {
			if x.principal.ID == s.ID {
				per++
			}
		}
		switch {
		case total >= maxTotal:
			h.subMu.Unlock()
			write(w, 429, map[string]any{"jsonrpc": "2.0", "id": id,
				"error": map[string]any{"code": -32000, "message": "too many subscriptions"}})
			return
		case per >= maxPer:
			h.subMu.Unlock()
			write(w, 429, map[string]any{"jsonrpc": "2.0", "id": id,
				"error": map[string]any{"code": -32000, "message": "too many subscriptions for this principal"}})
			return
		}
		h.subs[sub] = struct{}{}
		h.subMu.Unlock()
		defer func() {
			h.subMu.Lock()
			delete(h.subs, sub)
			h.subMu.Unlock()
		}()
	}

	// SSE を始める。バッファリングするプロキシを通さない設定を付ける
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	subID := map[string]any{"io.modelcontextprotocol/subscriptionId": id}
	send := func(v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", b); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
		return true
	}
	note := func(method string, extra map[string]any) map[string]any {
		p := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}}
		for k, v := range extra {
			p[k] = v
		}
		return map[string]any{"jsonrpc": "2.0", "method": method, "params": p}
	}
	// 最初の必ず送る acknowledged。これより前に通知を送らない
	if !send(note("notifications/subscriptions/acknowledged", map[string]any{"notifications": ack})) {
		return
	}
	graceful := func(reason string) {
		send(note("notifications/cancelled", map[string]any{"requestId": id, "reason": reason}))
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
			"resultType": "complete", "_meta": subID}})
	}
	if !honored {
		graceful("no_supported_notifications")
		return
	}
	defer h.audit(s.ID, "mcp.listen", "", true, "close")
	h.audit(s.ID, "mcp.listen", "", true, fmt.Sprintf("%d", len(subList)))

	keepalive := time.NewTicker(h.seconds("mcp_listen_keepalive_sec"))
	defer keepalive.Stop()
	ttl := time.NewTimer(h.seconds("mcp_listen_ttl_sec"))
	defer ttl.Stop()
	for {
		select {
		case <-r.Context().Done(): // クライアントが切った = キャンセル
			return
		case <-sub.done:
			graceful(sub.reason)
			return
		case <-ttl.C:
			graceful("ttl_expired")
			return
		case <-sub.wake:
			for _, uri := range sub.drain() {
				if !h.Active(s.Principal) {
					graceful("principal_inactive")
					return
				}
				if uri == subPromptsListChanged {
					if !send(note("notifications/prompts/list_changed", nil)) {
						return
					}
					continue
				}
				if !h.subAllowed(s.Principal, uri) {
					continue
				}
				if !send(note("notifications/resources/updated", map[string]any{"uri": uri})) {
					return
				}
			}
		case <-keepalive.C:
			if !h.Active(s.Principal) {
				graceful("principal_inactive")
				return
			}
			_ = rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(w, ":\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}
