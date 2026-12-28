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
	return id, nil
}

// sweepApprovals は期限切れの承認待ちと、その仕事を閉じる。
func (h *Hub) sweepApprovals() {
	now := h.now().Unix()
	h.db.Exec(`UPDATE jobs SET state='cancelled',updated_at=? WHERE state='awaiting_approval'
		AND id IN(SELECT job_id FROM approvals WHERE state='pending' AND expires_at<=?)`, now, now)
	h.db.Exec(`UPDATE approvals SET state='expired' WHERE state='pending' AND expires_at<=?`, now)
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
	args = append(args, p.Limit+1)
	rows, err := h.db.Query(`SELECT rowid,id,requester_id,permission,summary,state,coalesce(device_id,''),coalesce(path,''),expires_at,coalesce(decided_by,''),coalesce(decided_at,0),coalesce(decision_reason,''),coalesce(reason,''),coalesce(risk,'medium')
		FROM approvals WHERE `+strings.Join(where, " AND ")+` ORDER BY `+p.orderSQL("rowid")+` LIMIT ?`, args...)
	if err != nil {
		return 0, nil, errInternal
	}
	defer rows.Close()
	items := []map[string]any{}
	seqs := []int64{}
	for rows.Next() {
		var rid int64
		var id, req, perm, summary, state, dev, path, decidedBy, decReason, reason, risk string
		var exp, decidedAt int64
		if rows.Scan(&rid, &id, &req, &perm, &summary, &state, &dev, &path, &exp, &decidedBy, &decidedAt, &decReason, &reason, &risk) != nil {
			return 0, nil, errInternal
		}
		m := map[string]any{
			"cursor": encodeCursor(rid),
			"id": id, "requester_id": req, "permissions": strings.Split(perm, ","),
			"summary": summary, "reason": reason, "risk": risk,
			"state": state, "device_id": dev, "path": path, "expires_at": rfc(exp),
			"decided_by": decidedBy, "decision_reason": decReason,
		}
		if decidedAt > 0 {
			m["decided_at"] = rfc(decidedAt)
		} else {
			m["decided_at"] = ""
		}
		items = append(items, m)
		seqs = append(seqs, rid)
	}
	if rows.Err() != nil {
		return 0, nil, errInternal
	}
	rows.Close()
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
		h.signal()
	}
	if file.String != "" && in.Decision == "allow" {
		if h.removeFile(file.String) != nil {
			return 0, nil, errInternal
		}
		h.emit(resFiles)
	}
	h.audit(s.ID, "approval."+in.Decision, id, true, "")
	h.recordActivity("approval", s.ID, requester, "承認"+map[string]string{"allow": "許可", "deny": "拒否"}[in.Decision]+": "+id, "approval", id, in.Decision == "deny", map[string]string{"deny": "approval_denied"}[in.Decision])
	return 204, nil, nil
}
