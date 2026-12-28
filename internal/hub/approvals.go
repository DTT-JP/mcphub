// 承認(仕様3の「承認必須」)。許可は「今回だけ」か、valid_for_sec の間の同じ対象。
package hub

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
)

type pending struct {
	Permission, Device, Path, Job, File, Summary, Reason, Risk string
}

func classifyApprovalRisk(perm string) string {
	for _, p := range strings.Split(perm, ",") {
		switch strings.TrimSpace(p) {
		case "cmd.admin", "file.delete":
			return "high"
		}
	}
	for _, p := range strings.Split(perm, ",") {
		switch strings.TrimSpace(p) {
		case "cmd.run", "input.control", "file.write":
			return "medium"
		}
	}
	return "low"
}

// evaluate は全部の権限を確認する。承認が要るものは、有効な承認がなければ need に入れる。
func (h *Hub) evaluate(p Principal, job string, record bool, list ...Access) (ok bool, need []string) {
	for _, a := range list {
		var d Decision
		if record {
			d = h.Authorize(a, p)
		} else {
			d = h.decide(p, a)
		}
		switch {
		case d == Deny:
			return false, nil
		case d == NeedApproval && !h.approved(p.ID, job, a):
			need = append(need, a.Permission)
		}
	}
	return true, need
}

func (h *Hub) approved(requester, job string, a Access) bool {
	path, _ := cleanPath(a.Path)
	var n int
	err := h.db.QueryRow(`SELECT count(*) FROM approvals WHERE requester_id=? AND state='allowed'
		AND instr(','||permission||',', ','||?||',')>0
		AND ((?<>'' AND job_id=?) OR (valid_until>? AND coalesce(device_id,'')=? AND coalesce(path,'')=?))`,
		requester, a.Permission, job, job, h.now().Unix(), a.DeviceID, path).Scan(&n)
	return err == nil && n > 0
}

// requestApproval は承認待ちを作り、持ち主を呼び出す。
func (h *Hub) requestApproval(requester string, p pending) (string, error) {
	id, now := randString(12), h.now().Unix()
	exp := now + h.setting("approval_expire_sec")
	risk := p.Risk
	if risk != "low" && risk != "medium" && risk != "high" && risk != "critical" {
		risk = classifyApprovalRisk(p.Permission)
	}
	reason := p.Reason
	if len(reason) > 500 {
		reason = excerptText(reason, 200)
	}
	summary := p.Summary
	if len(summary) > 500 {
		summary = excerptText(summary, 200)
	}
	if _, err := h.db.Exec(`INSERT INTO approvals(id,requester_id,job_id,permission,summary,state,expires_at,device_id,path,file_id,reason,risk)
		VALUES(?,?,?,?,?,'pending',?,?,?,?,?,?)`, id, requester, p.Job, p.Permission, summary, exp, p.Device, p.Path, p.File, reason, risk); err != nil {
		return "", err
	}
	if owner := h.resolveTarget("owner"); owner != "owner" {
		h.db.Exec(`INSERT INTO calls(id,creator_id,target_id,kind,urgency,state,expires_at,detail_ref,updated_at)
			VALUES(?,?,?,'approval','high','pending',?,?,?)`, randString(12), requester, owner, exp, id, now)
	}
	h.audit(requester, "approval.request", id, true, p.Permission)
	h.recordActivity("approval", requester, p.Device, "承認待ち: "+summary, "approval", id, risk == "high" || risk == "critical", "approval_pending_"+risk)
	h.publishDomainEvent("approval", id, "pending")
	h.publishBadges()
	return id, nil
}

// sweepApprovals は期限切れの承認待ちと、その仕事を閉じる。
// 状態が変化したときは SSE の badges を push する。
func (h *Hub) sweepApprovals() bool {
	now := h.now().Unix()
	var expiredIDs []string
	if rows, err := h.db.Query(`SELECT id FROM approvals WHERE state='pending' AND expires_at<=?`, now); err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				expiredIDs = append(expiredIDs, id)
			}
		}
		rows.Close()
	}
	r1, _ := h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE state='awaiting_approval'
		AND id IN(SELECT job_id FROM approvals WHERE state='pending' AND expires_at<=?)`, now, now)
	r2, _ := h.db.Exec(`UPDATE approvals SET state='expired' WHERE state='pending' AND expires_at<=?`, now)
	n1, _ := r1.RowsAffected()
	n2, _ := r2.RowsAffected()
	for _, id := range expiredIDs {
		h.publishDomainEvent("approval", id, "expired")
	}
	if n1 > 0 || n2 > 0 {
		h.publishBadges()
		return true
	}
	return false
}

func (h *Hub) listApprovals(r *http.Request, s *session) (int, any, *apiError) {
	p, e := h.parseListParams(r, "desc")
	if e != nil {
		return 0, nil, e
	}
	h.sweepApprovals()
	q := r.URL.Query()
	where := []string{"1=1"}
	args := []any{}
	p.applyCursorWhere("rowid", "coalesce(expires_at,0)", &where, &args)

	stateFilter := strings.TrimSpace(q.Get("status"))
	if stateFilter == "" {
		stateFilter = strings.TrimSpace(q.Get("state"))
	}
	if stateFilter != "" && stateFilter != "all" {
		if !slices.Contains([]string{"pending", "allowed", "denied", "expired"}, stateFilter) {
			return 0, nil, errBad
		}
		where = append(where, "state=?")
		args = append(args, stateFilter)
	}
	if v := strings.TrimSpace(q.Get("from")); v != "" {
		where = append(where, "requester_id=?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(q.Get("risk")); v != "" {
		if !slices.Contains([]string{"low", "medium", "high", "critical"}, v) {
			return 0, nil, errBad
		}
		where = append(where, "coalesce(risk,'medium')=?")
		args = append(args, v)
	}
	if p.Q != "" {
		like := likeContains(p.Q)
		where = append(where, `(summary LIKE ? ESCAPE '\' OR coalesce(reason,'') LIKE ? ESCAPE '\' OR permission LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	items, seqs, err := h.queryApprovalItems(strings.Join(where, " AND "), p.orderSQL("rowid"), p.Limit+1, args...)
	if err != nil {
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
	h.audit(s.ID, "admin.approvals.list", stateFilter, true, "")
	return 200, listEnvelope(items, p, hasMore, minSeq, maxSeq), nil
}

// queryApprovalItems は承認一覧・単体取得・ダッシュボード共通の取得+enrichment (H4)。
func (h *Hub) queryApprovalItems(where, orderBy string, limit int, args ...any) ([]map[string]any, []int64, error) {
	qargs := append(append([]any{}, args...), limit)
	rows, err := h.db.Query(`SELECT rowid,id,requester_id,permission,summary,state,coalesce(device_id,''),coalesce(path,''),expires_at,
		coalesce(decided_by,''),coalesce(decided_at,0),coalesce(decision_reason,''),coalesce(reason,''),coalesce(risk,'medium'),
		coalesce(job_id,''),coalesce(file_id,''),coalesce(valid_until,0)
		FROM approvals WHERE `+where+` ORDER BY `+orderBy+` LIMIT ?`, qargs...)
	if err != nil {
		return nil, nil, err
	}
	items := []map[string]any{}
	seqs := []int64{}
	for rows.Next() {
		var rid int64
		var id, req, perm, summary, state, dev, path, decidedBy, decReason, reason, risk, jobID, fileID string
		var exp, decidedAt, validUntil int64
		if rows.Scan(&rid, &id, &req, &perm, &summary, &state, &dev, &path, &exp, &decidedBy, &decidedAt, &decReason, &reason, &risk, &jobID, &fileID, &validUntil) != nil {
			rows.Close()
			return nil, nil, err
		}
		m := map[string]any{
			"cursor": encodeCursor(rid),
			"id":     id, "requester_id": req, "permissions": strings.Split(perm, ","),
			"summary": summary, "reason": reason, "risk": risk,
			"state": state, "device_id": dev, "path": path, "expires_at": rfc(exp),
			"decided_by": decidedBy, "decision_reason": decReason,
			"job_id": jobID, "file_id": fileID,
		}
		if decidedAt > 0 {
			m["decided_at"] = rfc(decidedAt)
		} else {
			m["decided_at"] = ""
		}
		if validUntil > 0 {
			m["valid_until"] = rfc(validUntil)
		}
		items = append(items, m)
		seqs = append(seqs, rid)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	h.enrichApprovalItems(items)
	return items, seqs, nil
}

// enrichApprovalItems は requester_name / device_name / file_name / decided_by_name と、
// 紐づくジョブのコマンド・入力アクションのプレビュー (command / payload_summary / action_detail) を付ける。
func (h *Hub) enrichApprovalItems(items []map[string]any) {
	if len(items) == 0 {
		return
	}
	var pids, fileIDs, jobIDs []string
	for _, it := range items {
		for _, k := range []string{"requester_id", "device_id", "decided_by"} {
			if v, _ := it[k].(string); v != "" {
				pids = append(pids, v)
			}
		}
		if v, _ := it["file_id"].(string); v != "" {
			fileIDs = append(fileIDs, v)
		}
		if v, _ := it["job_id"].(string); v != "" {
			jobIDs = append(jobIDs, v)
		}
	}
	names := batchPrincipalNames(h, pids)
	fileNames := map[string]string{}
	if ids := uniqueNonEmpty(fileIDs); len(ids) > 0 {
		rows, err := h.db.Query(`SELECT id,name FROM files WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...)
		if err == nil {
			for rows.Next() {
				var id, name string
				if rows.Scan(&id, &name) == nil {
					fileNames[id] = name
				}
			}
			rows.Close()
		}
	}
	type jobInfo struct {
		kind, args, detail, deviceID string
	}
	jobs := map[string]jobInfo{}
	if ids := uniqueNonEmpty(jobIDs); len(ids) > 0 {
		rows, err := h.db.Query(`SELECT id,kind,args,coalesce(detail,''),device_id FROM jobs WHERE id IN(`+placeholders(len(ids))+`)`, stringArgs(ids)...)
		if err == nil {
			for rows.Next() {
				var id, kind, args, detail, devID string
				if rows.Scan(&id, &kind, &args, &detail, &devID) == nil {
					jobs[id] = jobInfo{kind, args, detail, devID}
				}
			}
			rows.Close()
		}
	}
	for _, it := range items {
		if v, _ := it["requester_id"].(string); v != "" {
			if n := names[v]; n != "" {
				it["requester_name"] = n
			}
		}
		if v, _ := it["device_id"].(string); v != "" {
			if n := names[v]; n != "" {
				it["device_name"] = n
			}
		}
		if v, _ := it["decided_by"].(string); v != "" {
			if n := names[v]; n != "" {
				it["decided_by_name"] = n
			}
		}
		if v, _ := it["file_id"].(string); v != "" {
			if n := fileNames[v]; n != "" {
				it["file_name"] = n
			}
		}
		if jid, _ := it["job_id"].(string); jid != "" {
			if ji, ok := jobs[jid]; ok {
				cmd, summary, detail := describeJobPayloadDetail(ji.kind, ji.args, ji.detail)
				if cmd != "" {
					it["command"] = cmd
				}
				if summary != "" {
					it["payload_summary"] = summary
				}
				if detail != nil {
					it["action_detail"] = detail
				}
				d, _ := parseJobDetail(ji.detail)
				winID := d.WindowID
				if winID == "" {
					winID = jsonStr(parseJobArgs(ji.args), "window_id")
				}
				winTitle, app := d.WindowTitle, d.App
				if winID != "" && (winTitle == "" || app == "") && ji.deviceID != "" {
					t, a := h.lookupDeviceWindow(ji.deviceID, winID)
					if winTitle == "" {
						winTitle = t
					}
					if app == "" {
						app = a
					}
				}
				if winTitle != "" {
					it["window_title"] = winTitle
				}
				if app != "" {
					it["app"] = app
				}
				if winID != "" {
					if curSum, _ := it["summary"].(string); curSum != "" {
						if next := applyWindowLabelToSummary(curSum, winID, winTitle, app); next != curSum {
							it["summary"] = next
						}
					}
				}
			}
		}
	}
}

// adminGetApproval は単体取得 GET /api/admin/approvals/{id} (H5)。
func (h *Hub) adminGetApproval(r *http.Request, s *session) (int, any, *apiError) {
	id := r.PathValue("id")
	h.sweepApprovals()
	items, _, err := h.queryApprovalItems("id=?", "rowid ASC", 1, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if len(items) == 0 {
		h.audit(s.ID, "admin.approvals.read", id, false, "not_found")
		return 0, nil, errNotFound
	}
	h.audit(s.ID, "admin.approvals.read", id, true, "")
	return 200, items[0], nil
}

func (h *Hub) decideApproval(r *http.Request, s *session) (int, any, *apiError) {
	var in struct {
		Decision string
		ValidFor *int64 `json:"valid_for_sec"`
		Reason   string `json:"reason"`
	}
	if e := decode(r, &in); e != nil {
		return 0, nil, e
	}
	if !slices.Contains([]string{"allow", "deny"}, in.Decision) ||
		(in.ValidFor != nil && (*in.ValidFor <= 0 || *in.ValidFor > h.setting("approval_valid_max_sec"))) {
		return 0, nil, errBad
	}
	h.sweepApprovals()
	id := r.PathValue("id")
	var job, file sql.NullString
	var requester string
	if h.db.QueryRow(`SELECT job_id,file_id,requester_id FROM approvals WHERE id=? AND state='pending'`, id).Scan(&job, &file, &requester) != nil {
		return 0, nil, errNotFound
	}
	if in.Decision == "allow" {
		// 許可の瞬間にもし依頼者が停止・無効になっていれば許可しない(緊急停止を優先)
		var p Principal
		if h.db.QueryRow(`SELECT id,name,kind,disabled FROM principals WHERE id=?`, requester).
			Scan(&p.ID, &p.Name, &p.Kind, &p.Disabled) != nil || !h.Active(p) {
			return 0, nil, fail(409, "conflict", "依頼者が停止中か無効です")
		}
		if file.String != "" && h.decide(p, Access{Permission: "file.delete"}) == Deny {
			return 0, nil, fail(409, "conflict", "依頼者は今は削除できません")
		}
	}
	state, jobState, valid := "denied", "cancelled", int64(0)
	if in.Decision == "allow" {
		state, jobState = "allowed", "queued"
		if in.ValidFor != nil && file.String == "" {
			valid = h.now().Unix() + *in.ValidFor
		}
	}
	if len(in.Reason) > 500 {
		return 0, nil, errBad
	}
	res, err := h.db.Exec(`UPDATE approvals SET state=?,valid_until=?,decided_by=?,decided_at=?,decision_reason=? WHERE id=? AND state='pending'`,
		state, valid, s.ID, h.now().Unix(), in.Reason, id)
	if err != nil {
		return 0, nil, errInternal
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, nil, errNotFound
	}
	if job.String != "" {
		h.db.Exec(`UPDATE jobs SET state=?,updated_at=? WHERE id=? AND state='awaiting_approval'`, jobState, h.now().Unix(), job.String)
		h.emit(resJobsPfx+job.String, requester)
		h.publishJobEvent(job.String)
		h.signal()
	}
	if file.String != "" && in.Decision == "allow" {
		if h.removeFile(file.String) != nil {
			return 0, nil, errInternal
		}
		h.emit(resFiles)
		h.publishDomainEvent("file", file.String, "deleted")
	}
	h.audit(s.ID, "approval."+in.Decision, id, true, "")
	h.publishDomainEvent("approval", id, state)
	h.recordActivity("approval", s.ID, requester, "承認"+map[string]string{"allow": "許可", "deny": "拒否"}[in.Decision]+": "+id, "approval", id, in.Decision == "deny", map[string]string{"deny": "approval_denied"}[in.Decision])
	h.publishBadges()
	return 204, nil, nil
}
