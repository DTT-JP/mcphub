// v0.1.8 見守り横断タイムライン (/api/admin/activity), 確認済みマーク, バッジ件数 (/api/admin/badges)。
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
	flagged bool
	ev      adminEvent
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
		flagged: true,
		ev: adminEvent{
			Seq:     seq,
			At:      rfc(now),
			ActorID: actorID,
			Action:  "activity." + kind,
			Target:  targetID,
			Allowed: true,
			Detail:  reason,
		},
	}, nil
}

func (h *Hub) emitActivityEvents(events []activityPendingEvent) {
	for _, e := range events {
		if e.flagged {
			h.publishAdminEvent(e.ev)
		}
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
	seq, _ := res.LastInsertId()
	if flagged {
		h.publishAdminEvent(adminEvent{
			Seq:     seq,
			At:      rfc(now),
			ActorID: actorID,
			Action:  "activity." + kind,
			Target:  targetID,
			Allowed: true,
			Detail:  reason,
		})
	}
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
	rows, err := h.db.Query(`SELECT a.seq,a.id,a.kind,a.at,a.actor_id,coalesce(ap.name,''),coalesce(ap.kind,''),
		a.target_id,coalesce(tp.name,''),coalesce(tp.kind,''),
		a.ai_to_ai,a.flagged,a.flag_reason,a.summary,a.ref_type,a.ref_id,
		a.reviewed,a.review_status,a.review_note,a.reviewed_by,coalesce(a.reviewed_at,0)
		FROM activity a
		LEFT JOIN principals ap ON ap.id=a.actor_id
		LEFT JOIN principals tp ON tp.id=a.target_id
		WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("a.seq")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	items := []map[string]any{}
	var minSeq, maxSeq int64
	for rows.Next() {
		var seq, at, revAt int64
		var id, kind, actorID, actorName, actorKind, targetID, targetName, targetKind string
		var flagReason, summary, refType, refID, revStatus, revNote, revBy string
		var aiToAI, flagged, reviewed bool
		if rows.Scan(&seq, &id, &kind, &at, &actorID, &actorName, &actorKind,
			&targetID, &targetName, &targetKind,
			&aiToAI, &flagged, &flagReason, &summary, &refType, &refID,
			&reviewed, &revStatus, &revNote, &revBy, &revAt) != nil {
			rows.Close()
			return 0, nil, errInternal
		}
		if minSeq == 0 || seq < minSeq {
			minSeq = seq
		}
		if seq > maxSeq {
			maxSeq = seq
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
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
		minSeq, maxSeq = 0, 0
		for _, it := range items {
			if c, ok := decodeCursor(it["cursor"].(string)); ok {
				if minSeq == 0 || c < minSeq {
					minSeq = c
				}
				if c > maxSeq {
					maxSeq = c
				}
			}
		}
	}
	h.audit(s.ID, "admin.activity.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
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
	return 200, map[string]any{
		"id":            id,
		"reviewed":      true,
		"review_status": in.Status,
		"review_note":   strings.TrimSpace(in.Note),
		"reviewed_by":   s.ID,
		"reviewed_at":   rfc(now),
	}, nil
}

func (h *Hub) adminBadges(_ *http.Request, s *session) (int, any, *apiError) {
	_ = h.sweep()
	h.sweepApprovals()
	now := h.now().Unix()
	var pendingApprovals, pendingPairings, pendingOAuth, unreadCalls, flaggedActivity, activeStops int64
	_ = h.db.QueryRow(`SELECT count(*) FROM approvals WHERE state='pending'`).Scan(&pendingApprovals)
	_ = h.db.QueryRow(`SELECT count(*) FROM codes WHERE type='pairing' AND used_at IS NULL AND expires_at>?`, now).Scan(&pendingPairings)
	_ = h.db.QueryRow(`SELECT count(*) FROM codes WHERE type='oauth_request' AND used_at IS NULL AND expires_at>?`, now).Scan(&pendingOAuth)
	_ = h.db.QueryRow(`SELECT count(*) FROM calls WHERE target_id=? AND state='pending'`, s.ID).Scan(&unreadCalls)
	_ = h.db.QueryRow(`SELECT count(*) FROM activity WHERE flagged=1 AND reviewed=0`).Scan(&flaggedActivity)
	_ = h.db.QueryRow(`SELECT count(*) FROM stops`).Scan(&activeStops)
	h.audit(s.ID, "admin.badges", "", true, "")
	return 200, map[string]any{
		"pending_approvals": pendingApprovals,
		"pending_pairings":  pendingPairings,
		"pending_oauth":     pendingOAuth,
		"unread_calls":      unreadCalls,
		"flagged_activity":  flaggedActivity,
		"active_stops":      activeStops,
	}, nil
}
