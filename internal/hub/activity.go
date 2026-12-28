// v0.1.8 見守り横断タイムライン (/api/admin/activity), 確認済みマーク, バッジ件数 (/api/admin/badges)。
// v0.2.1: SSE の event: activity 分離 (H2)、ref_label 等の enrichment (H4)、単体 GET (H5)、badges 件数共通化 (H3)。
package hub

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var activityKinds = []string{"mail", "call", "board", "file", "cmd", "input", "approval", "stop"}

func (h *Hub) principalKind(id string) string {
	return h.principalKindQ(h.db, id)
}

func (h *Hub) principalKindQ(q rowQuerier, id string) string {
	if id == "" {
		return ""
	}
	var kind string
	if q.QueryRow(`SELECT kind FROM principals WHERE id=?`, id).Scan(&kind) != nil {
		return ""
	}
	return kind
}

func isNonHumanKind(kind string) bool {
	return kind != "" && kind != "admin" && kind != "human"
}

type activityPendingEvent struct {
	flagged    bool
	activityID string
	seq        int64
	at         string
	actorID    string
	targetID   string
	kind       string
	reason     string
	summary    string
}

// recordActivityTx はトランザクション内で横断タイムラインへ1件記録し、
// コミット後に publish する SSE イベント(要注意時)を返す。
func (h *Hub) recordActivityTx(tx *sql.Tx, kind, actorID, targetID, summary, refType, refID string, forceFlag bool, flagReason string) (activityPendingEvent, error) {
	if !slices.Contains(activityKinds, kind) {
		return activityPendingEvent{}, nil
	}
	actorKind := h.principalKindQ(tx, actorID)
	targetKind := h.principalKindQ(tx, targetID)
	aiToAI := actorKind == "ai" && isNonHumanKind(targetKind) && targetKind != "device"
	flagged := forceFlag
	reason := flagReason
	if !flagged {
		switch {
		case aiToAI && (kind == "mail" || kind == "call" || kind == "file"):
			flagged = true
			if reason == "" {
				reason = "ai_to_ai_" + kind
			}
		case kind == "stop":
			flagged = true
			if reason == "" {
				reason = "emergency_stop"
			}
		}
	}
	if len(summary) > 500 {
		summary = excerptText(summary, 200)
	}
	id := "act_" + randString(12)
	now := h.now().Unix()
	res, err := tx.Exec(`INSERT INTO activity(id,kind,at,actor_id,target_id,ai_to_ai,flagged,flag_reason,summary,ref_type,ref_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		id, kind, now, actorID, targetID, aiToAI, flagged, reason, summary, refType, refID)
	if err != nil {
		return activityPendingEvent{}, err
	}
	if !flagged {
		return activityPendingEvent{}, nil
	}
	seq, _ := res.LastInsertId()
	return activityPendingEvent{
		flagged:    true,
		activityID: id,
		seq:        seq,
		at:         rfc(now),
		actorID:    actorID,
		targetID:   targetID,
		kind:       kind,
		reason:     reason,
		summary:    summary,
	}, nil
}

func (h *Hub) publishActivityEvent(e activityPendingEvent) {
	if !e.flagged {
		return
	}
	if item := h.activityItemByID(e.activityID); item != nil {
		h.publishTypedEvent("activity", item)
		return
	}
	// DB から読み直せなかったときの最小フォールバック (audit とは別種別)
	h.publishTypedEvent("activity", map[string]any{
		"id": e.activityID, "kind": e.kind, "at": e.at,
		"actor_id": e.actorID, "target_id": e.targetID,
		"flagged": true, "flag_reason": e.reason, "summary": e.summary,
	})
}

func (h *Hub) emitActivityEvents(events []activityPendingEvent) {
	pushed := false
	for _, e := range events {
		if e.flagged {
			h.publishActivityEvent(e)
			pushed = true
		}
	}
	if pushed {
		h.publishBadges()
	}
}

// recordActivity は横断タイムラインへ1件記録する。
// AI同士(双方とも人間・管理者以外)のやりとりは必ず ai_to_ai=1 で記録し、要注意フラグを立てる。
func (h *Hub) recordActivity(kind, actorID, targetID, summary, refType, refID string, forceFlag bool, flagReason string) {
	if !slices.Contains(activityKinds, kind) {
		return
	}
	actorKind := h.principalKind(actorID)
	targetKind := h.principalKind(targetID)
	aiToAI := actorKind == "ai" && isNonHumanKind(targetKind) && targetKind != "device"
	flagged := forceFlag
	reason := flagReason
	if !flagged {
		switch {
		case aiToAI && (kind == "mail" || kind == "call" || kind == "file"):
			flagged = true
			if reason == "" {
				reason = "ai_to_ai_" + kind
			}
		case kind == "stop":
			flagged = true
			if reason == "" {
				reason = "emergency_stop"
			}
		}
	}
	if len(summary) > 500 {
		summary = excerptText(summary, 200)
	}
	id := "act_" + randString(12)
	now := h.now().Unix()
	res, err := h.db.Exec(`INSERT INTO activity(id,kind,at,actor_id,target_id,ai_to_ai,flagged,flag_reason,summary,ref_type,ref_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		id, kind, now, actorID, targetID, aiToAI, flagged, reason, summary, refType, refID)
	if err != nil {
		return
	}
	if flagged {
		seq, _ := res.LastInsertId()
		h.publishActivityEvent(activityPendingEvent{
			flagged: true, activityID: id, seq: seq, at: rfc(now), actorID: actorID,
			targetID: targetID, kind: kind, reason: reason, summary: summary,
		})
		h.publishBadges()
	}
}

const activitySelectSQL = `SELECT a.seq,a.id,a.kind,a.at,a.actor_id,coalesce(ap.name,''),coalesce(ap.kind,''),
	a.target_id,coalesce(tp.name,''),coalesce(tp.kind,''),
	a.ai_to_ai,a.flagged,a.flag_reason,a.summary,a.ref_type,a.ref_id,
	a.reviewed,a.review_status,a.review_note,a.reviewed_by,coalesce(a.reviewed_at,0)
	FROM activity a
	LEFT JOIN principals ap ON ap.id=a.actor_id
	LEFT JOIN principals tp ON tp.id=a.target_id`

func activityRowsToItems(rows *sql.Rows) ([]map[string]any, error) {
	items := []map[string]any{}
	for rows.Next() {
		var seq, at, revAt int64
		var id, kind, actorID, actorName, actorKind, targetID, targetName, targetKind string
		var flagReason, summary, refType, refID, revStatus, revNote, revBy string
		var aiToAI, flagged, reviewed bool
		if rows.Scan(&seq, &id, &kind, &at, &actorID, &actorName, &actorKind,
			&targetID, &targetName, &targetKind,
			&aiToAI, &flagged, &flagReason, &summary, &refType, &refID,
			&reviewed, &revStatus, &revNote, &revBy, &revAt) != nil {
			return nil, sql.ErrNoRows
		}
		m := map[string]any{
			"id":          id,
			"cursor":      encodeCursor(seq),
			"kind":        kind,
			"at":          rfc(at),
			"actor_id":    actorID,
			"actor_name":  actorName,
			"actor_kind":  actorKind,
			"target_id":   targetID,
			"target_name": targetName,
			"target_kind": targetKind,
			"ai_to_ai":    aiToAI,
			"flagged":     flagged,
			"flag_reason": flagReason,
			"summary":     summary,
			"ref_type":    refType,
			"ref_id":      refID,
			"reviewed":    reviewed,
			"_seq":        seq,
		}
		if reviewed {
			m["review_status"] = revStatus
			m["review_note"] = revNote
			m["reviewed_by"] = revBy
			if revAt > 0 {
				m["reviewed_at"] = rfc(revAt)
			}
		}
		items = append(items, m)
	}
	if rows.Err() != nil {
		return nil, rows.Err()
	}
	return items, nil
}

// enrichActivityItems は ref_label / ref_sub / ref_target / reviewed_by_name を追加する (H4)。
// すべて IN のバッチクエリで引く。呼び出し前に rows.Close() を済ませること。
func (h *Hub) enrichActivityItems(items []map[string]any) {
	if len(items) == 0 {
		return
	}
	var keys []refKey
	var reviewers []string
	for _, it := range items {
		rt, _ := it["ref_type"].(string)
		rid, _ := it["ref_id"].(string)
		if rt != "" && rid != "" {
			keys = append(keys, refKey{rt, rid})
		}
		if rb, ok := it["reviewed_by"].(string); ok && rb != "" {
			reviewers = append(reviewers, rb)
		}
	}
	resolved := h.resolveRefKeys(keys)
	names := batchPrincipalNames(h, reviewers)
	for _, it := range items {
		delete(it, "_seq")
		rt, _ := it["ref_type"].(string)
		rid, _ := it["ref_id"].(string)
		if rt != "" && rid != "" {
			if r, ok := resolved.lookup(rt, rid); ok {
				if r.Label != "" {
					it["ref_label"] = r.Label
				}
				if r.Sub != "" {
					it["ref_sub"] = r.Sub
				}
				if r.Route != "" {
					it["ref_route"] = r.Route
				}
				it["ref_target"] = refTargetObject(r)
			}
		}
		if rb, ok := it["reviewed_by"].(string); ok && rb != "" {
			if n := names[rb]; n != "" {
				it["reviewed_by_name"] = n
			}
		}
	}
}

func (h *Hub) activityItemByID(id string) map[string]any {
	if id == "" {
		return nil
	}
	rows, err := h.db.Query(activitySelectSQL+` WHERE a.id=?`, id)
	if err != nil {
		return nil
	}
	items, err := activityRowsToItems(rows)
	rows.Close()
	if err != nil || len(items) == 0 {
		return nil
	}
	h.enrichActivityItems(items)
	return items[0]
}

func (h *Hub) adminListActivity(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("a.seq", "a.at", &where, &args)

	if rawKind := strings.TrimSpace(q.Get("kind")); rawKind != "" {
		parts := strings.Split(rawKind, ",")
		kinds := make([]string, 0, len(parts))
		for _, pt := range parts {
			k := strings.ToLower(strings.TrimSpace(pt))
			if k == "" {
				continue
			}
			if !slices.Contains(activityKinds, k) {
				return 0, nil, failEx(400, "bad_request", "不明な kind です: "+k, false, false, "")
			}
			kinds = append(kinds, k)
		}
		if len(kinds) > 0 {
			ph := strings.Repeat("?,", len(kinds))
			ph = strings.TrimSuffix(ph, ",")
			where = append(where, "a.kind IN("+ph+")")
			for _, k := range kinds {
				args = append(args, k)
			}
		}
	}
	if v, present, ok := parseOptionalBool(q.Get("only_ai_to_ai")); !ok {
		return 0, nil, errBad
	} else if present {
		if v {
			where = append(where, "a.ai_to_ai=1")
		} else {
			where = append(where, "a.ai_to_ai=0")
		}
	}
	if v, present, ok := parseOptionalBool(q.Get("flagged")); !ok {
		return 0, nil, errBad
	} else if present {
		if v {
			where = append(where, "a.flagged=1")
		} else {
			where = append(where, "a.flagged=0")
		}
	}
	if v := strings.TrimSpace(q.Get("actor")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "a.actor_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("target")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "a.target_id=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(a.summary LIKE ? ESCAPE '\' OR a.flag_reason LIKE ? ESCAPE '\' OR a.ref_id LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}

	args = append(args, p.Limit+1)
	rows, err := h.db.Query(activitySelectSQL+` WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("a.seq")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	items, err := activityRowsToItems(rows)
	rows.Close()
	if err != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	for _, it := range items {
		if sq, ok := it["_seq"].(int64); ok {
			if minSeq == 0 || sq < minSeq {
				minSeq = sq
			}
			if sq > maxSeq {
				maxSeq = sq
			}
		}
	}
	h.enrichActivityItems(items)
	h.audit(s.ID, "admin.activity.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// adminGetActivity は単体取得 GET /api/admin/activity/{id} (H5)。
func (h *Hub) adminGetActivity(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	item := h.activityItemByID(id)
	if item == nil {
		h.audit(s.ID, "admin.activity.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.activity.read", id, true, "")
	return 200, item, nil
}

func (h *Hub) adminReviewActivity(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var in struct {
		Status string `json:"status"`
		Note   string `json:"note"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if in.Status != "ok" && in.Status != "note" {
		return 0, nil, failEx(400, "bad_request", "status は ok または note を指定してください", false, false, "")
	}
	if !utf8.ValidString(in.Note) || utf8.RuneCountInString(in.Note) > 500 ||
		strings.IndexFunc(in.Note, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) >= 0 {
		return 0, nil, failEx(400, "bad_request", "note が不正または長すぎます", false, false, "")
	}
	now := h.now().Unix()
	res, err := h.db.Exec(`UPDATE activity SET reviewed=1,review_status=?,review_note=?,reviewed_by=?,reviewed_at=? WHERE id=?`,
		in.Status, strings.TrimSpace(in.Note), s.ID, now, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.activity.review", id, true, in.Status)
	h.publishBadges()
	return 200, map[string]any{
		"id":            id,
		"reviewed":      true,
		"review_status": in.Status,
		"review_note":   strings.TrimSpace(in.Note),
		"reviewed_by":   s.ID,
		"reviewed_at":   rfc(now),
	}, nil
}

// badgeCounts は /api/admin/badges と SSE event: badges で共通の件数スナップショット。
func (h *Hub) badgeCounts(adminID string) map[string]any {
	now := h.now().Unix()
	var pendingApprovals, pendingPairings, pendingOAuth, unreadCalls, flaggedActivity, activeStops, unreadMailOwner int64
	_ = h.db.QueryRow(`SELECT count(*) FROM approvals WHERE state='pending' AND (expires_at IS NULL OR expires_at>?)`, now).Scan(&pendingApprovals)
	_ = h.db.QueryRow(`SELECT count(*) FROM codes WHERE type='pairing' AND used_at IS NULL AND expires_at>?`, now).Scan(&pendingPairings)
	_ = h.db.QueryRow(`SELECT count(*) FROM codes WHERE type='oauth_request' AND used_at IS NULL AND expires_at>?`, now).Scan(&pendingOAuth)
	if adminID != "" {
		_ = h.db.QueryRow(`SELECT count(*) FROM calls WHERE target_id=? AND state='pending'`, adminID).Scan(&unreadCalls)
		_ = h.db.QueryRow(`SELECT count(*) FROM mail_recipients WHERE principal_id=? AND read_at IS NULL`, adminID).Scan(&unreadMailOwner)
	}
	_ = h.db.QueryRow(`SELECT count(*) FROM activity WHERE flagged=1 AND reviewed=0`).Scan(&flaggedActivity)
	_ = h.db.QueryRow(`SELECT count(*) FROM stops`).Scan(&activeStops)
	var unreadThreads int64
	if adminID != "" {
		unreadThreads = h.countUnreadBoardThreads(adminID)
	}
	return map[string]any{
		"pending_approvals": pendingApprovals,
		"pending_pairings":  pendingPairings,
		"pending_oauth":     pendingOAuth,
		"unread_calls":      unreadCalls,
		"unread_threads":    unreadThreads,
		"unread_mail_owner": unreadMailOwner,
		"flagged_activity":  flaggedActivity,
		"active_stops":      activeStops,
	}
}

func (h *Hub) adminBadges(_ *http.Request, s *session) (int, any, *apiError) {
	_ = h.sweep()
	h.sweepApprovals()
	h.audit(s.ID, "admin.badges", "", true, "")
	return 200, h.badgeCounts(s.ID), nil
}
