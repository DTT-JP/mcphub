// 署名付き管理者専用の完全可視化 API (/api/admin/*)。閲覧系を含む全アクセスを audit へ記録する。
package hub

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type adminEvent struct {
	Seq     int64  `json:"seq"`
	At      string `json:"at"`
	ActorID string `json:"actor_id"`
	Action  string `json:"action"`
	Target  string `json:"target"`
	Allowed bool   `json:"allowed"`
	Detail  string `json:"detail"`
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

func excerptText(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}

// ---- メール (一覧は抜粋のみ、詳細は全文＋既読状況) ----

func (h *Hub) adminListMail(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	rows, err := h.db.Query(`SELECT m.seq,m.id,m.sender_id,coalesce(m.subject,''),coalesce(m.body,''),
		coalesce(m.reply_to,''),coalesce(m.urgency,''),m.created_at,
		coalesce((SELECT group_concat(r.principal_id) FROM mail_recipients r WHERE r.mail_id=m.id),'')
		FROM mail m WHERE m.seq>? ORDER BY m.seq DESC LIMIT 200`, from)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	next := from
	for rows.Next() {
		var seq, at int64
		var id, sender, subject, body, reply, urgency, recips string
		if rows.Scan(&seq, &id, &sender, &subject, &body, &reply, &urgency, &at, &recips) != nil {
			return 0, nil, errInternal
		}
		if seq > next {
			next = seq
		}
		items = append(items, map[string]any{
			"seq": seq, "id": id, "sender_id": sender, "subject": subject,
			"excerpt": excerptText(body, 120), "reply_to": reply, "urgency": urgency,
			"recipients": strings.FieldsFunc(recips, func(c rune) bool { return c == ',' }),
			"created_at": rfc(at),
		})
	}
	h.audit(s.ID, "admin.mail.list", "", true, "")
	return 200, map[string]any{"items": items, "next_after": next}, nil
}

func (h *Hub) adminGetMail(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	var seq, at int64
	var sender, subject, body, reply, urgency string
	err := h.db.QueryRow(`SELECT seq,sender_id,coalesce(subject,''),coalesce(body,''),coalesce(reply_to,''),coalesce(urgency,''),created_at
		FROM mail WHERE id=?`, id).Scan(&seq, &sender, &subject, &body, &reply, &urgency, &at)
	if err == sql.ErrNoRows {
		h.audit(s.ID, "admin.mail.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	if err != nil {
		return 0, nil, errInternal
	}
	rRows, err := h.db.Query(`SELECT principal_id,coalesce(read_at,0) FROM mail_recipients WHERE mail_id=?`, id)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rRows.Close()
	recipients := []map[string]any{}
	for rRows.Next() {
		var pid string
		var readAt int64
		if rRows.Scan(&pid, &readAt) == nil {
			m := map[string]any{"principal_id": pid, "read": readAt > 0}
			if readAt > 0 {
				m["read_at"] = rfc(readAt)
			}
			recipients = append(recipients, m)
		}
	}
	rRows.Close()
	aRows, err := h.db.Query(`SELECT file_id FROM mail_attachments WHERE mail_id=?`, id)
	attachments := []string{}
	if err == nil {
		for aRows.Next() {
			var fid string
			if aRows.Scan(&fid) == nil {
				attachments = append(attachments, fid)
			}
		}
		aRows.Close()
	}
	h.audit(s.ID, "admin.mail.read", id, true, "")
	return 200, map[string]any{
		"seq": seq, "id": id, "sender_id": sender, "subject": subject, "body": body,
		"reply_to": reply, "urgency": urgency, "created_at": rfc(at),
		"recipients": recipients, "attachment_ids": attachments,
	}, nil
}

// ---- 呼び出し ----

func (h *Hub) adminListCalls(r *http.Request, s *session) (int, any, *apiError) {
	from, e := after(r)
	if e != nil {
		return 0, nil, e
	}
	_ = h.sweep()
	items, err := h.queryCalls(`WHERE seq>?`, from)
	if err != nil {
		return 0, nil, errInternal
	}
	for i := range items {
		items[i].ClaimID = ""
	}
	if len(items) > 0 {
		from = items[len(items)-1].Seq
	}
	h.audit(s.ID, "admin.calls.list", "", true, "")
	return 200, map[string]any{"items": items, "next_after": from}, nil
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

func (h *Hub) adminListJobs(_ *http.Request, s *session) (int, any, *apiError) {
	h.sweepJobs()
	rows, err := h.db.Query(`SELECT id,device_id,requester_id,kind,state,exit_code,truncated,created_at,updated_at
		FROM jobs ORDER BY updated_at DESC LIMIT 200`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, dev, req, kind, state string
		var exit sql.NullInt64
		var trunc bool
		var created, updated int64
		if rows.Scan(&id, &dev, &req, &kind, &state, &exit, &trunc, &created, &updated) != nil {
			return 0, nil, errInternal
		}
		m := map[string]any{
			"id": id, "device_id": dev, "requester_id": req, "kind": kind,
			"state": state, "truncated": trunc, "created_at": rfc(created), "updated_at": rfc(updated),
		}
		if exit.Valid {
			m["exit_code"] = exit.Int64
		}
		items = append(items, m)
	}
	h.audit(s.ID, "admin.jobs.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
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
	return 204, nil, nil
}

func (h *Hub) adminListAITasks(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,requester_id,state,coalesce(request,''),created_at FROM ai_tasks ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, req, state, model string
		var created int64
		if rows.Scan(&id, &req, &state, &model, &created) != nil {
			return 0, nil, errInternal
		}
		items = append(items, map[string]any{"id": id, "requester_id": req, "state": state, "model": model, "created_at": rfc(created)})
	}
	h.audit(s.ID, "admin.ai.tasks.list", "", true, "")
	return 200, map[string]any{"items": items}, nil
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
	items, err := h.queryAdminTokens(`WHERE type='session' AND revoked_at IS NULL`)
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
	return 204, nil, nil
}

func (h *Hub) adminListPendingPairing(_ *http.Request, s *session) (int, any, *apiError) {
	rows, err := h.db.Query(`SELECT id,data,expires_at FROM codes WHERE type='pairing' AND used_at IS NULL AND expires_at>? ORDER BY expires_at DESC LIMIT 200`, h.now().Unix())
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
		var p pairing
		if json.Unmarshal([]byte(raw), &p) != nil {
			continue
		}
		// pairing.Secret は絶対に返さない
		items = append(items, map[string]any{
			"id": id, "name": p.Name, "expires_at": rfc(exp),
		})
	}
	h.audit(s.ID, "admin.pairing.pending", "", true, "")
	return 200, map[string]any{"items": items}, nil
}

// ---- 概要・SSEイベントストリーム ----

func (h *Hub) adminOverview(_ *http.Request, s *session) (int, any, *apiError) {
	_ = h.sweep()
	h.sweepApprovals()
	h.sweepJobs()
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
	h.audit(s.ID, "admin.overview", "", true, "")
	return 200, map[string]any{
		"principals":        principals,
		"calls_active":      callsPending,
		"approvals_pending": approvalsPending,
		"jobs_active":       jobsRunning,
		"ai_tasks_running":  aiRunning,
		"files_latest":      filesTotal,
		"uploads_pending":   uploadsPending,
		"mail_total":        mailTotal,
		"board_threads":     boardThreads,
	}, nil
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
	h.adminSubs[ch] = struct{}{}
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
		b, err := json.Marshal(ev)
		if err != nil || !utf8.Valid(b) {
			return false
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: audit\ndata: %s\n\n", ev.Seq, b); err != nil {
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
			_ = h.db.QueryRow(`SELECT count(*) FROM tokens t JOIN principals p ON p.id=t.principal_id
				WHERE t.id=? AND t.revoked_at IS NULL AND p.disabled=0 AND (t.expires_at IS NULL OR t.expires_at>?)`,
				s.TokenID, h.now().Unix()).Scan(&valid)
			if valid != 1 {
				return
			}
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}
