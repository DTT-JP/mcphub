// 署名付き管理者専用の完全可視化 API (/api/admin/*)。閲覧系を含む全アクセスを audit へ記録する。
package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// adminEvent は管理者向け SSE (/api/admin/events) の1イベント。
// v0.2.1: Event で種別 (audit / activity / badges / screen_log / job) を分ける。
// Payload が入っているイベントはそれをそのまま data として送る。
type adminEvent struct {
	Event   string `json:"-"`
	Seq     int64  `json:"seq"`
	At      string `json:"at"`
	ActorID string `json:"actor_id"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Allowed bool   `json:"allowed"`
	Detail  string `json:"detail"`
	Payload any    `json:"-"`
}

func (ev adminEvent) eventName() string {
	if ev.Event == "" {
		return "audit"
	}
	return ev.Event
}

// adminSub は SSE 購読者1本。トークンID (同一セッションの接続数制限) と
// 管理者主体ID (unread_calls などのバッジを購読者ごとに計算するため) を持つ。
type adminSub struct {
	tokenID string
	adminID string
}

func (h *Hub) publishAdminEvent(ev adminEvent) {
	h.adminSubMu.Lock()
	defer h.adminSubMu.Unlock()
	for ch := range h.adminSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// publishTypedEvent は audit 以外の種別イベント (activity / badges / screen_log / job /
// mail / call / board / file / approval / stop / sign / pairing / principal / settings /
// ai_task / guide / session / transfer) を配信する。
func (h *Hub) publishTypedEvent(event string, payload any) {
	h.publishAdminEvent(adminEvent{Event: event, Payload: payload})
}

// publishBadges は現在のバッジ件数を購読中の管理者 SSE へ push する (H3)。
// 購読者がいなければ何もしない。
func (h *Hub) publishBadges() {
	h.adminSubMu.Lock()
	if len(h.adminSubs) == 0 {
		h.adminSubMu.Unlock()
		return
	}
	subs := make([]struct {
		ch      chan adminEvent
		adminID string
	}, 0, len(h.adminSubs))
	for ch, sub := range h.adminSubs {
		subs = append(subs, struct {
			ch      chan adminEvent
			adminID string
		}{ch, sub.adminID})
	}
	h.adminSubMu.Unlock()
	base := h.badgeCounts("")
	for _, sub := range subs {
		counts := make(map[string]any, len(base))
		for k, v := range base {
			counts[k] = v
		}
		var unread int64
		_ = h.db.QueryRow(`SELECT count(*) FROM calls WHERE target_id=? AND state='pending'`, sub.adminID).Scan(&unread)
		counts["unread_calls"] = unread
		counts["unread_threads"] = h.countUnreadBoardThreads(sub.adminID)
		var unreadMail int64
		_ = h.db.QueryRow(`SELECT count(*) FROM mail_recipients WHERE principal_id=? AND read_at IS NULL`, sub.adminID).Scan(&unreadMail)
		counts["unread_mail_owner"] = unreadMail
		select {
		case sub.ch <- adminEvent{Event: "badges", Payload: counts}:
		default:
		}
	}
}

func excerptText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

// ---- メール (一覧は抜粋のみ、詳細は全文＋既読状況) ----

func (h *Hub) adminListMail(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("m.seq", "m.created_at", &where, &args)
	// v0.2.2 #41: フォルダ絞込 (Owner = s.ID 基準)。未指定は従来どおり全件。
	switch box := strings.ToLower(strings.TrimSpace(q.Get("box"))); box {
	case "":
	case "all":
	case "inbox":
		where = append(where, "EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?)")
		args = append(args, s.ID)
	case "sent":
		where = append(where, "m.sender_id=?")
		args = append(args, s.ID)
	case "others":
		where = append(where, "m.sender_id<>? AND NOT EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?)")
		args = append(args, s.ID, s.ID)
	case "unread":
		where = append(where, "EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=? AND r.read_at IS NULL)")
		args = append(args, s.ID)
	default:
		return 0, nil, failEx(400, "bad_request", "box は inbox, sent, others, all, unread のいずれかを指定してください", false, false, "")
	}
	if v := strings.TrimSpace(q.Get("from")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "m.sender_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("to")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "EXISTS(SELECT 1 FROM mail_recipients r WHERE r.mail_id=m.id AND r.principal_id=?)")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("thread_id")); v != "" {
		if !validateFilterText(v) {
			return 0, nil, errBad
		}
		where = append(where, "coalesce(m.thread_id,m.id)=?")
		args = append(args, v)
	}
	if v, present, ok := parseOptionalBool(q.Get("ai_to_ai")); !ok {
		return 0, nil, errBad
	} else if present {
		cond := `EXISTS(SELECT 1 FROM principals sp WHERE sp.id=m.sender_id AND sp.kind='ai') AND EXISTS(SELECT 1 FROM mail_recipients r JOIN principals rp ON rp.id=r.principal_id WHERE r.mail_id=m.id AND rp.kind='ai')`
		if v {
			where = append(where, cond)
		} else {
			where = append(where, "NOT ("+cond+")")
		}
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(coalesce(m.subject,'') LIKE ? ESCAPE '\' OR coalesce(m.body,'') LIKE ? ESCAPE '\')`)
		args = append(args, like, like)
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT m.seq,m.id,m.sender_id,coalesce(m.subject,''),coalesce(m.body,''),
		coalesce(m.reply_to,''),coalesce(m.urgency,''),coalesce(m.thread_id,m.id),coalesce(m.priority,'normal'),coalesce(m.status_tag,''),coalesce(m.refs,'[]'),m.created_at
		FROM mail m WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("m.seq")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, at int64
		var id, sender, subject, body, reply, urgency, threadID, priority, statusTag, refsJSON string
		if rows.Scan(&seq, &id, &sender, &subject, &body, &reply, &urgency, &threadID, &priority, &statusTag, &refsJSON, &at) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"seq": seq, "cursor": encodeCursor(seq), "id": id, "sender_id": sender, "subject": subject,
			"excerpt": excerptText(body, 120), "reply_to": reply, "urgency": urgency,
			"from_id": sender, "thread_id": threadID, "priority": priority, "status_tag": statusTag,
			"refs": parseMailRefs(refsJSON), "sent_at": rfc(at),
			"created_at": rfc(at),
		})
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	for _, it := range items {
		sq := it["seq"].(int64)
		if minSeq == 0 || sq < minSeq {
			minSeq = sq
		}
		if sq > maxSeq {
			maxSeq = sq
		}
	}
	rows.Close()
	h.enrichMailItems(items, s.ID, true)
	h.enrichMailSubjects(items)
	for _, it := range items {
		// 後方互換の recipients 配列 (全宛先。管理者なので BCC も含む) を to/cc/bcc から組み立てる
		recips := []string{}
		for _, k := range []string{"to", "cc", "bcc"} {
			if ids, ok := it[k].([]string); ok {
				recips = append(recips, ids...)
			}
		}
		it["recipients"] = recips
	}
	h.addAdminMailListExtras(items, s.ID)
	h.audit(s.ID, "admin.mail.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// addAdminMailListExtras は一覧に read_by_owner / thread_count / has_attachments を付ける (#41)。
func (h *Hub) addAdminMailListExtras(items []map[string]any, ownerID string) {
	if len(items) == 0 {
		return
	}
	var mailIDs, threadIDs []string
	for _, it := range items {
		if id, _ := it["id"].(string); id != "" {
			mailIDs = append(mailIDs, id)
		}
		if tid, _ := it["thread_id"].(string); tid != "" {
			threadIDs = append(threadIDs, tid)
		}
	}
	mailIDs = uniqueNonEmpty(mailIDs)
	threadIDs = uniqueNonEmpty(threadIDs)
	readByOwner := map[string]bool{}
	if len(mailIDs) > 0 {
		args := append([]any{ownerID}, stringArgs(mailIDs)...)
		if rows, err := h.db.Query(`SELECT mail_id FROM mail_recipients WHERE principal_id=? AND read_at IS NOT NULL AND mail_id IN(`+placeholders(len(mailIDs))+`)`, args...); err == nil {
			for rows.Next() {
				var mid string
				if rows.Scan(&mid) == nil {
					readByOwner[mid] = true
				}
			}
			rows.Close()
		}
	}
	threadCount := map[string]int64{}
	if len(threadIDs) > 0 {
		if rows, err := h.db.Query(`SELECT coalesce(thread_id,id), count(*) FROM mail WHERE coalesce(thread_id,id) IN(`+placeholders(len(threadIDs))+`) GROUP BY coalesce(thread_id,id)`, stringArgs(threadIDs)...); err == nil {
			for rows.Next() {
				var tid string
				var c int64
				if rows.Scan(&tid, &c) == nil {
					threadCount[tid] = c
				}
			}
			rows.Close()
		}
	}
	for _, it := range items {
		id, _ := it["id"].(string)
		tid, _ := it["thread_id"].(string)
		it["read_by_owner"] = readByOwner[id]
		cnt := threadCount[tid]
		if cnt == 0 {
			cnt = 1
		}
		it["thread_count"] = cnt
		hasAtt := false
		if ids, ok := it["attachment_ids"].([]string); ok && len(ids) > 0 {
			hasAtt = true
		}
		it["has_attachments"] = hasAtt
	}
}

func (h *Hub) adminGetMail(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	item, e := h.getMailDetail(id, s.ID, true, false)
	if e != nil {
		if e == errNotFound {
			h.audit(s.ID, "admin.mail.read", id, false, "not_found")
		}
		return 0, nil, e
	}
	// 後方互換のため従来の recipients 配列（read_status と同じ中身）も併記
	if rs, ok := item["read_status"].([]map[string]any); ok {
		item["recipients"] = rs
	}
	h.audit(s.ID, "admin.mail.read", id, true, "")
	return 200, item, nil
}

// adminDeleteMail は管理者によるメール削除 (#41: 削除で SSE mail を配信)。
func (h *Hub) adminDeleteMail(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var n int
	if h.db.QueryRow(`SELECT count(*) FROM mail WHERE id=?`, id).Scan(&n) != nil {
		return 0, nil, errInternal
	}
	if n == 0 {
		h.audit(s.ID, "admin.mail.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if _, err := h.db.Exec(`DELETE FROM mail WHERE id=?`, id); err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.mail.delete", id, true, "")
	h.publishDomainEvent("mail", id, "deleted")
	h.emit(resMail)
	h.publishBadges()
	return 204, nil, nil
}

func (h *Hub) adminListCalls(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	_ = h.sweep()
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("seq", "updated_at", &where, &args)
	if v := strings.TrimSpace(q.Get("from")); v != "" {
		where = append(where, "creator_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("to")); v != "" {
		where = append(where, "target_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		if !slices.Contains([]string{"pending", "claimed", "done", "failed", "cancelled", "expired"}, v) {
			return 0, nil, failEx(400, "bad_request", "不明な status です: "+v, false, false, "")
		}
		where = append(where, "state=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(coalesce(detail_ref,'') LIKE ? ESCAPE '\' OR coalesce(result_ref,'') LIKE ? ESCAPE '\' OR kind LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, p.Limit+1)
	items, err := h.queryCallsLimit(`WHERE `+strings.Join(where, " AND "), p.orderSQL("seq"), args...)
	if err != nil {
		return 0, nil, errInternal
	}
	h.enrichCallNames(items)
	h.enrichCallRefs(items)
	hasMore := len(items) > p.Limit
	if hasMore {
		items = items[:p.Limit]
	}
	var minSeq, maxSeq int64
	for i := range items {
		items[i].ClaimID = ""
		if minSeq == 0 || items[i].Seq < minSeq {
			minSeq = items[i].Seq
		}
		if items[i].Seq > maxSeq {
			maxSeq = items[i].Seq
		}
	}
	h.audit(s.ID, "admin.calls.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// adminGetCall は単体取得 GET /api/admin/calls/{id} (H5)。
func (h *Hub) adminGetCall(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	_ = h.sweep()
	items, err := h.queryCallsLimit(`WHERE id=?`, "seq ASC", id, 1)
	if err != nil {
		return 0, nil, errInternal
	}
	if len(items) == 0 {
		h.audit(s.ID, "admin.calls.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.enrichCallNames(items)
	h.enrichCallRefs(items)
	items[0].ClaimID = ""
	h.audit(s.ID, "admin.calls.read", id, true, "")
	return 200, items[0], nil
}

func (h *Hub) adminCancelCall(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	_ = h.sweep()
	now := h.now().Unix()
	var creator, target string
	if err := h.db.QueryRow(`SELECT creator_id,target_id FROM calls WHERE id=?`, id).Scan(&creator, &target); err != nil {
		h.audit(s.ID, "admin.calls.cancel", id, false, "not_found")
		return 0, nil, errNotFound
	}
	res, err := h.db.Exec(`UPDATE calls SET state='cancelled',claim_id=NULL,lease_until=NULL,updated_at=? WHERE id=? AND state IN('pending','claimed')`, now, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errConflict
	}
	h.audit(s.ID, "admin.calls.cancel", id, true, "")
	h.emit(resCalls, creator, target)
	h.publishDomainEvent("call", id, "cancelled")
	h.publishBadges()
	return 200, map[string]any{"id": id, "state": "cancelled"}, nil
}

// ---- 共有ファイル・アップロード ----

func (h *Hub) adminListFiles(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	rows, err := h.db.Query(`SELECT coalesce(q.seq,0),f.id,f.owner_id,f.name,f.size,f.sha256,f.created_at,coalesce(f.logical_id,f.id),coalesce(f.version,1),coalesce(f.is_latest,1)
		FROM files f LEFT JOIN file_seq q ON q.file_id=f.id WHERE f.complete=1 AND coalesce(q.seq,0)>? ORDER BY coalesce(q.seq,0) DESC LIMIT 200`, from)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var seq, size, at, ver int64
		var id, owner, name, sha, lid string
		var isLatest bool
		if rows.Scan(&seq, &id, &owner, &name, &size, &sha, &at, &lid, &ver, &isLatest) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"seq": seq, "id": id, "owner_id": owner, "name": name, "size": size,
			"sha256": sha, "created_at": rfc(at), "logical_id": lid, "version": ver, "is_latest": isLatest,
		})
	}
	rows.Close()
	h.audit(s.ID, "admin.files.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminDownloadFile(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	u, err := h.getUpload(id)
	if errors.Is(err, sql.ErrNoRows) || !u.Complete {
		h.audit(s.ID, "admin.files.download", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	rng := r.Header.Get("Range")
	if len(rng) > 64 {
		rng = rng[:64]
	}
	h.audit(s.ID, "admin.files.download", id, true, rng)
	return 200, download{h.filePath(u.ID), u.Name, u.SHA, time.Unix(u.Create, 0)}, nil
}

func (h *Hub) adminDeleteFile(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	if _, err := h.getUpload(id); err != nil {
		h.audit(s.ID, "admin.files.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if h.removeFile(id) != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.files.delete", id, true, "")
	h.emit(resFiles)
	h.publishDomainEvent("file", id, "deleted")
	return 204, nil, nil
}

func (h *Hub) adminListUploads(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT f.id,f.owner_id,f.name,f.size,f.part_size,f.created_at,
		(SELECT count(*) FROM upload_parts p WHERE p.file_id=f.id)
		FROM files f WHERE f.complete=0 ORDER BY f.created_at DESC LIMIT 200`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, owner, name string
		var size, partSize, at, parts int64
		if rows.Scan(&id, &owner, &name, &size, &partSize, &at, &parts) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"id": id, "owner_id": owner, "name": name, "size": size,
			"part_size": partSize, "received_parts": parts, "created_at": rfc(at),
		})
	}
	rows.Close()
	h.audit(s.ID, "admin.uploads.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminDeleteUpload(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	u, err := h.getUpload(id)
	if errors.Is(err, sql.ErrNoRows) || u.Complete {
		h.audit(s.ID, "admin.uploads.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	if h.removeFile(id) != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.uploads.delete", id, true, "")
	return 204, nil, nil
}

// ---- ジョブ・表札・AIタスク・転送 ----

func (h *Hub) adminListJobs(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	h.sweepJobs()
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("rowid", "updated_at", &where, &args)
	if v := strings.TrimSpace(q.Get("device_id")); v != "" {
		where = append(where, "device_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("status")); v != "" {
		if !slices.Contains([]string{"queued", "running", "awaiting_approval", "succeeded", "failed", "cancelled", "unknown"}, v) {
			return 0, nil, failEx(400, "bad_request", "不明な status です: "+v, false, false, "")
		}
		where = append(where, "state=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(id LIKE ? ESCAPE '\' OR kind LIKE ? ESCAPE '\' OR requester_id LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT rowid,id,device_id,requester_id,kind,state,exit_code,truncated,created_at,updated_at,args,coalesce(detail,'')
		FROM jobs WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("rowid")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	seqs := []int64{}
	var pids []string
	for rows.Next() {
		var rid int64
		var id, dev, req, kind, state, argsRaw, detailRaw string
		var exit sql.NullInt64
		var trunc bool
		var created, updated int64
		if rows.Scan(&rid, &id, &dev, &req, &kind, &state, &exit, &trunc, &created, &updated, &argsRaw, &detailRaw) != nil {
			return 0, nil, errInternal
		}
		m := map[string]any{
			"cursor": encodeCursor(rid),
			"id":     id, "device_id": dev, "requester_id": req, "kind": kind,
			"state": state, "truncated": trunc, "created_at": rfc(created), "updated_at": rfc(updated),
		}
		if exit.Valid {
			m["exit_code"] = exit.Int64
		}
		applyJobPayloadDetail(m, kind, argsRaw, detailRaw)
		items = append(items, m)
		seqs = append(seqs, rid)
		pids = append(pids, dev, req)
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
	rows.Close()
	names := batchPrincipalNames(h, pids)
	for _, it := range items {
		if n := names[it["requester_id"].(string)]; n != "" {
			it["requester_name"] = n
		}
		if n := names[it["device_id"].(string)]; n != "" {
			it["device_name"] = n
		}
	}
	h.audit(s.ID, "admin.jobs.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// adminGetJob は単体取得 GET /api/admin/jobs/{id} (H5)。出力ではなくメタ情報+引数プレビューを返す。
func (h *Hub) adminGetJob(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	h.sweepJobs()
	var dev, req, kind, state, argsRaw, detailRaw string
	var exit sql.NullInt64
	var trunc bool
	var created, updated int64
	err := h.db.QueryRow(`SELECT device_id,requester_id,kind,state,exit_code,truncated,created_at,updated_at,args,coalesce(detail,'') FROM jobs WHERE id=?`, id).
		Scan(&dev, &req, &kind, &state, &exit, &trunc, &created, &updated, &argsRaw, &detailRaw)
	if errors.Is(err, sql.ErrNoRows) {
		h.audit(s.ID, "admin.jobs.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	m := map[string]any{
		"id": id, "device_id": dev, "requester_id": req, "kind": kind,
		"state": state, "truncated": trunc, "created_at": rfc(created), "updated_at": rfc(updated),
	}
	if exit.Valid {
		m["exit_code"] = exit.Int64
	}
	applyJobPayloadDetail(m, kind, argsRaw, detailRaw)
	names := batchPrincipalNames(h, []string{dev, req})
	if n := names[req]; n != "" {
		m["requester_name"] = n
	}
	if n := names[dev]; n != "" {
		m["device_name"] = n
	}
	h.audit(s.ID, "admin.jobs.read", id, true, "")
	return 200, m, nil
}

func (h *Hub) adminCancelJob(r *http.Request, s *session) (int, any, *apiError) {
	return h.cancelJob(r, s)
}

func (h *Hub) adminListSigns(_ *http.Request, s *session) (int, any, *apiError) {
	now := h.now().Unix()
	rows, err := h.db.Query(`SELECT device_id,state,coalesce(reason,''),set_by,coalesce(expires_at,0) FROM signs ORDER BY device_id`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var dev, state, reason, setBy string
		var exp int64
		if rows.Scan(&dev, &state, &reason, &setBy, &exp) != nil {
			return 0, nil, errInternal
		}
		m := map[string]any{"device_id": dev, "state": state, "reason": reason, "set_by": setBy, "expired": exp > 0 && exp <= now}
		if exp > 0 {
			m["expires_at"] = rfc(exp)
		}
		items = append(items, m)
	}
	rows.Close()
	h.audit(s.ID, "admin.signs.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminDeleteSign(r *http.Request, s *session) (int, any, *apiError) {
	dev := r.PathValue("device_id")
	res, err := h.db.Exec(`DELETE FROM signs WHERE device_id=?`, dev)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		h.audit(s.ID, "admin.signs.delete", dev, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.signs.delete", dev, true, "")
	h.publishDomainEvent("sign", dev, "cleared")
	return 204, nil, nil
}

func (h *Hub) adminListAITasks(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("rowid", "created_at", &where, &args)
	if v := strings.TrimSpace(q.Get("principal")); v != "" {
		where = append(where, "requester_id=?")
		args = append(args, v)
	}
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
		where = append(where, `(id LIKE ? ESCAPE '\' OR coalesce(request,'') LIKE ? ESCAPE '\' OR requester_id LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT rowid,id,requester_id,state,coalesce(request,''),created_at FROM ai_tasks WHERE `+
		strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("rowid")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	seqs := []int64{}
	for rows.Next() {
		var rid, created int64
		var id, req, state, model string
		if rows.Scan(&rid, &id, &req, &state, &model, &created) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"cursor": encodeCursor(rid), "id": id, "requester_id": req, "state": state, "model": model, "created_at": rfc(created),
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
	rows.Close()
	var pids []string
	for _, it := range items {
		if v, _ := it["requester_id"].(string); v != "" {
			pids = append(pids, v)
		}
	}
	names := batchPrincipalNames(h, pids)
	for _, it := range items {
		if v, _ := it["requester_id"].(string); v != "" {
			if n := names[v]; n != "" {
				it["requester_name"] = n
			}
		}
	}
	h.audit(s.ID, "admin.ai.tasks.list", "", true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// adminGetAITask は単体取得 GET /api/admin/ai/tasks/{id} (H5)。
func (h *Hub) adminGetAITask(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var req, state, model, result string
	var created int64
	err := h.db.QueryRow(`SELECT requester_id,state,coalesce(request,''),coalesce(result,''),created_at FROM ai_tasks WHERE id=?`, id).
		Scan(&req, &state, &model, &result, &created)
	if errors.Is(err, sql.ErrNoRows) {
		h.audit(s.ID, "admin.ai.tasks.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	m := map[string]any{
		"id": id, "task_id": id, "requester_id": req, "state": state, "model": model,
		"result": result, "created_at": rfc(created),
	}
	if state == "failed" || state == "cancelled" {
		m["error"] = result
		delete(m, "result")
	}
	if n := batchPrincipalNames(h, []string{req})[req]; n != "" {
		m["requester_name"] = n
	}
	h.audit(s.ID, "admin.ai.tasks.read", id, true, "")
	return 200, m, nil
}

func (h *Hub) adminCancelAITask(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var state string
	if err := h.db.QueryRow(`SELECT state FROM ai_tasks WHERE id=?`, id).Scan(&state); err != nil {
		h.audit(s.ID, "admin.ai.tasks.cancel", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if state != "running" {
		return 0, nil, errConflict
	}
	h.cancelAITask(id)
	h.db.Exec(`UPDATE ai_tasks SET state='cancelled',result='管理者により中止されました' WHERE id=? AND state='running'`, id)
	h.audit(s.ID, "admin.ai.tasks.cancel", id, true, "")
	h.publishDomainEvent("ai_task", id, "cancelled")
	return 200, map[string]any{"id": id, "state": "cancelled"}, nil
}

func (h *Hub) adminDeviceTransfers(r *http.Request, s *session) (int, any, *apiError) {
	dev := r.PathValue("id")
	rows, err := h.db.Query(`SELECT job_id,kind,requester_id,path,coalesce(name,''),coalesce(file_id,''),size,coalesce(sha256,''),received,created_at
		FROM transfers WHERE device_id=? ORDER BY created_at DESC LIMIT 200`, dev)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var jobID, kind, req, path, name, fileID, sha string
		var size, received, at int64
		if rows.Scan(&jobID, &kind, &req, &path, &name, &fileID, &size, &sha, &received, &at) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{
			"job_id": jobID, "kind": kind, "requester_id": req, "path": path,
			"name": name, "file_id": fileID, "size": size, "sha256": sha,
			"received": received, "created_at": rfc(at),
		})
	}
	rows.Close()
	h.audit(s.ID, "admin.transfers.list", dev, true, "")
	return 200, map[string]any{"items": items}, nil
}

// ---- トークン・OAuth・セッション・ペアリング (秘密値やハッシュは絶対に返さない) ----

func (h *Hub) queryAdminTokens(where string, args ...any) ([]map[string]any, error) {
	rows, err := h.db.Query(`SELECT id,principal_id,type,coalesce(label,''),coalesce(client_id,''),coalesce(reauth_until,0),coalesce(expires_at,0),coalesce(revoked_at,0),created_at
		FROM tokens `+where+` ORDER BY created_at DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, pid, typ, label, client string
		var reauth, exp, rev, created int64
		if err := rows.Scan(&id, &pid, &typ, &label, &client, &reauth, &exp, &rev, &created); err != nil {
			return nil, err
		}
		m := map[string]any{
			"id": id, "principal_id": pid, "type": typ, "label": label,
			"client_id": client, "created_at": rfc(created), "revoked": rev > 0,
		}
		if reauth > 0 {
			m["reauth_until"] = rfc(reauth)
		}
		if exp > 0 {
			m["expires_at"] = rfc(exp)
		}
		if rev > 0 {
			m["revoked_at"] = rfc(rev)
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func (h *Hub) adminListTokens(_ *http.Request, s *session) (int, any, *apiError) {
	items, err := h.queryAdminTokens("")
	if err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.tokens.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminListPrincipalTokens(r *http.Request, s *session) (int, any, *apiError) {
	pid := r.PathValue("id")
	items, err := h.queryAdminTokens(`WHERE principal_id=?`, pid)
	if err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.tokens.list", pid, true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminListOAuthRequests(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,data,expires_at FROM codes WHERE type='oauth_request' AND used_at IS NULL AND expires_at>? ORDER BY expires_at DESC LIMIT 200`, h.now().Unix())
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, raw string
		var exp int64
		if rows.Scan(&id, &raw, &exp) != nil {
			continue
		}
		var q oauthReq
		if json.Unmarshal([]byte(raw), &q) != nil {
			continue
		}
		items = append(items, map[string]any{
			"id": id, "client_id": q.Client, "client_name": q.Name,
			"redirect_uri": q.Redirect, "expires_at": rfc(exp),
		})
	}
	rows.Close()
	h.audit(s.ID, "admin.oauth.requests.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminListOAuthClients(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,coalesce(name,''),redirect_uris,coalesce(principal_id,''),created_at FROM oauth_clients ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, urisRaw, pid string
		var created int64
		if rows.Scan(&id, &name, &urisRaw, &pid, &created) != nil {
			continue
		}
		var uris []string
		_ = json.Unmarshal([]byte(urisRaw), &uris)
		items = append(items, map[string]any{
			"id": id, "name": name, "redirect_uris": uris, "principal_id": pid, "created_at": rfc(created),
		})
	}
	rows.Close()
	h.audit(s.ID, "admin.oauth.clients.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminDeleteOAuthClient(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	now := h.now().Unix()
	tx, err := h.db.Begin()
	if err != nil {
		return 0, nil, errInternal
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE tokens SET revoked_at=? WHERE client_id=? AND type IN('oauth_access','oauth_refresh') AND revoked_at IS NULL`, now, id); err != nil {
		return 0, nil, errInternal
	}
	res, err := tx.Exec(`DELETE FROM oauth_clients WHERE id=?`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		_ = tx.Rollback()
		h.audit(s.ID, "admin.oauth.clients.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if tx.Commit() != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.oauth.clients.delete", id, true, "")
	return 204, nil, nil
}

func (h *Hub) adminListSessions(_ *http.Request, s *session) (int, any, *apiError) {
	items, err := h.queryAdminTokens(`WHERE type='session' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)`, h.now().Unix())
	if err != nil {
		return 0, nil, errInternal
	}
	h.audit(s.ID, "admin.sessions.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

func (h *Hub) adminDeleteSession(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	res, err := h.db.Exec(`UPDATE tokens SET revoked_at=? WHERE id=? AND type='session' AND revoked_at IS NULL`, h.now().Unix(), id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		h.audit(s.ID, "admin.sessions.delete", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.sessions.delete", id, true, "")
	h.publishDomainEvent("session", id, "revoked")
	return 204, nil, nil
}

func (h *Hub) adminListPendingPairing(_ *http.Request, s *session) (int, any, *apiError) {
	h.audit(s.ID, "admin.pairing.pending", "", true, "")
	return 200, map[string]any{"items": h.pendingPairingItems()}, nil
}

func (h *Hub) pendingPairingItems() []map[string]any {
	rows, err := h.db.Query(`SELECT id,data,expires_at FROM codes WHERE type='pairing' AND used_at IS NULL AND expires_at>? ORDER BY expires_at DESC LIMIT 200`, h.now().Unix())
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, raw string
		var exp int64
		if rows.Scan(&id, &raw, &exp) != nil {
			continue
		}
		var p pairing
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue
		}
		// pairing.Secret は絶対に返さない
		items = append(items, map[string]any{
			"id": id, "name": p.Name, "expires_at": rfc(exp),
		})
	}
	return items
}

// ---- 概要・SSEイベントストリーム ----

func (h *Hub) overviewCounts() map[string]any {
	var principals, callsPending, approvalsPending, jobsRunning, aiRunning, filesTotal, uploadsPending, mailTotal, boardThreads int64
	_ = h.db.QueryRow(`SELECT count(*) FROM principals`).Scan(&principals)
	_ = h.db.QueryRow(`SELECT count(*) FROM calls WHERE state IN('pending','claimed')`).Scan(&callsPending)
	_ = h.db.QueryRow(`SELECT count(*) FROM approvals WHERE state='pending'`).Scan(&approvalsPending)
	_ = h.db.QueryRow(`SELECT count(*) FROM jobs WHERE state IN('queued','running','awaiting_approval')`).Scan(&jobsRunning)
	_ = h.db.QueryRow(`SELECT count(*) FROM ai_tasks WHERE state='running'`).Scan(&aiRunning)
	_ = h.db.QueryRow(`SELECT count(*) FROM files WHERE complete=1 AND is_latest=1`).Scan(&filesTotal)
	_ = h.db.QueryRow(`SELECT count(*) FROM files WHERE complete=0`).Scan(&uploadsPending)
	_ = h.db.QueryRow(`SELECT count(*) FROM mail`).Scan(&mailTotal)
	_ = h.db.QueryRow(`SELECT count(*) FROM board_threads`).Scan(&boardThreads)
	return map[string]any{
		"principals":        principals,
		"calls_active":      callsPending,
		"approvals_pending": approvalsPending,
		"jobs_active":       jobsRunning,
		"ai_tasks_running":  aiRunning,
		"files_latest":      filesTotal,
		"uploads_pending":   uploadsPending,
		"mail_total":        mailTotal,
		"board_threads":     boardThreads,
	}
}

func (h *Hub) adminOverview(_ *http.Request, s *session) (int, any, *apiError) {
	_ = h.sweep()
	h.sweepApprovals()
	h.sweepJobs()
	h.audit(s.ID, "admin.overview", "", true, "")
	return 200, h.overviewCounts(), nil
}

// adminDashboard は概要画面が必要とする情報を1JSONにまとめて返す (H6)。
func (h *Hub) adminDashboard(_ *http.Request, s *session) (int, any, *apiError) {
	_ = h.sweep()
	h.sweepApprovals()
	h.sweepJobs()
	counts := h.overviewCounts()

	// 緊急停止の一覧 (対象名付き)
	stops := []map[string]any{}
	var stopTargets []string
	stopRows, err := h.db.Query(`SELECT id,scope,coalesce(target,''),coalesce(reason,''),created_at FROM stops ORDER BY rowid DESC`)
	if err == nil {
		for stopRows.Next() {
			var id, scope, target, reason string
			var created int64
			if stopRows.Scan(&id, &scope, &target, &reason, &created) == nil {
				stops = append(stops, map[string]any{"id": id, "scope": scope, "target": target, "reason": reason, "created_at": rfc(created)})
				if (scope == "principal" || scope == "device") && target != "" {
					stopTargets = append(stopTargets, target)
				}
			}
		}
		stopRows.Close()
	}
	if len(stopTargets) > 0 {
		names := batchPrincipalNames(h, stopTargets)
		for _, st := range stops {
			if n := names[st["target"].(string)]; n != "" {
				st["target_name"] = n
			}
		}
	}

	// 承認待ち上位5件 (名前・コマンドプレビュー付き)
	pendingApprovals, _, err := h.queryApprovalItems("state='pending'", "expires_at ASC", 5)
	if err != nil {
		return 0, nil, errInternal
	}

	// 端末一覧 (表札・警告・オンライン付き)
	var devices []map[string]any
	if recs, err := h.loadDeviceRecords(); err == nil {
		devices = h.deviceItems(recs, s.Principal)
	} else {
		devices = []map[string]any{}
	}

	recentAudit := h.recentAuditItems(6)
	h.audit(s.ID, "admin.dashboard", "", true, "")
	return 200, map[string]any{
		"counts":            counts,
		"active_stops":      stops,
		"pending_approvals": pendingApprovals,
		"devices":           devices,
		"pending_pairings":  h.pendingPairingItems(),
		"recent_audit":      recentAudit,
	}, nil
}

// recentAuditItems は閲覧系 (read=true) を除いた直近の監査ログを enrichment 付きで返す。
func (h *Hub) recentAuditItems(limit int) []map[string]any {
	rows, err := h.db.Query(`SELECT seq,at,coalesce(actor_id,''),action,coalesce(target,''),allowed,coalesce(detail,'')
		FROM audit ORDER BY seq DESC LIMIT ?`, limit*25)
	if err != nil {
		return []map[string]any{}
	}
	items := []map[string]any{}
	for rows.Next() {
		var seq, at int64
		var actor, action, target, detail string
		var allowed bool
		if rows.Scan(&seq, &at, &actor, &action, &target, &allowed, &detail) == nil {
			items = append(items, map[string]any{"seq": seq, "cursor": encodeCursor(seq), "at": rfc(at), "actor_id": actor,
				"action": action, "target": target, "allowed": allowed, "detail": detail})
		}
	}
	rows.Close()
	h.enrichAuditItems(items)
	out := make([]map[string]any, 0, limit)
	for _, it := range items {
		if read, _ := it["read"].(bool); read {
			continue
		}
		out = append(out, it)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// jobItemByID は単体取得・SSE event: job で共用する、名前と引数プレビュー付きのジョブ情報 (監査なし)。
func (h *Hub) jobItemByID(id string) (map[string]any, bool) {
	var dev, req, kind, state, argsRaw, detailRaw string
	var exit sql.NullInt64
	var trunc bool
	var created, updated int64
	err := h.db.QueryRow(`SELECT device_id,requester_id,kind,state,exit_code,truncated,created_at,updated_at,args,coalesce(detail,'') FROM jobs WHERE id=?`, id).
		Scan(&dev, &req, &kind, &state, &exit, &trunc, &created, &updated, &argsRaw, &detailRaw)
	if err != nil {
		return nil, false
	}
	m := map[string]any{
		"id": id, "device_id": dev, "requester_id": req, "kind": kind,
		"state": state, "truncated": trunc, "created_at": rfc(created), "updated_at": rfc(updated),
	}
	if exit.Valid {
		m["exit_code"] = exit.Int64
	}
	applyJobPayloadDetail(m, kind, argsRaw, detailRaw)
	names := batchPrincipalNames(h, []string{dev, req})
	if n := names[req]; n != "" {
		m["requester_name"] = n
	}
	if n := names[dev]; n != "" {
		m["device_name"] = n
	}
	return m, true
}

func (h *Hub) publishJobEvent(id string) {
	// ライブ画面のジョブは毎フレームの SSE 配信を省く (#27)
	if h.isLiveJob(id) {
		return
	}
	var argsRaw string
	if h.db.QueryRow(`SELECT coalesce(args,'') FROM jobs WHERE id=?`, id).Scan(&argsRaw) == nil && jobArgsLive(argsRaw) {
		return
	}
	if item, ok := h.jobItemByID(id); ok {
		h.publishTypedEvent("job", item)
	}
}

// adminGetFile は単体取得 GET /api/admin/files/{id} (メタ情報。中身は既存の /content) (H5)。
func (h *Hub) adminGetFile(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var seq, size, at, ver int64
	var owner, name, sha, lid string
	var isLatest, complete bool
	err := h.db.QueryRow(`SELECT coalesce(q.seq,0),f.owner_id,f.name,f.size,f.sha256,f.created_at,coalesce(f.logical_id,f.id),coalesce(f.version,1),coalesce(f.is_latest,1),f.complete
		FROM files f LEFT JOIN file_seq q ON q.file_id=f.id WHERE f.id=?`, id).
		Scan(&seq, &owner, &name, &size, &sha, &at, &lid, &ver, &isLatest, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		h.audit(s.ID, "admin.files.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	m := map[string]any{
		"seq": seq, "id": id, "owner_id": owner, "name": name, "size": size,
		"sha256": sha, "created_at": rfc(at), "logical_id": lid, "version": ver, "is_latest": isLatest,
		"complete": complete,
	}
	if n := batchPrincipalNames(h, []string{owner})[owner]; n != "" {
		m["owner_name"] = n
	}
	if complete {
		m["content_url"] = "/api/admin/files/" + id + "/content"
	}
	h.audit(s.ID, "admin.files.read", id, true, "")
	return 200, m, nil
}

// adminEvents は署名付き管理者専用の SSE ストリーム(15秒 heartbeat & Last-Event-ID 対応)。
func (h *Hub) adminEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store")
	if !h.allowRate(clientIP(r)) {
		write(w, 429, fail(429, "rate_limited", "回数の上限を超えました"))
		return
	}
	s := h.authenticate(r)
	if s == nil {
		write(w, 401, errAuth)
		return
	}
	if s.Kind != "admin" || s.Type != "session" {
		h.audit(s.ID, "admin.access", r.Method+" "+r.URL.Path, false, "")
		write(w, 403, errForbid)
		return
	}
	if e := h.checkOwner(r, s, "admin"); e != nil {
		write(w, e.Status, e)
		return
	}
	var lastID int64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			write(w, 400, errBad)
			return
		}
		lastID = n
	}

	maxSubs := int(h.setting("admin_events_max_total"))
	if maxSubs <= 0 {
		maxSubs = 16
	}
	ch := make(chan adminEvent, 64)
	h.adminSubMu.Lock()
	if len(h.adminSubs) >= maxSubs {
		h.adminSubMu.Unlock()
		write(w, 429, fail(429, "rate_limited", "管理者イベント接続の上限に達しました"))
		return
	}
	perSess := 0
	for _, sub := range h.adminSubs {
		if sub.tokenID == s.TokenID {
			perSess++
		}
	}
	if perSess >= 4 {
		h.adminSubMu.Unlock()
		write(w, 429, fail(429, "rate_limited", "同一セッションのイベント接続上限に達しました"))
		return
	}
	h.adminSubs[ch] = adminSub{tokenID: s.TokenID, adminID: s.ID}
	h.adminSubMu.Unlock()
	h.audit(s.ID, "admin.events.open", "", true, strconv.FormatInt(lastID, 10))
	defer func() {
		h.adminSubMu.Lock()
		delete(h.adminSubs, ch)
		h.adminSubMu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(200)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	send := func(ev adminEvent) bool {
		var b []byte
		var err error
		if ev.Payload != nil {
			b, err = json.Marshal(ev.Payload)
		} else {
			b, err = json.Marshal(ev)
		}
		if err != nil || !utf8.Valid(b) {
			return false
		}
		name := ev.eventName()
		var line string
		if name == "audit" && ev.Payload == nil {
			line = fmt.Sprintf("id: %d\nevent: audit\ndata: %s\n\n", ev.Seq, b)
		} else {
			// audit 以外は id を付けない (Last-Event-ID は audit の seq だけを指す)
			line = fmt.Sprintf("event: %s\ndata: %s\n\n", name, b)
		}
		if _, err := io.WriteString(w, line); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	// Last-Event-ID が指定されていれば欠落分を安全に再送(最大100件)
	if lastID > 0 {
		rows, err := h.db.Query(`SELECT seq,at,coalesce(actor_id,''),action,coalesce(target,''),allowed,coalesce(detail,'')
			FROM audit WHERE seq>? ORDER BY seq LIMIT 100`, lastID)
		if err == nil {
			var replay []adminEvent
			for rows.Next() {
				var ev adminEvent
				var at int64
				if rows.Scan(&ev.Seq, &at, &ev.ActorID, &ev.Action, &ev.Target, &ev.Allowed, &ev.Detail) == nil {
					if isReadOnlyAuditAction(ev.Action) {
						continue // 閲覧系の監査ノイズは再送しない
					}
					ev.Event = "audit"
					ev.At = rfc(at)
					replay = append(replay, ev)
				}
			}
			rows.Close()
			for _, ev := range replay {
				if !send(ev) {
					return
				}
			}
		}
	}
	if _, err := io.WriteString(w, ": connected\n\n"); err != nil || rc.Flush() != nil {
		return
	}
	// 接続直後に現在のバッジ件数を1回だけ送る (30秒ポーリングの置き換え用)。
	if !send(adminEvent{Event: "badges", Payload: h.badgeCounts(s.ID)}) {
		return
	}

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if !send(ev) {
				return
			}
		case <-heartbeat.C:
			// 接続中も管理者セッション有効性を再確認
			var valid int
			nowUnix := h.now().Unix()
			_ = h.db.QueryRow(`SELECT count(*) FROM tokens t JOIN principals p ON p.id=t.principal_id
				WHERE t.id=? AND t.revoked_at IS NULL AND p.disabled=0 AND (t.expires_at IS NULL OR t.expires_at>?) AND coalesce(t.reauth_until,0)>?`,
				s.TokenID, nowUnix, nowUnix).Scan(&valid)
			if valid != 1 {
				return
			}
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}
